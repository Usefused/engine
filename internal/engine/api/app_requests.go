package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/strictjson"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
)

const (
	// defaultAppRequestWaitCap bounds synchronous duplicate waiters when no Prefer header is supplied.
	defaultAppRequestWaitCap = 5 * time.Second
	// appRequestPollMinDelay and appRequestPollMaxDelay jitter polling without holding DB tx or worker slots.
	appRequestPollMinDelay = 50 * time.Millisecond
	appRequestPollMaxDelay = 200 * time.Millisecond
	// maxAppRequestReconcileBodyBytes caps operator reconciliation request payloads.
	maxAppRequestReconcileBodyBytes = 4096
)

// canonicalSHA256Hex JSON-encodes, canonicalizes, and returns the lowercase SHA-256 hex digest of v.
func canonicalSHA256Hex(v any) (string, error) {
	encoded, err := json.Marshal(v)
	// Reject unserializable values before attempting canonicalization.
	if err != nil {
		return "", err
	}
	canonical, err := canonicaljson.Canonicalize(encoded)
	// Reject duplicate keys, invalid UTF-8, or oversized canonical JSON.
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// parseOptionalAppRequestIdempotencyKey validates an optional bounded visible-ASCII
// Idempotency-Key header and returns its raw value and lowercase SHA-256 hex digest.
func parseOptionalAppRequestIdempotencyKey(request *http.Request) (string, string, *restExecutionError) {
	values := request.Header.Values("Idempotency-Key")
	// Omitted header means a keyless request; policy decides whether that is allowed.
	if len(values) == 0 {
		return "", "", nil
	}
	// Reject duplicate, empty, whitespace-padded, or oversized headers so digest identity is unique.
	if len(values) != 1 || len(values[0]) == 0 || len(values[0]) > 256 || strings.TrimSpace(values[0]) != values[0] {
		return "", "", newRESTExecutionError(http.StatusBadRequest, "invalid_request", "a valid Idempotency-Key is required")
	}
	for _, ch := range values[0] {
		// Reject control characters and whitespace so header and digest stay unambiguous.
		if ch < 0x21 || ch > 0x7e {
			return "", "", newRESTExecutionError(http.StatusBadRequest, "invalid_request", "Idempotency-Key must contain visible ASCII characters")
		}
	}
	digest := sha256.Sum256([]byte(values[0]))
	return values[0], hex.EncodeToString(digest[:]), nil
}

// normalizeInputWithSchemaDefaults fills missing optional top-level object properties
// from the entry schema's declared default values so equivalent requests hash identically.
func normalizeInputWithSchemaDefaults(rawInput json.RawMessage, schema map[string]any) json.RawMessage {
	// Skip normalization when either raw input or schema metadata is absent.
	if len(rawInput) == 0 || schema == nil {
		return rawInput
	}
	props, ok := schema["properties"].(map[string]any)
	// Only object schemas with declared properties can supply default values.
	if !ok || len(props) == 0 {
		return rawInput
	}
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(rawInput))
	dec.UseNumber()
	// Non-object JSON inputs are left untouched so fingerprinting preserves exact input semantics.
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return rawInput
	}
	changed := false
	for name, rawProp := range props {
		// Preserve caller-supplied keys verbatim, including explicit null or zero values.
		if _, present := obj[name]; present {
			continue
		}
		prop, ok := rawProp.(map[string]any)
		// Ignore malformed schema property descriptors rather than panicking or guessing defaults.
		if !ok {
			continue
		}
		// Inject only explicit schema defaults for omitted top-level properties.
		if defVal, hasDefault := prop["default"]; hasDefault {
			obj[name] = defVal
			changed = true
		}
	}
	// Avoid re-marshaling when no default was applied so exact caller JSON stays intact.
	if !changed {
		return rawInput
	}
	encoded, err := json.Marshal(obj)
	// Fall back to raw input if re-encoding unexpectedly fails.
	if err != nil {
		return rawInput
	}
	return encoded
}

// computeAppRequestFingerprint builds a canonical SHA-256 fingerprint from the logical
// operation, normalized input, bucket override, selectors, and pagination controls.
// Tracing headers, Prefer/wait, transport, raw tokens, and current app version are excluded.
func computeAppRequestFingerprint(publicOp string, decoded restExecutionRequest, inputSchema map[string]any) (string, error) {
	normalizedInput := normalizeInputWithSchemaDefaults(decoded.Input, inputSchema)
	var canonicalInput json.RawMessage
	// Canonicalize non-empty input before embedding so key order cannot alter the fingerprint.
	if len(normalizedInput) > 0 {
		canon, err := canonicaljson.Canonicalize(normalizedInput)
		if err != nil {
			return "", err
		}
		canonicalInput = canon
	}
	return canonicalSHA256Hex(struct {
		Operation  string                 `json:"operation"`
		Input      json.RawMessage        `json:"input"`
		BucketID   *uuid.UUID             `json:"bucket_id,omitempty"`
		Selector   *restExecutionSelector `json:"selector,omitempty"`
		Pagination *restPaginationIntent  `json:"pagination,omitempty"`
	}{
		Operation:  publicOp,
		Input:      canonicalInput,
		BucketID:   decoded.BucketID,
		Selector:   decoded.Selector,
		Pagination: decoded.Pagination,
	})
}

