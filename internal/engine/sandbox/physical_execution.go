package sandbox

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// PhysicalExecutionRequest contains in-flight provider inputs only. Callers
// must derive child idempotency identity on ctx before entering this boundary.
type PhysicalExecutionRequest struct {
	Params      map[string]any
	Credentials map[string]any
	Environment string
	// IdempotencyKey carries only an explicit caller- or author-supplied provider key.
	IdempotencyKey string
	// StepCheckpointKey carries an Engine-internal local checkpoint identity and is
	// never forwarded as an outbound Idempotency-Key header or retry-safety proof.
	StepCheckpointKey string
	// ForceRefresh bypasses operation-cache reads for this call without overriding Idempotency-Key replay.
	ForceRefresh    bool
	RequestBodyHash string
	Pagination      *engine.PaginationIntent
	// Transport is a server-owned ingress label. Public callers cannot set it;
	// adapters use it to preserve REST across Unified child goroutines.
	Transport string
}

// IsReadMethod reports whether a resolved physical endpoint uses a read-only HTTP method
// eligible for caller-bounded pagination.
func (operation ResolvedPhysicalOperation) IsReadMethod() bool {
	// Invalid or missing handles cannot establish read-only safety.
	if operation.match == nil {
		return false
	}
	return isMCPReadMethod(operation.match.endpoint.Method)
}

// isMCPReadMethod recognizes read-only HTTP methods eligible for caller-supplied pagination caps.
func isMCPReadMethod(method string) bool {
	return strings.EqualFold(strings.TrimSpace(method), "GET") || strings.EqualFold(strings.TrimSpace(method), "HEAD")
}

// ValidateResolvedPhysicalPaginationIntent checks request controls against the exact immutable operation before fanout begins.
func ValidateResolvedPhysicalPaginationIntent(operation ResolvedPhysicalOperation, intent *engine.PaginationIntent) error {
	// Omitted intent preserves the resolved operation's automatic pagination behavior.
	if intent == nil {
		return nil
	}
	// Invalid opaque handles must fail closed before their cached service metadata is read.
	if operation.match == nil || operation.match.service == nil || !operation.match.allowed {
		return engine.ErrPaginationIntentInvalid
	}
	// Reject caller pagination bounds on non-read methods even if a misconfigured spec carries pagination config.
	if !isMCPReadMethod(operation.match.endpoint.Method) {
		return &engine.PaginationIntentValidationError{Reason: engine.PaginationIntentNotSupported}
	}
	object := fusedToIntegrationObject(operation.match.service, operation.match.endpoint)
	return engine.ValidatePaginationIntentPolicy(intent, object.Pagination)
}

// ErrPhysicalOperationNotAllowed is the stable pre-provider authorization
// decision exposed to in-process transport adapters.
var ErrPhysicalOperationNotAllowed = errors.New("ScopeError: operation not allowed by token")

type physicalResultValidator func() error

// ExecuteResolvedPhysicalJSON keeps collection and validation inside the
// physical accounting boundary, so collector failures are audited and counted
// as failures of this child execution.
func ExecuteResolvedPhysicalJSON(
	ctx context.Context,
	dispatcher *engine.Dispatcher,
	identity auth.RuntimeIdentity,
	operation ResolvedPhysicalOperation,
	request PhysicalExecutionRequest,
) (result PhysicalExecutionResult, err error) {
	collector := newBoundedJSONResponseCollector()
	validate := func() error {
		var validationErr error
		result, validationErr = collector.Result()
		return validationErr
	}
	err = executeResolvedPhysicalBoundary(ctx, dispatcher, identity, operation, request, collector, validate)
	return result, err
}

// ExecuteResolvedPhysicalSuccess runs a compensation through the canonical
// physical boundary while accepting successful bodyless provider responses.
func ExecuteResolvedPhysicalSuccess(
	ctx context.Context,
	dispatcher *engine.Dispatcher,
	identity auth.RuntimeIdentity,
	operation ResolvedPhysicalOperation,
	request PhysicalExecutionRequest,
) error {
	collector := &successfulResponseCollector{}
	return executeResolvedPhysicalBoundary(ctx, dispatcher, identity, operation, request, collector, collector.Result)
}

