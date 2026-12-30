package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/requestbinding"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const maxTokenEndUserRefBytes = 255

var (
	// ErrTokenOperationForbidden indicates the presenting Execution Token does not grant the requested operation.
	ErrTokenOperationForbidden = errors.New("operation is not permitted by execution token")
	// ErrTokenBucketRequired indicates the operation needs credentials but the token binds no bucket for that service.
	ErrTokenBucketRequired = errors.New("no credential bucket is bound for this service")
	// ErrTokenBucketConflict indicates contradictory bucket bindings exist for the same service slug and UUID.
	ErrTokenBucketConflict = errors.New("conflicting service bucket bindings on execution token")
	// ErrTokenFixedBindingMissing indicates a fixed-binding token has no pinned OAuth connection for a connected operation.
	ErrTokenFixedBindingMissing = errors.New("fixed execution token has no bound connection for this service")
	// ErrTokenBindingModeInvalid indicates an unrecognized binding mode on the validated token identity.
	ErrTokenBindingModeInvalid = errors.New("execution token binding mode is invalid")
	// ErrTokenSelectorInvalid indicates malformed caller-supplied end_user_ref or resource_id selector values.
	ErrTokenSelectorInvalid = errors.New("execution selector is invalid")
	// ErrCapabilityExecutorUnavailable indicates no capability App executor is wired to handle app:fn invocations.
	ErrCapabilityExecutorUnavailable = errors.New("capability runtime executor is unavailable")
	// ErrNativeDispatcherUnavailable indicates the Go native physical dispatcher is not configured.
	ErrNativeDispatcherUnavailable = errors.New("native execution dispatcher is unavailable")
)

// TokenNativeExecutionRequest carries one pre-resolved native service:op call for app-free Go execution.
type TokenNativeExecutionRequest struct {
	Identity       auth.ExecutionTokenIdentity
	Operation      ResolvedFlatOperation
	Input          map[string]any
	Selector       TokenExecutionSelector
	Pagination     *engine.PaginationIntent
	IdempotencyKey string
	Transport      string
	SessionID      string
}

// TokenNativeExecutionResult captures the bounded JSON response and secret-free audit lineage of a native call.
type TokenNativeExecutionResult struct {
	Output           json.RawMessage
	StatusCode       int
	BucketID         *uuid.UUID
	AuthConnectionID *uuid.UUID
}

// TokenPhysicalExecutor executes native workspace service:op operations directly in Go
// (zero JS workers, zero AppRuntime/appID lookup) using the presenting Execution Token's
// bound bucket(s), fixed/dynamic OAuth bindings, Engine secret resolution, and Dispatcher.
type TokenPhysicalExecutor struct {
	db                    store.Store
	masterKey             []byte
	dispatcher            *engine.Dispatcher
	authRefresh           *AuthRefreshCoordinator
	accountID             uuid.UUID
	piiVault              *PIIVault
	catalog               *FlatCatalogResolver
	operationCache        *OperationCache
	cachePolicyResolver   OperationCachePolicyResolver
	publishedServiceStore store.ServiceExtensionStore
}

// SetPIIRuntime attaches an ephemeral PII vault and flat-catalog resolver for outbound input
// detokenization and post-call after-hook tokenization (including Engine-registered PII plugins).
func (e *TokenPhysicalExecutor) SetPIIRuntime(vault *PIIVault, catalog *FlatCatalogResolver) {
	// Guard against nil receivers during optional startup or test wiring.
	if e == nil {
		return
	}
	e.piiVault = vault
	e.catalog = catalog
}

// SetOperationCache attaches a service-level OperationCache coordinator for native read caching
// and clearedBy generation invalidation.
func (e *TokenPhysicalExecutor) SetOperationCache(cache *OperationCache) {
	// Guard against nil receivers during optional startup or test wiring.
	if e == nil {
		return
	}
	e.operationCache = cache
}

// SetCachePolicyResolver registers an optional service-level cache policy hook (e.g. from
// fused_published_services in Wave 2) evaluated per native execution request.
func (e *TokenPhysicalExecutor) SetCachePolicyResolver(resolver OperationCachePolicyResolver) {
	// Guard against nil receivers during optional startup or test wiring.
	if e == nil {
		return
	}
	e.cachePolicyResolver = resolver
}

// SetPublishedServiceStore attaches or replaces the ServiceExtensionStore used to overlay
// published service default_headers, timeout_ms, and retry_config on live native calls.
func (e *TokenPhysicalExecutor) SetPublishedServiceStore(s store.ServiceExtensionStore) {
	// Guard against nil receivers during optional startup or test wiring.
	if e == nil {
		return
	}
	e.publishedServiceStore = s
}

// NewTokenPhysicalExecutor constructs an app-free native service executor sharing Engine's Dispatcher and OAuth refresh coordinator.
func NewTokenPhysicalExecutor(
	db store.Store,
	masterKey []byte,
	dispatcher *engine.Dispatcher,
	authRefresh *AuthRefreshCoordinator,
	accountID ...uuid.UUID,
) *TokenPhysicalExecutor {
	var resolvedAccountID uuid.UUID
	// Preserve optional workspace account ID for cross-replica provider rate-limit attribution.
	if len(accountID) > 0 {
		resolvedAccountID = accountID[0]
	}
	// Construct a default refresh coordinator lazily when storage and master key are available.
	if authRefresh == nil && db != nil && len(masterKey) == 32 {
		authRefresh = NewAuthRefreshCoordinator(db, masterKey)
	}
	var pubStore store.ServiceExtensionStore
	// Auto-wire published service policy lookup whenever the backing store implements ServiceExtensionStore.
	if candidate, ok := db.(store.ServiceExtensionStore); ok {
		pubStore = candidate
	}
	return &TokenPhysicalExecutor{
		db:                    db,
		masterKey:             masterKey,
		dispatcher:            dispatcher,
		authRefresh:           authRefresh,
		accountID:             resolvedAccountID,
		publishedServiceStore: pubStore,
	}
}

// ResolveTokenServiceBucket resolves the exact outbound bucket bound on identity for a service
// in strict precedence order: ServiceBuckets[normSlug | bareSlug | serviceID] -> DefaultBucketID.
// Any disagreement among matching keys fails closed with ErrTokenBucketConflict, and any matched
// key pointing to uuid.Nil fails closed rather than falling back to DefaultBucketID.
func ResolveTokenServiceBucket(identity auth.ExecutionTokenIdentity, serviceSlug string, serviceID uuid.UUID) (uuid.UUID, error) {
	normSlug := strings.ToLower(strings.TrimSpace(serviceSlug))
	var bareSlug string
	// Derive the bare service slug when the workspace stores a provider-qualified "@provider/<slug>" slug.
	if strings.HasPrefix(normSlug, "@") {
		// Accept non-empty bare suffixes after the provider scope delimiter.
		if _, bare, hasSlash := strings.Cut(normSlug, "/"); hasSlash && bare != "" {
			bareSlug = bare
		}
	}
	var normID string
	// Normalize non-nil service UUID strings to lowercase for case-insensitive matching.
	if serviceID != uuid.Nil {
		normID = strings.ToLower(serviceID.String())
	}

	var matchedBucket uuid.UUID
	hasMatch := false
	hasNilMatch := false
	hasConflict := false
	for rawKey, bucketID := range identity.ServiceBuckets {
		normKey := strings.ToLower(strings.TrimSpace(rawKey))
		// Ignore empty map keys safely.
		if normKey == "" {
			continue
		}
		// Match exact normalized slug, bare "@provider/<slug>" suffix, or service UUID.
		matches := (normSlug != "" && normKey == normSlug) ||
			(bareSlug != "" && normKey == bareSlug) ||
			(normID != "" && normKey == normID)
		// Skip bucket overrides belonging to unrelated services.
		if !matches {
			continue
		}
		// Record explicit uuid.Nil overrides so we fail closed instead of falling back to DefaultBucketID.
		if bucketID == uuid.Nil {
			hasNilMatch = true
			continue
		}
		// Detect conflicting non-nil bucket targets deterministically across Go map iteration order.
		if hasMatch && matchedBucket != bucketID {
			hasConflict = true
			continue
		}
		matchedBucket = bucketID
		hasMatch = true
	}

	// Fail closed deterministically whenever two matching overrides disagree (including valid UUID vs uuid.Nil).
	if hasConflict || (hasMatch && hasNilMatch) {
		return uuid.Nil, ErrTokenBucketConflict
	}
	// Fail closed when matching service override(s) explicitly map to uuid.Nil rather than falling back to DefaultBucketID.
	if hasNilMatch {
		return uuid.Nil, ErrTokenBucketRequired
	}
	// Return the unambiguous per-service bucket override when matched.
	if hasMatch {
		return matchedBucket, nil
	}
	// Fall back ONLY to the token's explicitly bound DefaultBucketID; never fall back to workspace defaults.
	if identity.DefaultBucketID != nil && *identity.DefaultBucketID != uuid.Nil {
		return *identity.DefaultBucketID, nil
	}
	return uuid.Nil, nil
}