// computeEntrySchemaDigest hashes the entry's input and output schemas canonically.
func computeEntrySchemaDigest(inSchema, outSchema map[string]any) string {
	digest, err := canonicalSHA256Hex(struct {
		Input  map[string]any `json:"input"`
		Output map[string]any `json:"output"`
	}{Input: inSchema, Output: outSchema})
	// Omit digest on unexpected schema serialization errors so callers handle absence explicitly.
	if err != nil {
		return ""
	}
	return "sha256:" + digest
}

// appRequestAuthScope records the originating principal's routing and token-policy
// boundary inside fused_app_requests so replays can verify scope consistency.
type appRequestAuthScope struct {
	BucketID          string   `json:"bucket_id,omitempty"`
	AllowAll          bool     `json:"allow_all"`
	AllowedOperations []string `json:"allowed_operations,omitempty"`
	BindingMode       string   `json:"binding_mode,omitempty"`
}

// encodeAppRequestAuthScope captures the originating principal's routing scope for retry verification.
func encodeAppRequestAuthScope(identity auth.RuntimeIdentity, bucketID *uuid.UUID) (json.RawMessage, error) {
	scope := appRequestAuthScope{
		AllowAll:          identity.TokenPolicy.AllowAll,
		AllowedOperations: identity.TokenPolicy.AllowedOperations,
		BindingMode:       string(identity.BindingMode),
	}
	// Persist only nonzero explicit bucket overrides so nil/default routing encodes cleanly as omitted.
	if bucketID != nil && *bucketID != uuid.Nil {
		scope.BucketID = bucketID.String()
	}
	return json.Marshal(scope)
}

// appRequestAdmissionContext holds resolved inputs for executing a unified app request with fencing.
type appRequestAdmissionContext struct {
	scope         *store.AppRuntime
	identity      auth.RuntimeIdentity
	bundle        *store.UnifiedAppBundle
	resolvedEntry *resolvedUnifiedAppEntry
	decoded       restExecutionRequest
	canonical     []byte
	rawKey        string
	keyHash       string
	wait          time.Duration
	waitRequested bool
}

