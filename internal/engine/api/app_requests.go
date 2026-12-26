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
	"slices"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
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

// validateOptionalAppRequestIdempotencyKey validates an optional bounded visible-ASCII
// idempotency key string across REST and MCP transports, returning raw key and SHA-256 hex digest.
func validateOptionalAppRequestIdempotencyKey(raw string) (string, string, *restExecutionError) {
	// Empty strings represent keyless invocations whose eligibility depends on entry policy.
	if raw == "" {
		return "", "", nil
	}
	// Enforce length and trim invariants so keys cannot alias through leading/trailing whitespace.
	if len(raw) > 256 || strings.TrimSpace(raw) != raw {
		return "", "", newRESTExecutionError(http.StatusBadRequest, "invalid_request", "a valid Idempotency-Key is required")
	}
	for _, ch := range raw {
		// Reject control characters and internal spaces so transport encodings stay unambiguous.
		if ch < 0x21 || ch > 0x7e {
			return "", "", newRESTExecutionError(http.StatusBadRequest, "invalid_request", "Idempotency-Key must contain visible ASCII characters")
		}
	}
	digest := sha256.Sum256([]byte(raw))
	return raw, hex.EncodeToString(digest[:]), nil
}

// parseOptionalAppRequestIdempotencyKey validates an optional bounded visible-ASCII
// Idempotency-Key header and returns its raw value and lowercase SHA-256 hex digest.
func parseOptionalAppRequestIdempotencyKey(request *http.Request) (string, string, *restExecutionError) {
	values := request.Header.Values("Idempotency-Key")
	// Omitted header means a keyless request; policy decides whether that is allowed.
	if len(values) == 0 {
		return "", "", nil
	}
	// Reject duplicate or explicitly empty headers before checking visible-ASCII bounds.
	if len(values) != 1 || len(values[0]) == 0 {
		return "", "", newRESTExecutionError(http.StatusBadRequest, "invalid_request", "a valid Idempotency-Key is required")
	}
	return validateOptionalAppRequestIdempotencyKey(values[0])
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
	return canonicaljson.SHA256Hex(struct {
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
	digest, err := canonicaljson.SHA256Hex(struct {
		Input  map[string]any `json:"input"`
		Output map[string]any `json:"output"`
	}{Input: inSchema, Output: outSchema})
	// Omit digest on unexpected schema serialization errors so callers handle absence explicitly.
	if err != nil {
		return ""
	}
	return "sha256:" + digest
}

// appRequestSelectorScope captures normalized environment, connected-user, auth-scheme,
// and resource routing selectors bound to one fenced request.
type appRequestSelectorScope struct {
	Environment string `json:"environment,omitempty"`
	EndUserRef  string `json:"end_user_ref,omitempty"`
	AuthType    string `json:"auth_type,omitempty"`
	AuthName    string `json:"auth_name,omitempty"`
	ResourceID  string `json:"resource_id,omitempty"`
}

// appRequestAuthScope records the originating principal's effective bucket, per-service BucketRef
// UUIDs, selector routing, and token-policy boundary inside fused_app_requests so replays verify scope consistency.
type appRequestAuthScope struct {
	BucketID          string                   `json:"bucket_id,omitempty"`
	EffectiveBucketID string                   `json:"effective_bucket_id,omitempty"`
	ServiceBucketIDs  []string                 `json:"service_bucket_ids,omitempty"`
	Selector          *appRequestSelectorScope `json:"selector,omitempty"`
	AllowAll          bool                     `json:"allow_all"`
	AllowedOperations []string                 `json:"allowed_operations,omitempty"`
	BindingMode       string                   `json:"binding_mode,omitempty"`
}

// resolveEffectiveAppRequestBucketID returns the effective runtime bucket UUID (explicit
// per-request override when present, otherwise the app family/version's default runtime bucket).
func (s *EngineGRPCServer) resolveEffectiveAppRequestBucketID(ctx context.Context, ac appRequestAdmissionContext) *uuid.UUID {
	// Prefer an explicit per-request bucket override when supplied by the caller.
	if ac.decoded.BucketID != nil && *ac.decoded.BucketID != uuid.Nil {
		id := *ac.decoded.BucketID
		return &id
	}
	// Use the preloaded app version runtime default bucket when present on admission context.
	if ac.scope != nil && ac.scope.BucketID != uuid.Nil {
		id := ac.scope.BucketID
		return &id
	}
	// Fall back to loading AppRuntime from the backing store when scope was not preloaded.
	if s != nil && s.store != nil && ac.identity.AppID != uuid.Nil {
		if rt, err := s.store.GetAppRuntime(ctx, ac.identity.AppID); err == nil && rt != nil && rt.BucketID != uuid.Nil {
			id := rt.BucketID
			return &id
		}
	}
	return nil
}

// resolveNormalizedAppRequestSelector canonicalizes REST selector fields and merges any
// MCP session connected-auth selectors so replays cannot cross credential/user scopes.
func resolveNormalizedAppRequestSelector(ctx context.Context, ac appRequestAdmissionContext) *appRequestSelectorScope {
	var out appRequestSelectorScope
	// Normalize explicit REST selector fields first when supplied on the request payload.
	if sel := ac.decoded.Selector; sel != nil {
		out.Environment = strings.ToLower(strings.TrimSpace(sel.Environment))
		out.EndUserRef = strings.TrimSpace(sel.EndUserRef)
		out.AuthType = authrouting.CanonicalType(sel.AuthType, "")
		out.AuthName = strings.TrimSpace(sel.AuthName)
		out.ResourceID = strings.ToLower(strings.TrimSpace(sel.ResourceID))
	}
	// Merge MCP handshake auth selectors (important for MCP function exports where decoded.Selector is nil).
	if mcpAuth := sandbox.MCPAuthContextFromContext(ctx); len(mcpAuth) > 0 {
		if out.EndUserRef == "" {
			if ref, _ := mcpAuth["fused_end_user_ref"].(string); strings.TrimSpace(ref) != "" {
				out.EndUserRef = strings.TrimSpace(ref)
			} else if legacyRef, _ := mcpAuth["end_user_ref"].(string); strings.TrimSpace(legacyRef) != "" {
				out.EndUserRef = strings.TrimSpace(legacyRef)
			}
		}
		if out.AuthType == "" {
			if rawType, _ := mcpAuth["fused_auth_type"].(string); strings.TrimSpace(rawType) != "" {
				out.AuthType = authrouting.CanonicalType(rawType, "")
			}
		}
		if out.AuthName == "" {
			if rawName, _ := mcpAuth["fused_auth_name"].(string); strings.TrimSpace(rawName) != "" {
				out.AuthName = strings.TrimSpace(rawName)
			}
		}
		if out.ResourceID == "" {
			if rawRes, _ := mcpAuth["fused_resource_id"].(string); strings.TrimSpace(rawRes) != "" {
				out.ResourceID = strings.ToLower(strings.TrimSpace(rawRes))
			}
		}
	}
	// Omit the selector object entirely when all normalized dimensions are empty.
	if out == (appRequestSelectorScope{}) {
		return nil
	}
	return &out
}

// appRequestSelectorsEqual compares two normalized selector scopes, treating nil and zero structs identically.
func appRequestSelectorsEqual(a, b *appRequestSelectorScope) bool {
	var left, right appRequestSelectorScope
	// Normalize nil pointers to empty structs so omitted and all-empty selectors compare equal.
	if a != nil {
		left = appRequestSelectorScope{
			Environment: strings.ToLower(strings.TrimSpace(a.Environment)),
			EndUserRef:  strings.TrimSpace(a.EndUserRef),
			AuthType:    authrouting.CanonicalType(a.AuthType, ""),
			AuthName:    strings.TrimSpace(a.AuthName),
			ResourceID:  strings.ToLower(strings.TrimSpace(a.ResourceID)),
		}
	}
	if b != nil {
		right = appRequestSelectorScope{
			Environment: strings.ToLower(strings.TrimSpace(b.Environment)),
			EndUserRef:  strings.TrimSpace(b.EndUserRef),
			AuthType:    authrouting.CanonicalType(b.AuthType, ""),
			AuthName:    strings.TrimSpace(b.AuthName),
			ResourceID:  strings.ToLower(strings.TrimSpace(b.ResourceID)),
		}
	}
	return left == right
}

// encodeAppRequestAuthScope captures the originating principal's explicit and effective
// runtime bucket, sorted per-service BucketRef UUIDs, normalized selector scope, and token policy.
func encodeAppRequestAuthScope(
	identity auth.RuntimeIdentity,
	explicitBucketID *uuid.UUID,
	effectiveBucketID *uuid.UUID,
	selector *appRequestSelectorScope,
	serviceBucketIDs ...string,
) (json.RawMessage, error) {
	scope := appRequestAuthScope{
		Selector:          selector,
		AllowAll:          identity.TokenPolicy.AllowAll,
		AllowedOperations: identity.TokenPolicy.AllowedOperations,
		BindingMode:       string(identity.BindingMode),
	}
	// Persist nonzero explicit bucket overrides separately from default family bucket resolution.
	if explicitBucketID != nil && *explicitBucketID != uuid.Nil {
		scope.BucketID = explicitBucketID.String()
	}
	// Persist the resolved effective bucket ID (explicit override or family default runtime bucket).
	if effectiveBucketID != nil && *effectiveBucketID != uuid.Nil {
		scope.EffectiveBucketID = effectiveBucketID.String()
	}
	// Persist sorted per-service Manifest v2 BucketRef UUIDs when no explicit per-request bucket override was supplied.
	if len(serviceBucketIDs) > 0 {
		scope.ServiceBucketIDs = canonicaljson.NormalizeSortedUniqueStrings(serviceBucketIDs)
	}
	return json.Marshal(scope)
}

// resolveAndAuthorizeEntryServiceBuckets resolves every distinct non-empty Manifest v2 per-service
// BucketRef reachable by ac.resolvedEntry.AllowedOperationPins (when ac.decoded.BucketID == nil),
// enforcing live owner bucket.use authorization and returning sorted canonical bucket UUID strings.
func (s *EngineGRPCServer) resolveAndAuthorizeEntryServiceBuckets(
	ctx context.Context,
	ac appRequestAdmissionContext,
) ([]string, *restExecutionError) {
	// Explicit caller-supplied per-request bucket overrides supersede per-service Manifest v2 BucketRef defaults.
	if ac.decoded.BucketID != nil && *ac.decoded.BucketID != uuid.Nil {
		return nil, nil
	}
	// Guard missing entry descriptors defensively.
	if ac.resolvedEntry == nil || len(ac.resolvedEntry.AllowedOperationPins) == 0 {
		return nil, nil
	}
	meta := ensureManifestOperationMeta(ac.resolvedEntry.CacheMeta, ac.bundle)
	// Fast-return with zero DB queries when the manifest declares no per-operation metadata.
	if len(meta) == 0 {
		return nil, nil
	}
	seenRefs := make(map[string]struct{})
	var rawRefs []string
	for _, pin := range ac.resolvedEntry.AllowedOperationPins {
		ref := manifestServiceBucketRefForBinding(meta, pin)
		// Skip operations that inherit the app family's default runtime bucket.
		if ref == "" {
			continue
		}
		// Deduplicate shared BucketRefs across multiple pinned operations so each bucket is authorized once.
		if _, dup := seenRefs[ref]; !dup {
			seenRefs[ref] = struct{}{}
			rawRefs = append(rawRefs, ref)
		}
	}
	// Fast-return when none of this entry's pinned operations reference a per-service BucketRef.
	if len(rawRefs) == 0 {
		return nil, nil
	}
	resolvedIDs := make([]string, 0, len(rawRefs))
	for _, ref := range rawRefs {
		bucketID, err := sandbox.ResolveAndAuthorizeManifestBucketRef(
			ctx, s.store, ac.identity.AccountID, ac.identity.AppFamilyID, ac.identity.AppID, ac.identity.TokenID, ref, false,
		)
		// Map missing bucket or revoked owner bucket.use permission to 403 Forbidden.
		if errors.Is(err, sandbox.ErrManifestServiceBucketDenied) {
			return nil, newRESTExecutionError(http.StatusForbidden, "bucket_selection_denied", "runtime bucket selection is not permitted")
		}
		// Map RBAC/bucket storage failures to 503 Service Unavailable fail-closed.
		if err != nil || bucketID == uuid.Nil {
			return nil, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "runtime bucket authorization is unavailable")
		}
		resolvedIDs = append(resolvedIDs, bucketID.String())
	}
	return canonicaljson.NormalizeSortedUniqueStrings(resolvedIDs), nil
}

// authorizeServiceAppRequestBucket verifies live owner bucket.use permission for a recorded per-service bucket UUID.
func (s *EngineGRPCServer) authorizeServiceAppRequestBucket(
	ctx context.Context,
	accountID, appFamilyID, appID, bucketID uuid.UUID,
) *restExecutionError {
	// Skip when no backing store or concrete bucket UUID is present.
	if s == nil || s.store == nil || bucketID == uuid.Nil {
		return nil
	}
	_, err := sandbox.ResolveAndAuthorizeManifestBucketRef(ctx, s.store, accountID, appFamilyID, appID, uuid.Nil, bucketID.String(), false)
	// Map revoked owner bucket.use permission onto 403 Forbidden before replaying any cached response.
	if errors.Is(err, sandbox.ErrManifestServiceBucketDenied) {
		return newRESTExecutionError(http.StatusForbidden, "bucket_selection_denied", "runtime bucket selection is not permitted")
	}
	// Fail closed with 503 on storage errors during RBAC re-verification.
	if err != nil {
		return newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "runtime bucket authorization is unavailable")
	}
	return nil
}