// ValidateAndSanitizeTokenSelectorForIdentity enforces identity.BindingMode AND verified actor isolation:
// whenever identity.VerifiedActorFingerprint is non-empty, any caller-supplied end_user_ref is rejected fail-closed
// and runtime routing locks unconditionally to fixed binding mode (preventing dynamic end_user_ref injection).
func ValidateAndSanitizeTokenSelectorForIdentity(identity auth.ExecutionTokenIdentity, sel TokenExecutionSelector) (TokenExecutionSelector, error) {
	effectiveMode := identity.BindingMode
	// Verified end-user actor tokens never accept runtime caller end_user_ref overrides and lock strictly to fixed binding mode.
	if strings.TrimSpace(identity.VerifiedActorFingerprint) != "" {
		if strings.TrimSpace(sel.EndUserRef) != "" {
			return TokenExecutionSelector{}, ErrTokenSelectorInvalid
		}
		effectiveMode = store.ExecutionTokenBindingFixed
	}
	return ValidateAndSanitizeTokenSelector(effectiveMode, sel)
}

// ValidateAndSanitizeTokenSelector validates identity.BindingMode and caller selector fields uniformly
// across both native service:op and capability app:fn execution paths, stripping identity selectors on fixed tokens.
func ValidateAndSanitizeTokenSelector(mode store.ExecutionTokenBindingMode, sel TokenExecutionSelector) (TokenExecutionSelector, error) {
	// Fail closed on unrecognized token binding modes before inspecting caller routing hints.
	if !mode.Valid() {
		return TokenExecutionSelector{}, ErrTokenBindingModeInvalid
	}
	clean := TokenExecutionSelector{
		AuthType:    strings.TrimSpace(sel.AuthType),
		AuthName:    strings.TrimSpace(sel.AuthName),
		Environment: strings.TrimSpace(sel.Environment),
	}
	// Reject ASCII control characters in non-identity routing fields before header or profile lookups.
	if containsControlChars(clean.AuthType) || containsControlChars(clean.AuthName) || containsControlChars(clean.Environment) {
		return TokenExecutionSelector{}, ErrTokenSelectorInvalid
	}
	// Fixed-binding tokens unconditionally strip caller endUserRef and resourceId selectors.
	if mode == store.ExecutionTokenBindingFixed {
		return clean, nil
	}
	// Dynamic tokens validate optional caller endUserRef against byte length and control-character rules.
	endUserRef := strings.TrimSpace(sel.EndUserRef)
	// Enforce length and ASCII control-character ceilings whenever an endUserRef is provided.
	if endUserRef != "" {
		// Reject oversized or control-character endUserRef values before lookup or telemetry.
		if len(endUserRef) > maxTokenEndUserRefBytes || containsControlChars(endUserRef) {
			return TokenExecutionSelector{}, ErrTokenSelectorInvalid
		}
		clean.EndUserRef = endUserRef
	}
	// Dynamic tokens validate optional caller resourceId strictly as a non-nil Engine UUID.
	resourceID := strings.TrimSpace(sel.ResourceID)
	// Parse and canonicalize supplied resourceId values before reaching connected-resource storage.
	if resourceID != "" {
		parsed, err := uuid.Parse(resourceID)
		// Reject malformed or nil UUID resourceId selectors fail-closed.
		if err != nil || parsed == uuid.Nil {
			return TokenExecutionSelector{}, ErrTokenSelectorInvalid
		}
		clean.ResourceID = parsed.String()
	}
	return clean, nil
}

// ExecuteTokenNativeOperation executes one resolved native service:op directly through Engine's Go Dispatcher.
func (e *TokenPhysicalExecutor) ExecuteTokenNativeOperation(
	ctx context.Context,
	req TokenNativeExecutionRequest,
) (TokenNativeExecutionResult, error) {
	// Fail closed when executor or dispatcher is unconfigured.
	if e == nil || e.dispatcher == nil {
		return TokenNativeExecutionResult{}, ErrNativeDispatcherUnavailable
	}
	// Require a resolved service contract endpoint before reading secrets or opening sockets.
	if req.Operation.Kind != FlatCatalogKindService || req.Operation.ServiceMetadata == nil || req.Operation.Endpoint == nil {
		return TokenNativeExecutionResult{}, ErrFlatCatalogOperationNotFound
	}
	// Defense-in-depth: re-verify token operation authorization before touching secrets or network I/O.
	if !req.Identity.AllowsOperation(req.Operation.Operation) {
		return TokenNativeExecutionResult{}, ErrTokenOperationForbidden
	}

	ctx, span := otel.Tracer("engine").Start(ctx, "engine.runtime.native.execute")
	defer span.End()
	recordTokenLineageSpanAttrs(span, req.Identity, req.Operation)

	endpoint := req.Operation.Endpoint
	metadata, pubSvc, overlayErr := e.resolvePublishedServiceMetadataOverlay(ctx, req)
	// Fail closed when published service policy lookup or validation fails rather than silently bypassing policy.
	if overlayErr != nil {
		span.SetStatus(codes.Error, "published_service_policy_failed")
		return TokenNativeExecutionResult{}, overlayErr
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
			return TokenNativeExecutionResult{}, err
		}
	}

	ctx = engine.ContextWithExecutionTimings(ctx, engine.NewExecutionTimings())
	ctx = engine.ContextWithPaginationIntent(ctx, req.Pagination)
	ctx = engine.ContextWithIdempotencyKeyPresent(ctx, strings.TrimSpace(req.IdempotencyKey) != "")
	ctx, cancelExecution, executionTimeoutMs := contextWithExecutionPolicyTimeout(ctx, metadata.TimeoutMs, span)
	defer cancelExecution()

	bucketID, credentials, bucketValues, err := e.resolveNativeCredentials(ctx, req, metadata, endpoint)
	// Stop before environment or HTTP dispatch when bucket, fixed binding, or secret resolution fails.
	if err != nil {
		span.SetStatus(codes.Error, "credential_resolution_failed")
		return TokenNativeExecutionResult{}, err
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

	srv, resolution, err := serviceForRuntimeEnvironment(metadata, req.Selector.Environment, credentials, bucketValues)
	// Fail closed on invalid environment or SSRF-rejected server template variables.
	if err != nil {
		span.SetStatus(codes.Error, "environment_resolution_failed")
		return TokenNativeExecutionResult{}, err
	}
	// Apply operation-level server overrides with SSRF validation before dispatch.
	if _, err := applyOperationRuntimeServer(metadata, srv, obj, resolution, credentials, bucketValues); err != nil {
		span.SetStatus(codes.Error, "operation_server_resolution_failed")
		return TokenNativeExecutionResult{}, err
	}

	piiScope := PIIVaultScopeFromIdentity(req.Identity, req.SessionID)
	dispatchInput := req.Input
	// Detokenize caller-supplied PII tokens into a cloned copy before dispatch so stored canonical receipt inputs stay untouched.
	if e.piiVault != nil && !shouldSkipPII(ctx) {
		dispatchInput = e.piiVault.DetokenizeMap(piiScope, req.Input)
	}

	params := paramsWithExecutionHeaders(dispatchInput, req.IdempotencyKey, "")
	cachePlan, cacheErr := e.resolveOperationCachePlan(ctx, req)
	// Surface explicit policy resolver errors fail-closed rather than silently bypassing policy.
	if cacheErr != nil {
		span.SetStatus(codes.Error, "cache_policy_resolution_failed")
		return TokenNativeExecutionResult{
			BucketID:         optionalUUIDPtr(bucketID),
			AuthConnectionID: resolvedConnID,
		}, cacheErr
	}

	body, resolvedStatus, _, execErr := e.dispatchWithOptionalOperationCache(
		ctx, req, metadata, endpoint, srv, obj, params, credentials, bucketValues, executionTimeoutMs, cachePlan, span,
	)
	// Surface dispatcher transport, retry, rate-limit, response-contract, or timeout failures without leaking secrets.
	if execErr != nil {
		span.SetAttributes(attribute.Int("provider_http_status", resolvedStatus))
		span.SetStatus(codes.Error, "provider_dispatch_failed")
		return TokenNativeExecutionResult{
			StatusCode:       resolvedStatus,
			BucketID:         optionalUUIDPtr(bucketID),
			AuthConnectionID: resolvedConnID,
		}, execErr
	}

	// Evaluate workspace-local post-call PII hooks on native responses unless suppressed by an internal plugin recursion guard.
	if e.piiVault != nil && !shouldSkipPII(ctx) && metadata != nil && len(metadata.AfterHooks) > 0 {
		processedBody, piiErr := ProcessNativeOutput(ctx, PIIProcessRequest{
			Hooks:     metadata.AfterHooks,
			SourceOp:  req.Operation.Operation,
			RawOutput: body,
			Transport: req.Transport,
			Identity:  req.Identity,
			Selector:  req.Selector,
			Vault:     e.piiVault,
			Scope:     piiScope,
			Catalog:   e.catalog,
			Physical:  e,
		})
		// Fail closed whenever a blocking PII hook or vault bound fails so raw PII never escapes to the caller.
		if piiErr != nil {
			span.SetAttributes(attribute.Int("provider_http_status", resolvedStatus))
			span.SetStatus(codes.Error, "pii_processing_failed")
			return TokenNativeExecutionResult{
				StatusCode:       resolvedStatus,
				BucketID:         optionalUUIDPtr(bucketID),
				AuthConnectionID: resolvedConnID,
			}, piiErr
		}
		body = processedBody
	}

	span.SetAttributes(attribute.Int("provider_http_status", resolvedStatus))
	return TokenNativeExecutionResult{
		Output:           body,
		StatusCode:       resolvedStatus,
		BucketID:         optionalUUIDPtr(bucketID),
		AuthConnectionID: resolvedConnID,
	}, nil
}