// isIndeterminateAppRequestFailure reports whether a failed call may have reached
// the provider with an unknown outcome and must therefore pin the fence unresolved.
func isIndeterminateAppRequestFailure(ctx context.Context, env capabilityExecutionEnvelope, runErr *restExecutionError) bool {
	// Function execution explicitly classifies ambiguous post-dispatch outcomes as indeterminate.
	if env.Status == "indeterminate" {
		return true
	}
	// Caller cancellation or context deadline after dispatch leaves provider state unknown.
	if ctx.Err() != nil {
		return true
	}
	// No REST error object means the failure was already classified via env.Status.
	if runErr == nil {
		return false
	}
	// Explicit unresolved replay conflicts remain pinned unresolved.
	if runErr.code == "idempotency_unresolved" {
		return true
	}
	// Transport timeouts, resets, and upstream 408/502/503/504 responses cannot prove non-execution.
	switch runErr.status {
	case http.StatusRequestTimeout, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// executeUnifiedAppWithRequestFence enforces idempotency mode ("on"|"off"|"required"),
// checks existing fences before expected_app_id / current-version schema validation, and
// coordinates atomic winner/loser admission with bounded waiters.
func (s *EngineGRPCServer) executeUnifiedAppWithRequestFence(
	writer http.ResponseWriter,
	request *http.Request,
	ac appRequestAdmissionContext,
) (handled bool, result capabilityExecutionEnvelope, requestErr *restExecutionError) {
	mode := "on"
	// Default to "on" unless the manifest entry declares an explicit idempotency policy.
	if ac.resolvedEntry != nil && ac.resolvedEntry.Entry != nil && ac.resolvedEntry.Entry.Idempotency != "" {
		mode = ac.resolvedEntry.Entry.Idempotency
	}
	// Explicit "off" always executes independently without touching fused_app_requests.
	if mode == "off" {
		return false, capabilityExecutionEnvelope{}, nil
	}
	// Missing key on "required" rejects immediately with 400 before dispatch.
	if ac.keyHash == "" {
		if mode == "required" {
			return true, capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusBadRequest, "idempotency_key_required", "Idempotency-Key is required for this operation")
		}
		// Keyless "on" permits independent executions (e.g., two intentional keyless escalations).
		return false, capabilityExecutionEnvelope{}, nil
	}
	reqStore, ok := s.store.(store.AppRequestStore)
	// Always fail closed when durable request storage is unavailable.
	if !ok {
		return true, capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "app request idempotency storage is unavailable")
	}
	var inSchema, outSchema map[string]any
	if ac.resolvedEntry != nil && ac.resolvedEntry.Entry != nil {
		inSchema = ac.resolvedEntry.Entry.InputSchema
		outSchema = ac.resolvedEntry.Entry.OutputSchema
	}
	fingerprint, err := computeAppRequestFingerprint(ac.resolvedEntry.PublicPath, ac.decoded, inSchema)
	// Reject uncanonicalizable request bodies before checking or inserting durable fences.
	if err != nil {
		return true, capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusBadRequest, "invalid_request", "request input cannot be fingerprinted")
	}
	schemaDigest := computeEntrySchemaDigest(inSchema, outSchema)
	// Check existing fence FIRST so retries never fail on expected_app_id or newer version schema checks.
	existing, err := reqStore.GetAppRequestByIdentity(request.Context(), store.AppRequestIdentity{
		AccountID:          ac.identity.AccountID,
		AppFamilyID:        ac.identity.AppFamilyID,
		PublicOperation:    ac.resolvedEntry.PublicPath,
		CallerPrincipalID:  ac.identity.PrincipalID,
		IdempotencyKeyHash: ac.keyHash,
	})
	// Serve existing fence immediately on lookup hit before enforcing current-version admission guards.
	if err == nil && existing != nil {
		res, reqErr := s.serveExistingAppRequest(writer, request, reqStore, existing, ac, fingerprint, schemaDigest)
		return true, res, reqErr
	}
	// Any DB error other than authoritative absence must fail closed with 503.
	if err != nil && !errors.Is(err, store.ErrAppRequestNotFound) {
		return true, capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "app request storage is unavailable")
	}
	// Only new admissions enforce expected_app_id against the current promoted version.
	if reqErr := validateUnifiedAppExpectedVersion(ac.decoded.ExpectedAppID, ac.identity.AppID); reqErr != nil {
		return true, capabilityExecutionEnvelope{}, reqErr
	}
	// Reject function-disallowed selectors/pagination only after ruling out a retry hit.
	if reqErr := validateUnifiedAppRESTControls(ac.decoded, ac.resolvedEntry.EntryKind); reqErr != nil {
		return true, capabilityExecutionEnvelope{}, reqErr
	}
	authScopeJSON, err := encodeAppRequestAuthScope(ac.identity, ac.decoded.BucketID)
	// Fail closed rather than reserving a fence with corrupt or empty auth scope metadata.
	if err != nil {
		return true, capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "failed to encode app request auth scope")
	}
	// Build fence row and optional initial ExecutionResult for function entries inside one tx.
	executionKind := ac.resolvedEntry.EntryKind
	if executionKind != "native" {
		executionKind = "function"
	}
	fence := store.AppRequest{
		ID:                   uuid.New(),
		AccountID:            ac.identity.AccountID,
		AppFamilyID:          ac.identity.AppFamilyID,
		PublicOperation:      ac.resolvedEntry.PublicPath,
		CallerPrincipalID:    ac.identity.PrincipalID,
		IdempotencyKeyHash:   ac.keyHash,
		RequestFingerprint:   fingerprint,
		OriginalAppID:        ac.identity.AppID,
		OriginalAppVersion:   ac.scope.Version,
		OriginalEntryID:      ac.resolvedEntry.EntryID,
		OriginalSchemaDigest: schemaDigest,
		AuthScopeJSON:        authScopeJSON,
		ExecutionKind:        executionKind,
	}
	var initialResult *store.ExecutionResult
	var initialHandle string
	// Function entries atomically reserve their durable execution result alongside the request fence.
	if executionKind == "function" {
		handle, handleHash, hErr := newExecutionReadHandle()
		if hErr != nil {
			return true, capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "failed to mint execution read handle")
		}
		initialHandle = handle
		execID := uuid.New()
		runManifest := synthesizeV2RunManifest(ac.resolvedEntry)
		rec := store.ExecutionResult{
			ID:                 execID,
			AccountID:          ac.identity.AccountID,
			AppFamilyID:        ac.identity.AppFamilyID,
			AppID:              ac.identity.AppID,
			AppVersion:         ac.scope.Version,
			EntryID:            ac.resolvedEntry.EntryID,
			PublicOperation:    ac.resolvedEntry.PublicPath,
			AppTokenID:         ac.identity.TokenID,
			PrincipalID:        ac.identity.PrincipalID,
			ReadHandleHash:     handleHash,
			IdempotencyKeyHash: ac.keyHash,
			Status:             "queued",
			Input:              ac.decoded.Input,
			Mode:               "live",
			BucketID:           ac.decoded.BucketID,
			Recovery:           runManifest.Recovery,
			RecoveryOrigin:     ac.identity.RecoveryOrigin,
		}
		fence.ExecutionID = &execID
		initialResult = &rec
	}
	// Reserve atomically and commit BEFORE acquiring any worker or provider slot.
	reserved, created, err := reqStore.ReserveAppRequest(request.Context(), fence, initialResult)
	if err != nil {
		return true, capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "app request reservation failed")
	}
	// Lost a concurrent admission race: transaction is already closed, zero worker slots held.
	if !created {
		res, reqErr := s.serveExistingAppRequest(writer, request, reqStore, reserved, ac, fingerprint, schemaDigest)
		return true, res, reqErr
	}
	res, reqErr := s.runWinningAppRequest(request.Context(), reqStore, reserved, ac, initialResult, initialHandle)
	return true, res, reqErr
}