// executeResolvedPhysicalBoundary applies authorization, concurrency, tracing,
// and accounting exactly once around one pre-resolved provider dispatch.
func executeResolvedPhysicalBoundary(
	ctx context.Context,
	dispatcher *engine.Dispatcher,
	identity auth.RuntimeIdentity,
	operation ResolvedPhysicalOperation,
	request PhysicalExecutionRequest,
	stream engine.ResponseStream,
	validate physicalResultValidator,
) (err error) {
	match, err := operation.matchForIdentity(identity)
	if err != nil {
		return err
	}
	ctx = preparePhysicalExecutionContext(ctx, request)
	ctx = withSDKPhysicalQueue(ctx, identity)
	executionStarted := time.Now()
	ctx, span := startPhysicalExecutionSpan(ctx, identity, match.endpoint.Name)
	defer span.End()
	decrement, err := trackAuthenticatedExecution(ctx, identity, span)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return err
	}
	defer decrement()
	auditState := executionAuditState{identity: identity, endpointName: match.endpoint.Name, startedAt: executionStarted, match: match}
	defer finalizePhysicalExecution(ctx, span, &auditState, &err)
	// Enforce active workspace service status in memory so removed services stop without hot-path RBAC DB queries.
	if checker, ok := globalObjectCache.(interface{ IsServiceDisabled(uuid.UUID) bool }); ok && checker.IsServiceDisabled(match.service.ID) {
		span.SetAttributes(attribute.String("authorization.outcome", "service_disabled"))
		span.SetStatus(codes.Error, store.ErrServiceDeleted.Error())
		return store.ErrServiceDeleted
	}
	if err = authorizePhysicalOperation(ctx, identity, match, span); err != nil {
		return err
	}
	recordExecutionContractNegotiation(span, match.service.ExecutionContractEnvelope, nil)
	err = executeResolvedProviderOperation(ctx, dispatcher, identity, match, request, stream, span, &auditState, executionStarted)
	if err == nil && validate != nil {
		err = validate()
		if err != nil {
			span.SetStatus(codes.Error, executionFailureDescription(err, auditState.providerHTTPStatus))
		}
	}
	return err
}

// withSDKPhysicalQueue shares bounded provider capacity across SDK transports.
func withSDKPhysicalQueue(ctx context.Context, identity auth.RuntimeIdentity) context.Context {
	// SDK REST and gRPC calls use the same plan limit while MCP has its own gate.
	if identity.Kind == store.AppKindSDK && ExecutionTransportFromContext(ctx) != models.EngineExecutionTransportMCP {
		return withPhysicalOperationQueue(ctx)
	}
	return ctx
}

// preparePhysicalExecutionContext attaches replay identity, timings, and an
// optional server-owned transport to one physical child context.
func preparePhysicalExecutionContext(ctx context.Context, request PhysicalExecutionRequest) context.Context {
	ctx = engine.ContextWithExecutionTimings(ctx, engine.NewExecutionTimings())
	requestHash := engine.BindPaginationIntentRequestHash(request.RequestBodyHash, request.Pagination)
	// Local checkpoint identity falls back to StepCheckpointKey so Engine's internal store
	// keeps deduplicating steps even when no explicit provider key was supplied.
	localKey := strings.TrimSpace(request.IdempotencyKey)
	if localKey == "" {
		localKey = strings.TrimSpace(request.StepCheckpointKey)
	}
	// Only an explicit non-synthetic key may flow to outbound headers or unlock unsafe retries.
	providerKey := normalizeProviderIdempotencyKey(request.IdempotencyKey)
	ctx = contextWithExecutionIdentity(ctx, localKey, requestHash)
	ctx = contextWithProviderIdempotencyKey(ctx, providerKey)
	ctx = engine.ContextWithPaginationIntent(ctx, request.Pagination)
	// Propagate explicit live-refresh intent only when requested so default contexts stay minimal.
	if request.ForceRefresh {
		ctx = ContextWithForceCacheRefresh(ctx, true)
	}
	// Empty transport preserves the historical SDK default. Explicit REST is
	// carried on each child so scheduler goroutines cannot lose attribution.
	if request.Transport != "" {
		ctx = contextWithExecutionTransport(ctx, request.Transport)
	}
	return engine.ContextWithIdempotencyKeyPresent(ctx, providerKey != "")
}

// matchForIdentity prevents an opaque operation resolved for one app from being replayed under another identity.
func (operation ResolvedPhysicalOperation) matchForIdentity(identity auth.RuntimeIdentity) (*scopedEndpoint, error) {
	if operation.match == nil || operation.match.service == nil || !operation.match.allowed {
		return nil, errors.New("resolved physical operation is invalid")
	}
	if identity.AppID == uuid.Nil || operation.appID != identity.AppID {
		return nil, errors.New("ScopeError: resolved physical operation belongs to another app")
	}
	return operation.match, nil
}