// resolveOperationCachePlan resolves optional service-level read caching and clearedBy write
// invalidation plans from the registered policy hook or per-request context metadata.
func (e *TokenPhysicalExecutor) resolveOperationCachePlan(ctx context.Context, req TokenNativeExecutionRequest) (*OperationCachePlan, error) {
	// Prefer the explicitly wired service-level policy resolver (e.g. Wave 2 published-service policies).
	if e.cachePolicyResolver != nil {
		plan, err := e.cachePolicyResolver(ctx, req)
		// Propagate policy resolution failures fail-closed rather than silently bypassing policy.
		if err != nil {
			return nil, err
		}
		// Return the resolver-supplied plan directly when present.
		if plan != nil {
			return plan, nil
		}
	}
	policy := OperationCachePolicyFromContext(ctx)
	invalidates := OperationCacheInvalidationsFromContext(ctx)
	forceRefresh := ForceCacheRefreshFromContext(ctx)
	opKey := strings.TrimSpace(OperationCacheKeyFromContext(ctx))
	// Fast-path skip when neither a policy hook nor context cache directives are active.
	if policy == nil && len(invalidates) == 0 && !forceRefresh && opKey == "" {
		return nil, nil
	}
	return &OperationCachePlan{
		Policy:       policy,
		Invalidates:  invalidates,
		ForceRefresh: forceRefresh,
		OperationKey: opKey,
	}, nil
}

// effectiveOperationCache selects the per-request context coordinator first, then the executor-bound
// coordinator, and finally the process-default coordinator.
func (e *TokenPhysicalExecutor) effectiveOperationCache(ctx context.Context) *OperationCache {
	// Explicit context coordinators isolate multi-replica harnesses from process-global state.
	if ctx != nil {
		if oc, ok := ctx.Value(operationCacheCtxKey{}).(*OperationCache); ok && oc != nil {
			return oc
		}
	}
	// Prefer the executor-bound coordinator ahead of any process-global default.
	if e.operationCache != nil {
		return e.operationCache
	}
	return OperationCacheFromContext(ctx)
}

// resolvePublishedServiceMetadataOverlay loads any active published service policy extension for
// req.Operation's parent (service_id, service_version_id) and overlays default_headers, timeout_ms,
// and retry_config onto a shallow metadata copy without mutating shared snapshots.
func (e *TokenPhysicalExecutor) resolvePublishedServiceMetadataOverlay(
	ctx context.Context,
	req TokenNativeExecutionRequest,
) (*fusedobject.ServiceMetadata, *store.PublishedService, error) {
	metadata := req.Operation.ServiceMetadata
	// Skip lookup cleanly when no ServiceExtensionStore is wired on this executor.
	if e == nil || e.publishedServiceStore == nil || metadata == nil {
		return metadata, nil, nil
	}
	pub, err := e.publishedServiceStore.ResolvePublishedServiceForParent(
		ctx,
		req.Operation.ServiceID,
		req.Operation.ServiceVersionID,
		req.Operation.ServiceSlug,
	)
	// Absent published service extensions leave workspace/snapshot metadata unchanged.
	if errors.Is(err, store.ErrPublishedServiceNotFound) {
		return metadata, nil, nil
	}
	// Propagate database lookup failures fail-closed rather than silently dropping published policies.
	if err != nil {
		return nil, nil, fmt.Errorf("resolve published service policy: %w", err)
	}
	// Treat (nil, nil) from minimal stores as no published policy extension.
	if pub == nil {
		return metadata, nil, nil
	}
	overridden, err := ApplyPublishedServiceExecutionOverlay(metadata, req.Operation.Endpoint, pub, req.IdempotencyKey)
	// Reject invalid published headers, timeouts, or unsafe retry rules fail-closed before dispatch.
	if err != nil {
		return nil, nil, err
	}
	return overridden, pub, nil
}