// runWinningAppRequest marks the fence running, executes the admitted operation once,
// and commits either a terminal replayable outcome or an unresolved fence on unknown outcome.
func (s *EngineGRPCServer) runWinningAppRequest(
	ctx context.Context,
	reqStore store.AppRequestStore,
	reserved *store.AppRequest,
	ac appRequestAdmissionContext,
	initialResult *store.ExecutionResult,
	initialHandle string,
) (capabilityExecutionEnvelope, *restExecutionError) {
	// Mark fence running BEFORE starting any external work; abort immediately on persistence failure.
	if err := reqStore.MarkAppRequestRunning(ctx, reserved.ID); err != nil {
		slog.ErrorContext(ctx, "Failed to mark app request running", slog.String("request_id", reserved.ID.String()), slog.Any("error", err))
		return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "app request state transition failed")
	}
	var env capabilityExecutionEnvelope
	var runErr *restExecutionError
	// Dispatch native entries through the zero-JS path and function entries through the worker runtime.
	if reserved.ExecutionKind == "native" {
		env, runErr = s.executeNativeUnifiedAppEntry(ctx, ac.identity, ac.scope.Version, ac.resolvedEntry, ac.decoded, ac.canonical, ac.rawKey, models.EngineExecutionTransportREST)
	} else {
		results, ok := s.store.(store.ExecutionResultStore)
		// Abort and close the fence cleanly if execution result storage disappeared after reservation.
		if !ok {
			if cErr := reqStore.CompleteAppRequest(context.WithoutCancel(ctx), reserved.ID, "failed", http.StatusServiceUnavailable, nil, "runtime_unavailable", "execution result store unavailable", store.DefaultAppRequestTTL); cErr != nil {
				slog.ErrorContext(ctx, "Failed to complete app request after missing result store", slog.String("request_id", reserved.ID.String()), slog.Any("error", cErr))
			}
			return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "execution result store unavailable")
		}
		runManifest := synthesizeV2RunManifest(ac.resolvedEntry)
		spec := capabilityRunSpec{
			transport:          models.EngineExecutionTransportREST,
			identity:           ac.identity,
			version:            ac.scope.Version,
			bundle:             ac.bundle,
			manifest:           runManifest,
			resolvedEntry:      ac.resolvedEntry,
			EntryID:            ac.resolvedEntry.EntryID,
			PublicOperation:    ac.resolvedEntry.PublicPath,
			input:              ac.decoded.Input,
			mode:               "live",
			bucketID:           ac.decoded.BucketID,
			idempotencyKeyHash: ac.keyHash,
		}
		prepared, prepErr := s.prepareCapabilityRun(ctx, spec)
		// Pre-dispatch preparation failures are safe to mark failed with no provider side effects.
		if prepErr != nil {
			if cErr := reqStore.CompleteAppRequest(context.WithoutCancel(ctx), reserved.ID, "failed", prepErr.status, nil, prepErr.code, prepErr.message, store.DefaultAppRequestTTL); cErr != nil {
				slog.ErrorContext(ctx, "Failed to complete app request after preparation failure", slog.String("request_id", reserved.ID.String()), slog.Any("error", cErr))
				return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "failed to persist app request outcome")
			}
			return capabilityExecutionEnvelope{}, prepErr
		}
		prepared.id = initialResult.ID
		prepared.readHandle = initialHandle
		prepared.results = results
		prepared.created = true
		env, runErr = s.runAdmittedCapability(ctx, spec, prepared)
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	// Persist unresolved fence with expires_at=NULL whenever provider outcome is indeterminate,
	// timed out, reset, cancelled, or returned an ambiguous 408/502/503/504 failure.
	if isIndeterminateAppRequestFailure(ctx, env, runErr) {
		code, msg := "execution_interrupted", "provider outcome is unresolved"
		if env.Error != nil {
			code = env.Error.Code
			msg = env.Error.Message
		}
		if runErr != nil {
			code = runErr.code
			msg = runErr.message
		}
		if err := reqStore.MarkAppRequestUnresolved(finishCtx, reserved.ID, code, msg); err != nil {
			slog.ErrorContext(ctx, "Failed to mark app request unresolved", slog.String("request_id", reserved.ID.String()), slog.Any("error", err))
			return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "failed to persist unresolved app request state")
		}
		return env, runErr
	}
	// Persist non-sensitive replayable error envelope when a deterministic failure occurred.
	if runErr != nil {
		body, marshalErr := json.Marshal(restExecutionErrorEnvelope{Error: restExecutionErrorBody{Code: runErr.code, Message: runErr.message, Details: runErr.details}})
		// Drop oversized or unmarshalable error bodies rather than persisting unbounded JSONB.
		if marshalErr != nil || len(body) > store.MaxAppRequestResponseBytes {
			body = nil
		}
		if err := reqStore.CompleteAppRequest(finishCtx, reserved.ID, "failed", runErr.status, body, runErr.code, runErr.message, store.DefaultAppRequestTTL); err != nil {
			slog.ErrorContext(ctx, "Failed to complete failed app request", slog.String("request_id", reserved.ID.String()), slog.Any("error", err))
			return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "failed to persist app request outcome")
		}
		return env, runErr
	}
	replayEnv := env
	// Never persist one-time execution read handles inside replayable fence records.
	replayEnv.ReadHandle = ""
	body, marshalErr := json.Marshal(replayEnv)
	// Surface serialization failure as 503 and pin the fence unresolved since execution already completed.
	if marshalErr != nil {
		slog.ErrorContext(ctx, "Failed to marshal app request replay envelope", slog.String("request_id", reserved.ID.String()), slog.Any("error", marshalErr))
		if uErr := reqStore.MarkAppRequestUnresolved(finishCtx, reserved.ID, "response_serialization_failed", "response could not be serialized for replay"); uErr != nil {
			slog.ErrorContext(ctx, "Failed to mark app request unresolved after marshal failure", slog.String("request_id", reserved.ID.String()), slog.Any("error", uErr))
		}
		return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "failed to persist app request outcome")
	}
	// Enforce the 16 MiB replay ceiling before persisting to PostgreSQL JSONB.
	if len(body) > store.MaxAppRequestResponseBytes {
		const tooLargeMsg = "response exceeded the 16 MiB replay storage limit"
		if err := reqStore.CompleteAppRequest(finishCtx, reserved.ID, "failed", http.StatusBadGateway, nil, "response_too_large", tooLargeMsg, store.DefaultAppRequestTTL); err != nil {
			slog.ErrorContext(ctx, "Failed to persist response_too_large app request failure", slog.String("request_id", reserved.ID.String()), slog.Any("error", err))
			return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "failed to persist app request outcome")
		}
		return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusBadGateway, "response_too_large", tooLargeMsg)
	}
	termStatus := "succeeded"
	errCode, errMsg := "", ""
	// Record logical failed function outcomes with status="failed" while retaining the replay envelope.
	if env.Status == "failed" {
		termStatus = "failed"
		if env.Error != nil {
			errCode = env.Error.Code
			errMsg = env.Error.Message
		}
	}
	if err := reqStore.CompleteAppRequest(finishCtx, reserved.ID, termStatus, http.StatusOK, body, errCode, errMsg, store.DefaultAppRequestTTL); err != nil {
		slog.ErrorContext(ctx, "Failed to complete app request", slog.String("request_id", reserved.ID.String()), slog.Any("error", err))
		return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "failed to persist app request outcome")
	}
	return env, nil
}