// startPhysicalExecutionSpan opens the bounded child span owned by one physical call.
func startPhysicalExecutionSpan(ctx context.Context, identity auth.RuntimeIdentity, endpointName string) (context.Context, trace.Span) {
	return otel.Tracer("engine").Start(ctx, "engine.dispatch.execute", trace.WithAttributes(
		attribute.String("app.id", identity.AppID.String()),
		attribute.String("endpoint_name", endpointName),
		// Report only explicit provider idempotency keys on outbound telemetry spans.
		attribute.Bool("idempotency_key_present", providerIdempotencyKeyFromContext(ctx) != ""),
		attribute.Bool("request_body_hash_present", requestBodyHashFromContext(ctx) != ""),
		attribute.Int("execution.contract_version", 0),
		attribute.Int("execution.required_capabilities_count", 0),
		attribute.String("execution.contract_negotiation.outcome", "not_reached"),
	))
}

// authorizePhysicalOperation enforces token policy and Unified App per-entry
// pin isolation before the physical provider call begins.
func authorizePhysicalOperation(ctx context.Context, identity auth.RuntimeIdentity, match *scopedEndpoint, span trace.Span) error {
	// Unified Apps must execute physical operations strictly through an Engine-issued entry invocation.
	if identity.Kind == store.AppKindUnifiedApp {
		invocation, err := authorizeUnifiedAppInvocation(ctx, identity, span)
		// Fail closed when the Go-only entry invocation context is absent or denied by token policy.
		if err != nil {
			return err
		}
		// Reject endpoints outside the active entry's exact pinned service/version/endpoint binding.
		if err := authorizeUnifiedAppBinding(invocation, match, span); err != nil {
			return err
		}
		span.SetAttributes(attribute.String("authorization.outcome", "allowed"))
		return nil
	}
	// Non-Unified Apps authorize directly against the physical endpoint name.
	if identity.AllowsOperation(match.endpoint.Name) {
		span.SetAttributes(attribute.String("authorization.outcome", "allowed"))
		return nil
	}
	return denyOperation(span)
}

// finalizePhysicalExecution publishes one durable receipt even if the caller disconnects.
func finalizePhysicalExecution(ctx context.Context, span trace.Span, state *executionAuditState, execErr *error) {
	auditCtx := context.WithoutCancel(ctx)
	recordEngineExecutionAudit(auditCtx, span, *state, *execErr)
}

// executeResolvedProviderOperation reuses the direct execution path after exact
// operation admission has already selected the service and endpoint.
func executeResolvedProviderOperation(
	ctx context.Context,
	dispatcher *engine.Dispatcher,
	identity auth.RuntimeIdentity,
	match *scopedEndpoint,
	request PhysicalExecutionRequest,
	stream engine.ResponseStream,
	span trace.Span,
	auditState *executionAuditState,
	resolutionStarted time.Time,
) (err error) {
	ctx, cancelExecution, executionTimeoutMs := contextWithExecutionPolicyTimeout(ctx, match.service.TimeoutMs, span)
	defer cancelExecution()
	defer func() { err = normalizeExecutionTimeout(ctx, err, executionTimeoutMs) }()
	if dispatcher == nil {
		span.SetStatus(codes.Error, "dispatcher not initialized")
		return errors.New("engine dispatcher not initialized")
	}
	ctx, err = bindIdempotentRequest(ctx, identity, match, request)
	// Reusing a caller key must remain bound to the complete server-admitted request.
	if err != nil {
		return err
	}
	// Bucket revocation applies before both cached replay and new provider effects.
	if err := authorizeRuntimeBucketBeforeReplay(ctx, identity); err != nil {
		return err
	}
	params, obj := prepareResolvedProviderInputs(ctx, match, request.Params)
	if replayed, replayErr := tryReplayFromIdempotencyCache(ctx, span, identity.AppID, obj, stream, auditState); replayErr != nil || replayed {
		engine.MeasureExecutionTiming(ctx, "engine_resolution_total", resolutionStarted)
		return replayErr
	}
	credentials, bucketValues, err := prepareResolvedProviderCredentials(ctx, identity, match, obj, request.Credentials)
	if err != nil {
		return err
	}
	// Operation cache runs strictly AFTER authorization, bucket checks, idempotency replay,
	// and credential resolution so revoked credentials fail closed and replays beat freshness.
	// Calls without an operation-cache coordinator or policy (including kind: sdk and kind: mcp)
	// skip this block completely.
	oc := OperationCacheFromContext(ctx)
	cachePolicy := OperationCachePolicyFromContext(ctx)
	invalidations := OperationCacheInvalidationsFromContext(ctx)
	if oc != nil && cachePolicy != nil {
		// Honor ForceRefresh directly on request in case a caller bypasses preparePhysicalExecutionContext.
		if request.ForceRefresh {
			ctx = ContextWithForceCacheRefresh(ctx, true)
		}
		handled, cacheErr := oc.tryServeOrFetchOperationCache(ctx, dispatcher, identity, match, obj, params, credentials, request.Credentials, bucketValues, request.Environment, stream, span, auditState, executionTimeoutMs, resolutionStarted, cachePolicy)
		if handled || cacheErr != nil {
			return cacheErr
		}
	}
	ctx, err = contextWithProviderRateLimitIdentity(ctx, identity.AccountID, credentials)
	if err != nil {
		return err
	}
	engine.MeasureExecutionTiming(ctx, "engine_resolution_total", resolutionStarted)
	err = dispatchResolvedProvider(ctx, dispatcher, identity, match, obj, params, credentials, bucketValues, request.Environment, stream, span, auditState, executionTimeoutMs)
	// Advance generations for clearedBy read targets after confirmed or ambiguous writes without retrying the provider.
	if oc != nil && len(invalidations) > 0 {
		// Prefer the dispatcher-resolved environment so default-server writes match read scope keys.
		writeEnv := strings.ToLower(strings.TrimSpace(auditState.selectedEnvironment))
		if writeEnv == "" {
			writeEnv = canonicalOperationCacheEnvironment(match.service, request.Environment)
		}
		if connScopeKey, stable := ComputeOperationCacheConnScope(OperationCacheKeyInput{
			AccountID:    identity.AccountID,
			AppFamilyID:  identity.AppFamilyID,
			AppID:        identity.AppID,
			ServiceID:    match.service.ID,
			EndpointID:   match.endpoint.ID,
			Identity:     identity,
			AuthConfigs:  match.service.AuthConfigs,
			Credentials:  credentials,
			BucketValues: bucketValues,
			Environment:  writeEnv,
		}); stable {
			oc.invalidateTargetsAfterWrite(ctx, connScopeKey, invalidations, err, auditState.providerHTTPStatus)
		}
	}
	return err
}

