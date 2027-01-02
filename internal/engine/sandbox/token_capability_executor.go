package sandbox

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/executionappvm"
	"github.com/Usefused/engine/internal/engine/executionappvm/qjswasm"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

const (
	defaultCapabilityProgramCacheSize = 256
	maxCapabilityRecursionDepth       = 8
	capabilityCompileTimeout          = 15 * time.Second
)

var (
	// ErrCapabilityRecursionLimitExceeded signals nested app:fn invocations exceeded the hard depth ceiling.
	ErrCapabilityRecursionLimitExceeded = errors.New("capability recursion depth limit exceeded")
	// ErrCapabilityBundleInvalid signals a missing, malformed, or mismatched capability bundle or manifest.
	ErrCapabilityBundleInvalid = errors.New("capability bundle or manifest is invalid")
	// ErrCapabilityExecutionFailed is the sanitized error returned when guest or downstream execution fails.
	ErrCapabilityExecutionFailed = errors.New("capability execution failed")
)

// TokenCapabilityExecutorOption customizes bounded cache size or narrowed recursion depth on TokenCapabilityExecutor.
type TokenCapabilityExecutorOption func(*TokenCapabilityExecutor)

// WithCapabilityProgramCacheSize bounds the LRU cache of compiled QuickJS WASM capability programs.
func WithCapabilityProgramCacheSize(size int) TokenCapabilityExecutorOption {
	return func(e *TokenCapabilityExecutor) {
		// Apply positive overrides while preserving the default cap when callers pass non-positive sizes.
		if size > 0 {
			e.cache = newCapabilityProgramCache(size)
		}
	}
}

// WithCapabilityMaxRecursionDepth narrows the maximum nested app:fn recursion depth without widening past 8.
func WithCapabilityMaxRecursionDepth(depth int) TokenCapabilityExecutorOption {
	return func(e *TokenCapabilityExecutor) {
		// Clamp explicit overrides to [1, maxCapabilityRecursionDepth] so callers can never disable cycle protection.
		if depth >= 1 && depth <= maxCapabilityRecursionDepth {
			e.maxDepth = depth
		}
	}
}

// WithCapabilityPIIVault attaches an ephemeral PII vault for capability input detokenization and egress tokenization.
func WithCapabilityPIIVault(vault *PIIVault) TokenCapabilityExecutorOption {
	return func(e *TokenCapabilityExecutor) {
		e.piiVault = vault
	}
}

// CapabilityProgramCacheStats exposes secret-free compiled-program cache counters for observability and tests.
type CapabilityProgramCacheStats struct {
	Hits     int64
	Misses   int64
	Compiles int64
	Entries  int
}

// SharedCapabilityWasmEngine returns the process-wide compiled QuickJS WASM runtime shared by Engine capabilities.
func SharedCapabilityWasmEngine() (*qjswasm.Engine, error) {
	return capabilityWasmEngine()
}

// TokenCapabilityExecutor executes public v1 Capability App entries ("app:fn") inside production QuickJS WASM,
// caching compiled bytecode by immutable bundle digest and attenuating downstream catalog operations per entry.
type TokenCapabilityExecutor struct {
	engine      *qjswasm.Engine
	catalog     *FlatCatalogResolver
	physical    *TokenPhysicalExecutor
	piiVault    *PIIVault
	cache       *capabilityProgramCache
	maxDepth    int
	controlFunc func() executionappvm.RunControl
}

// SetPIIVault attaches or replaces the ephemeral PII vault used for detokenizing inputs and tokenizing return outputs.
func (e *TokenCapabilityExecutor) SetPIIVault(vault *PIIVault) {
	// Guard against nil receivers defensively during optional runtime setup.
	if e == nil {
		return
	}
	e.piiVault = vault
}

var _ CapabilityEntryExecutor = (*TokenCapabilityExecutor)(nil)

// NewTokenCapabilityExecutor constructs a QuickJS WASM capability executor sharing Engine's catalog and native dispatcher.
func NewTokenCapabilityExecutor(
	qjsEngine *qjswasm.Engine,
	catalog *FlatCatalogResolver,
	physical *TokenPhysicalExecutor,
	opts ...TokenCapabilityExecutorOption,
) *TokenCapabilityExecutor {
	exec := &TokenCapabilityExecutor{
		engine:   qjsEngine,
		catalog:  catalog,
		physical: physical,
		cache:    newCapabilityProgramCache(defaultCapabilityProgramCacheSize),
		maxDepth: maxCapabilityRecursionDepth,
	}
	for _, opt := range opts {
		// Skip nil functional options defensively.
		if opt != nil {
			opt(exec)
		}
	}
	return exec
}

// CacheStats returns a snapshot of the compiled-program LRU cache hit, miss, compile, and occupancy counts.
func (e *TokenCapabilityExecutor) CacheStats() CapabilityProgramCacheStats {
	// Return zero stats cleanly when called on an uninitialized executor.
	if e == nil || e.cache == nil {
		return CapabilityProgramCacheStats{}
	}
	return e.cache.stats()
}

// ExecuteCapabilityEntry validates the sealed capability manifest, retrieves or compiles the cached QuickJS WASM
// program by immutable bundle digest, and executes req.EntryName under per-entry privilege attenuation.
func (e *TokenCapabilityExecutor) ExecuteCapabilityEntry(
	ctx context.Context,
	req CapabilityEntryRequest,
) (CapabilityEntryResult, error) {
	res, _, err := e.executeCapabilityEntryAtDepth(ctx, req, 0, nil)
	return res, err
}