// resolveOriginalEntrySchemas loads the original version's entry input/output schemas
// when a retry arrives after traffic promotion (OriginalAppID != current AppID).
func (s *EngineGRPCServer) resolveOriginalEntrySchemas(ctx context.Context, existing *store.AppRequest) (map[string]any, map[string]any, bool) {
	bundle, _, found, reqErr := s.loadVerifiedUnifiedAppBundle(ctx, existing.OriginalAppID)
	// Return unavailable if the historical bundle cannot be loaded or verified.
	if reqErr != nil || !found || bundle == nil {
		return nil, nil, false
	}
	resolved, err := resolveUnifiedAppEntry(bundle.Manifest, existing.PublicOperation)
	// Fall back if the original operation entry cannot be resolved cleanly from the bundle.
	if err != nil || resolved == nil || resolved.Entry == nil {
		return nil, nil, false
	}
	return resolved.Entry.InputSchema, resolved.Entry.OutputSchema, true
}

// serveExistingAppRequest validates fingerprint, live authorization, schema compatibility,
// and either replays a terminal outcome, returns unresolved conflict, or runs a bounded
// cancellable waiter without holding open transactions or worker slots.
func (s *EngineGRPCServer) serveExistingAppRequest(
	writer http.ResponseWriter,
	request *http.Request,
	reqStore store.AppRequestStore,
	existing *store.AppRequest,
	ac appRequestAdmissionContext,
	fingerprint string,
	schemaDigest string,
) (capabilityExecutionEnvelope, *restExecutionError) {
	effectiveFingerprint := fingerprint
	// Across a promotion (v1 -> v2), normalize against the original version's schema defaults
	// (or canonical raw input if unavailable) before declaring a fingerprint conflict.
	if existing.OriginalAppID != ac.identity.AppID {
		var origInSchema map[string]any
		if inSchema, _, ok := s.resolveOriginalEntrySchemas(request.Context(), existing); ok {
			origInSchema = inSchema
		}
		if origFP, fpErr := computeAppRequestFingerprint(ac.resolvedEntry.PublicPath, ac.decoded, origInSchema); fpErr == nil {
			effectiveFingerprint = origFP
		}
	}
	// Step 1: Reject different logical request bodies without leaking prior inputs.
	if existing.RequestFingerprint != effectiveFingerprint {
		return capabilityExecutionEnvelope{}, newRESTExecutionErrorWithDetails(http.StatusConflict, "idempotency_conflict",
			"This idempotency key was already used for a different request. Fused rejected this request before calling the provider.",
			map[string]any{"provider_execution": "not_started"})
	}
	// Step 2: Re-authorize principal, live operation allowlist, recorded auth scope, bucket, and service status.
	if existing.CallerPrincipalID != ac.identity.PrincipalID || !ac.identity.AllowsOperation(existing.PublicOperation) {
		return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusForbidden, "operation_not_allowed", "caller is not authorized for this request")
	}
	boundBucket, reqErr := s.checkAppRequestAuthScope(request.Context(), existing, ac)
	if reqErr != nil {
		return capabilityExecutionEnvelope{}, reqErr
	}
	// Step 3: Verify compatible schema digest before replaying.
	if existing.OriginalSchemaDigest != "" && schemaDigest != "" && existing.OriginalSchemaDigest != schemaDigest {
		return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusConflict, "idempotency_conflict", "idempotency key belongs to an incompatible schema version")
	}
	// Step 4/5/6: Evaluate current state, waiting boundedly if queued or running.
	if env, done, reqErr := evaluateAppRequestState(writer, existing); done {
		return env, reqErr
	}
	waitBudget := defaultAppRequestWaitCap
	// Honor an explicit Prefer wait budget when the caller requested async/bounded waiting.
	if ac.waitRequested {
		waitBudget = ac.wait
	}
	rawToken, _ := restBearerToken(request)
	reauthorize := func(ctx context.Context, latest *store.AppRequest) *restExecutionError {
		return s.reauthorizeAppRequestReplay(ctx, ac.identity, latest, boundBucket, rawToken)
	}
	return s.waitForAppRequest(writer, request.Context(), reqStore, existing, ac.identity, ac.waitRequested, waitBudget, reauthorize)
}