// dispatchWithOptionalOperationCache executes one native provider call with optional read-through
// caching, stale-while-revalidate refresh, and clearedBy generation invalidation after writes.
// The returned boolean reports whether an upstream provider HTTP dispatch occurred on this request.
func (e *TokenPhysicalExecutor) dispatchWithOptionalOperationCache(
	ctx context.Context,
	req TokenNativeExecutionRequest,
	metadata *fusedobject.ServiceMetadata,
	endpoint *fusedobject.Endpoint,
	srv *models.Service,
	obj *models.IntegrationObject,
	params map[string]any,
	credentials map[string]any,
	bucketValues []store.BucketValue,
	executionTimeoutMs int,
	plan *OperationCachePlan,
	span trace.Span,
) (json.RawMessage, int, bool, error) {
	var upstreamDispatched atomic.Bool
	liveDispatch := func(dispatchCtx context.Context, creds map[string]any, vals []store.BucketValue) (OperationCacheNativeResult, error) {
		// Attach per-account/bucket/connection provider rate-limit identity when account attribution is configured.
		if e.accountID != uuid.Nil {
			rlCtx, rlErr := contextWithProviderRateLimitIdentity(dispatchCtx, e.accountID, creds)
			// Fail closed on malformed internal rate-limit identity metadata before calling the provider.
			if rlErr != nil {
				return OperationCacheNativeResult{}, rlErr
			}
			dispatchCtx = rlCtx
		}
		upstreamDispatched.Store(true)
		collector := &tokenNativeResponseCollector{}
		status, dispatchErr := e.dispatcher.ExecuteStream(dispatchCtx, srv, obj, params, creds, vals, collector)
		// Capture status frames returned directly from ExecuteStream when not streamed via callback.
		if status > 0 {
			_ = engine.SendResponseStatus(collector, status)
		}
		// Normalize execution policy timeouts and surface transport or dispatcher errors immediately.
		if dispatchErr != nil {
			dispatchErr = normalizeExecutionTimeout(dispatchCtx, dispatchErr, executionTimeoutMs)
			resolvedStatus := status
			// Fall back to any status frame already observed by the stream collector.
			if resolvedStatus == 0 {
				resolvedStatus = collector.status
			}
			return OperationCacheNativeResult{Status: resolvedStatus}, dispatchErr
		}
		body, resolvedStatus, collectErr := collector.Result()
		// Prefer the dispatcher HTTP status when collector captured zero before returning an error.
		if resolvedStatus == 0 {
			resolvedStatus = status
		}
		// Return non-2xx, oversized, or non-JSON responses without marking them cacheable.
		if collectErr != nil {
			return OperationCacheNativeResult{Status: resolvedStatus}, collectErr
		}
		return OperationCacheNativeResult{
			Body:      body,
			Status:    resolvedStatus,
			MediaType: "json",
			Cacheable: true,
		}, nil
	}

	oc := e.effectiveOperationCache(ctx)
	// Attempt read-through caching only when a coordinator and positive-TTL read policy are active.
	if oc != nil && plan != nil && plan.Policy != nil && plan.Policy.TTL > 0 {
		opKey := strings.TrimSpace(plan.OperationKey)
		// Derive a deterministic operation key when callers did not supply an explicit override.
		if opKey == "" {
			opKey = strings.TrimSpace(req.Operation.Operation)
		}
		if opKey == "" {
			opKey = req.Operation.ServiceID.String() + ":" + endpoint.Name
		}
		res, handled, err := oc.ExecuteNativeRead(ctx, OperationCacheNativeReadRequest{
			AccountID:       e.accountID,
			ServiceID:       req.Operation.ServiceID,
			EndpointID:      endpoint.ID,
			Metadata:        metadata,
			Obj:             obj,
			Policy:          plan.Policy,
			OperationKey:    opKey,
			ForceRefresh:    plan.ForceRefresh,
			CallerPrincipal: resolveTokenCacheCallerPrincipal(req.Identity),
			Environment:     req.Selector.Environment,
			Params:          params,
			Credentials:     credentials,
			BucketValues:    bucketValues,
			Pagination:      req.Pagination,
			Span:            span,
			LiveDispatch:    liveDispatch,
			RefreshResolve: func(refreshCtx context.Context) (map[string]any, []store.BucketValue, error) {
				_, freshCreds, freshVals, credErr := e.resolveNativeCredentials(refreshCtx, req, metadata, endpoint)
				return freshCreds, freshVals, credErr
			},
		})
		// Return cached or coalesced outcome immediately whenever the read cache handled the request.
		if handled {
			return res.Body, res.Status, upstreamDispatched.Load(), err
		}
	}

	res, execErr := liveDispatch(ctx, credentials, bucketValues)
	// Advance generations for clearedBy read targets after confirmed or ambiguous mutating calls.
	if oc != nil && plan != nil && len(plan.Invalidates) > 0 {
		canonicalEnv := canonicalOperationCacheEnvironment(metadata, req.Selector.Environment)
		connScopeKey, stable := ComputeOperationCacheConnScope(OperationCacheKeyInput{
			AccountID:    e.accountID,
			ServiceID:    req.Operation.ServiceID,
			AuthConfigs:  serviceAuthConfigsOrNil(metadata),
			Credentials:  credentials,
			BucketValues: bucketValues,
			Environment:  canonicalEnv,
		})
		// Only invalidate when a stable authenticated connection scope was derived.
		if stable {
			// Distinguish definite HTTP status errors (so 4xx does not invalidate) from transport errors.
			invalidationErr := execErr
			var statusErr *PhysicalResponseStatusError
			if errors.As(execErr, &statusErr) {
				invalidationErr = nil
			}
			oc.InvalidateTargetsAfterWrite(ctx, connScopeKey, plan.Invalidates, invalidationErr, res.Status)
		}
	}
	return res.Body, res.Status, upstreamDispatched.Load(), execErr
}