// executeCapabilityEntryAtDepth runs one capability entry at a tracked nesting depth to prevent capability cycles,
// also returning whether any downstream provider call reached dispatch so callers never misclassify partial side effects.
// For nested calls (depth > 0), downstream taints and explicit usePii() values are merged into parentTaints while returning
// raw JSON to the parent QuickJS runtime; at root return (depth == 0), explicit marks and value taints are tokenized.
func (e *TokenCapabilityExecutor) executeCapabilityEntryAtDepth(
	ctx context.Context,
	req CapabilityEntryRequest,
	depth int,
	parentTaints *PIITaintTable,
) (CapabilityEntryResult, bool, error) {
	// Fail closed when executor, flat-catalog resolver, or compiled-program cache dependencies are missing.
	if e == nil || e.catalog == nil || e.cache == nil {
		return CapabilityEntryResult{}, false, ErrCapabilityExecutorUnavailable
	}
	// Enforce the explicit recursion ceiling before parsing bundles or acquiring WASM instances.
	if depth > e.maxDepth {
		return CapabilityEntryResult{}, false, ErrCapabilityRecursionLimitExceeded
	}
	qjsEng, err := e.resolveEngine()
	// Fail closed when QuickJS WASM runtime is unavailable instead of falling back unsandboxed.
	if err != nil {
		return CapabilityEntryResult{}, false, err
	}

	entryManifest, bundleBytes, err := resolveAndValidateCapabilityRequest(req)
	// Reject missing bundles, tampered manifests, or unknown entries before compiling or running guest code.
	if err != nil {
		return CapabilityEntryResult{}, false, err
	}

	sanitizedSelector, err := ValidateAndSanitizeTokenSelectorForIdentity(req.Identity, req.Selector)
	// Enforce uniform binding-mode, verified-actor isolation, and selector rules even when ExecuteCapabilityEntry is invoked directly.
	if err != nil {
		return CapabilityEntryResult{}, false, err
	}

	piiScope := PIIVaultScopeFromIdentity(req.Identity, req.SessionID)
	inputForVM := req.Input
	var detokenizedInputValues []string
	// Detokenize root caller inputs into a cloned copy before QuickJS execution so deterministic guest code sees real values
	// while stored receipt canonical inputs keep opaque tokens.
	if depth == 0 && e.piiVault != nil && !shouldSkipPII(ctx) {
		inputForVM, detokenizedInputValues = e.piiVault.DetokenizeMapWithValues(piiScope, req.Input)
	}

	inputJSON, err := marshalCapabilityInputJSON(inputForVM)
	// Reject oversized or unserializable inputs before touching the WASM runtime.
	if err != nil {
		return CapabilityEntryResult{}, false, err
	}

	prog, err := e.cache.getOrCompile(ctx, qjsEng, bundleBytes)
	// Preserve caller cancellation while keeping compilation errors sanitized.
	if err != nil {
		// Propagate context cancellation or deadline cleanly to runtime receipt classification.
		if ctx.Err() != nil {
			return CapabilityEntryResult{}, false, ctx.Err()
		}
		return CapabilityEntryResult{}, false, ErrCapabilityBundleInvalid
	}

	ctx, span := otel.Tracer("engine").Start(ctx, "engine.runtime.capability.execute")
	defer span.End()
	recordCapabilitySpanAttrs(span, req, depth)

	hostBridge := newCapabilityCatalogHost(e, req, entryManifest, sanitizedSelector, depth)
	// Taint any raw values detokenized from the caller's root input so echoing them back re-tokenizes instead of leaking PII.
	for _, rawVal := range detokenizedInputValues {
		hostBridge.taints.Add(rawVal)
	}
	control := e.resolveRunControl()
	runRes, runErr := qjsEng.RunCapabilityEntry(ctx, prog, req.EntryName, inputJSON, entryManifest, hostBridge, control)

	bucketID, connID := hostBridge.lineage()
	hadEffect := hostBridge.hadDownstreamEffect()
	// Attach secret-free resolved bucket and connection lineage onto the span when downstream calls occurred.
	if bucketID != nil {
		span.SetAttributes(attribute.String("bucket.id", bucketID.String()))
	}
	// Record opaque OAuth connection lineage without exposing tokens or user identifiers.
	if connID != nil {
		span.SetAttributes(attribute.String("auth.connection_id", connID.String()))
	}

	// Hard policy or recursion violations always take precedence even if guest code caught the host rejection.
	if fatalErr := hostBridge.fatalError(); fatalErr != nil {
		span.SetStatus(codes.Error, "capability_policy_violation")
		return CapabilityEntryResult{BucketID: bucketID, AuthConnectionID: connID}, hadEffect, fatalErr
	}
	// Sanitize guest, VM, and downstream host failures so internal provider details and allowlists never leak,
	// and never classify a failure as pre-dispatch once any downstream provider call was dispatched.
	if runErr != nil {
		sanitizedErr := sanitizeCapabilityRunError(ctx, runErr, hostBridge.lastDownstreamError(), hadEffect)
		span.SetStatus(codes.Error, "capability_execution_failed")
		return CapabilityEntryResult{BucketID: bucketID, AuthConnectionID: connID}, hadEffect, sanitizedErr
	}

	finalOutput := runRes.Output
	// At nested depth, propagate child service taints and explicit usePii() values up to the parent host while returning raw JSON.
	if depth > 0 {
		if parentTaints != nil && e.piiVault != nil && !shouldSkipPII(ctx) {
			parentTaints.Merge(hostBridge.taints)
			if taintErr := CollectExplicitMarksAsTaints(runRes.Output, runRes.PIIMarks, req.Transport, parentTaints); taintErr != nil {
				span.SetStatus(codes.Error, "pii_taint_collection_failed")
				return CapabilityEntryResult{BucketID: bucketID, AuthConnectionID: connID}, hadEffect, taintErr
			}
		}
	} else if e.piiVault != nil && !shouldSkipPII(ctx) {
		// At root egress, tokenize both explicit usePii() marks and value-based taint matches regardless of output key names.
		tokenized, piiErr := ApplyCapabilityReturnPII(runRes.Output, runRes.PIIMarks, hostBridge.taints, req.Transport, e.piiVault, piiScope)
		// Fail closed if vault bounds or JSON processing fail so raw PII never returns to the caller.
		if piiErr != nil {
			span.SetStatus(codes.Error, "pii_tokenization_failed")
			return CapabilityEntryResult{BucketID: bucketID, AuthConnectionID: connID}, hadEffect, piiErr
		}
		finalOutput = tokenized
	}

	return CapabilityEntryResult{
		Output:           finalOutput,
		StatusCode:       http.StatusOK,
		BucketID:         bucketID,
		AuthConnectionID: connID,
	}, hadEffect, nil
}

// resolveEngine returns the explicitly injected QuickJS WASM engine or initializes Engine's shared instance.
func (e *TokenCapabilityExecutor) resolveEngine() (*qjswasm.Engine, error) {
	// Prefer the caller-injected engine when present (e.g. startup shared engine or isolated test engine).
	if e.engine != nil {
		return e.engine, nil
	}
	eng, err := capabilityWasmEngine()
	// Map process-wide WASM startup errors to the standard runtime availability sentinel.
	if err != nil {
		return nil, ErrCapabilityExecutorUnavailable
	}
	return eng, nil
}

// resolveRunControl constructs bounded RunControl for one capability invocation, using deterministic defaults.
func (e *TokenCapabilityExecutor) resolveRunControl() executionappvm.RunControl {
	// Honor optional test hook for deterministic clocks/seeds when configured.
	if e.controlFunc != nil {
		return e.controlFunc()
	}
	return executionappvm.RunControl{}
}

