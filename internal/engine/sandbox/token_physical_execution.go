package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/mcpcatalog"
	"github.com/Usefused/engine/internal/engine/requestbinding"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/connectionprofile"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/secretref"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	maxTokenEndUserRefBytes     = 255
	oauthMCPToolCacheTTL        = 5 * time.Minute
	maxOAuthMCPToolCacheEntries = 512
	oauthMCPToolProbeTimeout    = 5 * time.Second
)

// cachedOAuthToolSet retains one end-user OAuth connection's live upstream MCP tool-name set with bounded TTL.
type cachedOAuthToolSet struct {
	names     map[string]struct{}
	expiresAt time.Time
}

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
	discoverToolNames     func(context.Context, string, map[string]string) (map[string]struct{}, error)
	oauthToolCacheClock   func() time.Time
	oauthToolCacheMu      sync.Mutex
	oauthToolCache        map[string]cachedOAuthToolSet
}

// SetMCPToolNameDiscoverer overrides the live MCP tools/list probe function (used by deterministic runtime tests).
func (e *TokenPhysicalExecutor) SetMCPToolNameDiscoverer(fn func(context.Context, string, map[string]string) (map[string]struct{}, error)) {
	// Guard against nil receivers during optional test wiring.
	if e == nil {
		return
	}
	e.discoverToolNames = fn
}