// checkAppRequestAuthScope validates recorded AuthScopeJSON (failing closed when
// empty or malformed), checks bucket/policy/binding-mode consistency, enforces live
// bucket authorization, and rejects replay if a pinned service is currently disabled.
func (s *EngineGRPCServer) checkAppRequestAuthScope(ctx context.Context, existing *store.AppRequest, ac appRequestAdmissionContext) (*uuid.UUID, *restExecutionError) {
	// Missing auth scope metadata must fail closed rather than skipping scope verification.
	if len(existing.AuthScopeJSON) == 0 {
		return nil, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "app request auth scope metadata is missing")
	}
	var recorded appRequestAuthScope
	// Corrupt stored auth scope must fail closed instead of admitting replay.
	if err := json.Unmarshal(existing.AuthScopeJSON, &recorded); err != nil {
		return nil, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "app request auth scope metadata is invalid")
	}
	requested := ""
	if ac.decoded.BucketID != nil && *ac.decoded.BucketID != uuid.Nil {
		requested = ac.decoded.BucketID.String()
	}
	// Reject retries whose explicit bucket override differs from the recorded scope.
	if recorded.BucketID != requested {
		return nil, newRESTExecutionError(http.StatusForbidden, "access_denied", "idempotency key auth scope does not match requested bucket")
	}
	// Reject retries when the caller's token binding mode changed from the original request.
	if recorded.BindingMode != "" && recorded.BindingMode != string(ac.identity.BindingMode) {
		return nil, newRESTExecutionError(http.StatusForbidden, "access_denied", "idempotency key auth scope does not match caller binding mode")
	}
	// Verify the recorded scope actually authorized the operation (guards against tampered/corrupt rows).
	if !recorded.AllowAll {
		found := false
		for _, op := range recorded.AllowedOperations {
			if op == existing.PublicOperation {
				found = true
				break
			}
		}
		if !found {
			return nil, newRESTExecutionError(http.StatusForbidden, "operation_not_allowed", "recorded auth scope does not permit this operation")
		}
	}
	var boundBucket *uuid.UUID
	// Enforce live bucket authorization whenever a bucket override is bound to the fence.
	if recorded.BucketID != "" {
		parsed, err := uuid.Parse(recorded.BucketID)
		if err != nil || parsed == uuid.Nil {
			return nil, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "recorded bucket scope is invalid")
		}
		boundBucket = &parsed
		if reqErr := s.authorizeRuntimeBucket(ctx, capabilityRunSpec{identity: ac.identity, bucketID: boundBucket}); reqErr != nil {
			return nil, reqErr
		}
	}
	// Stop replay immediately if any pinned service backing this entry has been disabled.
	if checker, ok := s.restRuntime.(interface{ IsServiceDisabled(uuid.UUID) bool }); ok && ac.resolvedEntry != nil {
		for _, pin := range ac.resolvedEntry.AllowedOperationPins {
			if checker.IsServiceDisabled(pin.ServiceID) {
				return nil, newRESTExecutionError(http.StatusForbidden, "service_disabled", "service backing this operation is disabled")
			}
		}
	}
	return boundBucket, nil
}