// resolveAndValidateCapabilityRequest validates the bundle source, parses the sealed v1 manifest,
// confirms app identity match, and validates the requested entry manifest fail-closed.
func resolveAndValidateCapabilityRequest(req CapabilityEntryRequest) (executionappvm.CapabilityEntryManifest, []byte, error) {
	// Require a non-empty immutable JS bundle before inspecting manifest metadata.
	if req.Bundle == nil || strings.TrimSpace(req.Bundle.BundleJS) == "" {
		return executionappvm.CapabilityEntryManifest{}, nil, ErrCapabilityBundleInvalid
	}
	manifestRaw := req.ManifestRaw
	// Fall back to the bundle's embedded manifest bytes when callers did not duplicate ManifestRaw.
	if len(manifestRaw) == 0 {
		manifestRaw = req.Bundle.Manifest
	}
	// Missing manifests cannot authorize entry operations and must fail closed.
	if len(manifestRaw) == 0 {
		return executionappvm.CapabilityEntryManifest{}, nil, ErrCapabilityBundleInvalid
	}
	manifest, err := executionappvm.ParseCapabilityAppManifest(manifestRaw)
	// Reject corrupt, legacy, or non-v1 manifests without exposing parser internals.
	if err != nil {
		return executionappvm.CapabilityEntryManifest{}, nil, ErrCapabilityBundleInvalid
	}
	reqSlug := strings.ToLower(strings.TrimSpace(req.AppSlug))
	// Reject manifests whose declared app slug disagrees with the resolved catalog target slug.
	if reqSlug != "" && manifest.App.Name != reqSlug {
		return executionappvm.CapabilityEntryManifest{}, nil, ErrCapabilityBundleInvalid
	}
	entryManifest, exists := manifest.Entries[req.EntryName]
	// Reject unknown or non-exported entry names fail-closed.
	if !exists {
		return executionappvm.CapabilityEntryManifest{}, nil, ErrFlatCatalogOperationNotFound
	}
	// Re-validate entry schemas, idempotency mode, and operation syntax before entering QuickJS.
	if err := executionappvm.ValidateCapabilityEntryManifest(req.EntryName, entryManifest); err != nil {
		return executionappvm.CapabilityEntryManifest{}, nil, ErrCapabilityBundleInvalid
	}
	return entryManifest, []byte(req.Bundle.BundleJS), nil
}

// marshalCapabilityInputJSON encodes caller input as bounded valid JSON for the QuickJS VM boundary.
func marshalCapabilityInputJSON(input map[string]any) ([]byte, error) {
	// Normalize nil inputs to an empty JSON object matching the runtime contract.
	if input == nil {
		return []byte("{}"), nil
	}
	raw, err := json.Marshal(input)
	// Reject unserializable or oversized inputs before allocating WASM guest memory.
	if err != nil || len(raw) == 0 || len(raw) > executionappvm.MaxInputBytes || !json.Valid(raw) {
		return nil, ErrTokenSelectorInvalid
	}
	return raw, nil
}

// recordCapabilitySpanAttrs attaches secret-free token, operation, and nesting metadata to capability spans.
func recordCapabilitySpanAttrs(
	span interface{ SetAttributes(...attribute.KeyValue) },
	req CapabilityEntryRequest,
	depth int,
) {
	attrs := []attribute.KeyValue{
		attribute.String("token.id", req.Identity.TokenID.String()),
		attribute.String("operation.name", req.Operation),
		attribute.String("operation.kind", string(FlatCatalogKindApp)),
		attribute.String("capability.app_slug", req.AppSlug),
		attribute.String("capability.entry_name", req.EntryName),
		attribute.Int("capability.depth", depth),
	}
	// Include parent token lineage on depth-1 substitute calls without recording secrets or allowlists.
	if req.Identity.ParentTokenID != nil && *req.Identity.ParentTokenID != uuid.Nil {
		attrs = append(attrs, attribute.String("token.parent_id", req.Identity.ParentTokenID.String()))
	}
	span.SetAttributes(attrs...)
}

// capabilityCatalogHost bridges QuickJS fused.call() requests into manifest-authorized flat-catalog
// resolution while binding all outbound credentials strictly to the presenting caller's ExecutionTokenIdentity.
type capabilityCatalogHost struct {
	executor        *TokenCapabilityExecutor
	identity        auth.ExecutionTokenIdentity
	callerSelector  TokenExecutionSelector
	entryAllowedOps map[string]struct{}
	executionID     uuid.UUID
	depth           int
	transport       string
	sessionID       string
	taints          *PIITaintTable

	mu               sync.Mutex
	fatalErr         error
	downstreamErr    error
	dispatchedAny    bool
	bucketID         *uuid.UUID
	authConnectionID *uuid.UUID
}

var _ executionappvm.CapabilityEntryHost = (*capabilityCatalogHost)(nil)

// newCapabilityCatalogHost constructs a per-invocation host bridge scoped strictly to entryManifest.Operations.
func newCapabilityCatalogHost(
	executor *TokenCapabilityExecutor,
	req CapabilityEntryRequest,
	entryManifest executionappvm.CapabilityEntryManifest,
	callerSelector TokenExecutionSelector,
	depth int,
) *capabilityCatalogHost {
	allowed := make(map[string]struct{}, len(entryManifest.Operations))
	for _, op := range entryManifest.Operations {
		allowed[op] = struct{}{}
	}
	return &capabilityCatalogHost{
		executor:        executor,
		identity:        req.Identity,
		callerSelector:  callerSelector,
		entryAllowedOps: allowed,
		executionID:     req.ExecutionID,
		depth:           depth,
		transport:       req.Transport,
		sessionID:       req.SessionID,
		taints:          NewPIITaintTable(),
	}
}

// CallCatalog resolves one AST-approved downstream catalog operation (service:op or nested app:fn)
// using manifest privilege attenuation while resolving credentials strictly from the caller token.
func (h *capabilityCatalogHost) CallCatalog(ctx context.Context, callReq executionappvm.CatalogCallRequest) (json.RawMessage, error) {
	// Defense-in-depth alongside EnforceEntryHost: reject any operation outside the sealed entry allowlist.
	if _, permitted := h.entryAllowedOps[callReq.Operation]; !permitted {
		h.recordFatalError(executionappvm.ErrCapabilityOperationForbidden)
		return nil, executionappvm.ErrCapabilityOperationForbidden
	}

	target, activity, canonical, effectivePin, err := parseCapabilityCatalogOperation(callReq.Operation, h.identity.VersionPins)
	// Reject malformed identifiers or version-pin conflicts fail-closed before touching catalog storage.
	if err != nil {
		h.recordDownstreamError(err)
		return nil, sanitizeHostBridgeError(err)
	}

	mergedSelector, err := mergeAndSanitizeCapabilitySelector(h.identity, h.callerSelector, callReq.Selector)
	// Reject verified-actor end_user_ref overrides, strip fixed-token identity overrides, and reject malformed dynamic selectors before secret resolution.
	if err != nil {
		h.recordDownstreamError(err)
		return nil, sanitizeHostBridgeError(err)
	}

	inputMap, err := decodeCatalogCallInputObject(callReq.Input)
	// Require downstream flat-catalog inputs to be valid JSON objects.
	if err != nil {
		h.recordDownstreamError(err)
		return nil, sanitizeHostBridgeError(err)
	}

	resolved, err := resolveManifestAuthorizedOperation(ctx, h.executor.catalog, target, activity, canonical, effectivePin, h.identity)
	// Abort when the manifest-declared target service or nested app entry cannot be resolved cleanly.
	if err != nil {
		h.recordDownstreamError(err)
		return nil, sanitizeHostBridgeError(err)
	}

	// Route manifest-authorized downstream calls strictly by catalog kind (native Go vs nested QuickJS app).
	switch resolved.Kind {
	case FlatCatalogKindService:
		return h.dispatchNativeCall(ctx, resolved, inputMap, mergedSelector, callReq)
	case FlatCatalogKindApp:
		return h.dispatchNestedAppCall(ctx, resolved, inputMap, mergedSelector, callReq)
	default:
		h.recordDownstreamError(ErrFlatCatalogOperationNotFound)
		return nil, sanitizeHostBridgeError(ErrFlatCatalogOperationNotFound)
	}
}

