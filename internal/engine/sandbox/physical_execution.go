package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/connectionprofile"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/retrypolicy"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type manifestOperationExecutionPolicyCtxKey struct{}

// ManifestAuthPolicyCandidate represents one allowed auth scheme selector compiled from Manifest v2 AuthPolicy.
type ManifestAuthPolicyCandidate struct {
	AuthType   string
	AuthScheme string
	AuthName   string
	Location   string
	KeyName    string
	// NameIsSynthetic marks compiler-synthesized default names (`<type>_<index>` or shorthand kind names)
	// that may resolve unambiguously by canonical auth family when not literally present on the service contract.
	NameIsSynthetic bool
}

// ManifestOperationExecutionPolicy carries the immutable compiled Manifest v2
// service and per-operation execution overlays for a single Unified App call.
type ManifestOperationExecutionPolicy struct {
	AppID                uuid.UUID
	ServiceLocalID       string
	DefaultHeaders       map[string]string
	DynamicHeaders       map[string]string
	AuthType             string
	AuthScheme           string
	AuthName             string
	AuthPolicyCandidates []ManifestAuthPolicyCandidate
	AuthPolicyInvalid    string
	BucketRef            string
	TimeoutMs            *int
	HasRetryOverride     bool
	RetryAttempts        *int
	RetryConfig          *retrypolicy.Config
}

// ContextWithManifestOperationExecutionPolicy attaches a defensive clone of policy onto ctx.
func ContextWithManifestOperationExecutionPolicy(ctx context.Context, policy *ManifestOperationExecutionPolicy) context.Context {
	// Leave the parent context untouched when no compiled service/operation policy applies.
	if policy == nil {
		return ctx
	}
	return context.WithValue(ctx, manifestOperationExecutionPolicyCtxKey{}, cloneManifestOperationExecutionPolicy(policy))
}

// ClearManifestOperationExecutionPolicy strips any caller app execution policy before crossing an app boundary.
func ClearManifestOperationExecutionPolicy(ctx context.Context) context.Context {
	// Avoid wrapping contexts that carry no active Manifest v2 policy overlay.
	if ManifestOperationExecutionPolicyFromContext(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, manifestOperationExecutionPolicyCtxKey{}, (*ManifestOperationExecutionPolicy)(nil))
}

// ManifestOperationExecutionPolicyFromContext returns a defensive clone of the policy attached to ctx, if any.
func ManifestOperationExecutionPolicyFromContext(ctx context.Context) *ManifestOperationExecutionPolicy {
	// Nil contexts never carry an execution policy overlay.
	if ctx == nil {
		return nil
	}
	policy, _ := ctx.Value(manifestOperationExecutionPolicyCtxKey{}).(*ManifestOperationExecutionPolicy)
	return cloneManifestOperationExecutionPolicy(policy)
}