// reauthorizeAppRequestReplay re-checks live token validity, operation allowlist,
// and bound bucket authority right before waitForAppRequest returns a replay or handle.
func (s *EngineGRPCServer) reauthorizeAppRequestReplay(
	ctx context.Context,
	identity auth.RuntimeIdentity,
	latest *store.AppRequest,
	boundBucket *uuid.UUID,
	rawToken string,
) *restExecutionError {
	liveIdentity := identity
	// Re-validate the bearer token against live authority so mid-wait revocations deny replay.
	if s.tokenValidator != nil && rawToken != "" {
		validated, err := s.tokenValidator.Validate(ctx, identity.AppID, rawToken)
		if err != nil || validated.PrincipalID != latest.CallerPrincipalID {
			return newRESTExecutionError(http.StatusUnauthorized, "authentication_failed", "app authentication is no longer valid")
		}
		liveIdentity = validated
	}
	// Deny replay if the token's operation allowlist was narrowed during the wait.
	if !liveIdentity.AllowsOperation(latest.PublicOperation) {
		return newRESTExecutionError(http.StatusForbidden, "operation_not_allowed", "caller is no longer authorized for this operation")
	}
	// Re-check live bucket authority when the fenced request used an explicit bucket override.
	if boundBucket != nil {
		if reqErr := s.authorizeRuntimeBucket(ctx, capabilityRunSpec{identity: liveIdentity, bucketID: boundBucket}); reqErr != nil {
			return reqErr
		}
	}
	return nil
}

// evaluateAppRequestState maps terminal and unresolved rows to immediate HTTP outcomes.
func evaluateAppRequestState(writer http.ResponseWriter, req *store.AppRequest) (capabilityExecutionEnvelope, bool, *restExecutionError) {
	switch req.Status {
	case "succeeded", "failed", "reconciled":
		writer.Header().Set("Idempotency-Replayed", "true")
		var env capabilityExecutionEnvelope
		// Replay the stored execution envelope directly when present and valid.
		if len(req.ResponseBody) > 0 && json.Unmarshal(req.ResponseBody, &env) == nil && env.ExecutionID != uuid.Nil {
			env.ReadHandle = ""
			return env, true, nil
		}
		// Fallback for failed envelopes recorded with error code/message only.
		status := http.StatusBadGateway
		if req.ResponseStatus != nil && *req.ResponseStatus >= 400 {
			status = *req.ResponseStatus
		}
		code := req.ErrorCode
		if code == "" {
			code = "execution_failed"
		}
		return capabilityExecutionEnvelope{}, true, newRESTExecutionError(status, code, req.ErrorMessage)
	case "unresolved":
		return capabilityExecutionEnvelope{}, true, newRESTExecutionErrorWithDetails(http.StatusConflict, "idempotency_unresolved",
			"An earlier request with this idempotency key has an unresolved provider outcome. Fused blocked this retry and did not call the provider again.",
			map[string]any{"provider_execution": "not_started", "previous_outcome": "unresolved"})
	default:
		return capabilityExecutionEnvelope{}, false, nil
	}
}

// waitForAppRequest polls authoritatively without open DB transactions or worker slots
// and re-checks live authorization before returning a replayed outcome or async handle.
func (s *EngineGRPCServer) waitForAppRequest(
	writer http.ResponseWriter,
	ctx context.Context,
	reqStore store.AppRequestStore,
	initial *store.AppRequest,
	identity auth.RuntimeIdentity,
	allowAsyncHandle bool,
	budget time.Duration,
	reauthorize func(context.Context, *store.AppRequest) *restExecutionError,
) (capabilityExecutionEnvelope, *restExecutionError) {
	deadline := time.Now().Add(budget)
	for {
		remaining := time.Until(deadline)
		// Exit loop once the caller's bounded wait budget is exhausted.
		if remaining <= 0 {
			break
		}
		jitter := appRequestPollMinDelay + time.Duration(rand.Int64N(int64(appRequestPollMaxDelay-appRequestPollMinDelay)))
		// Never sleep past the caller's remaining wait deadline.
		if jitter > remaining {
			jitter = remaining
		}
		timer := time.NewTimer(jitter)
		select {
		case <-ctx.Done():
			timer.Stop()
			return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusRequestTimeout, "request_cancelled", "request ended while waiting for existing execution")
		case <-timer.C:
		}
		latest, err := reqStore.GetAppRequestByID(ctx, initial.AccountID, initial.AppFamilyID, initial.ID)
		// Fail closed if authoritative fence status cannot be read during polling.
		if err != nil {
			return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "app request status unavailable")
		}
		if latest.Status == "succeeded" || latest.Status == "failed" || latest.Status == "reconciled" || latest.Status == "unresolved" {
			// Re-verify live token/operation authority before returning a completed replay.
			if reauthorize != nil {
				if authErr := reauthorize(ctx, latest); authErr != nil {
					return capabilityExecutionEnvelope{}, authErr
				}
			}
			env, _, reqErr := evaluateAppRequestState(writer, latest)
			return env, reqErr
		}
		initial = latest
	}
	// Perform one final authoritative read before deciding between 202 handle vs 409 retry-after.
	latest, err := reqStore.GetAppRequestByID(ctx, initial.AccountID, initial.AppFamilyID, initial.ID)
	if err != nil {
		return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "app request status unavailable")
	}
	// Re-verify live token/operation authority on the final return even if revoked during the wait.
	if reauthorize != nil {
		if authErr := reauthorize(ctx, latest); authErr != nil {
			return capabilityExecutionEnvelope{}, authErr
		}
	}
	if env, done, reqErr := evaluateAppRequestState(writer, latest); done {
		return env, reqErr
	}
	// Async callers receive a fresh short-lived principal-bound handle to poll the in-flight execution.
	if allowAsyncHandle && latest.ExecutionID != nil {
		handle, handleHash, err := newExecutionReadHandle()
		if err != nil {
			return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "failed to issue execution read handle")
		}
		if err := reqStore.IssueExecutionReadHandle(ctx, latest.AccountID, latest.AppFamilyID, *latest.ExecutionID, identity.PrincipalID, handleHash, store.DefaultExecutionReadHandleTTL); err != nil {
			return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "failed to persist execution read handle")
		}
		return capabilityExecutionEnvelope{
			Operation:   latest.PublicOperation,
			ExecutionID: *latest.ExecutionID,
			AppID:       latest.OriginalAppID,
			AppFamilyID: latest.AppFamilyID,
			Version:     latest.OriginalAppVersion,
			Status:      latest.Status,
			Mode:        "live",
			ReadHandle:  handle,
			CreatedAt:   latest.CreatedAt,
		}, nil
	}
	writer.Header().Set("Retry-After", "1")
	return capabilityExecutionEnvelope{}, newRESTExecutionErrorWithDetails(http.StatusConflict, "idempotency_in_progress",
		"An earlier request with this idempotency key is still running. Retry after the indicated delay.",
		map[string]any{"provider_execution": "not_started", "previous_outcome": "in_progress"})
}