// dispatchNativeCall executes an AST-approved downstream service:op directly in Go using the caller's token buckets and bindings.
func (h *capabilityCatalogHost) dispatchNativeCall(
	ctx context.Context,
	resolved ResolvedFlatOperation,
	inputMap map[string]any,
	selector TokenExecutionSelector,
	callReq executionappvm.CatalogCallRequest,
) (json.RawMessage, error) {
	var pagination *engine.PaginationIntent
	// Translate optional guest pagination ceilings into Engine's bounded PaginationIntent.
	if callReq.Pagination != nil && callReq.Pagination.MaxPages > 0 {
		pagination = &engine.PaginationIntent{MaxPages: int(callReq.Pagination.MaxPages)}
	}
	dispatchInput := inputMap
	// Detokenize any PII tokens passed by guest code into a cloned copy before dispatching upstream.
	if h.executor.piiVault != nil && !shouldSkipPII(ctx) {
		scope := PIIVaultScopeFromIdentity(h.identity, h.sessionID)
		dispatchInput = h.executor.piiVault.DetokenizeMap(scope, inputMap)
	}
	nativeRes, dispatched, err := executeManifestAuthorizedNativeOperation(ctx, h.executor.physical, TokenNativeExecutionRequest{
		Identity:       h.identity,
		Operation:      resolved,
		Input:          dispatchInput,
		Selector:       selector,
		Pagination:     pagination,
		IdempotencyKey: callReq.IdempotencyKey,
		Transport:      h.transport,
		SessionID:      h.sessionID,
	})
	h.recordLineage(nativeRes.BucketID, nativeRes.AuthConnectionID)
	// Record that an upstream HTTP dispatch occurred so subsequent failures cannot release idempotency locks.
	if dispatched {
		h.recordDownstreamDispatched()
	}
	// Capture typed downstream failure for outer sanitization while returning an opaque error into JS.
	if err != nil {
		h.recordDownstreamError(err)
		return nil, sanitizeHostBridgeError(err)
	}
	// Collect value-based PII taints from active service after-hooks without mutating the raw output returned to QuickJS.
	if h.executor.piiVault != nil && !shouldSkipPII(ctx) && resolved.ServiceMetadata != nil && len(resolved.ServiceMetadata.AfterHooks) > 0 {
		if piiErr := CollectServiceTaints(ctx, PIITaintRequest{
			Hooks:     resolved.ServiceMetadata.AfterHooks,
			SourceOp:  resolved.Operation,
			RawOutput: nativeRes.Output,
			Transport: h.transport,
			Identity:  h.identity,
			Selector:  selector,
			Catalog:   h.executor.catalog,
			Physical:  h.executor.physical,
			Taints:    h.taints,
		}); piiErr != nil {
			h.recordDownstreamError(piiErr)
			return nil, sanitizeHostBridgeError(piiErr)
		}
	}
	// Clear any prior swallowed downstream error after a successful host call.
	h.recordDownstreamSuccess(dispatched)
	return nativeRes.Output, nil
}

// dispatchNestedAppCall invokes a nested capability app:fn while enforcing the hard recursion depth ceiling.
func (h *capabilityCatalogHost) dispatchNestedAppCall(
	ctx context.Context,
	resolved ResolvedFlatOperation,
	inputMap map[string]any,
	selector TokenExecutionSelector,
	callReq executionappvm.CatalogCallRequest,
) (json.RawMessage, error) {
	nextDepth := h.depth + 1
	// Halt recursive capability chains immediately once nesting exceeds maxDepth (<= 8).
	if nextDepth > h.executor.maxDepth {
		h.recordFatalError(ErrCapabilityRecursionLimitExceeded)
		return nil, ErrCapabilityRecursionLimitExceeded
	}
	nestedRes, nestedHadEffect, err := h.executor.executeCapabilityEntryAtDepth(ctx, CapabilityEntryRequest{
		Operation:      resolved.Operation,
		AppSlug:        resolved.AppSlug,
		AppFamilyID:    resolved.AppFamilyID,
		AppID:          resolved.AppID,
		AppVersion:     resolved.Version,
		EntryName:      resolved.EntryName,
		Bundle:         resolved.Bundle,
		ManifestRaw:    resolved.ManifestRaw,
		Input:          inputMap,
		Selector:       selector,
		IdempotencyKey: callReq.IdempotencyKey,
		ExecutionID:    h.executionID,
		Identity:       h.identity,
		Transport:      h.transport,
		SessionID:      h.sessionID,
	}, nextDepth, h.taints)
	h.recordLineage(nestedRes.BucketID, nestedRes.AuthConnectionID)
	// Propagate downstream dispatch tracking from nested capability runs into the parent host state.
	if nestedHadEffect {
		h.recordDownstreamDispatched()
	}
	// Escalate recursion or policy violations from nested capabilities so outer catch blocks cannot swallow them.
	if err != nil {
		// Propagate hard cycle and policy guards as fatal errors up the entire capability call chain.
		if errors.Is(err, ErrCapabilityRecursionLimitExceeded) || errors.Is(err, executionappvm.ErrCapabilityOperationForbidden) {
			h.recordFatalError(err)
			return nil, err
		}
		h.recordDownstreamError(err)
		return nil, sanitizeHostBridgeError(err)
	}
	// Clear any prior swallowed downstream error once the nested capability succeeds.
	h.recordDownstreamSuccess(nestedHadEffect)
	return nestedRes.Output, nil
}

// recordFatalError records the earliest hard policy or recursion violation under mutex protection.
func (h *capabilityCatalogHost) recordFatalError(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	// Preserve the first violation so later cascading cancellations do not overwrite it.
	if h.fatalErr == nil {
		h.fatalErr = err
	}
}

// fatalError returns any hard policy or recursion violation recorded during the capability run.
func (h *capabilityCatalogHost) fatalError() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.fatalErr
}

// recordDownstreamError captures the most recent downstream failure for bounded outer error classification.
func (h *capabilityCatalogHost) recordDownstreamError(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.downstreamErr = err
}

// recordDownstreamDispatched latches that at least one upstream provider call reached dispatch.
func (h *capabilityCatalogHost) recordDownstreamDispatched() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dispatchedAny = true
}