// resolveNativeCredentials enforces token bucket binding, fixed vs dynamic connection binding,
// static secret decryption, OAuth refresh, and workspace connection profile bindings without any AppRuntime.
func (e *TokenPhysicalExecutor) resolveNativeCredentials(
	ctx context.Context,
	req TokenNativeExecutionRequest,
	metadata *fusedobject.ServiceMetadata,
	endpoint *fusedobject.Endpoint,
) (uuid.UUID, map[string]any, []store.BucketValue, error) {
	selector, err := ValidateAndSanitizeTokenSelectorForIdentity(req.Identity, req.Selector)
	// Reject invalid binding modes, verified-actor end_user_ref overrides, and malformed caller selectors before touching buckets or credentials.
	if err != nil {
		return uuid.Nil, nil, nil, err
	}
	bucketID, err := ResolveTokenServiceBucket(req.Identity, req.Operation.ServiceSlug, req.Operation.ServiceID)
	// Abort immediately when service bucket bindings conflict or map to uuid.Nil.
	if err != nil {
		return uuid.Nil, nil, nil, err
	}

	// Prevent fixed-binding tokens with a pinned service connection from switching to static auth or another auth_name.
	if err := enforceFixedBindingCallerSelector(req.Identity, req.Operation.ServiceID, metadata.AuthConfigs, endpoint.SecurityRequirements, selector); err != nil {
		return uuid.Nil, nil, nil, err
	}

	credentials := make(map[string]any, 8)
	// Carry non-secret auth scheme selection when explicitly requested by the caller.
	if selector.AuthType != "" {
		credentials[credentialKeyFusedAuthType] = selector.AuthType
	}
	// Preserve caller-selected auth scheme name for multi-scheme disambiguation.
	if selector.AuthName != "" {
		credentials[credentialKeyFusedAuthName] = selector.AuthName
	}
	// Mark connected resource requirement only from the immutable service contract metadata.
	if metadata.ConnectConfig != nil {
		credentials["fused_resource_required"] = "true"
	}

	var resolver *secretResolver
	// Apply reviewed workspace OAuth flow selection BEFORE fixed/dynamic binding resolution (matching secret_resolver.go:119-124).
	if e.db != nil {
		resolver = &secretResolver{
			db:                 e.db,
			masterKey:          e.masterKey,
			refreshCoordinator: e.authRefresh,
		}
		// Resolve workspace OAuth2 flow profile before applying token bindings so profile.AuthName informs binding lookup.
		if err := applyNativeWorkspaceOAuthProfile(ctx, resolver, req.Operation.ServiceID, req.Operation.ServiceVersionID, metadata.AuthConfigs, credentials); err != nil {
			return uuid.Nil, nil, nil, err
		}
	}

	// Enforce fixed vs dynamic binding semantics strictly before any secret or connection lookup.
	if err := applyTokenBindingSelector(req.Identity, req.Operation.ServiceID, metadata.AuthConfigs, endpoint.SecurityRequirements, selector, credentials); err != nil {
		return uuid.Nil, nil, nil, err
	}

	anonymousAllowed := isNativeOperationAnonymous(metadata.AuthConfigs, endpoint.SecurityRequirements, credentials)
	// Handle tokens with no bound bucket for this service strictly according to anonymous allowance.
	if bucketID == uuid.Nil {
		// Fail closed whenever credentials or selectors are required without a bound bucket.
		if !anonymousAllowed {
			return uuid.Nil, nil, nil, ErrTokenBucketRequired
		}
		return uuid.Nil, credentials, nil, nil
	}
	credentials["fused_bucket_id"] = bucketID.String()

	// Skip store lookups cleanly when no backing store is wired and the endpoint is anonymous.
	if resolver == nil {
		// Anonymous endpoints can still dispatch without secret storage; authenticated ones fail closed.
		if anonymousAllowed {
			return bucketID, credentials, nil, nil
		}
		return uuid.Nil, nil, nil, ErrNativeDispatcherUnavailable
	}

	bindings, err := loadNativeWorkspaceBindings(ctx, e.db, bucketID, req.Operation.ServiceID, req.Operation.ServiceVersionID, requestedAuthType(credentials), endpoint.Name)
	// Propagate workspace binding lookup errors rather than silently dropping required tenant headers/URLs.
	if err != nil {
		return uuid.Nil, nil, nil, err
	}
	// Mark connected resource lookup required whenever any workspace binding interpolates ${resource.*}.
	if requestbinding.HasDynamicSource(bindings) {
		credentials["fused_resource_required"] = "true"
	}

	// Resolve static secrets and connected OAuth credentials for every non-anonymous or auth-bearing operation,
	// matching secret_resolver.go so len(SecurityRequirements)==0 && len(AuthConfigs)>0 fails closed.
	if !anonymousAllowed || len(endpoint.SecurityRequirements) > 0 || len(metadata.AuthConfigs) > 0 {
		// Load static secrets strictly from bucketID with zero fallback to other buckets.
		if err := resolver.mergeStoredSecrets(ctx, bucketID, req.Operation.ServiceID, credentials, metadata.AuthConfigs, endpoint.SecurityRequirements); err != nil {
			return uuid.Nil, nil, nil, err
		}
		// Require an explicit user connection when every required alternative is connected OAuth/OIDC and neither fixed nor dynamic identity was resolved.
		if err := ensureConnectedIdentityPresent(bucketID, req.Operation.ServiceID, metadata.AuthConfigs, endpoint.SecurityRequirements, credentials); err != nil {
			return uuid.Nil, nil, nil, err
		}
		// Resolve connected OAuth/OIDC access tokens (with foreground refresh) strictly inside bucketID.
		if err := resolver.resolveConnectedAuth(ctx, bucketID, req.Operation.ServiceID, metadata.AuthConfigs, endpoint.SecurityRequirements, credentials); err != nil {
			return uuid.Nil, nil, nil, err
		}
	}

	values, err := resolveRequestBindings(bindings, credentials, bucketID)
	// Abort when required resource or binding expressions cannot be resolved.
	if err != nil {
		return uuid.Nil, nil, nil, err
	}
	// Interpolate ambient ${bucket.env.*}, ${bucket.values.*}, and ${bucket.secrets.*} strictly from bucketID.
	if err := resolver.resolveDynamicBucketValues(ctx, bucketID, req.Operation.ServiceID, values); err != nil {
		return uuid.Nil, nil, nil, err
	}
	return bucketID, credentials, values, nil
}

// enforceFixedBindingCallerSelector blocks callers on a fixed-binding token from bypassing a pinned
// service connection by requesting a static auth_type (e.g. api_key) or a non-matching auth_name.
func enforceFixedBindingCallerSelector(
	identity auth.ExecutionTokenIdentity,
	serviceID uuid.UUID,
	auths fusedobject.AuthConfigs,
	requirements authrouting.Requirements,
	selector TokenExecutionSelector,
) error {
	// Dynamic tokens and fixed tokens without a pinned connection for this service have no pinned scheme to bypass.
	if identity.BindingMode != store.ExecutionTokenBindingFixed || !hasFixedBindingForService(identity.Bindings, serviceID) {
		return nil
	}
	// Reject any explicit caller auth_type that switches away from connected OAuth/OIDC schemes.
	if selector.AuthType != "" && !isConnectedAuthSelector(canonicalAuthSelector(selector.AuthType)) {
		return ErrTokenSelectorInvalid
	}
	// Reject any explicit caller auth_name that does not identify a connected scheme bound on this token.
	if selector.AuthName != "" {
		authType, configured := requiredNamedAuthType(auths, requirements, selector.AuthName)
		// Refuse static or undeclared auth_name selectors when this service has a fixed connected binding.
		if !configured || !isConnectedAuthSelector(authType) {
			return ErrTokenSelectorInvalid
		}
		// Refuse connected auth_name selectors that do not match the token's pinned binding for this service.
		if _, matched := findExecutionTokenFixedBinding(identity.Bindings, serviceID, selector.AuthName); !matched {
			return ErrTokenSelectorInvalid
		}
	}
	return nil
}

// applyTokenBindingSelector enforces fixed vs dynamic connection binding rules on the credential envelope.
// When BindingMode is fixed, caller-supplied endUserRef and resourceId are unconditionally stripped and replaced
// with the immutable binding from fused_execution_token_bindings.
func applyTokenBindingSelector(
	identity auth.ExecutionTokenIdentity,
	serviceID uuid.UUID,
	auths fusedobject.AuthConfigs,
	requirements authrouting.Requirements,
	selector TokenExecutionSelector,
	credentials map[string]any,
) error {
	// Defense-in-depth: verified actor tokens unconditionally reject any runtime end_user_ref override.
	if strings.TrimSpace(identity.VerifiedActorFingerprint) != "" && strings.TrimSpace(selector.EndUserRef) != "" {
		return ErrTokenSelectorInvalid
	}
	// Fixed tokens and verified actor-bound tokens ignore caller endUserRef and resourceId unconditionally and pin exact DB-verified connections.
	if identity.BindingMode == store.ExecutionTokenBindingFixed || strings.TrimSpace(identity.VerifiedActorFingerprint) != "" {
		delete(credentials, "fused_end_user_ref")
		delete(credentials, "end_user_ref")
		delete(credentials, "fused_resource_id")

		// Anonymous services with no security requirements and no auth definitions require no fixed OAuth binding.
		if len(requirements) == 0 && len(auths) == 0 {
			return nil
		}
		connectedAuthName, err := selectedConnectedAuthName(credentials, auths, requirements)
		// Propagate invalid explicit auth_type/auth_name combinations immediately.
		if err != nil {
			return err
		}
		// On dual-auth endpoints where static auth precedes OAuth, still honor a fixed token's pinned connected binding.
		if connectedAuthName == "" && hasFixedBindingForService(identity.Bindings, serviceID) {
			connectedAuthName = pinnedConnectedAuthNameForEndpoint(identity.Bindings, serviceID, auths, requirements)
		}
		// Static-only schemes (api_key, bearer, basic, mtls) without a matching connected endpoint do not use user bindings.
		if connectedAuthName == "" {
			return nil
		}
		binding, found := findExecutionTokenFixedBinding(identity.Bindings, serviceID, connectedAuthName)
		// Fail closed when a fixed token invokes a connected operation without a pinned binding row.
		if !found {
			return ErrTokenFixedBindingMissing
		}
		// Pin the exact connected scheme name from the token's immutable binding or resolved connected scheme.
		if binding.AuthName != "" {
			credentials[credentialKeyFusedAuthName] = binding.AuthName
		} else {
			// Retain the resolved connected auth scheme name when the binding used a service-wide blank auth_name.
			credentials[credentialKeyFusedAuthName] = connectedAuthName
		}
		// Set canonical connected auth_type so dual-auth endpoints never fall back to static bucket secrets.
		if pinnedType, ok := requiredNamedAuthType(auths, requirements, credentialString(credentials, credentialKeyFusedAuthName)); ok && isConnectedAuthSelector(pinnedType) {
			credentials[credentialKeyFusedAuthType] = pinnedType
		}
		credentials["fused_connection_id"] = binding.AuthConnectionID.String()
		// Pin the exact provider resource when the fixed token binding locked a resource ID.
		if binding.ResourceID != nil && *binding.ResourceID != uuid.Nil {
			credentials["fused_resource_id"] = binding.ResourceID.String()
		}
		return nil
	}

	// Dynamic tokens forward already-validated caller endUserRef into connected-auth resolution.
	if selector.EndUserRef != "" {
		credentials["fused_end_user_ref"] = selector.EndUserRef
	}
	// Dynamic tokens forward already-validated caller resourceId into connected-resource resolution.
	if selector.ResourceID != "" {
		credentials["fused_resource_id"] = selector.ResourceID
	}
	return nil
}