// UnifiedAppRequestReconcileHandler resolves an unresolved fused_app_requests fence
// under explicit app manage authority and records a durable audit event.
func UnifiedAppRequestReconcileHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.app_request.reconcile")
		defer span.End()
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := accesscontrol.ActorFromContext(ctx)
		// Reject unauthenticated reconciliation requests before reading route parameters.
		if !ok {
			writeRESTExecutionError(w, newRESTExecutionError(http.StatusUnauthorized, "authentication_required", "authentication is required"))
			return
		}
		familyID, err := uuid.Parse(chi.URLParam(r, "family_id"))
		if err != nil || familyID == uuid.Nil {
			writeRESTExecutionError(w, newRESTExecutionError(http.StatusBadRequest, "invalid_request", "family_id must be a UUID"))
			return
		}
		requestID, err := uuid.Parse(chi.URLParam(r, "request_id"))
		if err != nil || requestID == uuid.Nil {
			writeRESTExecutionError(w, newRESTExecutionError(http.StatusBadRequest, "invalid_request", "request_id must be a UUID"))
			return
		}
		// Enforce explicit manage permission on the family before modifying any fence.
		if err := (accesscontrol.SnapshotAuthorizer{}).CheckAll(ctx, actor, accesscontrol.Requirement{
			Permission: accesscontrol.PermissionAppUnifiedAppManage,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: familyID},
		}); err != nil {
			writeAppLifecycleError(w, span, err)
			return
		}
		var body struct {
			Note string `json:"note"`
		}
		// Reject oversized (>4 KiB) or malformed/unknown-field JSON reconciliation bodies.
		if r.Body != nil {
			raw, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAppRequestReconcileBodyBytes))
			if readErr != nil {
				writeRESTExecutionError(w, newRESTExecutionError(http.StatusBadRequest, "invalid_request", "reconciliation request body must not exceed 4096 bytes"))
				return
			}
			if len(bytes.TrimSpace(raw)) > 0 {
				if err := strictjson.Decode(raw, &body, "reconciliation request"); err != nil {
					writeRESTExecutionError(w, newRESTExecutionError(http.StatusBadRequest, "invalid_request", "reconciliation request body must be a valid JSON object"))
					return
				}
			}
		}
		reqStore, ok := s.(store.AppRequestStore)
		// Fail explicitly if durable request storage is not wired.
		if !ok {
			writeRESTExecutionError(w, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "app request reconciliation is unavailable"))
			return
		}
		updated, err := reqStore.ReconcileAppRequest(ctx, store.AppRequestReconcileParams{
			AccountID:    actor.AccountID,
			AppFamilyID:  familyID,
			RequestID:    requestID,
			SubjectID:    actor.SubjectID,
			CredentialID: actor.CredentialID,
			Note:         strings.TrimSpace(body.Note),
			TraceID:      span.SpanContext().TraceID().String(),
		})
		if errors.Is(err, store.ErrAppRequestNotFound) {
			writeRESTExecutionError(w, newRESTExecutionError(http.StatusNotFound, "request_not_found", "app request not found"))
			return
		}
		if errors.Is(err, store.ErrAppRequestNotUnresolved) {
			writeRESTExecutionError(w, newRESTExecutionError(http.StatusConflict, "request_not_unresolved", "only unresolved requests can be reconciled"))
			return
		}
		if err != nil {
			writeRESTExecutionError(w, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "failed to reconcile app request"))
			return
		}
		writeRESTExecutionJSON(w, http.StatusOK, updated)
	}
}