// appRequestAdmissionContext holds resolved inputs for executing a unified app request with fencing.
type appRequestAdmissionContext struct {
	ctx            context.Context
	transport      string
	rawBearerToken string
	scope          *store.AppRuntime
	identity       auth.RuntimeIdentity
	bundle         *store.UnifiedAppBundle
	resolvedEntry  *resolvedUnifiedAppEntry
	decoded        restExecutionRequest
	canonical      []byte
	rawKey         string
	keyHash        string
	wait           time.Duration
	waitRequested  bool
}

// requestContext returns the HTTP request context when present, falling back to transport-neutral ctx.
func (ac appRequestAdmissionContext) requestContext(request *http.Request) context.Context {
	// Prefer the live HTTP request context on REST calls.
	if request != nil {
		return request.Context()
	}
	// Use the explicit context supplied by non-HTTP transports such as MCP.
	if ac.ctx != nil {
		return ac.ctx
	}
	return context.Background()
}

// effectiveTransport returns the configured execution transport label, defaulting to REST.
func (ac appRequestAdmissionContext) effectiveTransport() string {
	// Preserve explicit MCP or custom transport attribution when set.
	if ac.transport != "" {
		return ac.transport
	}
	return models.EngineExecutionTransportREST
}

// appVersion returns the resolved app version string from scope or RuntimeIdentity.
func (ac appRequestAdmissionContext) appVersion() string {
	// Prefer the loaded AppRuntime version when available.
	if ac.scope != nil && ac.scope.Version != "" {
		return ac.scope.Version
	}
	return ac.identity.AppVersion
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
	ctx := ac.requestContext(request)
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
	existing, err := reqStore.GetAppRequestByIdentity(ctx, store.AppRequestIdentity{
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
	effectiveBucketID := s.resolveEffectiveAppRequestBucketID(ctx, ac)
	serviceBucketIDs, reqErr := s.resolveAndAuthorizeEntryServiceBuckets(ctx, ac)
	// Reject admission before creating a fence row when any per-service BucketRef is missing or lacks owner bucket.use.
	if reqErr != nil {
		return true, capabilityExecutionEnvelope{}, reqErr
	}
	normalizedSelector := resolveNormalizedAppRequestSelector(ctx, ac)
	authScopeJSON, err := encodeAppRequestAuthScope(ac.identity, ac.decoded.BucketID, effectiveBucketID, normalizedSelector, serviceBucketIDs...)
	// Fail closed rather than reserving a fence with corrupt or empty auth scope metadata.
	if err != nil {
		return true, capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "failed to encode app request auth scope")
	}
	// Build fence row and optional initial ExecutionResult for function entries inside one tx.
	executionKind := ac.resolvedEntry.EntryKind
	if executionKind != "native" {
		executionKind = "function"
	}
	appVersion := ac.appVersion()
	fence := store.AppRequest{
		ID:                   uuid.New(),
		AccountID:            ac.identity.AccountID,
		AppFamilyID:          ac.identity.AppFamilyID,
		PublicOperation:      ac.resolvedEntry.PublicPath,
		CallerPrincipalID:    ac.identity.PrincipalID,
		IdempotencyKeyHash:   ac.keyHash,
		RequestFingerprint:   fingerprint,
		OriginalAppID:        ac.identity.AppID,
		OriginalAppVersion:   appVersion,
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
			AppVersion:         appVersion,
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
	reserved, created, err := reqStore.ReserveAppRequest(ctx, fence, initialResult)
	if err != nil {
		return true, capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "app request reservation failed")
	}
	// Lost a concurrent admission race: transaction is already closed, zero worker slots held.
	if !created {
		res, reqErr := s.serveExistingAppRequest(writer, request, reqStore, reserved, ac, fingerprint, schemaDigest)
		return true, res, reqErr
	}
	res, reqErr := s.runWinningAppRequest(ctx, reqStore, reserved, ac, initialResult, initialHandle)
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
	transport := ac.effectiveTransport()
	appVersion := ac.appVersion()
	// Dispatch native entries through the zero-JS path and function entries through the worker runtime.
	// Pass an empty SDK idempotency key to executeNativeUnifiedAppEntry because fused_app_requests is
	// the authoritative principal-, operation-, and auth-scoped fence (and reconciliation owner) for
	// Unified Apps; double-recording in SDK-scoped fused_engine_idempotency_keys would leak across
	// principals and remain stuck pending after operator allow_retry reconciliation.
	if reserved.ExecutionKind == "native" {
		env, runErr = s.executeNativeUnifiedAppEntry(ctx, ac.identity, appVersion, ac.resolvedEntry, ac.decoded, ac.canonical, "", transport)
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
			transport:          transport,
			identity:           ac.identity,
			version:            appVersion,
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
	ctx := ac.requestContext(request)
	// Step 1: Re-authorize principal, live operation allowlist, recorded auth scope (including
	// effective default bucket and selector scope), and service status BEFORE comparing request
	// fingerprints so cross-scope callers always receive 403 without a fingerprint oracle.
	if existing.CallerPrincipalID != ac.identity.PrincipalID || !ac.identity.AllowsOperation(existing.PublicOperation) {
		return capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusForbidden, "operation_not_allowed", "caller is not authorized for this request")
	}
	boundBucket, reqErr := s.checkAppRequestAuthScope(ctx, existing, ac)
	if reqErr != nil {
		return capabilityExecutionEnvelope{}, reqErr
	}
	effectiveFingerprint := fingerprint
	// Across a promotion (v1 -> v2), normalize against the original version's schema defaults
	// (or canonical raw input if unavailable) before declaring a fingerprint conflict.
	if existing.OriginalAppID != ac.identity.AppID {
		var origInSchema map[string]any
		if inSchema, _, ok := s.resolveOriginalEntrySchemas(ctx, existing); ok {
			origInSchema = inSchema
		}
		if origFP, fpErr := computeAppRequestFingerprint(ac.resolvedEntry.PublicPath, ac.decoded, origInSchema); fpErr == nil {
			effectiveFingerprint = origFP
		}
	}
	// Step 2: Reject different logical request bodies without leaking prior inputs.
	if existing.RequestFingerprint != effectiveFingerprint {
		return capabilityExecutionEnvelope{}, newRESTExecutionErrorWithDetails(http.StatusConflict, "idempotency_conflict",
			"This idempotency key was already used for a different request. Fused rejected this request before calling the provider.",
			map[string]any{"provider_execution": "not_started"})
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
	var rawToken string
	// Extract the bearer token from the HTTP request when present, or from transport-neutral context.
	if request != nil {
		rawToken, _ = restBearerToken(request)
	} else {
		rawToken = ac.rawBearerToken
	}
	reauthorize := func(reauthCtx context.Context, latest *store.AppRequest) *restExecutionError {
		return s.reauthorizeAppRequestReplay(reauthCtx, ac.identity, latest, boundBucket, rawToken)
	}
	return s.waitForAppRequest(writer, ctx, reqStore, existing, ac.identity, ac.waitRequested, waitBudget, reauthorize)
}

// authorizeDefaultAppRequestBucket verifies live owner bucket.use permission for an app family's
// effective default bucket when supported by the configured store.
func (s *EngineGRPCServer) authorizeDefaultAppRequestBucket(ctx context.Context, accountID, appFamilyID, bucketID uuid.UUID) *restExecutionError {
	// Skip when no backing store or concrete bucket UUID is present.
	if s == nil || s.store == nil || bucketID == uuid.Nil {
		return nil
	}
	authorizer, ok := s.store.(store.AppRequestDefaultBucketAuthorizer)
	// Unit-test stubs that do not implement default-bucket RBAC lookups remain non-blocking.
	if !ok {
		return nil
	}
	allowed, err := authorizer.AuthorizeAppFamilyEffectiveBucket(ctx, accountID, appFamilyID, bucketID)
	// Fail closed on storage errors rather than assuming bucket authority survived an outage.
	if err != nil {
		return newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "runtime bucket authorization is unavailable")
	}
	// Reject replay with 403 when access to the family's default bucket was revoked or deleted.
	if !allowed {
		return newRESTExecutionError(http.StatusForbidden, "bucket_selection_denied", "runtime bucket selection is not permitted")
	}
	return nil
}

// checkAppRequestAuthScope validates recorded AuthScopeJSON (failing closed when
// empty or malformed), checks explicit/effective bucket, selector, policy, and binding-mode
// consistency, enforces live bucket authorization, and rejects replay if a service is disabled.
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
	currentEffective := s.resolveEffectiveAppRequestBucketID(ctx, ac)
	// Reject retries when the family's effective default bucket changed across versions or overrides.
	if recorded.EffectiveBucketID != "" && currentEffective != nil && recorded.EffectiveBucketID != currentEffective.String() {
		return nil, newRESTExecutionError(http.StatusForbidden, "access_denied", "idempotency key auth scope does not match effective runtime bucket")
	}
	currentSelector := resolveNormalizedAppRequestSelector(ctx, ac)
	// Reject retries whose normalized environment, user, auth, or resource selector changed.
	if !appRequestSelectorsEqual(recorded.Selector, currentSelector) {
		return nil, newRESTExecutionError(http.StatusForbidden, "access_denied", "idempotency key auth scope does not match request selector")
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
	// Enforce live bucket authorization whenever an explicit bucket override is bound to the fence.
	if recorded.BucketID != "" {
		parsed, err := uuid.Parse(recorded.BucketID)
		if err != nil || parsed == uuid.Nil {
			return nil, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "recorded bucket scope is invalid")
		}
		boundBucket = &parsed
		if reqErr := s.authorizeRuntimeBucket(ctx, capabilityRunSpec{identity: ac.identity, bucketID: boundBucket}); reqErr != nil {
			return nil, reqErr
		}
	} else {
		appFamilyID := existing.AppFamilyID
		// Fall back to the live RuntimeIdentity family UUID if legacy fence rows omitted AppFamilyID.
		if appFamilyID == uuid.Nil {
			appFamilyID = ac.identity.AppFamilyID
		}
		// Re-verify live owner bucket.use authority on the family's default runtime bucket when recorded.
		if recorded.EffectiveBucketID != "" {
			parsedDefault, err := uuid.Parse(recorded.EffectiveBucketID)
			if err != nil || parsedDefault == uuid.Nil {
				return nil, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "recorded effective bucket scope is invalid")
			}
			if reqErr := s.authorizeDefaultAppRequestBucket(ctx, ac.identity.AccountID, appFamilyID, parsedDefault); reqErr != nil {
				return nil, reqErr
			}
		}
		// Resolve and authorize current entry per-service BucketRefs BEFORE serving any cached replay.
		currentServiceBuckets, svcReqErr := s.resolveAndAuthorizeEntryServiceBuckets(ctx, ac)
		if svcReqErr != nil {
			return nil, svcReqErr
		}
		// Reject replay across buckets when a promoted version changed, added, or removed a service's BucketRef.
		if !slices.Equal(canonicaljson.NormalizeSortedUniqueStrings(recorded.ServiceBucketIDs), currentServiceBuckets) {
			return nil, newRESTExecutionError(http.StatusForbidden, "access_denied", "idempotency key auth scope does not match service runtime buckets")
		}
		// Re-verify live owner bucket.use permission on every per-service bucket UUID bound to the recorded fence.
		for _, rawSvcBucket := range recorded.ServiceBucketIDs {
			parsedSvcBucket, parseErr := uuid.Parse(rawSvcBucket)
			// Fail closed with 503 if a persisted per-service bucket UUID in the fence record is corrupted.
			if parseErr != nil || parsedSvcBucket == uuid.Nil {
				return nil, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "recorded service bucket scope is invalid")
			}
			// Re-verify live owner bucket.use permission before serving any cached replay for this service bucket.
			if reqErr := s.authorizeServiceAppRequestBucket(ctx, ac.identity.AccountID, appFamilyID, ac.identity.AppID, parsedSvcBucket); reqErr != nil {
				return nil, reqErr
			}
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
// and bound explicit or default bucket authority right before waitForAppRequest returns.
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
		return nil
	}
	// Re-check live default and per-service BucketRef authority on non-override fences before returning to waiters.
	if len(latest.AuthScopeJSON) > 0 {
		var recorded appRequestAuthScope
		if json.Unmarshal(latest.AuthScopeJSON, &recorded) == nil && recorded.BucketID == "" {
			// Re-verify the family default runtime bucket when recorded on the fence.
			if recorded.EffectiveBucketID != "" {
				if parsedDefault, err := uuid.Parse(recorded.EffectiveBucketID); err == nil && parsedDefault != uuid.Nil {
					if reqErr := s.authorizeDefaultAppRequestBucket(ctx, liveIdentity.AccountID, latest.AppFamilyID, parsedDefault); reqErr != nil {
						return reqErr
					}
				}
			}
			// Re-verify every per-service Manifest v2 BucketRef UUID recorded on the fence.
			for _, rawSvcBucket := range recorded.ServiceBucketIDs {
				parsedSvcBucket, parseErr := uuid.Parse(rawSvcBucket)
				// Fail closed if persisted service bucket scope metadata is corrupt.
				if parseErr != nil || parsedSvcBucket == uuid.Nil {
					return newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "recorded service bucket scope is invalid")
				}
				if reqErr := s.authorizeServiceAppRequestBucket(ctx, liveIdentity.AccountID, latest.AppFamilyID, liveIdentity.AppID, parsedSvcBucket); reqErr != nil {
					return reqErr
				}
			}
		}
	}
	return nil
}