// hasFixedBindingForService reports whether bindings contains at least one pinned connection for serviceID.
func hasFixedBindingForService(bindings []store.ExecutionTokenBinding, serviceID uuid.UUID) bool {
	// Skip lookup when serviceID is unset.
	if serviceID == uuid.Nil {
		return false
	}
	for i := range bindings {
		// Match only concrete non-nil connection bindings targeting this exact service.
		if bindings[i].ServiceID == serviceID && bindings[i].AuthConnectionID != uuid.Nil {
			return true
		}
	}
	return false
}

// pinnedConnectedAuthNameForEndpoint returns a connected OAuth/OIDC scheme required by the endpoint
// that matches one of the token's fixed bindings for serviceID.
func pinnedConnectedAuthNameForEndpoint(
	bindings []store.ExecutionTokenBinding,
	serviceID uuid.UUID,
	auths fusedobject.AuthConfigs,
	requirements authrouting.Requirements,
) string {
	// Check exact named bindings first so multi-OAuth endpoints select the token's explicitly pinned scheme.
	for i := range bindings {
		b := bindings[i]
		// Ignore bindings for other services, blank names, or nil connection IDs.
		if b.ServiceID != serviceID || b.AuthConnectionID == uuid.Nil || b.AuthName == "" {
			continue
		}
		// Accept the named binding only when the endpoint actually declares it as a connected scheme.
		if authType, ok := requiredNamedAuthType(auths, requirements, b.AuthName); ok && isConnectedAuthSelector(authType) {
			return b.AuthName
		}
	}
	// Fall back to the endpoint's default connected scheme when the token pins a service-wide blank auth_name.
	return defaultConnectedAuthName(auths, requirements)
}

// findExecutionTokenFixedBinding finds the pinned binding matching (serviceID, authName) on a fixed token.
func findExecutionTokenFixedBinding(bindings []store.ExecutionTokenBinding, serviceID uuid.UUID, authName string) (store.ExecutionTokenBinding, bool) {
	var fallback *store.ExecutionTokenBinding
	fallbackCount := 0
	for i := range bindings {
		b := bindings[i]
		// Bindings apply strictly to their exact target service ID.
		if b.ServiceID != serviceID || b.AuthConnectionID == uuid.Nil {
			continue
		}
		// Prefer exact auth_name match first.
		if b.AuthName == authName {
			return b, true
		}
		// Allow a single blank-auth_name service binding when unambiguous.
		if b.AuthName == "" {
			fallback = &bindings[i]
			fallbackCount++
		}
	}
	// Admit the blank-auth_name binding only when it is uniquely unambiguous for this service.
	if fallbackCount == 1 && fallback != nil {
		return *fallback, true
	}
	return store.ExecutionTokenBinding{}, false
}

// isNativeOperationAnonymous reports whether the operation can execute without any bucket credentials or user connection.
func isNativeOperationAnonymous(auths fusedobject.AuthConfigs, requirements authrouting.Requirements, credentials map[string]any) bool {
	// Any explicit auth selector or resolved connection identity requires bucket-scoped credential handling.
	if requestedAuthType(credentials) != "" || requestedAuthName(credentials) != "" ||
		connectedEndUserRef(credentials) != "" || credentialString(credentials, "fused_connection_id") != "" {
		return false
	}
	// Services declaring neither auth configs nor security requirements are unauthenticated.
	if len(requirements) == 0 && len(auths) == 0 {
		return true
	}
	return requirementsPermitAnonymous(requirements)
}

// ensureConnectedIdentityPresent fails closed when a non-anonymous operation has only connected OAuth/OIDC alternatives
// and no user connection (dynamic end_user_ref or fixed connection_id) was supplied.
func ensureConnectedIdentityPresent(
	bucketID, serviceID uuid.UUID,
	auths fusedobject.AuthConfigs,
	requirements authrouting.Requirements,
	credentials map[string]any,
) error {
	// Skip when an identity is already present or anonymous access is permitted.
	if connectedEndUserRef(credentials) != "" || credentialString(credentials, "fused_connection_id") != "" || requirementsPermitAnonymous(requirements) {
		return nil
	}
	// Check whether any static alternative already populated credentials or is eligible.
	if hasStaticAuthAlternative(auths, requirements, credentials) {
		return nil
	}
	// Every remaining alternative requires a connected user OAuth/OIDC grant.
	if defaultConnectedAuthName(auths, requirements) != "" {
		return newConnectionRequiredError(bucketID.String(), serviceID.String(), "")
	}
	return nil
}

// hasStaticAuthAlternative reports whether at least one security alternative can be satisfied purely by static bucket secrets.
func hasStaticAuthAlternative(auths fusedobject.AuthConfigs, requirements authrouting.Requirements, credentials map[string]any) bool {
	definitions, err := fusedAuthDefinitions(auths)
	// Invalid auth definitions cannot establish a static alternative.
	if err != nil {
		return false
	}
	for _, alt := range requirements {
		// Skip security alternatives incompatible with caller auth_type/auth_name selectors.
		if !alternativeMatchesSelectors(alt, definitions, credentials) {
			continue
		}
		// An empty alternative permits anonymous execution without a connected user grant.
		if len(alt.Schemes) == 0 {
			return true
		}
		allStatic := true
		for _, scheme := range alt.Schemes {
			def, ok := definitions[scheme.Scheme]
			// Any unknown or OAuth/OIDC scheme disqualifies this alternative from being purely static.
			if !ok || selectedAuthIsConnected(def, credentials) {
				allStatic = false
				break
			}
		}
		// Found at least one complete static alternative compatible with caller selectors.
		if allStatic {
			return true
		}
	}
	return false
}

// loadNativeWorkspaceBindings loads optional workspace connection profile bindings without failing on minimal test stores.
func loadNativeWorkspaceBindings(
	ctx context.Context,
	db store.Store,
	bucketID, serviceID, serviceVersionID uuid.UUID,
	authType, operationID string,
) ([]store.WorkspaceConnectionBinding, error) {
	bindingStore, ok := db.(interface {
		ListWorkspaceBindingsForExecution(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, string, string) ([]store.WorkspaceConnectionBinding, error)
	})
	// Minimal test stores without workspace connection profiles safely return no extra bindings.
	if !ok {
		return nil, nil
	}
	bindings, err := bindingStore.ListWorkspaceBindingsForExecution(ctx, bucketID, serviceID, serviceVersionID, authType, operationID)
	// Propagate store failures rather than dropping required request bindings silently.
	if err != nil {
		return nil, fmt.Errorf("load workspace bindings: %w", err)
	}
	return bindings, nil
}