// recordDownstreamSuccess clears stale swallowed errors after a successful host call and latches side effects.
func (h *capabilityCatalogHost) recordDownstreamSuccess(dispatched bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.downstreamErr = nil
	// Latch dispatchedAny permanently whenever this successful call touched an upstream provider.
	if dispatched {
		h.dispatchedAny = true
	}
}

// hadDownstreamEffect reports whether any downstream native call reached provider dispatch during this run.
func (h *capabilityCatalogHost) hadDownstreamEffect() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.dispatchedAny
}

// lastDownstreamError returns the most recent downstream host error observed during execution.
func (h *capabilityCatalogHost) lastDownstreamError() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.downstreamErr
}

// recordLineage records secret-free resolved bucket and connection UUIDs across concurrent host calls.
func (h *capabilityCatalogHost) recordLineage(bucketID, connID *uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	// Record the first non-nil bucket lineage observed so receipts reflect the resolved credential boundary.
	if h.bucketID == nil && bucketID != nil && *bucketID != uuid.Nil {
		copied := *bucketID
		h.bucketID = &copied
	}
	// Record the first non-nil connected OAuth lineage observed.
	if h.authConnectionID == nil && connID != nil && *connID != uuid.Nil {
		copied := *connID
		h.authConnectionID = &copied
	}
}

// lineage returns copies of the recorded secret-free bucket and connection UUID pointers.
func (h *capabilityCatalogHost) lineage() (*uuid.UUID, *uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var b, c *uuid.UUID
	// Copy UUID pointers defensively before releasing the host lock.
	if h.bucketID != nil {
		copied := *h.bucketID
		b = &copied
	}
	// Copy connection UUID pointer defensively before releasing the host lock.
	if h.authConnectionID != nil {
		copied := *h.authConnectionID
		c = &copied
	}
	return b, c
}

// resolveManifestAuthorizedOperation resolves one AST-approved catalog operation without requiring the
// caller's Execution Token allowlist to grant the private downstream operation directly.
func resolveManifestAuthorizedOperation(
	ctx context.Context,
	r *FlatCatalogResolver,
	target, activity, canonical, pin string,
	identity auth.ExecutionTokenIdentity,
) (ResolvedFlatOperation, error) {
	// Reject calls when the catalog resolver is unconfigured.
	if r == nil {
		return ResolvedFlatOperation{}, ErrFlatCatalogUnavailable
	}
	baseTarget, surface, hasSurface, ok := auth.SplitOperationTarget(target)
	// Reject malformed operation targets fail-closed before touching storage.
	if !ok {
		return ResolvedFlatOperation{}, ErrFlatCatalogOperationInvalid
	}
	serviceMatch, serviceFound, serviceErr := r.resolveServiceTarget(ctx, baseTarget)
	// Propagate storage or service-alias ambiguity errors fail-closed.
	if serviceErr != nil {
		return ResolvedFlatOperation{}, serviceErr
	}
	appMatch, appFound, appErr := r.resolveAppTarget(ctx, baseTarget)
	// Propagate capability-app lookup errors immediately so corrupted state never shadows services.
	if appErr != nil {
		return ResolvedFlatOperation{}, appErr
	}
	// Reject collisions where both a workspace service and a capability app share the same slug.
	if serviceFound && appFound {
		return ResolvedFlatOperation{}, ErrFlatCatalogTargetAmbiguous
	}
	// Secondary /mcp and /a2a surfaces resolve strictly against workspace services, never Capability Apps.
	if hasSurface {
		// Fail closed if a /mcp or /a2a operation targets a Capability App or unknown service.
		if !serviceFound {
			return ResolvedFlatOperation{}, ErrFlatCatalogOperationNotFound
		}
		return r.resolveServiceOperation(ctx, serviceMatch, baseTarget, surface, activity, canonical, pin, identity)
	}
	// Resolve native service endpoint contract metadata when target uniquely identifies a service.
	if serviceFound {
		return r.resolveServiceOperation(ctx, serviceMatch, baseTarget, "", activity, canonical, pin, identity)
	}
	// Resolve public capability entry when target uniquely identifies a deployed capability App.
	if appFound {
		return r.resolveAppOperation(appMatch, baseTarget, activity, canonical, pin)
	}
	return ResolvedFlatOperation{}, ErrFlatCatalogOperationNotFound
}