// hydrateReconciledExecutionEnvelope ensures an operator-recorded 2xx JSON payload
// forms a valid capabilityExecutionEnvelope even for native entries where ExecutionID is nil.
func hydrateReconciledExecutionEnvelope(req *store.AppRequest, body json.RawMessage) (capabilityExecutionEnvelope, bool) {
	// Require a non-empty valid JSON body before constructing a replayable envelope.
	if len(bytes.TrimSpace(body)) == 0 || !json.Valid(body) {
		return capabilityExecutionEnvelope{}, false
	}
	fallbackExecID := req.ID
	// Prefer the linked execution result ID whenever the fenced request created one.
	if req.ExecutionID != nil && *req.ExecutionID != uuid.Nil {
		fallbackExecID = *req.ExecutionID
	}
	var env capabilityExecutionEnvelope
	// Detect whether the operator provided an execution envelope object vs raw operation output JSON.
	if json.Unmarshal(body, &env) == nil && (env.ExecutionID != uuid.Nil || env.Operation != "" || env.Status != "" || len(env.Output) > 0 || env.Error != nil) {
		if env.ExecutionID == uuid.Nil {
			env.ExecutionID = fallbackExecID
		}
		if env.Operation == "" {
			env.Operation = req.PublicOperation
		}
		if env.AppID == uuid.Nil {
			env.AppID = req.OriginalAppID
		}
		if env.AppFamilyID == uuid.Nil {
			env.AppFamilyID = req.AppFamilyID
		}
		if env.Version == "" {
			env.Version = req.OriginalAppVersion
		}
		if env.Status == "" {
			env.Status = "succeeded"
		}
		if env.Mode == "" {
			env.Mode = "live"
		}
		if env.CreatedAt.IsZero() {
			env.CreatedAt = req.CreatedAt
		}
		env.ReadHandle = ""
		return env, true
	}
	// Wrap raw JSON output payloads (e.g. {"ok":true}) into a canonical succeeded envelope.
	return capabilityExecutionEnvelope{
		Operation:   req.PublicOperation,
		ExecutionID: fallbackExecID,
		AppID:       req.OriginalAppID,
		AppFamilyID: req.AppFamilyID,
		Version:     req.OriginalAppVersion,
		Status:      "succeeded",
		Mode:        "live",
		Output:      append(json.RawMessage(nil), body...),
		CreatedAt:   req.CreatedAt,
	}, true
}