// applyNativeWorkspaceOAuthProfile applies multi-flow OAuth selection when the store exposes WorkspaceProfileStore.
func applyNativeWorkspaceOAuthProfile(
	ctx context.Context,
	resolver *secretResolver,
	serviceID, serviceVersionID uuid.UUID,
	auths fusedobject.AuthConfigs,
	credentials map[string]any,
) error {
	req := CredentialRequest{
		ServiceID:        serviceID,
		ServiceVersionID: serviceVersionID,
		AuthType:         requestedAuthType(credentials),
		Auths:            auths,
	}
	// Avoid requiring WorkspaceProfileStore unless the service actually declares multiple OAuth2 flows.
	if _, needed := workspaceOAuthProfileLookup(req); !needed {
		return nil
	}
	return resolver.applyWorkspaceOAuthProfile(ctx, req, credentials)
}

// tokenNativeResponseCollector captures bounded JSON or empty-2xx provider responses without logging provider payloads.
type tokenNativeResponseCollector struct {
	statusCapture
	body        bytes.Buffer
	mediaFamily string
}

// Send appends response chunks strictly within maxPhysicalJSONResponseBytes.
func (c *tokenNativeResponseCollector) Send(chunk []byte) error {
	// Preserve sticky collection errors without reading further bytes.
	if c.err != nil {
		return c.err
	}
	// Reject oversized upstream responses to protect Engine memory.
	if len(chunk) > maxPhysicalJSONResponseBytes-c.body.Len() {
		c.body.Reset()
		c.err = ErrPhysicalResponseTooLarge
		return c.err
	}
	_, err := c.body.Write(chunk)
	return err
}

// SendStatus captures the upstream HTTP status code immutably.
func (c *tokenNativeResponseCollector) SendStatus(status int) error {
	return c.captureStatus(status)
}

// SendResponseContract captures the upstream HTTP status and media family classification.
func (c *tokenNativeResponseCollector) SendResponseContract(status int, mediaFamily string) error {
	// Reject conflicting HTTP status frames before recording the response media family.
	if err := c.captureStatus(status); err != nil {
		return err
	}
	c.mediaFamily = mediaFamily
	return nil
}

// Result validates the captured status and returns compacted valid UTF-8 JSON
// (or JSON null for empty 2xx responses) while preserving exact integer literals.
func (c *tokenNativeResponseCollector) Result() (json.RawMessage, int, error) {
	// Surface sticky size or status-conflict errors first.
	if c.err != nil {
		return nil, c.status, c.err
	}
	// Reject non-2xx upstream HTTP statuses with bounded status metadata only.
	if c.status < 200 || c.status >= 300 {
		return nil, c.status, &PhysicalResponseStatusError{StatusCode: c.status}
	}
	trimmed := bytes.TrimSpace(c.body.Bytes())
	// Empty successful responses (such as 204 No Content) project cleanly as JSON null.
	if len(trimmed) == 0 {
		return json.RawMessage("null"), c.status, nil
	}
	// Reject explicitly non-JSON response media types before parsing.
	if c.mediaFamily != "" && c.mediaFamily != "json" {
		return nil, c.status, ErrPhysicalResponseNotJSON
	}
	compacted, err := compactSingleJSONDocument(trimmed)
	// Fail closed when a provider returns invalid UTF-8, malformed JSON, or trailing tokens on a 2xx status.
	if err != nil {
		return nil, c.status, ErrPhysicalResponseNotJSON
	}
	return json.RawMessage(compacted), c.status, nil
}

// TokenExecuteRequest is the transport-neutral execution request shared by POST /v1/execute and POST /mcp.
type TokenExecuteRequest struct {
	Identity       auth.ExecutionTokenIdentity
	Operation      string
	Input          map[string]any
	Selector       TokenExecutionSelector
	Pagination     *engine.PaginationIntent
	IdempotencyKey string
	ExecutionID    uuid.UUID
	Transport      string
	SessionID      string
}

// TokenExecuteResult is the transport-neutral outcome returned to POST /v1/execute and POST /mcp.
type TokenExecuteResult struct {
	Operation        string
	Kind             FlatCatalogKind
	Version          string
	Output           json.RawMessage
	StatusCode       int
	BucketID         *uuid.UUID
	AuthConnectionID *uuid.UUID
}

// TokenRuntimeExecutor unifies flat-catalog resolution, token allowlist checks, shared parent+child quota
// accounting, app-free native service dispatch, and capability App dispatch across /v1/execute and /mcp.
type TokenRuntimeExecutor struct {
	catalog    *FlatCatalogResolver
	physical   *TokenPhysicalExecutor
	capability CapabilityEntryExecutor
	quota      *auth.TokenQuotaLimiter
}

// NewTokenRuntimeExecutor constructs the single shared execution runtime used by HTTP /v1/execute and /mcp.
func NewTokenRuntimeExecutor(
	catalog *FlatCatalogResolver,
	physical *TokenPhysicalExecutor,
	capability CapabilityEntryExecutor,
	quota *auth.TokenQuotaLimiter,
) *TokenRuntimeExecutor {
	// Ensure a valid quota limiter always exists so parent+child rate and concurrency caps are never bypassed.
	if quota == nil {
		quota = auth.NewTokenQuotaLimiter()
	}
	return &TokenRuntimeExecutor{
		catalog:    catalog,
		physical:   physical,
		capability: capability,
		quota:      quota,
	}
}

// SetPIIVault wires an ephemeral PII vault into both the native physical executor and the capability executor.
func (e *TokenRuntimeExecutor) SetPIIVault(vault *PIIVault) {
	// Guard against nil receivers during optional startup or test wiring.
	if e == nil {
		return
	}
	// Wire both the vault and catalog resolver into the native executor so PII plugin services can resolve internally.
	if e.physical != nil {
		e.physical.SetPIIRuntime(vault, e.catalog)
	}
	// Propagate the shared vault to capability executors supporting optional PII vault attachment.
	if capVaultAware, ok := e.capability.(interface{ SetPIIVault(*PIIVault) }); ok && capVaultAware != nil {
		capVaultAware.SetPIIVault(vault)
	}
}

// Catalog returns the token-filtered GET /v1/catalog projection for the presenting Execution Token.
func (e *TokenRuntimeExecutor) Catalog(ctx context.Context, identity auth.ExecutionTokenIdentity) (CatalogResponse, error) {
	// Fail closed when catalog resolution is unavailable.
	if e == nil || e.catalog == nil {
		return CatalogResponse{}, ErrFlatCatalogUnavailable
	}
	return e.catalog.ProjectCatalog(ctx, identity)
}

// Resolve authorizes and resolves one flat-catalog operation without consuming execution quota.
func (e *TokenRuntimeExecutor) Resolve(ctx context.Context, identity auth.ExecutionTokenIdentity, operation string) (ResolvedFlatOperation, error) {
	// Fail closed when the runtime executor or catalog resolver is unconfigured.
	if e == nil || e.catalog == nil {
		return ResolvedFlatOperation{}, ErrFlatCatalogUnavailable
	}
	// Reject malformed identifiers before checking token grants.
	_, _, canonical, err := ParseFlatOperation(operation)
	// Stop immediately on invalid syntax or wildcard operations.
	if err != nil {
		return ResolvedFlatOperation{}, err
	}
	// Enforce token allowlist strictly with zero fallback to legacy routes or attachments.
	if !identity.AllowsOperation(canonical) {
		return ResolvedFlatOperation{}, ErrTokenOperationForbidden
	}
	return e.catalog.ResolveOperation(ctx, identity, canonical)
}

// AcquireQuota acquires one shared parent+child rate and concurrency slot for identity.
func (e *TokenRuntimeExecutor) AcquireQuota(identity auth.ExecutionTokenIdentity) (func(), error) {
	// Fail closed when the runtime executor or quota limiter is unconfigured.
	if e == nil || e.quota == nil {
		return nil, ErrFlatCatalogUnavailable
	}
	return e.quota.Acquire(auth.QuotaSpecFromIdentity(identity))
}