// manifestOperationExecutionPolicyForApp returns the attached policy only when it belongs to appID
// (or carries uuid.Nil in direct unit-test contexts), preventing cross-app leakage.
func manifestOperationExecutionPolicyForApp(ctx context.Context, appID uuid.UUID) *ManifestOperationExecutionPolicy {
	// Nil contexts cannot supply an app-scoped execution policy.
	if ctx == nil {
		return nil
	}
	policy, _ := ctx.Value(manifestOperationExecutionPolicyCtxKey{}).(*ManifestOperationExecutionPolicy)
	// Reject absent overlays or overlays bound to a different caller app version.
	if policy == nil || (policy.AppID != uuid.Nil && policy.AppID != appID) {
		return nil
	}
	return policy
}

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
	execPolicy := manifestOperationExecutionPolicyForApp(ctx, identity.AppID)
	effectiveMatch, policyErr := applyManifestOperationExecutionPolicy(ctx, match, execPolicy)
	// Abort before allocating provider timeouts or making network calls when authored policy validation fails.
	if policyErr != nil {
		span.SetStatus(codes.Error, policyErr.Error())
		return policyErr
	}
	auditState.match = effectiveMatch
	ctx, cancelExecution, executionTimeoutMs := contextWithExecutionPolicyTimeout(ctx, effectiveMatch.service.TimeoutMs, span)
	defer cancelExecution()
	defer func() { err = normalizeExecutionTimeout(ctx, err, executionTimeoutMs) }()
	if dispatcher == nil {
		span.SetStatus(codes.Error, "dispatcher not initialized")
		return errors.New("engine dispatcher not initialized")
	}
	// Scope idempotency request hashing to any per-service BucketRef so replays never cross buckets.
	if execPolicy != nil && strings.TrimSpace(execPolicy.BucketRef) != "" {
		request.RequestBodyHash = hashExecutionValue("fused.manifest.bucket_ref.v1\x00" + request.RequestBodyHash + "\x00" + strings.TrimSpace(execPolicy.BucketRef))
	}
	ctx, err = bindIdempotentRequest(ctx, identity, effectiveMatch, request)
	// Reusing a caller key must remain bound to the complete server-admitted request.
	if err != nil {
		return err
	}
	// Bucket revocation applies before both cached replay and new provider effects.
	if err := authorizeRuntimeBucketBeforeReplay(ctx, identity); err != nil {
		return err
	}
	// Per-service Manifest v2 BucketRef authority is likewise checked before idempotency replay.
	if err := authorizeManifestServiceBucketBeforeReplay(ctx, identity, execPolicy); err != nil {
		return err
	}
	params, obj := prepareResolvedProviderInputs(ctx, effectiveMatch, request.Params)
	if replayed, replayErr := tryReplayFromIdempotencyCache(ctx, span, identity.AppID, obj, stream, auditState); replayErr != nil || replayed {
		engine.MeasureExecutionTiming(ctx, "engine_resolution_total", resolutionStarted)
		return replayErr
	}
	credentials, bucketValues, err := prepareResolvedProviderCredentials(ctx, identity, effectiveMatch, obj, request.Credentials)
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
		handled, cacheErr := oc.tryServeOrFetchOperationCache(ctx, dispatcher, identity, effectiveMatch, obj, params, credentials, request.Credentials, bucketValues, request.Environment, stream, span, auditState, executionTimeoutMs, resolutionStarted, cachePolicy)
		if handled || cacheErr != nil {
			return cacheErr
		}
	}
	ctx, err = contextWithProviderRateLimitIdentity(ctx, identity.AccountID, credentials)
	if err != nil {
		return err
	}
	engine.MeasureExecutionTiming(ctx, "engine_resolution_total", resolutionStarted)
	err = dispatchResolvedProvider(ctx, dispatcher, identity, effectiveMatch, obj, params, credentials, bucketValues, request.Environment, stream, span, auditState, executionTimeoutMs)
	// Advance generations for clearedBy read targets after confirmed or ambiguous writes without retrying the provider.
	if oc != nil && len(invalidations) > 0 {
		// Prefer the dispatcher-resolved environment so default-server writes match read scope keys.
		writeEnv := strings.ToLower(strings.TrimSpace(auditState.selectedEnvironment))
		if writeEnv == "" {
			writeEnv = canonicalOperationCacheEnvironment(effectiveMatch.service, request.Environment)
		}
		if connScopeKey, stable := ComputeOperationCacheConnScope(OperationCacheKeyInput{
			AccountID:    identity.AccountID,
			AppFamilyID:  identity.AppFamilyID,
			AppID:        identity.AppID,
			ServiceID:    effectiveMatch.service.ID,
			EndpointID:   effectiveMatch.endpoint.ID,
			Identity:     identity,
			AuthConfigs:  effectiveMatch.service.AuthConfigs,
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

// prepareResolvedProviderCredentials adds resource requirements, applies Manifest v2 AuthPolicy
// defaults/compatibility checks, narrows operation security alternatives to policy-allowed schemes,
// and resolves bucket or connected-auth credentials.
func prepareResolvedProviderCredentials(
	ctx context.Context,
	identity auth.RuntimeIdentity,
	match *scopedEndpoint,
	object *models.IntegrationObject,
	credentials map[string]any,
) (map[string]any, []store.BucketValue, error) {
	credentials = withConnectedResourceRequirement(credentials, match.service.ConnectConfig)
	// Enforce Manifest v2 AuthPolicy compatibility and apply default auth selectors when declared.
	if execPolicy := manifestOperationExecutionPolicyForApp(ctx, identity.AppID); execPolicy != nil {
		var err error
		var filteredReqs authrouting.Requirements
		credentials, filteredReqs, err = applyManifestAuthPolicyWithRequirements(credentials, match.service.AuthConfigs, object.SecurityRequirements, execPolicy)
		// Abort before reading any bucket material when AuthPolicy or caller selectors conflict.
		if err != nil {
			return nil, nil, err
		}
		// Narrow per-call IntegrationObject security requirements whenever AuthPolicy pruned OR alternatives.
		if filteredReqs != nil {
			object.SecurityRequirements = filteredReqs
		}
	}
	return resolveMatchedExecutionCredentials(ctx, match, object, identity, credentials)
}

// cloneManifestOperationExecutionPolicy produces a deep copy so shared Manifest v2 metadata is never mutated.
func cloneManifestOperationExecutionPolicy(policy *ManifestOperationExecutionPolicy) *ManifestOperationExecutionPolicy {
	// Preserve nil pointers rather than synthesizing empty policy structs.
	if policy == nil {
		return nil
	}
	copied := *policy
	copied.DefaultHeaders = cloneOptionalStringMap(policy.DefaultHeaders)
	copied.DynamicHeaders = cloneOptionalStringMap(policy.DynamicHeaders)
	// Deep-copy multi-scheme AuthPolicy candidates so per-call resolution never mutates cached manifest maps.
	if len(policy.AuthPolicyCandidates) > 0 {
		copied.AuthPolicyCandidates = append([]ManifestAuthPolicyCandidate(nil), policy.AuthPolicyCandidates...)
	}
	// Allocate a distinct timeout integer so per-call clamping never mutates precomputed maps.
	if policy.TimeoutMs != nil {
		t := *policy.TimeoutMs
		copied.TimeoutMs = &t
	}
	// Allocate a distinct retry-attempt integer for the same immutability guarantee.
	if policy.RetryAttempts != nil {
		r := *policy.RetryAttempts
		copied.RetryAttempts = &r
	}
	copied.RetryConfig = cloneRetryConfigValue(policy.RetryConfig)
	return &copied
}

// cloneOptionalStringMap clones non-empty string maps while keeping empty maps nil.
func cloneOptionalStringMap(values map[string]string) map[string]string {
	// Return nil for empty maps so callers avoid unnecessary heap allocations.
	if len(values) == 0 {
		return nil
	}
	return cloneStringMap(values)
}

// cloneRetryConfigValue deep-clones a retrypolicy.Config including nested rule predicate and header slices.
func cloneRetryConfigValue(cfg *retrypolicy.Config) *retrypolicy.Config {
	// Nil retry configs stay nil to represent disabled retries cleanly.
	if cfg == nil {
		return nil
	}
	copied := *cfg
	copied.Rules = make([]retrypolicy.Rule, len(cfg.Rules))
	for i, rule := range cfg.Rules {
		r := rule
		r.Predicates.Methods = append([]string(nil), rule.Predicates.Methods...)
		r.Predicates.OperationKinds = append([]retrypolicy.OperationKind(nil), rule.Predicates.OperationKinds...)
		r.Predicates.Statuses = append([]retrypolicy.StatusRange(nil), rule.Predicates.Statuses...)
		r.Predicates.Errors = append([]retrypolicy.ErrorKind(nil), rule.Predicates.Errors...)
		r.Predicates.RequiredProviderHeaders = append([]string(nil), rule.Predicates.RequiredProviderHeaders...)
		r.Action.RetryAfterHeaders = make([]retrypolicy.RetryAfterHeader, len(rule.Action.RetryAfterHeaders))
		for j, hdr := range rule.Action.RetryAfterHeaders {
			h := hdr
			h.Formats = append([]retrypolicy.RetryAfterFormat(nil), hdr.Formats...)
			r.Action.RetryAfterHeaders[j] = h
		}
		copied.Rules[i] = r
	}
	return &copied
}

// LookupWorkspaceExecutionPolicyOverride reads the operator workspace execution policy override
// for (serviceID, rawVersionID) from db without mutating cached ServiceMetadata.
func LookupWorkspaceExecutionPolicyOverride(ctx context.Context, db store.Store, serviceID uuid.UUID, rawVersionID string) *store.WorkspaceExecutionPolicyOverride {
	return lookupWorkspaceExecutionPolicyOverrideFromStore(ctx, db, serviceID, rawVersionID)
}

// lookupWorkspaceExecutionPolicyOverrideFromStore queries db (preferring single-service cached lookup,
// falling back to batch lookup) for an active workspace execution policy override.
func lookupWorkspaceExecutionPolicyOverrideFromStore(ctx context.Context, db store.Store, serviceID uuid.UUID, rawVersionID string) *store.WorkspaceExecutionPolicyOverride {
	versionID, err := uuid.Parse(strings.TrimSpace(rawVersionID))
	// Invalid or nil version UUIDs cannot match any workspace execution policy row.
	if err != nil || serviceID == uuid.Nil || versionID == uuid.Nil {
		return nil
	}
	// Unit-test harnesses without a backing store have no workspace policy overrides to apply.
	if db == nil {
		return nil
	}
	// Prefer single-service effective override lookup when implemented by the store.
	if single, ok := db.(interface {
		GetEffectiveWorkspaceExecutionPolicyOverride(context.Context, uuid.UUID, uuid.UUID) (*store.WorkspaceExecutionPolicyOverride, error)
	}); ok {
		override, lookupErr := single.GetEffectiveWorkspaceExecutionPolicyOverride(ctx, serviceID, versionID)
		// Soft-fail store errors to match LocalObjectCache.applyExecutionPolicyOverride behavior.
		if lookupErr == nil {
			return override
		}
	}
	// Fall back to batch effective override lookup for narrow test stores implementing only batch reads.
	if batch, ok := db.(store.WorkspaceExecutionPolicyBatchStore); ok {
		ref := store.WorkspaceExecutionPolicyRef{ServiceID: serviceID, ServiceVersionID: versionID}
		// Return the exact (serviceID, versionID) entry when batch lookup succeeds.
		if overrides, batchErr := batch.GetEffectiveWorkspaceExecutionPolicyOverrides(ctx, []store.WorkspaceExecutionPolicyRef{ref}); batchErr == nil {
			return overrides[ref]
		}
	}
	return nil
}

// activeSandboxStore locates the configured Engine store from LocalObjectCache or secretResolver.
func activeSandboxStore() store.Store {
	// Prefer the local object cache's store handle when wired.
	if loc, ok := globalObjectCache.(*LocalObjectCache); ok && loc != nil && loc.db != nil {
		return loc.db
	}
	// Fall back to the secret resolver's store handle when tests use a custom ObjectCache double.
	if sr, ok := globalSecretResolver.(*secretResolver); ok && sr != nil && sr.db != nil {
		return sr.db
	}
	return nil
}

// applyManifestOperationExecutionPolicy returns an immutable per-call scopedEndpoint copy with
// Manifest v2 DefaultHeaders, TimeoutMs, RetryConfig, and AuthConfigs overlaid—never mutating LocalObjectCache.
func applyManifestOperationExecutionPolicy(
	ctx context.Context,
	match *scopedEndpoint,
	policy *ManifestOperationExecutionPolicy,
) (*scopedEndpoint, error) {
	// Return the original pointer directly when no Manifest v2 service/operation overlay applies.
	if match == nil || match.service == nil || policy == nil {
		return match, nil
	}
	svcCopy, err := applyManifestServiceMetadataPolicy(ctx, activeSandboxStore(), match.service, match.endpoint, match.serviceVersionID, policy)
	// Propagate authored header, timeout, retry, or authPolicy validation errors before network dispatch.
	if err != nil {
		return nil, err
	}
	// Preserve the original scopedEndpoint pointer when no metadata dimension needed cloning.
	if svcCopy == match.service {
		return match, nil
	}
	matchCopy := *match
	matchCopy.service = svcCopy
	return &matchCopy, nil
}

// applyManifestServiceMetadataPolicy clones metadata when needed and applies Manifest v2
// DefaultHeaders, TimeoutMs, RetryConfig, and AuthPolicy scheme narrowing bounded by operator overrides.
func applyManifestServiceMetadataPolicy(
	ctx context.Context,
	db store.Store,
	service *fusedobject.ServiceMetadata,
	endpoint fusedobject.Endpoint,
	rawVersionID string,
	policy *ManifestOperationExecutionPolicy,
) (*fusedobject.ServiceMetadata, error) {
	// Return unchanged metadata when either service or policy is nil.
	if service == nil || policy == nil {
		return service, nil
	}
	// Fail closed immediately when Manifest v2 declared an invalid or unrecognized AuthPolicy shape.
	if policy.AuthPolicyInvalid != "" {
		return nil, fmt.Errorf("invalid service authPolicy: %s", policy.AuthPolicyInvalid)
	}
	hasHeaders := len(policy.DefaultHeaders) > 0
	hasTimeout := policy.TimeoutMs != nil
	hasRetry := policy.HasRetryOverride || policy.RetryAttempts != nil || policy.RetryConfig != nil
	hasAuth := policyHasAuthSelector(policy)
	// Avoid cloning service metadata when the policy carries only BucketRef or DynamicHeaders.
	if !hasHeaders && !hasTimeout && !hasRetry && !hasAuth {
		return service, nil
	}

	workspaceOverride := lookupWorkspaceExecutionPolicyOverrideFromStore(ctx, db, service.ID, rawVersionID)
	svcCopy := *service

	// 1. Validate and narrow service AuthConfigs to the policy-permitted subset so disallowed schemes never execute.
	if hasAuth {
		allowedConfigs, authErr := ResolveManifestAuthPolicyConfigs(service.AuthConfigs, endpoint.SecurityRequirements, policy)
		// Reject incompatible or ambiguous service AuthPolicy declarations before dispatch.
		if authErr != nil {
			return nil, authErr
		}
		svcCopy.AuthConfigs = fusedobject.AuthConfigs(allowedConfigs)
	}

	// 2. Validate and merge static DefaultHeaders while keeping workspace operator overrides authoritative.
	if hasHeaders {
		merged, err := ResolveEffectiveManifestDefaultHeaders(svcCopy.DefaultHeaders, policy, workspaceOverride)
		// Abort before dispatch if any authored static header violates protected-header or CRLF rules.
		if err != nil {
			return nil, err
		}
		svcCopy.DefaultHeaders = fusedobject.DefaultHeaders(merged)
	}

	// 3. Apply per-call TimeoutMs bounded by operator workspace TimeoutMs ceilings.
	if hasTimeout {
		effectiveTimeout, err := resolveEffectiveManifestTimeout(policy.TimeoutMs, workspaceOverride)
		// Stop before dispatch if the authored timeout falls outside positive 24h bounds.
		if err != nil {
			return nil, err
		}
		svcCopy.TimeoutMs = effectiveTimeout
	}

	// 4. Apply per-call immutable RetryConfig respecting HTTP method safety and operator ceilings.
	if hasRetry {
		effectiveRetry, err := resolveEffectiveManifestRetry(endpoint, svcCopy.TimeoutMs, svcCopy.DefaultHeaders, policy, workspaceOverride)
		// Stop before dispatch if the compiled or explicit retry policy fails v3 validation.
		if err != nil {
			return nil, err
		}
		svcCopy.RetryConfig = effectiveRetry
	}

	return &svcCopy, nil
}

// ResolveEffectiveManifestDefaultHeaders validates and merges Manifest v2 static DefaultHeaders
// over base service headers without mutating base, then re-applies any workspace operator
// DefaultHeaders override on top so operator policy always wins.
func ResolveEffectiveManifestDefaultHeaders(
	base fusedobject.DefaultHeaders,
	policy *ManifestOperationExecutionPolicy,
	workspaceOverride *store.WorkspaceExecutionPolicyOverride,
) (map[string]string, error) {
	effective := models.MergeDefaultHeaders(nil, base)
	// Validate and overlay authored Manifest v2 static DefaultHeaders when present.
	if policy != nil && len(policy.DefaultHeaders) > 0 {
		for key, val := range policy.DefaultHeaders {
			// Reject protected transport/auth-smuggling headers and CRLF values fail-closed before dispatch.
			if err := connectionprofile.ValidateResolvedHeader(key, val); err != nil {
				return nil, fmt.Errorf("invalid manifest defaultHeader %q: %w", key, err)
			}
		}
		effective = models.MergeDefaultHeaders(effective, policy.DefaultHeaders)
	}
	// Re-apply explicit workspace operator DefaultHeaders on top so operator policy always wins.
	if workspaceOverride != nil && len(workspaceOverride.DefaultHeaders) > 0 {
		effective = models.MergeDefaultHeaders(effective, workspaceOverride.DefaultHeaders)
	}
	return effective, nil
}

// ResolveEffectiveManifestTimeoutMs exports authored timeout validation and workspace ceiling clamping for lifecycle hooks.
func ResolveEffectiveManifestTimeoutMs(policyTimeout *int, workspaceOverride *store.WorkspaceExecutionPolicyOverride) (*int, error) {
	// Fall back to any workspace operator timeout override when the manifest policy omits a timeout.
	if policyTimeout == nil {
		if workspaceOverride != nil && workspaceOverride.TimeoutMs != nil && *workspaceOverride.TimeoutMs > 0 {
			ms := *workspaceOverride.TimeoutMs
			return &ms, nil
		}
		return nil, nil
	}
	return resolveEffectiveManifestTimeout(policyTimeout, workspaceOverride)
}

// ResolveEffectiveManifestRetryConfig exports immutable per-call retry compilation/clamping for lifecycle hooks.
func ResolveEffectiveManifestRetryConfig(
	endpoint fusedobject.Endpoint,
	effectiveTimeoutMs *int,
	policy *ManifestOperationExecutionPolicy,
	workspaceOverride *store.WorkspaceExecutionPolicyOverride,
) (*retrypolicy.Config, error) {
	// When no manifest retry override applies, return a defensive clone of any workspace operator RetryConfig.
	if policy == nil || (!policy.HasRetryOverride && policy.RetryAttempts == nil && policy.RetryConfig == nil) {
		if workspaceOverride != nil && workspaceOverride.RetryConfig != nil {
			return cloneRetryConfigValue((*retrypolicy.Config)(workspaceOverride.RetryConfig)), nil
		}
		return nil, nil
	}
	return resolveEffectiveManifestRetry(endpoint, effectiveTimeoutMs, nil, policy, workspaceOverride)
}

// resolveEffectiveManifestTimeout validates an authored timeout and bounds it by any tighter workspace ceiling.
func resolveEffectiveManifestTimeout(policyTimeout *int, workspaceOverride *store.WorkspaceExecutionPolicyOverride) (*int, error) {
	// Nil timeout leaves the existing service/workspace timeout untouched.
	if policyTimeout == nil {
		return nil, nil
	}
	ms := *policyTimeout
	// Enforce positive millisecond bounds within retrypolicy v3's 24-hour maximum.
	if ms < 1 || int64(ms) > retrypolicy.MaxV3ElapsedMs {
		return nil, fmt.Errorf("manifest timeoutMs must be between 1 and %d, got %d", retrypolicy.MaxV3ElapsedMs, ms)
	}
	// Enforce tighter workspace operator timeout ceilings when configured.
	if workspaceOverride != nil && workspaceOverride.TimeoutMs != nil && *workspaceOverride.TimeoutMs > 0 && *workspaceOverride.TimeoutMs < ms {
		ms = *workspaceOverride.TimeoutMs
	}
	return &ms, nil
}

// resolveEffectiveManifestRetry compiles or clones an immutable per-call retrypolicy.Config,
// enforcing HTTP method idempotency safety and bounding attempts/elapsed time by operator ceilings.
func resolveEffectiveManifestRetry(
	endpoint fusedobject.Endpoint,
	effectiveTimeoutMs *int,
	_ map[string]string,
	policy *ManifestOperationExecutionPolicy,
	workspaceOverride *store.WorkspaceExecutionPolicyOverride,
) (*retrypolicy.Config, error) {
	opMaxAttempts, opMaxElapsed := operatorRetryCeilings(workspaceOverride)
	// Prefer explicit RetryAttempts (from `retry(n)` on the operation or service).
	if policy.RetryAttempts != nil {
		return buildManifestOperationRetryConfig(endpoint, *policy.RetryAttempts, effectiveTimeoutMs, opMaxAttempts, opMaxElapsed)
	}
	// Handle explicit retry(0) / disabled retry overrides when neither RetryAttempts nor RetryConfig is active.
	if policy.RetryConfig == nil {
		return nil, nil
	}
	// Adapt synthetic GET/read service retry configs emitted by plan-time shorthand compilation to the actual endpoint verb.
	if isSyntheticGetReadRetryConfig(policy.RetryConfig) {
		attempts := policy.RetryConfig.Rules[0].Action.MaxAttempts - 1
		return buildManifestOperationRetryConfig(endpoint, attempts, effectiveTimeoutMs, opMaxAttempts, opMaxElapsed)
	}
	return clampManifestRetryConfig(policy.RetryConfig, effectiveTimeoutMs, opMaxAttempts, opMaxElapsed)
}

// buildManifestOperationRetryConfig compiles `retry(attempts)` (where attempts is additional retries,
// so MaxAttempts = attempts + 1) into a validated retrypolicy.Config scoped to endpoint's method/kind.
func buildManifestOperationRetryConfig(
	endpoint fusedobject.Endpoint,
	attempts int,
	effectiveTimeoutMs *int,
	operatorMaxAttempts int,
	operatorMaxElapsed int64,
) (*retrypolicy.Config, error) {
	// Reject negative retry counts fail-closed.
	if attempts < 0 {
		return nil, fmt.Errorf("manifest retry attempts must be >= 0, got %d", attempts)
	}
	// Zero additional attempts disables retries cleanly (1 total attempt).
	if attempts == 0 {
		return nil, nil
	}
	maxAttempts := min(attempts+1, retrypolicy.MaxV3Attempts)
	// Cap total attempts by the workspace operator retry ceiling when configured.
	if operatorMaxAttempts > 0 && operatorMaxAttempts < maxAttempts {
		maxAttempts = operatorMaxAttempts
	}
	// Disable retries if an operator ceiling somehow restricts total attempts below 2.
	if maxAttempts < 2 {
		return nil, nil
	}

	maxElapsedMs := int64(30_000)
	// Align retry elapsed window with the effective per-call timeout when set.
	if effectiveTimeoutMs != nil && *effectiveTimeoutMs > 0 {
		maxElapsedMs = int64(*effectiveTimeoutMs)
	}
	// Cap retry elapsed window by any tighter workspace operator elapsed ceiling.
	if operatorMaxElapsed > 0 && operatorMaxElapsed < maxElapsedMs {
		maxElapsedMs = operatorMaxElapsed
	}

	rawKind := strings.ToLower(strings.TrimSpace(endpoint.OperationKind))
	method := strings.ToUpper(strings.TrimSpace(endpoint.Method))
	// Default missing HTTP methods on non-REST endpoints to GET only when operationKind is read or query; otherwise POST so safety holds.
	if method == "" {
		if rawKind == string(retrypolicy.OperationRead) || rawKind == string(retrypolicy.OperationQuery) {
			method = http.MethodGet
		} else {
			method = http.MethodPost
		}
	}
	var opKinds []retrypolicy.OperationKind
	// Preserve explicit GraphQL query/mutation kinds on predicates when valid.
	if kind := retrypolicy.OperationKind(rawKind); retrypolicy.ValidOperationKind(kind) {
		opKinds = []retrypolicy.OperationKind{kind}
	}

	idempotency := retrypolicy.IdempotencyKeyPredicate{Requirement: retrypolicy.IdempotencyKeyAny}
	unsafeVerb := retrypolicy.MethodRequiresIdempotencyKey(method) ||
		rawKind == string(retrypolicy.OperationWrite) ||
		rawKind == string(retrypolicy.OperationMutation)
	// Never blindly retry non-idempotent HTTP verbs or mutations unless an explicit non-synthetic Idempotency-Key header is present.
	if unsafeVerb {
		idempotency = retrypolicy.IdempotencyKeyPredicate{
			Requirement: retrypolicy.IdempotencyKeyRequired,
			Header:      "Idempotency-Key",
		}
	}

	baseDelayMs := min(int64(50), maxElapsedMs)
	maxDelayMs := min(int64(1_000), maxElapsedMs)
	jitterMs := min(int64(25), maxDelayMs)
	action := retrypolicy.Action{
		MaxAttempts:  maxAttempts,
		MaxElapsedMs: maxElapsedMs,
		Backoff: retrypolicy.Backoff{
			Strategy:    retrypolicy.BackoffExponential,
			BaseDelayMs: baseDelayMs,
			MaxDelayMs:  maxDelayMs,
			JitterMs:    jitterMs,
		},
		RetryAfterHeaders: []retrypolicy.RetryAfterHeader{{
			Name:       "Retry-After",
			Formats:    []retrypolicy.RetryAfterFormat{retrypolicy.RetryAfterDeltaSeconds, retrypolicy.RetryAfterHTTPDate},
			MaxDelayMs: max(int64(1), maxDelayMs),
		}},
	}
	cfg := &retrypolicy.Config{
		Version: retrypolicy.Version,
		Rules: []retrypolicy.Rule{
			{
				Predicates: retrypolicy.Predicates{
					Methods:           []string{method},
					OperationKinds:    opKinds,
					Statuses:          []retrypolicy.StatusRange{{Min: http.StatusTooManyRequests, Max: http.StatusTooManyRequests}, {Min: http.StatusInternalServerError, Max: 599}},
					BodyReplayability: retrypolicy.BodyReplayable,
					IdempotencyKey:    idempotency,
				},
				Action: action,
			},
			{
				Predicates: retrypolicy.Predicates{
					Methods:        []string{method},
					OperationKinds: append([]retrypolicy.OperationKind(nil), opKinds...),
					Errors: []retrypolicy.ErrorKind{
						retrypolicy.ErrorConnectTimeout,
						retrypolicy.ErrorReadTimeout,
						retrypolicy.ErrorConnectionReset,
						retrypolicy.ErrorTemporaryDNS,
						retrypolicy.ErrorTLSHandshake,
						retrypolicy.ErrorTransport,
					},
					BodyReplayability: retrypolicy.BodyReplayable,
					IdempotencyKey:    idempotency,
				},
				Action: cloneRetryConfigAction(action),
			},
		},
	}
	// Verify the constructed config through the shared retrypolicy v3 validator before use.
	if err := retrypolicy.Validate(cfg); err != nil {
		return nil, fmt.Errorf("invalid compiled manifest retry policy: %w", err)
	}
	return cfg, nil
}

// cloneRetryConfigAction deep-copies RetryAfterHeaders slices on a retrypolicy.Action.
func cloneRetryConfigAction(action retrypolicy.Action) retrypolicy.Action {
	copied := action
	copied.RetryAfterHeaders = make([]retrypolicy.RetryAfterHeader, len(action.RetryAfterHeaders))
	for i, hdr := range action.RetryAfterHeaders {
		h := hdr
		h.Formats = append([]retrypolicy.RetryAfterFormat(nil), hdr.Formats...)
		copied.RetryAfterHeaders[i] = h
	}
	return copied
}

// clampManifestRetryConfig clones an explicit RetryConfig and clamps its attempts and elapsed
// budgets to any tighter per-call timeout or workspace operator retry ceiling.
func clampManifestRetryConfig(
	cfg *retrypolicy.Config,
	effectiveTimeoutMs *int,
	operatorMaxAttempts int,
	operatorMaxElapsed int64,
) (*retrypolicy.Config, error) {
	cloned := cloneRetryConfigValue(cfg)
	for i := range cloned.Rules {
		act := &cloned.Rules[i].Action
		// Enforce workspace operator MaxAttempts ceiling on each rule.
		if operatorMaxAttempts >= 2 && act.MaxAttempts > operatorMaxAttempts {
			act.MaxAttempts = operatorMaxAttempts
		}
		// Enforce per-call timeout budget on each rule's MaxElapsedMs.
		if effectiveTimeoutMs != nil && *effectiveTimeoutMs > 0 && act.MaxElapsedMs > int64(*effectiveTimeoutMs) {
			act.MaxElapsedMs = int64(*effectiveTimeoutMs)
		}
		// Enforce workspace operator MaxElapsedMs ceiling when tighter.
		if operatorMaxElapsed >= 1 && act.MaxElapsedMs > operatorMaxElapsed {
			act.MaxElapsedMs = operatorMaxElapsed
		}
		// Keep backoff and Retry-After ceilings within MaxElapsedMs so retrypolicy.Validate succeeds.
		if act.Backoff.MaxDelayMs > act.MaxElapsedMs {
			act.Backoff.MaxDelayMs = act.MaxElapsedMs
		}
		if act.Backoff.BaseDelayMs > act.Backoff.MaxDelayMs {
			act.Backoff.BaseDelayMs = act.Backoff.MaxDelayMs
		}
		if act.Backoff.JitterMs > act.Backoff.MaxDelayMs {
			act.Backoff.JitterMs = act.Backoff.MaxDelayMs
		}
		for j := range act.RetryAfterHeaders {
			if act.RetryAfterHeaders[j].MaxDelayMs > act.MaxElapsedMs {
				act.RetryAfterHeaders[j].MaxDelayMs = max(int64(1), act.MaxElapsedMs)
			}
		}
	}
	// Validate the clamped config so malformed manifest JSON never reaches the retry loop.
	if err := retrypolicy.Validate(cloned); err != nil {
		return nil, fmt.Errorf("invalid manifest retryConfig: %w", err)
	}
	return cloned, nil
}

// operatorRetryCeilings extracts the maximum allowed attempts and elapsed duration across
// an operator workspace RetryConfig override, returning zero values when no override is set.
func operatorRetryCeilings(override *store.WorkspaceExecutionPolicyOverride) (int, int64) {
	// Return zero sentinels when the workspace has no operator RetryConfig override.
	if override == nil || override.RetryConfig == nil || len(override.RetryConfig.Rules) == 0 {
		return 0, 0
	}
	maxAttempts := 0
	maxElapsed := int64(0)
	for _, rule := range override.RetryConfig.Rules {
		// Track the highest permitted rule ceiling configured by the workspace operator.
		if rule.Action.MaxAttempts > maxAttempts {
			maxAttempts = rule.Action.MaxAttempts
		}
		if rule.Action.MaxElapsedMs > maxElapsed {
			maxElapsed = rule.Action.MaxElapsedMs
		}
	}
	return maxAttempts, maxElapsed
}

// isSyntheticGetReadRetryConfig recognizes the single-rule GET/read template emitted when
// plan-time service policy layers compile `retry(n)` without a concrete operation verb.
func isSyntheticGetReadRetryConfig(cfg *retrypolicy.Config) bool {
	// Custom multi-rule configs are preserved verbatim rather than re-synthesized.
	if cfg == nil || len(cfg.Rules) != 1 {
		return false
	}
	pred := cfg.Rules[0].Predicates
	return slices.Equal(pred.Methods, []string{http.MethodGet}) &&
		slices.Equal(pred.OperationKinds, []retrypolicy.OperationKind{retrypolicy.OperationRead}) &&
		len(pred.Errors) == 0 &&
		len(pred.RequiredProviderHeaders) == 0 &&
		pred.IdempotencyKey.Requirement == retrypolicy.IdempotencyKeyAny
}

// policyHasAuthSelector reports whether policy carries any AuthPolicy candidate, legacy selector, or validation failure.
func policyHasAuthSelector(policy *ManifestOperationExecutionPolicy) bool {
	// Nil policies carry no auth restriction.
	if policy == nil {
		return false
	}
	return policy.AuthPolicyInvalid != "" ||
		len(policy.AuthPolicyCandidates) > 0 ||
		strings.TrimSpace(policy.AuthType) != "" ||
		strings.TrimSpace(policy.AuthName) != ""
}

// effectiveAuthPolicyCandidates normalizes either structured AuthPolicyCandidates or single-selector fields.
func effectiveAuthPolicyCandidates(policy *ManifestOperationExecutionPolicy) []ManifestAuthPolicyCandidate {
	// Return nil when no policy was attached.
	if policy == nil {
		return nil
	}
	// Prefer the full ordered multi-scheme candidate slice produced by Manifest v2 extraction.
	if len(policy.AuthPolicyCandidates) > 0 {
		return policy.AuthPolicyCandidates
	}
	// Support direct unit-test structs that set only AuthType / AuthScheme / AuthName.
	if strings.TrimSpace(policy.AuthType) != "" || strings.TrimSpace(policy.AuthName) != "" {
		return []ManifestAuthPolicyCandidate{{
			AuthType:   strings.TrimSpace(policy.AuthType),
			AuthScheme: strings.TrimSpace(policy.AuthScheme),
			AuthName:   strings.TrimSpace(policy.AuthName),
		}}
	}
	return nil
}

// ResolveManifestAuthPolicyConfigs resolves all service AuthConfigs permitted by policy (and
// compatible with non-anonymous operation requirements), supporting multi-scheme OR allowlists
// and compiler-synthesized default scheme names (`<type>_<index>` or shorthand kind names).
func ResolveManifestAuthPolicyConfigs(
	auths fusedobject.AuthConfigs,
	requirements authrouting.Requirements,
	policy *ManifestOperationExecutionPolicy,
) ([]fusedobject.AuthConfig, error) {
	// Return all declared service schemes when no AuthPolicy restriction applies.
	if !policyHasAuthSelector(policy) {
		return append([]fusedobject.AuthConfig(nil), auths...), nil
	}
	// Reject malformed or unrecognized AuthPolicy shapes fail-closed.
	if policy.AuthPolicyInvalid != "" {
		return nil, fmt.Errorf("invalid service authPolicy: %s", policy.AuthPolicyInvalid)
	}
	candidates := effectiveAuthPolicyCandidates(policy)
	// Guard against empty candidate lists on non-empty invalid policies.
	if len(candidates) == 0 {
		return nil, errors.New("service authPolicy declares no valid auth schemes")
	}

	seenNames := make(map[string]struct{}, len(auths))
	matchedConfigs := make([]fusedobject.AuthConfig, 0, len(candidates))
	for _, cand := range candidates {
		resolved, err := resolveOneAuthCandidateAgainstContract(cand, auths)
		// Propagate ambiguous synthetic-name errors directly so authors get actionable guidance.
		if err != nil {
			return nil, err
		}
		for _, cfg := range resolved {
			// Deduplicate matched contract schemes while preserving authored candidate order.
			if _, exists := seenNames[cfg.Name]; !exists {
				seenNames[cfg.Name] = struct{}{}
				matchedConfigs = append(matchedConfigs, cfg)
			}
		}
	}
	// Fail closed whenever AuthPolicy matches zero schemes declared on the service contract.
	if len(matchedConfigs) == 0 {
		return nil, fmt.Errorf("service authPolicy (type=%q, name=%q) is incompatible with service auth configs", policy.AuthType, policy.AuthName)
	}

	// Filter matched schemes against operation security requirements when the endpoint is non-anonymous.
	if len(requirements) > 0 && !requirementsPermitAnonymous(requirements) {
		definitions, defErr := fusedAuthDefinitions(auths)
		// Propagate malformed contract definition errors before selecting credentials.
		if defErr != nil {
			return nil, defErr
		}
		allowedSet := make(map[string]struct{}, len(matchedConfigs))
		for _, cfg := range matchedConfigs {
			allowedSet[cfg.Name] = struct{}{}
		}
		permittedNames := make(map[string]struct{}, len(matchedConfigs))
		for _, alt := range requirements {
			// An operation OR-branch is satisfiable only when every required scheme in its AND-tuple is policy-allowed.
			if len(alt.Schemes) == 0 {
				continue
			}
			allAllowed := true
			for _, reqScheme := range alt.Schemes {
				if _, ok := allowedSet[reqScheme.Scheme]; !ok {
					allAllowed = false
					break
				}
			}
			// Record every scheme participating in at least one satisfiable operation security alternative.
			if allAllowed {
				for _, reqScheme := range alt.Schemes {
					if _, exists := definitions[reqScheme.Scheme]; exists {
						permittedNames[reqScheme.Scheme] = struct{}{}
					}
				}
			}
		}
		filtered := make([]fusedobject.AuthConfig, 0, len(permittedNames))
		for _, cfg := range matchedConfigs {
			// Retain only contract schemes allowed by both service AuthPolicy and endpoint security requirements.
			if _, ok := permittedNames[cfg.Name]; ok {
				filtered = append(filtered, cfg)
			}
		}
		// Reject AuthPolicy pins that conflict with every required security alternative on the target endpoint.
		if len(filtered) == 0 {
			return nil, fmt.Errorf("service authPolicy (type=%q, name=%q) is not allowed by operation security requirements", policy.AuthType, policy.AuthName)
		}
		return filtered, nil
	}
	return matchedConfigs, nil
}

// resolveOneAuthCandidateAgainstContract matches one ManifestAuthPolicyCandidate against service AuthConfigs,
// falling back from compiler-synthesized default names (`oauth2_0`, `bearer`, etc.) to unambiguous type/parameter matching.
func resolveOneAuthCandidateAgainstContract(cand ManifestAuthPolicyCandidate, auths fusedobject.AuthConfigs) ([]fusedobject.AuthConfig, error) {
	wantType := strings.TrimSpace(cand.AuthType)
	// Reject unschemed raw "http" selectors fail-closed instead of matching arbitrary HTTP schemes.
	if strings.EqualFold(wantType, "http") && strings.TrimSpace(cand.AuthScheme) == "" {
		return nil, errors.New("service authPolicy type \"http\" requires an explicit scheme")
	}
	// Canonicalize recognized OpenAPI and Fused auth family spellings.
	if wantType != "" {
		wantType = canonicalAuthConfigType(wantType, cand.AuthScheme)
	}
	wantName := strings.TrimSpace(cand.AuthName)

	// 1. Exact scheme-name match takes precedence whenever wantName is present on the service contract.
	if wantName != "" {
		var literalMatches []fusedobject.AuthConfig
		for _, cfg := range auths {
			// Match exact contract scheme name alongside any specified canonical type and apiKey transport metadata.
			if cfg.Name == wantName && (wantType == "" || canonicalFusedAuthType(cfg) == wantType) && apiKeyMetadataMatches(cand, cfg) {
				literalMatches = append(literalMatches, cfg)
			}
		}
		// Return immediately when the literal scheme name matched on the contract.
		if len(literalMatches) > 0 {
			return literalMatches, nil
		}
		// Explicit (non-synthetic) scheme names must never fall back to type-only matching.
		if !cand.NameIsSynthetic {
			return nil, nil
		}
	}

	// 2. Type-based match (for omitted scheme names or compiler-synthesized default scheme names).
	if wantType == "" {
		return nil, nil
	}
	var typeMatches []fusedobject.AuthConfig
	for _, cfg := range auths {
		// Match canonical auth family plus any declared apiKey location/paramName constraints.
		if canonicalFusedAuthType(cfg) == wantType && apiKeyMetadataMatches(cand, cfg) {
			typeMatches = append(typeMatches, cfg)
		}
	}
	// Compiler-synthesized scheme names (`oauth2_0`, `bearer`, etc.) require an unambiguous match on the contract.
	if cand.NameIsSynthetic && len(typeMatches) > 1 {
		return nil, fmt.Errorf("service authPolicy scheme %q (type=%q) is ambiguous across %d service auth schemes; specify an explicit scheme name", wantName, wantType, len(typeMatches))
	}
	return typeMatches, nil
}

// apiKeyMetadataMatches checks optional apiKey location (`in`) and parameter name (`key_name`) constraints when specified on cand.
func apiKeyMetadataMatches(cand ManifestAuthPolicyCandidate, cfg fusedobject.AuthConfig) bool {
	// Skip parameter checks when the candidate did not constrain apiKey location or key name.
	if strings.TrimSpace(cand.Location) == "" && strings.TrimSpace(cand.KeyName) == "" {
		return true
	}
	// Enforce case-insensitive transport location (`header`, `query`, `cookie`) when both sides specify one.
	if strings.TrimSpace(cand.Location) != "" && strings.TrimSpace(cfg.Location) != "" &&
		!strings.EqualFold(strings.TrimSpace(cand.Location), strings.TrimSpace(cfg.Location)) {
		return false
	}
	// Enforce key name matching (case-insensitive for HTTP headers, exact for query/cookie parameters).
	if strings.TrimSpace(cand.KeyName) != "" && strings.TrimSpace(cfg.KeyName) != "" {
		if strings.EqualFold(strings.TrimSpace(cfg.Location), "header") {
			return strings.EqualFold(strings.TrimSpace(cand.KeyName), strings.TrimSpace(cfg.KeyName))
		}
		return strings.TrimSpace(cand.KeyName) == strings.TrimSpace(cfg.KeyName)
	}
	return true
}

// ValidateManifestAuthPolicyForScheme verifies that an already-selected `(authType, authName)` pair
// (such as a connect lifecycle session's provisional OAuth scheme) is permitted by policy.
func ValidateManifestAuthPolicyForScheme(
	auths fusedobject.AuthConfigs,
	requirements authrouting.Requirements,
	policy *ManifestOperationExecutionPolicy,
	selectedAuthType, selectedAuthName string,
) error {
	// Nothing to validate when no AuthPolicy restriction was declared on the service binding.
	if !policyHasAuthSelector(policy) {
		return nil
	}
	probe := map[string]any{}
	// Populate canonical selector probes from the active session's auth family and scheme name.
	if strings.TrimSpace(selectedAuthType) != "" {
		probe[credentialKeyFusedAuthType] = canonicalAuthConfigType(selectedAuthType, "")
	}
	if strings.TrimSpace(selectedAuthName) != "" {
		probe[credentialKeyFusedAuthName] = strings.TrimSpace(selectedAuthName)
	}
	_, _, err := applyManifestAuthPolicyWithRequirements(probe, auths, requirements, policy)
	return err
}

// applyManifestAuthPolicy verifies AuthPolicy compatibility, blocks conflicting caller selectors,
// and injects default fused_auth_type / fused_auth_name selectors when unambiguous.
func applyManifestAuthPolicy(
	credentials map[string]any,
	auths fusedobject.AuthConfigs,
	requirements authrouting.Requirements,
	policy *ManifestOperationExecutionPolicy,
) (map[string]any, error) {
	updated, _, err := applyManifestAuthPolicyWithRequirements(credentials, auths, requirements, policy)
	return updated, err
}

// applyManifestAuthPolicyWithRequirements enforces Manifest v2 AuthPolicy against service AuthConfigs,
// operation SecurityRequirements, and caller-supplied selectors, returning narrowed credentials and requirements.
func applyManifestAuthPolicyWithRequirements(
	credentials map[string]any,
	auths fusedobject.AuthConfigs,
	requirements authrouting.Requirements,
	policy *ManifestOperationExecutionPolicy,
) (map[string]any, authrouting.Requirements, error) {
	// Nothing to enforce when the service binding declared no AuthPolicy selector or error.
	if !policyHasAuthSelector(policy) {
		return credentials, nil, nil
	}
	allowedConfigs, err := ResolveManifestAuthPolicyConfigs(auths, requirements, policy)
	// Fail closed when AuthPolicy is malformed or incompatible with service/endpoint security contracts.
	if err != nil {
		return nil, nil, err
	}

	callerType := requestedAuthType(credentials)
	callerName := requestedAuthName(credentials)
	matching := allowedConfigs
	// Prevent caller selector.auth_type / selector.auth_name bypass by intersecting against policy-allowed schemes.
	if callerType != "" || callerName != "" {
		matching = make([]fusedobject.AuthConfig, 0, len(allowedConfigs))
		for _, cfg := range allowedConfigs {
			typeOK := callerType == "" || canonicalFusedAuthType(cfg) == callerType
			nameOK := callerName == "" || cfg.Name == callerName
			// Keep only policy-allowed schemes that also satisfy every caller-supplied selector dimension.
			if typeOK && nameOK {
				matching = append(matching, cfg)
			}
		}
		// Reject caller selectors that attempt to select a scheme outside the service's pinned AuthPolicy.
		if len(matching) == 0 {
			return nil, nil, fmt.Errorf("caller auth selector (type=%q, name=%q) conflicts with service authPolicy", callerType, callerName)
		}
	}

	filteredReqs := filterRequirementsToAllowedConfigs(requirements, matching)

	resolvedType := commonCanonicalAuthType(matching)
	resolvedName := ""
	// Pin the exact scheme name whenever policy (plus any compatible caller selector) identifies a single scheme.
	if len(matching) == 1 {
		resolvedName = matching[0].Name
	}

	needSetType := callerType == "" && resolvedType != ""
	needSetName := callerName == "" && resolvedName != ""
	// Avoid map allocation when neither auth selector dimension needs injection.
	if !needSetType && !needSetName {
		return credentials, filteredReqs, nil
	}
	out := make(map[string]any, len(credentials)+2)
	for k, v := range credentials {
		out[k] = v
	}
	// Populate canonical auth type when omitted by caller and shared across all surviving schemes.
	if needSetType {
		out[credentialKeyFusedAuthType] = resolvedType
	}
	// Populate concrete auth scheme name when omitted by caller and uniquely determined.
	if needSetName {
		out[credentialKeyFusedAuthName] = resolvedName
	}
	return out, filteredReqs, nil
}

// commonCanonicalAuthType returns the shared canonical auth family when every config in cfgs agrees, else "".
func commonCanonicalAuthType(cfgs []fusedobject.AuthConfig) string {
	// Empty slices establish no shared auth family.
	if len(cfgs) == 0 {
		return ""
	}
	first := canonicalFusedAuthType(cfgs[0])
	for i := 1; i < len(cfgs); i++ {
		// Multi-family OR allowlists (e.g. oauth2 OR apiKey) leave the type selector open across families.
		if canonicalFusedAuthType(cfgs[i]) != first {
			return ""
		}
	}
	return first
}

// filterRequirementsToAllowedConfigs prunes operation security alternatives so multi-scheme OR allowlists
// cannot fall back to unpermitted schemes during bucket secret or connection resolution.
func filterRequirementsToAllowedConfigs(requirements authrouting.Requirements, allowed []fusedobject.AuthConfig) authrouting.Requirements {
	// Preserve empty requirements slices untouched.
	if len(requirements) == 0 {
		return nil
	}
	allowedNames := make(map[string]struct{}, len(allowed))
	for _, cfg := range allowed {
		allowedNames[cfg.Name] = struct{}{}
	}
	// Synthesize explicit single-scheme OR alternatives when the endpoint permitted anonymous fallback
	// so pinning an AuthPolicy forces authenticated dispatch through the allowed schemes.
	if requirementsPermitAnonymous(requirements) {
		synth := make(authrouting.Requirements, 0, len(allowed))
		for _, cfg := range allowed {
			synth = append(synth, authrouting.Alternative{
				Schemes: []authrouting.Requirement{{Scheme: cfg.Name}},
			})
		}
		return synth
	}
	filtered := make(authrouting.Requirements, 0, len(requirements))
	for _, alt := range requirements {
		// Drop anonymous alternatives when a service AuthPolicy explicitly requires authentication.
		if len(alt.Schemes) == 0 {
			continue
		}
		allPermitted := true
		for _, s := range alt.Schemes {
			if _, ok := allowedNames[s.Scheme]; !ok {
				allPermitted = false
				break
			}
		}
		// Keep only OR-branches whose complete scheme tuple lies within the policy-permitted set.
		if allPermitted {
			copiedSchemes := append([]authrouting.Requirement(nil), alt.Schemes...)
			filtered = append(filtered, authrouting.Alternative{Schemes: copiedSchemes})
		}
	}
	return filtered
}

type manifestServiceBucketAuthorizer interface {
	authorizeManifestServiceBucket(ctx context.Context, identity auth.RuntimeIdentity, bucketRef string) error
}

// authorizeManifestServiceBucketBeforeReplay enforces live owner bucket.use authorization on a
// per-service Manifest v2 BucketRef before an idempotency-cache hit can replay prior responses.
func authorizeManifestServiceBucketBeforeReplay(
	ctx context.Context,
	identity auth.RuntimeIdentity,
	policy *ManifestOperationExecutionPolicy,
) error {
	// Skip when no per-service BucketRef is configured on this operation.
	if policy == nil || strings.TrimSpace(policy.BucketRef) == "" {
		return nil
	}
	// Explicit per-request unifiedAppBucket overrides already ran authorizeRuntimeBucketBeforeReplay.
	if selected, ok := ctx.Value(unifiedAppBucketKey{}).(unifiedAppBucket); ok && selected.appID == identity.AppID && selected.bucketID != nil {
		return nil
	}
	// Skip pre-replay check only in unit tests without a wired secret resolver or account identity.
	if globalSecretResolver == nil || identity.AccountID == uuid.Nil {
		return nil
	}
	authorizer, ok := globalSecretResolver.(manifestServiceBucketAuthorizer)
	// Fail closed if a custom resolver cannot verify per-service BucketRef authority.
	if !ok {
		return errors.New("service bucket authorization unavailable")
	}
	return authorizer.authorizeManifestServiceBucket(ctx, identity, policy.BucketRef)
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