// evaluateAppRequestState maps terminal and unresolved rows to immediate HTTP outcomes.
func evaluateAppRequestState(writer http.ResponseWriter, req *store.AppRequest) (capabilityExecutionEnvelope, bool, *restExecutionError) {
	switch req.Status {
	case "succeeded", "failed":
		// Attach replay header only when serving an HTTP ResponseWriter directly.
		if writer != nil {
			writer.Header().Set("Idempotency-Replayed", "true")
		}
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
	case "reconciled":
		// Attach replay header only when serving an HTTP ResponseWriter directly.
		if writer != nil {
			writer.Header().Set("Idempotency-Replayed", "true")
		}
		// Honor operator-recorded error outcomes (>=400) deterministically without emitting 502.
		if req.ResponseStatus != nil && *req.ResponseStatus >= 400 {
			code := req.ErrorCode
			if code == "" {
				code = "idempotency_reconciled_closed"
			}
			msg := req.ErrorMessage
			if msg == "" {
				msg = "request fence was closed by operator reconciliation"
			}
			return capabilityExecutionEnvelope{}, true, newRESTExecutionError(*req.ResponseStatus, code, msg)
		}
		// Replay operator-recorded 2xx response payloads as canonical execution envelopes.
		if env, ok := hydrateReconciledExecutionEnvelope(req, req.ResponseBody); ok {
			return env, true, nil
		}
		// Defensive guard for in-flight waiters or historical reconciled rows without a recorded body:
		// return a deterministic 409 conflict rather than falling through to a bogus 502 Bad Gateway.
		if req.ErrorCode == store.AppRequestReconciledAllowRetryCode {
			return capabilityExecutionEnvelope{}, true, newRESTExecutionError(http.StatusConflict, "idempotency_reconciled_retryable",
				"This request fence was reconciled by an operator; retry the request to start a fresh execution.")
		}
		code := req.ErrorCode
		if code == "" {
			code = "idempotency_reconciled_closed"
		}
		msg := req.ErrorMessage
		if msg == "" {
			msg = "request fence was reconciled by an operator without a replayable response"
		}
		return capabilityExecutionEnvelope{}, true, newRESTExecutionError(http.StatusConflict, code, msg)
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
	if writer != nil {
		writer.Header().Set("Retry-After", "1")
	}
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
			Note           string          `json:"note"`
			Disposition    string          `json:"disposition"`
			ResponseStatus *int            `json:"response_status"`
			ResponseBody   json.RawMessage `json:"response_body"`
			ErrorCode      string          `json:"error_code"`
			ErrorMessage   string          `json:"error_message"`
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
			AccountID:      actor.AccountID,
			AppFamilyID:    familyID,
			RequestID:      requestID,
			SubjectID:      actor.SubjectID,
			CredentialID:   actor.CredentialID,
			Note:           strings.TrimSpace(body.Note),
			Disposition:    strings.TrimSpace(body.Disposition),
			ResponseStatus: body.ResponseStatus,
			ResponseBody:   body.ResponseBody,
			ErrorCode:      strings.TrimSpace(body.ErrorCode),
			ErrorMessage:   strings.TrimSpace(body.ErrorMessage),
			TraceID:        span.SpanContext().TraceID().String(),
		})
		if errors.Is(err, store.ErrExecutionResultInvalid) || errors.Is(err, store.ErrAppRequestResponseTooLarge) {
			writeRESTExecutionError(w, newRESTExecutionError(http.StatusBadRequest, "invalid_request", "reconciliation disposition or outcome payload is invalid"))
			return
		}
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