// Execute enforces token allowlist authorization, resolves the flat-catalog operation, acquires shared
// parent+child quota with guaranteed release, and dispatches native service:op or capability app:fn.
func (e *TokenRuntimeExecutor) Execute(ctx context.Context, req TokenExecuteRequest) (TokenExecuteResult, error) {
	resolved, err := e.Resolve(ctx, req.Identity, req.Operation)
	// Reject forbidden, malformed, unpinned, or unknown operations before consuming quota.
	if err != nil {
		return TokenExecuteResult{}, err
	}
	return e.ExecuteResolved(ctx, resolved, req)
}

// ExecuteResolved executes a pre-resolved flat-catalog operation without repeating catalog resolution,
// enforcing token allowlist containment, uniform selector validation, and shared parent+child quota.
func (e *TokenRuntimeExecutor) ExecuteResolved(
	ctx context.Context,
	resolved ResolvedFlatOperation,
	req TokenExecuteRequest,
) (TokenExecuteResult, error) {
	// Fail closed when the executor is uninitialized.
	if e == nil {
		return TokenExecuteResult{}, ErrFlatCatalogUnavailable
	}
	// Defense-in-depth: re-verify token allowlist containment before validating selectors or burning quota.
	if !req.Identity.AllowsOperation(resolved.Operation) {
		return TokenExecuteResult{}, ErrTokenOperationForbidden
	}
	sanitizedSelector, err := ValidateAndSanitizeTokenSelectorForIdentity(req.Identity, req.Selector)
	// Validate binding mode, verified-actor isolation, and caller selectors uniformly for both native and capability App paths before acquiring quota.
	if err != nil {
		return TokenExecuteResult{}, err
	}

	release, err := e.AcquireQuota(req.Identity)
	// Reject calls when either the token's own limit or its parent token's shared limit is exhausted.
	if err != nil {
		return TokenExecuteResult{}, err
	}
	defer release()

	// Normalize nil input maps so downstream providers and capabilities always receive a non-nil object.
	input := req.Input
	// Allocate an empty map when callers omit input arguments.
	if input == nil {
		input = map[string]any{}
	}

	// Route resolved operations strictly by their catalog target kind (Go native vs QuickJS capability).
	switch resolved.Kind {
	case FlatCatalogKindService:
		// Dispatch native service:op directly in Go without allocating JS workers or AppRuntime.
		nativeRes, nativeErr := e.physical.ExecuteTokenNativeOperation(ctx, TokenNativeExecutionRequest{
			Identity:       req.Identity,
			Operation:      resolved,
			Input:          input,
			Selector:       sanitizedSelector,
			Pagination:     req.Pagination,
			IdempotencyKey: req.IdempotencyKey,
			Transport:      req.Transport,
			SessionID:      req.SessionID,
		})
		return TokenExecuteResult{
			Operation:        resolved.Operation,
			Kind:             FlatCatalogKindService,
			Version:          resolved.Version,
			Output:           nativeRes.Output,
			StatusCode:       nativeRes.StatusCode,
			BucketID:         nativeRes.BucketID,
			AuthConnectionID: nativeRes.AuthConnectionID,
		}, nativeErr

	case FlatCatalogKindApp:
		// Fail closed when no QuickJS/WASM capability executor is wired for app:fn invocations.
		if e.capability == nil {
			return TokenExecuteResult{}, ErrCapabilityExecutorUnavailable
		}
		capRes, capErr := e.capability.ExecuteCapabilityEntry(ctx, CapabilityEntryRequest{
			Operation:      resolved.Operation,
			AppSlug:        resolved.AppSlug,
			AppFamilyID:    resolved.AppFamilyID,
			AppID:          resolved.AppID,
			AppVersion:     resolved.Version,
			EntryName:      resolved.EntryName,
			Bundle:         resolved.Bundle,
			ManifestRaw:    resolved.ManifestRaw,
			Input:          input,
			Selector:       sanitizedSelector,
			IdempotencyKey: req.IdempotencyKey,
			ExecutionID:    req.ExecutionID,
			Identity:       req.Identity,
			Transport:      req.Transport,
			SessionID:      req.SessionID,
		})
		return TokenExecuteResult{
			Operation:        resolved.Operation,
			Kind:             FlatCatalogKindApp,
			Version:          resolved.Version,
			Output:           capRes.Output,
			StatusCode:       capRes.StatusCode,
			BucketID:         capRes.BucketID,
			AuthConnectionID: capRes.AuthConnectionID,
		}, capErr

	default:
		// Reject any unrecognized catalog target kind fail-closed.
		return TokenExecuteResult{}, ErrFlatCatalogOperationNotFound
	}
}

// recordTokenLineageSpanAttrs attaches secret-free token and operation lineage metadata to OTEL spans.
func recordTokenLineageSpanAttrs(span interface{ SetAttributes(...attribute.KeyValue) }, identity auth.ExecutionTokenIdentity, op ResolvedFlatOperation) {
	attrs := []attribute.KeyValue{
		attribute.String("token.id", identity.TokenID.String()),
		attribute.String("operation.name", op.Operation),
		attribute.String("operation.kind", string(op.Kind)),
		attribute.String("service.id", op.ServiceID.String()),
	}
	// Record parent token lineage on substitute tokens without ever recording secrets or allowlists.
	if identity.ParentTokenID != nil && *identity.ParentTokenID != uuid.Nil {
		attrs = append(attrs, attribute.String("token.parent_id", identity.ParentTokenID.String()))
	}
	span.SetAttributes(attrs...)
}

// containsControlChars reports whether s contains ASCII control characters (0x00..0x1f or 0x7f).
func containsControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		// Reject CR, LF, NUL, and DEL control bytes that could corrupt logs or headers.
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// optionalUUIDPtr returns a heap pointer for non-nil UUIDs or nil for uuid.Nil.
func optionalUUIDPtr(id uuid.UUID) *uuid.UUID {
	// Omit unset UUIDs cleanly in JSON receipts and spans.
	if id == uuid.Nil {
		return nil
	}
	copied := id
	return &copied
}

const (
	idempotencyHeaderName     = "Idempotency-Key"
	requestBodyHashHeaderName = "X-Fused-Request-Body-Hash"
)

// paramsWithExecutionHeaders copies params and injects idempotency/request-hash headers without mutating caller maps.
func paramsWithExecutionHeaders(params map[string]any, idempotencyKey, requestBodyHash string) map[string]any {
	// Skip copying when neither idempotency header needs injection.
	if idempotencyKey == "" && requestBodyHash == "" {
		return params
	}
	out := make(map[string]any, len(params)+1)
	for key, value := range params {
		out[key] = value
	}
	headers := make(map[string]any)
	for key, value := range existingHeaders(params) {
		headers[key] = value
	}
	setHeaderIfMissing(headers, idempotencyHeaderName, idempotencyKey)
	setHeaderIfMissing(headers, requestBodyHashHeaderName, requestBodyHash)
	out["_headers"] = headers
	return out
}

// existingHeaders extracts a shallow map copy of caller-supplied _headers in either map[string]any or map[string]string form.
func existingHeaders(params map[string]any) map[string]any {
	// Preserve map[string]any headers when already typed generically.
	if headers, ok := params["_headers"].(map[string]any); ok {
		return headers
	}
	// Convert map[string]string headers into map[string]any for unified dispatch injection.
	if headers, ok := params["_headers"].(map[string]string); ok {
		out := make(map[string]any, len(headers))
		for k, v := range headers {
			out[k] = v
		}
		return out
	}
	return map[string]any{}
}

// setHeaderIfMissing inserts key=value into headers only when value is non-empty and no case-insensitive match exists.
func setHeaderIfMissing(headers map[string]any, key, value string) {
	// Do not overwrite explicit caller headers or insert blank values.
	if value == "" || hasHeader(headers, key) {
		return
	}
	headers[key] = value
}

// hasHeader reports whether headers already contains key under case-insensitive ASCII matching.
func hasHeader(headers map[string]any, key string) bool {
	for existing := range headers {
		// HTTP header names are case-insensitive, so compare with EqualFold.
		if strings.EqualFold(existing, key) {
			return true
		}
	}
	return false
}