// executeManifestAuthorizedNativeOperation runs the exact TokenPhysicalExecutor native dispatch pipeline
// for an operation already authorized by the sealed capability entry manifest, enforcing all caller-token
// bucket, fixed/dynamic OAuth binding, SSRF, pagination, timeout, and response-bounds invariants.
// The returned boolean reports whether provider HTTP dispatch was attempted.
func executeManifestAuthorizedNativeOperation(
	ctx context.Context,
	e *TokenPhysicalExecutor,
	req TokenNativeExecutionRequest,
) (TokenNativeExecutionResult, bool, error) {
	// Fail closed when physical executor or HTTP dispatcher is unconfigured.
	if e == nil || e.dispatcher == nil {
		return TokenNativeExecutionResult{}, false, ErrNativeDispatcherUnavailable
	}
	// Require a resolved native service contract endpoint before reading secrets or making network I/O.
	if req.Operation.Kind != FlatCatalogKindService || req.Operation.ServiceMetadata == nil || req.Operation.Endpoint == nil {
		return TokenNativeExecutionResult{}, false, ErrFlatCatalogOperationNotFound
	}

	ctx, span := otel.Tracer("engine").Start(ctx, "engine.runtime.capability.native_call")
	defer span.End()
	recordTokenLineageSpanAttrs(span, req.Identity, req.Operation)

	endpoint := req.Operation.Endpoint
	metadata, pubSvc, overlayErr := e.resolvePublishedServiceMetadataOverlay(ctx, req)
	// Fail closed when published service policy lookup or validation fails rather than bypassing policy.
	if overlayErr != nil {
		span.SetStatus(codes.Error, "published_service_policy_failed")
		return TokenNativeExecutionResult{}, false, overlayErr
	}
	// Cache the single-request published-service lookup in ctx so cachePolicyResolver avoids a redundant query.
	if e.publishedServiceStore != nil {
		ctx = contextWithResolvedPublishedService(ctx, pubSvc)
	}
	obj := fusedToIntegrationObject(metadata, *endpoint)

	// Validate pagination controls strictly against the service endpoint's compiled pagination policy.
	if req.Pagination != nil {
		// Reject invalid or policy-widening page ceilings before loading credentials or making provider calls.
		if err := engine.ValidatePaginationIntentPolicy(req.Pagination, obj.Pagination); err != nil {
			span.SetStatus(codes.Error, "pagination_invalid")
			return TokenNativeExecutionResult{}, false, err
		}
	}

	ctx = engine.ContextWithExecutionTimings(ctx, engine.NewExecutionTimings())
	ctx = engine.ContextWithPaginationIntent(ctx, req.Pagination)
	ctx = engine.ContextWithIdempotencyKeyPresent(ctx, strings.TrimSpace(req.IdempotencyKey) != "")
	ctx, cancelExecution, executionTimeoutMs := contextWithExecutionPolicyTimeout(ctx, metadata.TimeoutMs, span)
	defer cancelExecution()

	bucketID, credentials, bucketValues, err := e.resolveNativeCredentials(ctx, req, metadata, endpoint)
	// Stop before environment resolution or provider HTTP dispatch when bucket or binding resolution fails.
	if err != nil {
		span.SetStatus(codes.Error, "credential_resolution_failed")
		return TokenNativeExecutionResult{}, false, err
	}
	// Record secret-free resolved bucket lineage on the span when bound.
	if bucketID != uuid.Nil {
		span.SetAttributes(attribute.String("bucket.id", bucketID.String()))
	}
	var resolvedConnID *uuid.UUID
	// Record opaque connection lineage when connected OAuth/OIDC auth resolved a concrete connection.
	if connStr := credentialString(credentials, "fused_connection_id"); connStr != "" {
		// Attach only validated Engine-owned UUIDs to span attributes and receipt lineage.
		if parsed, parseErr := uuid.Parse(connStr); parseErr == nil && parsed != uuid.Nil {
			resolvedConnID = &parsed
			span.SetAttributes(attribute.String("auth.connection_id", parsed.String()))
		}
	}

	srv, resolution, err := serviceForRuntimeEnvironment(metadata, req.Selector.Environment, credentials, bucketValues, endpoint.OperationServers)
	// Fail closed on invalid environment or SSRF-rejected server template variables.
	if err != nil {
		span.SetStatus(codes.Error, "environment_resolution_failed")
		return TokenNativeExecutionResult{}, false, err
	}
	// Apply operation-level server overrides with SSRF validation before dispatch.
	if _, err := applyOperationRuntimeServer(metadata, srv, obj, resolution, credentials, bucketValues); err != nil {
		span.SetStatus(codes.Error, "operation_server_resolution_failed")
		return TokenNativeExecutionResult{}, false, err
	}
	// Require a concrete resolved target base URL after both service and operation server layers run.
	if strings.TrimSpace(srv.BaseURL) == "" {
		span.SetStatus(codes.Error, "environment_resolution_failed")
		return TokenNativeExecutionResult{}, false, &DefaultEnvironmentNotConfiguredError{Code: "default_environment_not_configured"}
	}

	params := paramsWithExecutionHeaders(req.Input, req.IdempotencyKey, "")
	cachePlan, cacheErr := e.resolveOperationCachePlan(ctx, req)
	// Surface explicit cache policy resolver errors fail-closed rather than silently bypassing policy.
	if cacheErr != nil {
		span.SetStatus(codes.Error, "cache_policy_resolution_failed")
		return TokenNativeExecutionResult{
			BucketID:         optionalUUIDPtr(bucketID),
			AuthConnectionID: resolvedConnID,
		}, false, cacheErr
	}

	body, resolvedStatus, dispatched, execErr := e.dispatchWithOptionalOperationCache(
		ctx, req, metadata, endpoint, srv, obj, params, credentials, bucketValues, executionTimeoutMs, cachePlan, span,
	)
	// Surface transport, retry, rate-limit, response-contract, or timeout errors cleanly without leaking secrets.
	if execErr != nil {
		span.SetAttributes(attribute.Int("provider_http_status", resolvedStatus))
		span.SetStatus(codes.Error, "provider_dispatch_failed")
		return TokenNativeExecutionResult{
			StatusCode:       resolvedStatus,
			BucketID:         optionalUUIDPtr(bucketID),
			AuthConnectionID: resolvedConnID,
		}, dispatched, execErr
	}

	span.SetAttributes(attribute.Int("provider_http_status", resolvedStatus))
	return TokenNativeExecutionResult{
		Output:           body,
		StatusCode:       resolvedStatus,
		BucketID:         optionalUUIDPtr(bucketID),
		AuthConnectionID: resolvedConnID,
	}, dispatched, nil
}

// parseCapabilityCatalogOperation parses "<target>[/mcp|/a2a][@<pin>]:<activity>" and reconciles any manifest pin
// against the caller token's VersionPins[baseTarget] (case-insensitively), failing closed on syntax or pin conflicts.
func parseCapabilityCatalogOperation(raw string, tokenPins map[string]string) (target, activity, canonical, effectivePin string, err error) {
	rawTarget, rawActivity, hasColon := strings.Cut(strings.TrimSpace(raw), ":")
	// Require canonical "<target>:<activity>" shape with a non-wildcard activity.
	if !hasColon || rawActivity == "*" || !isValidFlatActivity(rawActivity) {
		return "", "", "", "", ErrFlatCatalogOperationInvalid
	}
	// Split optional '@<pin>' BEFORE lowercasing (after '/' for scoped targets) so prerelease tag case stays intact.
	rawBase, manifestPin, hasPin, splitOK := auth.SplitCatalogTargetAndPin(rawTarget)
	// Reject malformed scoped targets missing '/' or carrying extra '@' delimiters fail-closed.
	if !splitOK {
		return "", "", "", "", ErrFlatCatalogOperationInvalid
	}
	opTarget := strings.ToLower(rawBase)
	baseTarget, surface, _, validTarget := auth.SplitOperationTarget(opTarget)
	// Validate the plain or provider-scoped target slug and optional /mcp or /a2a surface before reconciling pins.
	if !validTarget {
		return "", "", "", "", ErrFlatCatalogOperationInvalid
	}
	// Reject empty trailing '@' suffixes in manifest operation pins.
	if hasPin && strings.TrimSpace(manifestPin) == "" {
		return "", "", "", "", ErrFlatCatalogOperationInvalid
	}
	tokenPin, err := lookupTokenVersionPin(tokenPins, baseTarget)
	// Fail closed if mixed-case duplicate version pins in tokenPins disagree for baseTarget.
	if err != nil {
		return "", "", "", "", err
	}
	resolvedPin, err := reconcileCapabilityVersionPin(manifestPin, tokenPin)
	// Fail closed when a manifest pin and caller token pin cannot both be satisfied.
	if err != nil {
		return "", "", "", "", err
	}
	canonicalTarget := auth.FormatOperationTarget(baseTarget, surface)
	return canonicalTarget, rawActivity, canonicalTarget + ":" + rawActivity, resolvedPin, nil
}

// lookupTokenVersionPin matches target case-insensitively against tokenPins and fails closed on conflicting mixed-case keys.
func lookupTokenVersionPin(tokenPins map[string]string, target string) (string, error) {
	normTarget := strings.ToLower(strings.TrimSpace(target))
	// Skip map iteration when either target or tokenPins is empty.
	if normTarget == "" || len(tokenPins) == 0 {
		return "", nil
	}
	var matched string
	found := false
	for rawKey, rawPin := range tokenPins {
		// Compare normalized lowercase target keys for parity with ResolveTokenServiceBucket.
		if strings.ToLower(strings.TrimSpace(rawKey)) != normTarget {
			continue
		}
		pin := strings.TrimSpace(rawPin)
		// Reject contradictory mixed-case pin entries deterministically across Go map iteration order.
		if found && matched != pin {
			return "", ErrFlatCatalogVersionNotFound
		}
		matched = pin
		found = true
	}
	return matched, nil
}