// SetOAuthMCPCacheClock overrides the clock used for 5-minute OAuth MCP tool-set cache expiry in unit tests.
func (e *TokenPhysicalExecutor) SetOAuthMCPCacheClock(now func() time.Time) {
	// Guard against nil receivers during optional test wiring.
	if e == nil {
		return
	}
	e.oauthToolCacheClock = now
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
		discoverToolNames:     mcpcatalog.DiscoverToolNames,
		oauthToolCacheClock:   time.Now,
		oauthToolCache:        make(map[string]cachedOAuthToolSet),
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
		ReturnURL:   strings.TrimSpace(sel.ReturnURL),
	}
	// Reject ASCII control characters or oversized return_url values before header, profile, or connect-session lookups.
	if containsControlChars(clean.AuthType) || containsControlChars(clean.AuthName) || containsControlChars(clean.Environment) || containsControlChars(clean.ReturnURL) || len(clean.ReturnURL) > 2048 {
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

	srv, resolution, err := serviceForRuntimeEnvironment(metadata, req.Selector.Environment, credentials, bucketValues, endpoint.OperationServers)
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
	// Fail closed if neither service metadata nor operation servers yielded a concrete target URL.
	if strings.TrimSpace(srv.BaseURL) == "" {
		span.SetStatus(codes.Error, "environment_resolution_failed")
		return TokenNativeExecutionResult{}, &DefaultEnvironmentNotConfiguredError{Code: "default_environment_not_configured"}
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
		return e.executeSingleServiceAttempt(dispatchCtx, metadata, endpoint, srv, obj, params, creds, vals, executionTimeoutMs)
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

// executeSingleServiceAttempt dispatches one provider call over MCP Streamable HTTP or Engine's HTTP Dispatcher
// and enforces protocol-specific error and caching invariants (such as GraphQL HTTP 200 "errors" detection).
func (e *TokenPhysicalExecutor) executeSingleServiceAttempt(
	dispatchCtx context.Context,
	metadata *fusedobject.ServiceMetadata,
	endpoint *fusedobject.Endpoint,
	srv *models.Service,
	obj *models.IntegrationObject,
	params map[string]any,
	creds map[string]any,
	vals []store.BucketValue,
	executionTimeoutMs int,
) (OperationCacheNativeResult, error) {
	// Route MCP tool, prompt, and resource operations directly over MCP Streamable HTTP rather than plain REST POST.
	if endpoint != nil && strings.EqualFold(strings.TrimSpace(endpoint.ProviderProtocol), models.ProviderProtocolMCP) {
		return e.executeMCPAttempt(dispatchCtx, metadata, endpoint, srv, obj, params, creds, vals, executionTimeoutMs)
	}
	// Route A2A JSON-RPC operations (v1.0 and v0.3) directly over JSON-RPC 2.0 POST against the service BaseURL.
	if endpoint != nil && strings.EqualFold(strings.TrimSpace(endpoint.ProviderProtocol), models.ProviderProtocolA2A) &&
		strings.HasPrefix(strings.TrimSpace(endpoint.Path), "/a2a/jsonrpc") {
		return e.executeA2AJSONRPCAttempt(dispatchCtx, metadata, endpoint, srv, obj, params, creds, vals, executionTimeoutMs)
	}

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

	cacheable := true
	// Inspect 2xx GraphQL JSON payloads so responses with top-level "errors" are never cached and total failures return 502.
	if endpoint != nil && strings.EqualFold(strings.TrimSpace(endpoint.ProviderProtocol), models.ProviderProtocolGraphQL) &&
		resolvedStatus >= 200 && resolvedStatus < 300 {
		hasErrors, failed := inspectGraphQLResponseEnvelope(body)
		// Never cache a GraphQL response carrying a non-empty "errors" array, even when partial data is present.
		if hasErrors {
			cacheable = false
		}
		// Treat non-empty "errors" with missing or null "data" as an upstream GraphQL failure (HTTP 502).
		if failed {
			return OperationCacheNativeResult{Status: http.StatusBadGateway, Cacheable: false}, errors.New("upstream GraphQL execution returned errors")
		}
	}

	return OperationCacheNativeResult{
		Body:      body,
		Status:    resolvedStatus,
		MediaType: "json",
		Cacheable: cacheable,
	}, nil
}

// executeMCPAttempt builds outbound MCP headers, extracts clean arguments, and dispatches tools/call, prompts/get, or resources/read.
func (e *TokenPhysicalExecutor) executeMCPAttempt(
	dispatchCtx context.Context,
	metadata *fusedobject.ServiceMetadata,
	endpoint *fusedobject.Endpoint,
	srv *models.Service,
	obj *models.IntegrationObject,
	params map[string]any,
	creds map[string]any,
	vals []store.BucketValue,
	executionTimeoutMs int,
) (OperationCacheNativeResult, error) {
	mcpURL := resolveProtocolAttemptBaseURL(srv, vals)
	headers, secretValues, cleanArgs, prepErr := prepareMCPAttemptInputs(mcpURL, metadata, srv, obj, params, creds, vals)
	// Fail closed before opening network connections when auth routing or binding headers fail validation.
	if prepErr != nil {
		return OperationCacheNativeResult{}, prepErr
	}

	var (
		rawOutput json.RawMessage
		invokeErr error
		cacheable bool
	)
	// Dispatch the exact MCP capability protocol operation declared by endpoint.OperationKind.
	switch strings.ToLower(strings.TrimSpace(endpoint.OperationKind)) {
	case models.OperationKindTool:
		// Always derive the upstream MCP tool name from StableKey ("mcp:tool:<name>") so disambiguated flat names stay accurate.
		toolName := strings.TrimPrefix(strings.TrimSpace(endpoint.StableKey), "mcp:tool:")
		rawOutput, invokeErr = mcpcatalog.InvokeTool(dispatchCtx, mcpURL, headers, secretValues, toolName, cleanArgs)
	case models.OperationKindPrompt:
		promptName := strings.TrimPrefix(strings.TrimSpace(endpoint.StableKey), "mcp:prompt:")
		promptArgs := make(map[string]string, len(cleanArgs))
		for k, v := range cleanArgs {
			// MCP prompts accept string argument maps; omit nil values and format non-nil values cleanly.
			if v != nil {
				promptArgs[k] = fmt.Sprint(v)
			}
		}
		rawOutput, invokeErr = mcpcatalog.InvokePrompt(dispatchCtx, mcpURL, headers, secretValues, promptName, promptArgs)
		cacheable = true
	case models.OperationKindResource:
		targetURI, uriErr := resolveMCPResourceTargetURI(endpoint.Path, cleanArgs)
		// Fail closed with HTTP 400 when a static URI fails unescaping or a required template variable is missing.
		if uriErr != nil {
			return OperationCacheNativeResult{Status: http.StatusBadRequest}, uriErr
		}
		rawOutput, invokeErr = mcpcatalog.InvokeResource(dispatchCtx, mcpURL, headers, secretValues, targetURI)
		cacheable = true
	default:
		return OperationCacheNativeResult{Status: http.StatusBadRequest}, errors.New("unsupported MCP operation kind")
	}

	// Normalize policy timeouts and classify upstream MCP failures as HTTP 502 Bad Gateway.
	if invokeErr != nil {
		invokeErr = normalizeExecutionTimeout(dispatchCtx, invokeErr, executionTimeoutMs)
		return OperationCacheNativeResult{Status: http.StatusBadGateway}, invokeErr
	}
	return OperationCacheNativeResult{
		Body:      rawOutput,
		Status:    http.StatusOK,
		MediaType: "json",
		Cacheable: cacheable,
	}, nil
}

// resolveProtocolAttemptBaseURL extracts srv.BaseURL while honoring trusted connection_resource base_url bindings.
func resolveProtocolAttemptBaseURL(srv *models.Service, vals []store.BucketValue) string {
	targetURL := ""
	// Start from the environment-resolved service BaseURL when available.
	if srv != nil {
		targetURL = strings.TrimSpace(srv.BaseURL)
	}
	// Honor trusted connection-resource base_url bindings identically to Dispatcher.bindingBaseURL.
	for _, binding := range vals {
		if binding.Location != "base_url" || binding.SourceKind != "connection_resource" {
			continue
		}
		if binding.Mode == "force" || (binding.Mode == "default" && targetURL == "") {
			targetURL = strings.TrimSpace(binding.Value)
		}
	}
	return targetURL
}

// resolveMCPResourceTargetURI unescapes a static /mcp/resources/ URI or expands a /mcp/resource-templates/ URI template.
func resolveMCPResourceTargetURI(endpointPath string, cleanArgs map[string]any) (string, error) {
	// Static MCP resources encode their exact target URI after /mcp/resources/.
	if strings.HasPrefix(endpointPath, "/mcp/resources/") {
		targetURI, err := url.PathUnescape(strings.TrimPrefix(endpointPath, "/mcp/resources/"))
		// Reject malformed percent-encoding, blank URIs, or control characters fail-closed.
		if err != nil || strings.TrimSpace(targetURI) == "" || strings.ContainsAny(targetURI, "\r\n\x00") {
			return "", errors.New("invalid MCP resource URI")
		}
		return targetURI, nil
	}
	// Parameterized MCP resource templates encode an RFC 6570 "{var}" / "{+var}" template after /mcp/resource-templates/.
	if strings.HasPrefix(endpointPath, "/mcp/resource-templates/") {
		tpl, err := url.PathUnescape(strings.TrimPrefix(endpointPath, "/mcp/resource-templates/"))
		// Reject malformed percent-encoding or blank templates fail-closed.
		if err != nil || strings.TrimSpace(tpl) == "" {
			return "", errors.New("invalid MCP resource template")
		}
		return expandMCPResourceTemplate(tpl, cleanArgs)
	}
	return "", errors.New("unsupported MCP resource path")
}

// expandMCPResourceTemplate substitutes "{var}" (via url.PathEscape) and "{+var}" (preserving '/') from cleanArgs,
// failing closed whenever any template placeholder is missing, nil, empty, or contains control characters.
func expandMCPResourceTemplate(tpl string, cleanArgs map[string]any) (string, error) {
	var out strings.Builder
	for i := 0; i < len(tpl); i++ {
		// Reject stray closing braces outside placeholder expressions.
		if tpl[i] == '}' {
			return "", errors.New("malformed MCP resource template")
		}
		// Copy literal template bytes outside "{...}" blocks verbatim.
		if tpl[i] != '{' {
			out.WriteByte(tpl[i])
			continue
		}
		closeOff := strings.IndexByte(tpl[i+1:], '}')
		// Reject unclosed opening braces fail-closed.
		if closeOff < 0 {
			return "", errors.New("unclosed MCP resource template placeholder")
		}
		expr := tpl[i+1 : i+1+closeOff]
		// Reject nested braces inside a placeholder expression.
		if strings.ContainsRune(expr, '{') {
			return "", errors.New("malformed MCP resource template placeholder")
		}
		preserveSlashes := strings.HasPrefix(expr, "+")
		varName := strings.TrimPrefix(expr, "+")
		// Require a non-empty variable identifier inside the placeholder.
		if strings.TrimSpace(varName) == "" || varName != strings.TrimSpace(varName) {
			return "", errors.New("empty MCP resource template placeholder")
		}
		rawVal, exists := cleanArgs[varName]
		// Fail closed as a validation error when a required template argument was omitted or null.
		if !exists || rawVal == nil {
			return "", fmt.Errorf("missing required MCP resource template argument %q", varName)
		}
		strVal := fmt.Sprint(rawVal)
		// Reject empty strings and ASCII control characters before inserting into the resource URI.
		if strVal == "" || containsControlChars(strVal) {
			return "", fmt.Errorf("invalid MCP resource template argument %q", varName)
		}
		// Escape each slash-delimited segment for "{+var}" while escaping "/" as "%2F" for standard "{var}".
		if preserveSlashes {
			segments := strings.Split(strVal, "/")
			for idx, seg := range segments {
				if idx > 0 {
					out.WriteByte('/')
				}
				out.WriteString(url.PathEscape(seg))
			}
		} else {
			out.WriteString(url.PathEscape(strVal))
		}
		i += closeOff + 1
	}
	expanded := out.String()
	// Ensure the expanded URI is non-empty and free of control characters.
	if strings.TrimSpace(expanded) == "" || strings.ContainsAny(expanded, "\r\n\x00") {
		return "", errors.New("expanded MCP resource URI is invalid")
	}
	return expanded, nil
}

// executeA2AJSONRPCAttempt maps synthetic /a2a/jsonrpc* paths to exact A2A v1.0 or v0.3 JSON-RPC method names,
// resolves outbound headers/auth identically to MCP, and executes a bounded SSRF-safe JSON-RPC 2.0 POST.
func (e *TokenPhysicalExecutor) executeA2AJSONRPCAttempt(
	dispatchCtx context.Context,
	metadata *fusedobject.ServiceMetadata,
	endpoint *fusedobject.Endpoint,
	srv *models.Service,
	obj *models.IntegrationObject,
	params map[string]any,
	creds map[string]any,
	vals []store.BucketValue,
	executionTimeoutMs int,
) (OperationCacheNativeResult, error) {
	rpcMethod, ok := mapA2AJSONRPCMethod(strings.TrimSpace(endpoint.Path))
	// Reject unrecognized A2A JSON-RPC synthetic paths before touching network construction.
	if !ok {
		return OperationCacheNativeResult{Status: http.StatusBadRequest}, errors.New("unsupported A2A JSON-RPC path")
	}

	rawResolved := resolveProtocolAttemptBaseURL(srv, vals)
	targetURL := rawResolved
	// Trim redundant trailing slashes only on bare root origins while preserving explicit non-root A2A interface paths.
	if parsed, err := url.Parse(rawResolved); err == nil && (parsed.Path == "" || parsed.Path == "/") {
		targetURL = strings.TrimRight(rawResolved, "/")
	}

	headers, secretValues, cleanArgs, prepErr := prepareMCPAttemptInputs(targetURL, metadata, srv, obj, params, creds, vals)
	// Fail closed before opening sockets if auth placement or header binding validation fails.
	if prepErr != nil {
		return OperationCacheNativeResult{}, prepErr
	}

	rawOutput, invokeErr := mcpcatalog.InvokeA2AJSONRPC(dispatchCtx, targetURL, headers, secretValues, rpcMethod, cleanArgs)
	// Normalize policy timeouts and classify upstream A2A JSON-RPC errors as HTTP 502 Bad Gateway.
	if invokeErr != nil {
		invokeErr = normalizeExecutionTimeout(dispatchCtx, invokeErr, executionTimeoutMs)
		// Preserve deadline/cancellation sentinels so upstream timeout classification remains accurate.
		if errors.Is(invokeErr, context.DeadlineExceeded) || errors.Is(invokeErr, context.Canceled) {
			return OperationCacheNativeResult{Status: http.StatusGatewayTimeout}, invokeErr
		}
		return OperationCacheNativeResult{Status: http.StatusBadGateway}, errors.New("upstream A2A JSON-RPC execution failed")
	}
	return OperationCacheNativeResult{
		Body:      rawOutput,
		Status:    http.StatusOK,
		MediaType: "json",
		Cacheable: rpcMethod == "GetTask" || rpcMethod == "tasks/get",
	}, nil
}

// mapA2AJSONRPCMethod maps canonical synthetic A2A JSON-RPC endpoint paths to exact v1.0 or v0.3 JSON-RPC wire methods.
func mapA2AJSONRPCMethod(endpointPath string) (string, bool) {
	// Dispatch exact A2A v1.0 PascalCase and v0.3 slash-method JSON-RPC bindings.
	switch endpointPath {
	case "/a2a/jsonrpc/SendMessage":
		return "SendMessage", true
	case "/a2a/jsonrpc/GetTask":
		return "GetTask", true
	case "/a2a/jsonrpc/CancelTask":
		return "CancelTask", true
	case "/a2a/jsonrpc-v0/sendMessage":
		return "message/send", true
	case "/a2a/jsonrpc-v0/getTask":
		return "tasks/get", true
	case "/a2a/jsonrpc-v0/cancelTask":
		return "tasks/cancel", true
	default:
		return "", false
	}
}

// prepareMCPAttemptInputs merges service DefaultHeaders, bucket header bindings, caller _headers, and auth headers
// while stripping internal _headers from the MCP tool arguments map and collecting secret values for scrubbing.
func prepareMCPAttemptInputs(
	mcpURL string,
	metadata *fusedobject.ServiceMetadata,
	srv *models.Service,
	obj *models.IntegrationObject,
	params map[string]any,
	creds map[string]any,
	vals []store.BucketValue,
) (map[string]string, []string, map[string]any, error) {
	headers := make(map[string]string)
	// Seed outbound headers from service-level DefaultHeaders (including published service overlays).
	if metadata != nil {
		for k, v := range metadata.DefaultHeaders {
			if strings.TrimSpace(k) != "" && v != "" {
				headers[k] = v
			}
		}
	}
	if srv != nil {
		for k, v := range srv.DefaultHeaders {
			if strings.TrimSpace(k) != "" && v != "" && !hasStringHeader(headers, k) {
				headers[k] = v
			}
		}
	}

	var secretValues []string
	// Validate and apply non-forced workspace header bindings first so caller _headers retain precedence over defaults.
	for _, binding := range vals {
		if !strings.EqualFold(binding.Location, "header") {
			continue
		}
		// Recheck stored header names and values against protected transport header rules.
		if err := connectionprofile.ValidateResolvedHeader(binding.KeyName, binding.Value); err != nil {
			return nil, nil, nil, err
		}
		// Track bucket secret binding values so reflected header secrets are scrubbed fail-closed.
		if binding.SourceKind == "bucket_secret" && binding.Value != "" {
			secretValues = append(secretValues, binding.Value)
		}
		if binding.Mode == "default" && !hasStringHeader(headers, binding.KeyName) {
			headers[binding.KeyName] = binding.Value
		}
	}

	cleanArgs := make(map[string]any, len(params))
	for k, v := range params {
		// Strip reserved _headers from tool arguments while forwarding caller/idempotency headers onto HTTP transport.
		if k == "_headers" {
			for hk, hv := range existingHeaders(params) {
				strVal := fmt.Sprintf("%v", hv)
				if strings.TrimSpace(hk) != "" && strVal != "" {
					setStringHeaderCaseInsensitive(headers, hk, strVal)
				}
			}
			continue
		}
		cleanArgs[k] = v
	}

	// Apply forced tenant header bindings after caller _headers so forced workspace headers cannot be overridden.
	for _, binding := range vals {
		if strings.EqualFold(binding.Location, "header") && binding.Mode == "force" {
			setStringHeaderCaseInsensitive(headers, binding.KeyName, binding.Value)
		}
	}

	authHeaders, authSecrets, authErr := engine.ResolveServiceOutboundAuthHeaders(mcpURL, srv, obj, creds)
	// Abort before MCP connection setup if required authentication material or scheme selection failed.
	if authErr != nil {
		return nil, nil, nil, authErr
	}
	for k, v := range authHeaders {
		// Auth headers take final authority except when no Authorization header was produced and caller supplied one.
		setStringHeaderCaseInsensitive(headers, k, v)
	}
	secretValues = append(secretValues, authSecrets...)
	return headers, secretValues, cleanArgs, nil
}

// hasStringHeader reports whether headers already contains key under case-insensitive ASCII matching.
func hasStringHeader(headers map[string]string, key string) bool {
	for existing := range headers {
		// Compare HTTP header keys case-insensitively per RFC 9110.
		if strings.EqualFold(existing, key) {
			return true
		}
	}
	return false
}

// setStringHeaderCaseInsensitive replaces any case-insensitive match for key in headers with key=value.
func setStringHeaderCaseInsensitive(headers map[string]string, key, value string) {
	for existing := range headers {
		// Remove prior differently-cased header entries to prevent duplicate conflicting headers.
		if strings.EqualFold(existing, key) && existing != key {
			delete(headers, existing)
		}
	}
	headers[key] = value
}

// inspectGraphQLResponseEnvelope classifies a 2xx GraphQL JSON response for top-level execution errors.
// It returns hasErrors=true when top-level "errors" is a non-empty array, and failed=true when non-empty "errors"
// is paired with an omitted or null top-level "data" field.
func inspectGraphQLResponseEnvelope(body json.RawMessage) (hasErrors bool, failed bool) {
	var envelope map[string]json.RawMessage
	// Non-object JSON payloads have no GraphQL response envelope to classify.
	if err := json.Unmarshal(body, &envelope); err != nil || envelope == nil {
		return false, false
	}
	rawErrors, exists := envelope["errors"]
	// Responses without a top-level "errors" field succeeded cleanly.
	if !exists {
		return false, false
	}
	var errorsArr []json.RawMessage
	// Only a non-empty top-level "errors" array constitutes a GraphQL error signal.
	if err := json.Unmarshal(rawErrors, &errorsArr); err != nil || len(errorsArr) == 0 {
		return false, false
	}
	rawData, hasData := envelope["data"]
	// Missing or explicit null "data" alongside non-empty "errors" indicates complete GraphQL operation failure.
	if !hasData || bytes.Equal(bytes.TrimSpace(rawData), []byte("null")) {
		return true, true
	}
	return true, false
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

	effectiveRequirements := effectiveEndpointSecurityRequirements(metadata, *endpoint)
	// Prevent fixed-binding tokens with a pinned service connection from switching to static auth or another auth_name.
	if err := enforceFixedBindingCallerSelector(req.Identity, req.Operation.ServiceID, metadata.AuthConfigs, effectiveRequirements, selector); err != nil {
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
	if err := applyTokenBindingSelector(req.Identity, req.Operation.ServiceID, metadata.AuthConfigs, effectiveRequirements, selector, credentials); err != nil {
		return uuid.Nil, nil, nil, err
	}

	anonymousAllowed := isNativeOperationAnonymous(metadata.AuthConfigs, effectiveRequirements, credentials)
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
	if !anonymousAllowed || len(effectiveRequirements) > 0 || len(metadata.AuthConfigs) > 0 {
		// Load static secrets strictly from bucketID with zero fallback to other buckets.
		if err := resolver.mergeStoredSecrets(ctx, bucketID, req.Operation.ServiceID, credentials, metadata.AuthConfigs, effectiveRequirements); err != nil {
			return uuid.Nil, nil, nil, err
		}
		// Require an explicit user connection when every required alternative is connected OAuth/OIDC and neither fixed nor dynamic identity was resolved.
		if err := ensureConnectedIdentityPresent(bucketID, req.Operation.ServiceID, metadata.AuthConfigs, effectiveRequirements, credentials); err != nil {
			return uuid.Nil, nil, nil, err
		}
		// Resolve connected OAuth/OIDC access tokens (with foreground refresh) strictly inside bucketID.
		if err := resolver.resolveConnectedAuth(ctx, bucketID, req.Operation.ServiceID, metadata.AuthConfigs, effectiveRequirements, credentials); err != nil {
			return uuid.Nil, nil, nil, err
		}
	}

	// On standalone MCP or A2A services declaring zero AuthConfigs, optionally resolve a bound bucket OAuth token or bearer/API secret.
	if len(metadata.AuthConfigs) == 0 && (strings.EqualFold(endpoint.ProviderProtocol, models.ProviderProtocolMCP) ||
		strings.EqualFold(endpoint.ProviderProtocol, models.ProviderProtocolA2A)) {
		if err := resolveFallbackProtocolCredentials(ctx, resolver, req.Identity, bucketID, req.Operation.ServiceID, credentials); err != nil {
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

// resolveFallbackProtocolCredentials resolves an optional fixed connection token or stored bearer/API secret
// from bucketID for standalone MCP or A2A services whose contract declares zero explicit AuthConfigs.
func resolveFallbackProtocolCredentials(
	ctx context.Context,
	resolver *secretResolver,
	identity auth.ExecutionTokenIdentity,
	bucketID, serviceID uuid.UUID,
	credentials map[string]any,
) error {
	// Skip fallback lookup when no resolver, bucket, or master key is available, or when caller already supplied a fallback token.
	if resolver == nil || resolver.db == nil || bucketID == uuid.Nil || engine.FallbackBearerCredential(credentials) != "" {
		return nil
	}
	// Honor a fixed token's pinned OAuth/OIDC connection for this service even when AuthConfigs were omitted on the standalone card.
	if binding, found := findExecutionTokenFixedBinding(identity.Bindings, serviceID, ""); found {
		conn, err := resolver.db.GetAuthConnectionByIDForBuckets(ctx, binding.AuthConnectionID, []uuid.UUID{bucketID})
		// Propagate database failures rather than silently dropping a pinned connection.
		if err != nil {
			return fmt.Errorf("load fixed token connection: %w", err)
		}
		// Reject cross-bucket or cross-service connection bindings fail-closed.
		if conn == nil || conn.BucketID != bucketID || conn.ServiceID != serviceID {
			return store.ErrAppTokenBindingInvalid
		}
		usable, err := resolver.ensureUsableAuthConnection(ctx, conn)
		// Propagate expired/revoked connection errors rather than falling back to unauthenticated dispatch.
		if err != nil {
			return err
		}
		token, err := decryptAuthConnectionAccessToken(resolver.masterKey, usable)
		// Fail closed if the stored access token cannot be decrypted.
		if err != nil {
			return fmt.Errorf("failed to decrypt auth connection: %w", err)
		}
		credentials["fused_connection_id"] = usable.ID.String()
		credentials["fused_fallback_bearer_token"] = token
		return nil
	}

	// Check service-scoped static secrets first, then generic bucket-level secrets in priority order
	// via GetFirstCompleteSecretSet so only the winning secret row is loaded.
	serviceAlts := []store.SecretKeyAlternative{
		{Required: []string{"bearer_token"}},
		{Required: []string{"access_token"}},
		{Required: []string{"token"}},
		{Required: []string{"api_key"}},
	}
	bucketAlts := []store.SecretKeyAlternative{
		{Required: []string{secretref.KeyPrefix + "bearer_token"}},
		{Required: []string{secretref.KeyPrefix + "access_token"}},
		{Required: []string{secretref.KeyPrefix + "token"}},
		{Required: []string{secretref.KeyPrefix + "api_key"}},
	}
	for _, lookup := range []struct {
		targetServiceID uuid.UUID
		alternatives    []store.SecretKeyAlternative
	}{
		{targetServiceID: serviceID, alternatives: serviceAlts},
		{targetServiceID: uuid.Nil, alternatives: bucketAlts},
	} {
		// Skip duplicate uuid.Nil query when serviceID is already uuid.Nil.
		if lookup.targetServiceID == uuid.Nil && serviceID == uuid.Nil {
			continue
		}
		secrets, err := resolver.db.GetFirstCompleteSecretSet(ctx, bucketID, lookup.targetServiceID, lookup.alternatives)
		// Propagate secret store failures fail-closed instead of sending unauthenticated requests.
		if err != nil {
			return fmt.Errorf("load fallback bucket secret: %w", err)
		}
		if len(secrets) > 0 {
			val, decErr := resolver.decryptStoredSecret(serviceID, secrets[0])
			// Propagate secret expiry or decryption failures fail-closed.
			if decErr != nil {
				return decErr
			}
			credentials["fused_fallback_bearer_token"] = val
			return nil
		}
	}
	return nil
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
	Operation         string
	Kind              FlatCatalogKind
	Version           string
	Output            json.RawMessage
	StatusCode        int
	BucketID          *uuid.UUID
	AuthConnectionID  *uuid.UUID
	ProviderLatencyMs *int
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
	return e.CatalogWithSelector(ctx, identity, TokenExecutionSelector{})
}

// CatalogWithSelector projects the token-filtered flat catalog and narrows MCP tool operations against
// the active end-user OAuth connection's live upstream tools/list permissions when applicable.
func (e *TokenRuntimeExecutor) CatalogWithSelector(
	ctx context.Context,
	identity auth.ExecutionTokenIdentity,
	selector TokenExecutionSelector,
) (CatalogResponse, error) {
	// Fail closed when catalog resolution is unavailable.
	if e == nil || e.catalog == nil {
		return CatalogResponse{}, ErrFlatCatalogUnavailable
	}
	resp, err := e.catalog.ProjectCatalog(ctx, identity)
	// Abort before runtime intersection when baseline or bucket catalog projection fails.
	if err != nil {
		return CatalogResponse{}, err
	}
	// Narrow projected MCP tools when an active end-user OAuth connection is bound or selected.
	if e.physical != nil && len(resp.Operations) > 0 {
		e.physical.intersectOAuthMCPTools(ctx, e.catalog, identity, selector, &resp)
	}
	return resp, nil
}

// intersectOAuthMCPTools narrows projected MCP tool operations for targets backed by an active end-user
// OAuth/OIDC AuthConnection against a 5-minute cached tools/list name set while preserving pinned schemas/descriptions.
func (e *TokenPhysicalExecutor) intersectOAuthMCPTools(
	ctx context.Context,
	catalog *FlatCatalogResolver,
	identity auth.ExecutionTokenIdentity,
	selector TokenExecutionSelector,
	resp *CatalogResponse,
) {
	// Skip runtime OAuth intersection when executor, catalog, or projected operations are absent.
	if e == nil || catalog == nil || resp == nil || len(resp.Operations) == 0 {
		return
	}
	cleanSelector, err := ValidateAndSanitizeTokenSelectorForIdentity(identity, selector)
	// Leave the Grant-filtered pinned catalog intact if selector validation cannot proceed.
	if err != nil {
		return
	}

	type mcpTargetGroup struct {
		sampleOp     ResolvedFlatOperation
		hasSample    bool
		toolByOpIdx  map[int]string
	}
	groups := make(map[string]*mcpTargetGroup)
	targetOrder := make([]string, 0, 4)

	for idx, op := range resp.Operations {
		// Capability App entries never expose raw upstream MCP tools directly.
		if op.Kind != string(FlatCatalogKindService) {
			continue
		}
		resolved, resolveErr := catalog.ResolveOperation(ctx, identity, op.Operation)
		// Keep non-resolvable entries untouched rather than masking projection invariants.
		if resolveErr != nil || resolved.Endpoint == nil {
			continue
		}
		// Only MCP tool operations participate in end-user OAuth tools/list name intersection.
		if !strings.EqualFold(strings.TrimSpace(resolved.Endpoint.ProviderProtocol), models.ProviderProtocolMCP) ||
			!strings.EqualFold(strings.TrimSpace(resolved.Endpoint.OperationKind), models.OperationKindTool) {
			continue
		}
		grp, exists := groups[op.Target]
		// Initialize per-target tracking once in deterministic encounter order.
		if !exists {
			grp = &mcpTargetGroup{toolByOpIdx: make(map[int]string)}
			groups[op.Target] = grp
			targetOrder = append(targetOrder, op.Target)
		}
		// Retain the first resolved MCP tool operation on this target to drive single-pass credential resolution.
		if !grp.hasSample {
			grp.sampleOp = resolved
			grp.hasSample = true
		}
		grp.toolByOpIdx[idx] = strings.TrimPrefix(strings.TrimSpace(resolved.Endpoint.StableKey), "mcp:tool:")
	}

	// Fast-return with zero secret or network lookups when no projected operation is an MCP tool.
	if len(targetOrder) == 0 {
		return
	}

	dropIdx := make(map[int]bool)
	for _, target := range targetOrder {
		grp := groups[target]
		liveNames, shouldFilter := e.resolveOAuthLiveMCPToolNames(ctx, identity, cleanSelector, grp.sampleOp)
		// Static bucket secrets, anonymous servers, unconnected users, or transient probe failures keep pinned tools.
		if !shouldFilter {
			continue
		}
		for opIdx, upstreamToolName := range grp.toolByOpIdx {
			// Omit granted MCP tools that the end-user's OAuth token is not permitted to see upstream.
			if _, allowedUpstream := liveNames[upstreamToolName]; !allowedUpstream {
				dropIdx[opIdx] = true
			}
		}
	}

	// Avoid slice reallocation when every projected MCP tool remained permitted.
	if len(dropIdx) == 0 {
		return
	}
	filtered := make([]CatalogOperationDescriptor, 0, len(resp.Operations)-len(dropIdx))
	for idx, op := range resp.Operations {
		// Retain all non-dropped operations in their original deterministic flat-catalog order.
		if !dropIdx[idx] {
			filtered = append(filtered, op)
		}
	}
	resp.Operations = filtered
}

// resolveOAuthLiveMCPToolNames checks whether sampleOp resolves an active end-user OAuth AuthConnection
// and, if so, returns its 5-minute TTL-cached upstream MCP tool-name set.
func (e *TokenPhysicalExecutor) resolveOAuthLiveMCPToolNames(
	ctx context.Context,
	identity auth.ExecutionTokenIdentity,
	cleanSelector TokenExecutionSelector,
	sampleOp ResolvedFlatOperation,
) (map[string]struct{}, bool) {
	// Require a discoverer function and valid service metadata before resolving credentials.
	if e.discoverToolNames == nil || sampleOp.ServiceMetadata == nil || sampleOp.Endpoint == nil {
		return nil, false
	}
	probeReq := TokenNativeExecutionRequest{
		Identity:  identity,
		Operation: sampleOp,
		Selector:  cleanSelector,
	}
	metadata, _, overlayErr := e.resolvePublishedServiceMetadataOverlay(ctx, probeReq)
	// Degrade gracefully to pinned catalog descriptors if policy overlay lookup fails during catalog browsing.
	if overlayErr != nil || metadata == nil {
		return nil, false
	}
	_, credentials, bucketValues, credErr := e.resolveNativeCredentials(ctx, probeReq, metadata, sampleOp.Endpoint)
	// Unconnected end-users (prior to OAuth connect) keep pinned catalog descriptors so agents can discover and trigger connect.
	if credErr != nil {
		return nil, false
	}
	connID := strings.TrimSpace(credentialString(credentials, "fused_connection_id"))
	// Static bucket secrets and anonymous MCP servers never incur runtime tools/list probes.
	if connID == "" {
		return nil, false
	}

	obj := fusedToIntegrationObject(metadata, *sampleOp.Endpoint)
	srv, resolution, envErr := serviceForRuntimeEnvironment(metadata, cleanSelector.Environment, credentials, bucketValues, sampleOp.Endpoint.OperationServers)
	// Degrade gracefully if runtime server environment variables cannot be resolved during catalog read.
	if envErr != nil {
		return nil, false
	}
	// Apply operation-level MCP endpoint URL overrides identically to physical execution.
	if _, srvErr := applyOperationRuntimeServer(metadata, srv, obj, resolution, credentials, bucketValues); srvErr != nil {
		return nil, false
	}
	mcpURL := strings.TrimSpace(resolveProtocolAttemptBaseURL(srv, bucketValues))
	// Skip probing if no concrete MCP endpoint URL resolved.
	if mcpURL == "" {
		return nil, false
	}
	headers, _, _, prepErr := prepareMCPAttemptInputs(mcpURL, metadata, srv, obj, nil, credentials, bucketValues)
	// Degrade gracefully if outbound auth header synthesis fails.
	if prepErr != nil {
		return nil, false
	}

	cacheKey := buildOAuthMCPToolCacheKey(connID, mcpURL, headers)
	now := time.Now()
	// Use injectable test clock when configured.
	if e.oauthToolCacheClock != nil {
		now = e.oauthToolCacheClock()
	}

	e.oauthToolCacheMu.Lock()
	// Serve unexpired cached tool-name sets without hitting the remote MCP server.
	if cached, ok := e.oauthToolCache[cacheKey]; ok && now.Before(cached.expiresAt) {
		e.oauthToolCacheMu.Unlock()
		return cached.names, true
	}
	e.oauthToolCacheMu.Unlock()

	probeCtx, cancel := context.WithTimeout(ctx, oauthMCPToolProbeTimeout)
	defer cancel()
	liveNames, probeErr := e.discoverToolNames(probeCtx, mcpURL, headers)
	// Degrade gracefully to the Grant-filtered pinned catalog on transient upstream timeouts or 5xx errors.
	if probeErr != nil || liveNames == nil {
		return nil, false
	}

	e.oauthToolCacheMu.Lock()
	// Lazily initialize cache map when tests construct TokenPhysicalExecutor literals directly.
	if e.oauthToolCache == nil {
		e.oauthToolCache = make(map[string]cachedOAuthToolSet)
	}
	// Bound memory strictly by evicting expired entries (or clearing when full) before inserting a new key.
	if len(e.oauthToolCache) >= maxOAuthMCPToolCacheEntries {
		for k, v := range e.oauthToolCache {
			// Sweep expired entries first to retain active hot OAuth connections.
			if !now.Before(v.expiresAt) {
				delete(e.oauthToolCache, k)
			}
		}
		// Reset the map if all 512 slots remain concurrently active within the 5-minute window.
		if len(e.oauthToolCache) >= maxOAuthMCPToolCacheEntries {
			e.oauthToolCache = make(map[string]cachedOAuthToolSet)
		}
	}
	e.oauthToolCache[cacheKey] = cachedOAuthToolSet{
		names:     liveNames,
		expiresAt: now.Add(oauthMCPToolCacheTTL),
	}
	e.oauthToolCacheMu.Unlock()

	return liveNames, true
}

// buildOAuthMCPToolCacheKey hashes connection ID, endpoint URL, and outbound headers so plaintext OAuth tokens
// never reside in cache keys while token refreshes or scope changes invalidate stale entries immediately.
func buildOAuthMCPToolCacheKey(connID, mcpURL string, headers map[string]string) string {
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	_, _ = h.Write([]byte(connID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(mcpURL))
	for _, k := range keys {
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(strings.ToLower(strings.TrimSpace(k))))
		_, _ = h.Write([]byte{':'})
		_, _ = h.Write([]byte(headers[k]))
	}
	return hex.EncodeToString(h.Sum(nil))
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

	// Attach an ExecutionTimings collector when not already present so dispatcher provider_total
	// round-trip latency is accumulated across direct service calls and nested Capability App calls.
	timings, hasTimings := engine.ExecutionTimingsFromContext(ctx)
	if !hasTimings {
		timings = engine.NewExecutionTimings()
		ctx = engine.ContextWithExecutionTimings(ctx, timings)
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
			Operation:         resolved.Operation,
			Kind:              FlatCatalogKindService,
			Version:           resolved.Version,
			Output:            nativeRes.Output,
			StatusCode:        nativeRes.StatusCode,
			BucketID:          nativeRes.BucketID,
			AuthConnectionID:  nativeRes.AuthConnectionID,
			ProviderLatencyMs: extractProviderLatencyMs(timings),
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
			Operation:         resolved.Operation,
			Kind:              FlatCatalogKindApp,
			Version:           resolved.Version,
			Output:            capRes.Output,
			StatusCode:        capRes.StatusCode,
			BucketID:          capRes.BucketID,
			AuthConnectionID:  capRes.AuthConnectionID,
			ProviderLatencyMs: extractProviderLatencyMs(timings),
		}, capErr

	default:
		// Reject any unrecognized catalog target kind fail-closed.
		return TokenExecuteResult{}, ErrFlatCatalogOperationNotFound
	}
}

// extractProviderLatencyMs reads accumulated upstream provider_total round-trip latency
// from an ExecutionTimings collector, returning nil when no provider call occurred.
func extractProviderLatencyMs(timings *engine.ExecutionTimings) *int {
	// Skip when no timing collector was attached.
	if timings == nil {
		return nil
	}
	snap := timings.SnapshotMilliseconds()
	providerTotal, ok := snap["provider_total"]
	// Leave provider latency unset when execution completed or failed without calling an upstream provider.
	if !ok {
		return nil
	}
	ms := int(math.Round(providerTotal))
	// Clamp negative rounding edge cases to zero.
	if ms < 0 {
		ms = 0
	}
	return &ms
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