// prepareResolvedProviderInputs injects replay headers and maps the exact endpoint to the dispatcher object.
func prepareResolvedProviderInputs(ctx context.Context, match *scopedEndpoint, params map[string]any) (map[string]any, *models.IntegrationObject) {
	headersStarted := time.Now()
	// Forward only an explicit non-synthetic provider key, never a local step checkpoint key.
	params = paramsWithExecutionHeaders(params, providerIdempotencyKeyFromContext(ctx), requestBodyHashFromContext(ctx))
	engine.MeasureExecutionTiming(ctx, "execution_headers_inject", headersStarted)
	objectMapStarted := time.Now()
	object := fusedToIntegrationObject(match.service, match.endpoint)
	engine.MeasureExecutionTiming(ctx, "integration_object_map", objectMapStarted)
	return params, object
}

// prepareResolvedProviderCredentials adds resource requirements and resolves bucket or connected-auth credentials.
func prepareResolvedProviderCredentials(
	ctx context.Context,
	identity auth.RuntimeIdentity,
	match *scopedEndpoint,
	object *models.IntegrationObject,
	credentials map[string]any,
) (map[string]any, []store.BucketValue, error) {
	credentials = withConnectedResourceRequirement(credentials, match.service.ConnectConfig)
	return resolveMatchedExecutionCredentials(ctx, match, object, identity, credentials)
}

// dispatchResolvedProvider records resolved environment and HTTP status around the existing dispatcher and cache path.
func dispatchResolvedProvider(
	ctx context.Context,
	dispatcher *engine.Dispatcher,
	identity auth.RuntimeIdentity,
	match *scopedEndpoint,
	object *models.IntegrationObject,
	params, credentials map[string]any,
	bucketValues []store.BucketValue,
	environment string,
	stream engine.ResponseStream,
	span trace.Span,
	auditState *executionAuditState,
	executionTimeoutMs int,
) error {
	resolution, status, err := dispatchAndCache(ctx, dispatcher, match, object, params, credentials, bucketValues, environment, stream, span, identity.AppID)
	// The MCP adapter can turn a pre-provider connected-auth miss into exact client-header guidance without changing SDK behavior.
	err = classifyMCPEndUserRefRequirement(ctx, identity, match.service.AuthConfigs, object.SecurityRequirements, credentials, err)
	auditState.providerHTTPStatus = status
	auditState.selectedEnvironment = resolution.Environment
	auditState.environmentSource = resolution.Source
	auditState.providerHost = providerHost(resolution.BaseURL)
	return finishExecutionDispatch(ctx, span, status, executionTimeoutMs, err)
}