// reconcileCapabilityVersionPin returns the narrowest version pin satisfying both manifestPin and tokenPin.
func reconcileCapabilityVersionPin(manifestPin, tokenPin string) (string, error) {
	// Use the token's version pin when the manifest entry left the target unpinned.
	if manifestPin == "" {
		return tokenPin, nil
	}
	// Use the manifest's version pin when the token does not pin this target.
	if tokenPin == "" {
		return manifestPin, nil
	}
	// Identical pins satisfy both constraints directly.
	if manifestPin == tokenPin {
		return manifestPin, nil
	}
	// Narrow to manifestPin when it is an exact version within the token's major pin.
	if !strings.Contains(tokenPin, ".") && versionMatchesPin(manifestPin, tokenPin) {
		return manifestPin, nil
	}
	// Narrow to tokenPin when it is an exact version within the manifest's major pin.
	if !strings.Contains(manifestPin, ".") && versionMatchesPin(tokenPin, manifestPin) {
		return tokenPin, nil
	}
	return "", ErrFlatCatalogVersionNotFound
}

// mergeAndSanitizeCapabilitySelector overlays optional guest-supplied routing selectors onto the caller's
// validated selector and re-runs ValidateAndSanitizeTokenSelectorForIdentity so verified actor tokens reject
// guest end_user_ref overrides and fixed tokens always strip identity overrides.
func mergeAndSanitizeCapabilitySelector(
	identity auth.ExecutionTokenIdentity,
	base TokenExecutionSelector,
	override *executionappvm.CatalogCallSelector,
) (TokenExecutionSelector, error) {
	merged := base
	// Apply non-empty guest selector fields before binding-mode validation and verified-actor/fixed-mode enforcement.
	if override != nil {
		// Override environment only when explicitly requested by the capability call.
		if env := strings.TrimSpace(override.Environment); env != "" {
			merged.Environment = env
		}
		// Override endUserRef on dynamic non-actor tokens; verified-actor tokens reject it and fixed mode strips it below.
		if userRef := strings.TrimSpace(override.EndUserRef); userRef != "" {
			merged.EndUserRef = userRef
		}
		// Override authType; fixed mode with a pinned connection rejects non-connected switches downstream.
		if authType := strings.TrimSpace(override.AuthType); authType != "" {
			merged.AuthType = authType
		}
		// Override authName; fixed mode with a pinned connection rejects non-matching authName downstream.
		if authName := strings.TrimSpace(override.AuthName); authName != "" {
			merged.AuthName = authName
		}
		// Override resourceId on dynamic tokens; fixed mode unconditionally strips this below.
		if resID := strings.TrimSpace(override.ResourceID); resID != "" {
			merged.ResourceID = resID
		}
	}
	return ValidateAndSanitizeTokenSelectorForIdentity(identity, merged)
}

// decodeCatalogCallInputObject converts a guest CatalogCallRequest.Input payload into a plain JSON object map.
func decodeCatalogCallInputObject(raw json.RawMessage) (map[string]any, error) {
	trimmed := strings.TrimSpace(string(raw))
	// Normalize absent or explicit JSON null call inputs to an empty object.
	if trimmed == "" || trimmed == "null" {
		return map[string]any{}, nil
	}
	var out map[string]any
	// Require downstream flat-catalog call arguments to decode as a plain JSON object.
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		return nil, ErrTokenSelectorInvalid
	}
	return out, nil
}

// sanitizeHostBridgeError collapses downstream host/provider failures into opaque errors before returning to QuickJS.
func sanitizeHostBridgeError(err error) error {
	// Keep context cancellations intact so the VM runtime honors deadlines.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	// Preserve hard capability policy and recursion sentinels without internal details.
	if errors.Is(err, executionappvm.ErrCapabilityOperationForbidden) || errors.Is(err, ErrCapabilityRecursionLimitExceeded) {
		return err
	}
	return ErrCapabilityExecutionFailed
}

// sanitizeCapabilityRunError translates raw VM and downstream errors into safe, secret-free capability errors
// that never expose internal provider hosts, stack traces, raw provider bodies, or operation allowlists.
// Pre-dispatch sentinels are surfaced ONLY when hadDownstreamEffect is false so partial mutations lock receipts and idempotency keys.
func sanitizeCapabilityRunError(ctx context.Context, runErr, downstreamErr error, hadDownstreamEffect bool) error {
	// Surface policy violations cleanly via the canonical allowlist-free sentinel.
	if errors.Is(runErr, executionappvm.ErrCapabilityOperationForbidden) {
		return executionappvm.ErrCapabilityOperationForbidden
	}
	// Surface disabled-storage violations cleanly without internal host context.
	if errors.Is(runErr, executionappvm.ErrCapabilityStorageDisabled) {
		return executionappvm.ErrCapabilityStorageDisabled
	}
	// Surface recursion depth breaches cleanly via the canonical cycle-guard sentinel.
	if errors.Is(runErr, ErrCapabilityRecursionLimitExceeded) || errors.Is(downstreamErr, ErrCapabilityRecursionLimitExceeded) {
		return ErrCapabilityRecursionLimitExceeded
	}
	// Preserve explicit caller cancellation and execution deadlines for receipt status classification.
	if errors.Is(runErr, context.DeadlineExceeded) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return context.DeadlineExceeded
	}
	// Preserve caller interruption cleanly as context.Canceled.
	if errors.Is(runErr, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return context.Canceled
	}
	// Surface fail-closed PII hook blocks distinctly without leaking upstream provider or plugin details.
	if errors.Is(downstreamErr, ErrPIIHookBlocked) {
		return ErrPIIHookBlocked
	}
	// Surface pre-dispatch token/credential admission sentinels ONLY when zero upstream provider calls were dispatched;
	// once any provider call reached dispatch, collapse to ErrCapabilityExecutionFailed to preserve idempotency locks.
	if !hadDownstreamEffect {
		// Return known secret-free token-binding and credential sentinels when no provider side effects occurred.
		if safeErr := safeDownstreamCapabilityError(downstreamErr); safeErr != nil {
			return safeErr
		}
	}
	return ErrCapabilityExecutionFailed
}

// safeDownstreamCapabilityError returns secret-free Engine credential/bucket sentinels while discarding raw provider errors.
func safeDownstreamCapabilityError(err error) error {
	// Skip when no downstream failure was recorded.
	if err == nil {
		return nil
	}
	// Return canonical static token-bucket and fixed-binding sentinels directly.
	switch {
	case errors.Is(err, ErrTokenBucketRequired):
		return ErrTokenBucketRequired
	case errors.Is(err, ErrTokenBucketConflict):
		return ErrTokenBucketConflict
	case errors.Is(err, ErrTokenFixedBindingMissing):
		return ErrTokenFixedBindingMissing
	case errors.Is(err, ErrTokenBindingModeInvalid):
		return ErrTokenBindingModeInvalid
	case errors.Is(err, ErrTokenSelectorInvalid):
		return ErrTokenSelectorInvalid
	}
	var missingCred *CredentialMaterialMissingError
	// Preserve structured missing-credential guidance mapped by runtime_execute_handlers without secret leakage.
	if errors.As(err, &missingCred) {
		return missingCred
	}
	var connReq *ConnectionRequiredError
	// Preserve structured connected-OAuth requirement sentinels mapped by runtime_execute_handlers.
	if errors.As(err, &connReq) {
		return connReq
	}
	var reconnReq *ReconnectRequiredError
	// Preserve structured OAuth reconnect guidance mapped by runtime_execute_handlers.
	if errors.As(err, &reconnReq) {
		return reconnReq
	}
	var resReq *ResourceSelectionRequiredError
	// Preserve structured provider resource selection guidance mapped by runtime_execute_handlers.
	if errors.As(err, &resReq) {
		return resReq
	}
	return nil
}

// capabilityProgramCacheEntry holds one immutable QuickJS compiled Program in the bounded LRU list.
type capabilityProgramCacheEntry struct {
	digest  [32]byte
	program *qjswasm.Program
}

// capabilityCompileFlight deduplicates concurrent cold compilations for identical bundle digests.
type capabilityCompileFlight struct {
	done    chan struct{}
	program *qjswasm.Program
	err     error
}

// capabilityProgramCache is a thread-safe bounded LRU cache of compiled *qjswasm.Program values keyed by BundleDigest.
type capabilityProgramCache struct {
	capacity int

	mu       sync.Mutex
	items    map[[32]byte]*list.Element
	order    *list.List
	inflight map[[32]byte]*capabilityCompileFlight
	hits     int64
	misses   int64
	compiles int64
}

// newCapabilityProgramCache constructs a bounded LRU program cache with singleflight compile deduplication.
func newCapabilityProgramCache(capacity int) *capabilityProgramCache {
	// Guarantee a positive minimum capacity so hot bundles stay cached cleanly.
	if capacity <= 0 {
		capacity = defaultCapabilityProgramCacheSize
	}
	return &capabilityProgramCache{
		capacity: capacity,
		items:    make(map[[32]byte]*list.Element, capacity),
		order:    list.New(),
		inflight: make(map[[32]byte]*capabilityCompileFlight),
	}
}

// getOrCompile returns the cached compiled QuickJS Program for bundleBytes or compiles it once under singleflight.
func (c *capabilityProgramCache) getOrCompile(
	ctx context.Context,
	eng *qjswasm.Engine,
	bundleBytes []byte,
) (*qjswasm.Program, error) {
	return c.getOrCompileWith(ctx, bundleBytes, eng.Compile)
}

// getOrCompileWith executes bounded-LRU lookup and panic-safe singleflight compilation using compileFn.
func (c *capabilityProgramCache) getOrCompileWith(
	ctx context.Context,
	bundleBytes []byte,
	compileFn func(context.Context, []byte) (*qjswasm.Program, error),
) (*qjswasm.Program, error) {
	// Abort immediately when caller context is already canceled before touching cache or compiler state.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	digest := sha256.Sum256(bundleBytes)

	c.mu.Lock()
	// Serve cache hits immediately and promote the entry to the front of the LRU list.
	if elem, ok := c.items[digest]; ok {
		c.order.MoveToFront(elem)
		c.hits++
		prog := elem.Value.(*capabilityProgramCacheEntry).program
		c.mu.Unlock()
		return prog, nil
	}
	c.misses++
	// Join an existing in-flight compilation for the exact same digest rather than recompiling in parallel.
	if flight, running := c.inflight[digest]; running {
		c.mu.Unlock()
		return waitForCompileFlight(ctx, flight)
	}
	flight := &capabilityCompileFlight{done: make(chan struct{})}
	c.inflight[digest] = flight
	c.compiles++
	c.mu.Unlock()

	var (
		prog *qjswasm.Program
		err  error
	)
	completed := false
	// Guarantee inflight cleanup and channel closure even if compileFn panics so peer waiters never wedge.
	defer func() {
		// Skip fallback cleanup when the normal completion path already finalized flight state.
		if completed {
			return
		}
		c.mu.Lock()
		delete(c.inflight, digest)
		flight.program = nil
		flight.err = ErrCapabilityBundleInvalid
		close(flight.done)
		c.mu.Unlock()
	}()

	// Compile with an independent bounded timeout so one disconnecting caller cannot poison peer waiters.
	compileCtx, cancel := context.WithTimeout(context.Background(), capabilityCompileTimeout)
	prog, err = compileFn(compileCtx, bundleBytes)
	cancel()

	c.mu.Lock()
	delete(c.inflight, digest)
	// Insert only successfully compiled immutable programs into the bounded LRU cache.
	if err == nil && prog != nil {
		c.putLocked(digest, prog)
	}
	flight.program = prog
	flight.err = err
	close(flight.done)
	completed = true
	c.mu.Unlock()

	// Respect caller cancellation if the caller timed out while compilation ran.
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return prog, err
}

// waitForCompileFlight blocks until an in-flight compilation finishes or the waiter's context ends.
func waitForCompileFlight(ctx context.Context, flight *capabilityCompileFlight) (*qjswasm.Program, error) {
	// Wait for the shared compilation without blocking past the individual caller's cancellation deadline.
	select {
	case <-flight.done:
		return flight.program, flight.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// putLocked inserts or updates a compiled Program in the LRU list while holding c.mu.
func (c *capabilityProgramCache) putLocked(digest [32]byte, prog *qjswasm.Program) {
	// Refresh existing entry if a concurrent path already cached this digest.
	if existing, ok := c.items[digest]; ok {
		existing.Value.(*capabilityProgramCacheEntry).program = prog
		c.order.MoveToFront(existing)
		return
	}
	// Evict the least-recently-used entry when the cache reaches capacity.
	if c.order.Len() >= c.capacity {
		oldest := c.order.Back()
		// Remove the tail node and its map index atomically.
		if oldest != nil {
			entry := oldest.Value.(*capabilityProgramCacheEntry)
			delete(c.items, entry.digest)
			c.order.Remove(oldest)
		}
	}
	elem := c.order.PushFront(&capabilityProgramCacheEntry{digest: digest, program: prog})
	c.items[digest] = elem
}

// stats returns a thread-safe snapshot of cache hit, miss, compile, and entry counters.
func (c *capabilityProgramCache) stats() CapabilityProgramCacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return CapabilityProgramCacheStats{
		Hits:     c.hits,
		Misses:   c.misses,
		Compiles: c.compiles,
		Entries:  len(c.items),
	}
}
