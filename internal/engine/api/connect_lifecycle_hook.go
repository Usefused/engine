package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/connectauth"
	"github.com/Usefused/engine/internal/engine/connectresource"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/retrypolicy"
	"github.com/Usefused/engine/internal/shared/strictjson"
	"github.com/google/uuid"
)

const (
	connectHookTimeout          = 15 * time.Second
	maxConnectHookCalls         = 8
	maxConnectHookResponseBytes = 2 << 20
	maxConnectHookResources     = 100
	maxConnectHookReasonBytes   = 256
	maxConnectHookIDBytes       = 256
	maxConnectHookNameBytes     = 256
	maxConnectHookTypeBytes     = 128
	maxConnectHookMetaBytes     = 16 << 10
	maxConnectHookScopes        = 64
)

// ConnectHookRequest supplies verified session state and the Go-only provisional
// OAuth token to a connect lifecycle hook runner.
type ConnectHookRequest struct {
	Session     *store.ConnectSession
	ServiceMeta *fusedobject.ServiceMetadata
	Verifier    ServiceVerifier
	Token       oauthTokenResponse
}

// ConnectHookRunner executes a pinned Manifest v2 connect lifecycle hook using
// a provisional OAuth access token that never enters the JavaScript sandbox.
type ConnectHookRunner interface {
	RunConnectHook(ctx context.Context, req ConnectHookRequest) (callbackResourcePlan, error)
}

// ConnectCallbackOption configures optional runtime behavior on ConnectCallbackHandler
// without breaking existing handler or test call sites.
type ConnectCallbackOption func(*connectCallbackConfig)

type connectCallbackConfig struct {
	hookRunner ConnectHookRunner
}

// WithConnectHookRunner wires the Unified App connect lifecycle executor into ConnectCallbackHandler.
func WithConnectHookRunner(runner ConnectHookRunner) ConnectCallbackOption {
	return func(cfg *connectCallbackConfig) {
		cfg.hookRunner = runner
	}
}

// applyConnectCallbackOptions materializes optional callback hooks into one immutable config value.
func applyConnectCallbackOptions(opts []ConnectCallbackOption) connectCallbackConfig {
	var cfg connectCallbackConfig
	for _, opt := range opts {
		// Ignore nil options so callers may conditionally pass hook wiring without branching.
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

// resolveConnectLifecycleBinding validates an optional Unified App family ID at connect start
// and pins the promoted app version and Manifest v2 connect hook entry onto the session call.
func resolveConnectLifecycleBinding(ctx context.Context, s store.Store, call connectAdminCall, rawFamilyID string) (connectAdminCall, error) {
	trimmed := strings.TrimSpace(rawFamilyID)
	// Standalone workspace connections omit app_family_id and keep standard discovery behavior.
	if trimmed == "" {
		return call, nil
	}
	familyID, err := uuid.Parse(trimmed)
	// Reject malformed or nil family UUIDs before performing any authorization or bundle lookup.
	if err != nil || familyID == uuid.Nil {
		return call, connectRuntimeHTTPError{status: http.StatusBadRequest, code: "invalid_connect_app_family_id", message: "app_family_id must be a valid UUID"}
	}
	actor, ok := accesscontrol.ActorFromContext(ctx)
	// Family binding requires the authenticated control-plane actor established by the route.
	if !ok {
		return call, connectRuntimeHTTPError{status: http.StatusUnauthorized, code: "connect_authentication_required", message: "authentication is required"}
	}
	family, err := s.GetAppFamily(ctx, familyID)
	// Hide missing, cross-account, and non-Unified-App families behind one unavailable error to prevent enumeration.
	if err != nil || family == nil || family.AccountID != actor.AccountID || family.Kind != store.AppKindUnifiedApp {
		return call, connectRuntimeHTTPError{status: http.StatusForbidden, code: "connect_app_family_unavailable", message: "unified app family is unavailable"}
	}
	authz := accesscontrol.SnapshotAuthorizer{}
	appRead := accesscontrol.Requirement{
		Permission: accesscontrol.PermissionAppUnifiedAppRead,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: familyID},
	}
	hasAppRead := authz.CheckAll(ctx, actor, appRead) == nil
	app, rt, err := verifyConnectHookDeploymentAuthority(ctx, s, familyID, uuid.Nil)
	// Hide promotion and runtime state behind 403 when the caller lacks family-scoped read authority.
	if err != nil {
		if !hasAppRead {
			return call, connectRuntimeHTTPError{status: http.StatusForbidden, code: "connect_app_family_unavailable", message: "unified app family is unavailable"}
		}
		return call, err
	}
	// Guard against cross-account references before binding a promoted version.
	if app.AccountID != actor.AccountID {
		return call, connectRuntimeHTTPError{status: http.StatusForbidden, code: "connect_app_family_unavailable", message: "unified app family is unavailable"}
	}
	if err := authorizeConnectLifecycleFamily(ctx, actor, familyID, call.bucketID, rt.BucketID); err != nil {
		return call, err
	}
	targetAppID := app.AppID
	_, manifest, found, reqErr := findVerifiedUnifiedAppBundleFromStore(ctx, s, targetAppID)
	// Abort if the promoted version's bundle is absent or fails source/digest verification.
	if reqErr != nil || !found || manifest == nil {
		return call, connectRuntimeHTTPError{status: http.StatusConflict, code: "connect_lifecycle_hook_unavailable", message: "unified app bundle is unavailable"}
	}
	binding, err := findUniqueConnectLifecycleBinding(manifest, call.serviceID)
	// Missing or ambiguous connect hooks fail start admission before the browser handoff begins.
	if err != nil {
		return call, err
	}
	familyCopy := familyID
	appCopy := targetAppID
	call.appFamilyID = &familyCopy
	call.appID = &appCopy
	call.connectHookEntryID = binding.HandlerEntryID
	return call, nil
}

// authorizeConnectLifecycleFamily permits actors with family-scoped Unified App read,
// or bucket-scoped connection management strictly when the family runtime owns that bucket.
func authorizeConnectLifecycleFamily(ctx context.Context, actor accesscontrol.Actor, familyID, callBucketID, runtimeBucketID uuid.UUID) error {
	authz := accesscontrol.SnapshotAuthorizer{}
	appRead := accesscontrol.Requirement{
		Permission: accesscontrol.PermissionAppUnifiedAppRead,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: familyID},
	}
	// Family-scoped Unified App readers may initiate connect discovery for that family.
	if authz.CheckAll(ctx, actor, appRead) == nil {
		return nil
	}
	// Permit bucket-scoped connection management only for the bucket that owns the app runtime
	// so managers of bucket A cannot probe or bind a family belonging to bucket B.
	if runtimeBucketID != uuid.Nil && runtimeBucketID == callBucketID {
		connManage := accesscontrol.Requirement{
			Permission: accesscontrol.PermissionConnectionManage,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: callBucketID},
		}
		if authz.CheckAll(ctx, actor, connManage) == nil {
			return nil
		}
	}
	return connectRuntimeHTTPError{status: http.StatusForbidden, code: "connect_app_family_unavailable", message: "unified app family is unavailable"}
}

// findUniqueConnectLifecycleBinding locates the sole Manifest v2 connect lifecycle binding
// whose resolved service alias pins serviceID.
func findUniqueConnectLifecycleBinding(manifest *UnifiedAppManifestV2, serviceID uuid.UUID) (ManifestV2LifecycleBinding, error) {
	serviceIDsByLocal := make(map[string]string, len(manifest.Services))
	for _, svc := range manifest.Services {
		serviceIDsByLocal[svc.LocalID] = svc.ServiceID
	}
	wantServiceID := serviceID.String()
	var matched *ManifestV2LifecycleBinding
	for i := range manifest.Lifecycle {
		lc := &manifest.Lifecycle[i]
		// Only connect-phase bindings participate in OAuth callback discovery.
		if lc.Phase != "connect" {
			continue
		}
		// Skip bindings targeting a different service ID.
		if !strings.EqualFold(serviceIDsByLocal[lc.ServiceLocalID], wantServiceID) {
			continue
		}
		// Multiple connect hooks for the same service would make callback routing ambiguous.
		if matched != nil {
			return ManifestV2LifecycleBinding{}, connectRuntimeHTTPError{status: http.StatusBadRequest, code: "connect_lifecycle_hook_ambiguous", message: "multiple connect lifecycle hooks match this service"}
		}
		matched = lc
	}
	// Fail explicitly when the app version does not declare a connect hook for the target service.
	if matched == nil || findManifestV2Entry(manifest, matched.HandlerEntryID) == nil {
		return ManifestV2LifecycleBinding{}, connectRuntimeHTTPError{status: http.StatusBadRequest, code: "connect_lifecycle_hook_unavailable", message: "unified app has no connect lifecycle hook for this service"}
	}
	return *matched, nil
}

// RunConnectHook re-verifies pinned deployment authority and executes the Manifest v2 connect
// handler inside the confined QuickJS worker with a Go-only provisional OAuth access token.
func (s *EngineGRPCServer) RunConnectHook(ctx context.Context, req ConnectHookRequest) (callbackResourcePlan, error) {
	plan := callbackResourcePlan{validationStatus: "hook_failed"}
	// Enforce a bounded hook wall-time independent of the parent HTTP server timeout.
	hookCtx, cancel := context.WithTimeout(ctx, connectHookTimeout)
	defer cancel()
	session := req.Session
	// Guard against misrouted calls lacking the immutable app and entry pins.
	if session == nil || session.AppFamilyID == nil || session.AppID == nil || strings.TrimSpace(session.ConnectHookEntryID) == "" {
		return plan, connectRuntimeHTTPError{status: http.StatusBadRequest, code: "connect_hook_invalid_session", message: "connect hook session binding is incomplete"}
	}
	// Re-check promotion pointer and runtime activity so authority changes during the browser hop fail closed.
	app, _, err := verifyConnectHookDeploymentAuthority(hookCtx, s.store, *session.AppFamilyID, *session.AppID)
	// Record authority drift distinctly from hook execution failures for operator audit visibility.
	if err != nil {
		plan.validationStatus = "hook_authority_changed"
		return plan, err
	}
	bundle, manifest, found, reqErr := findVerifiedUnifiedAppBundleFromStore(hookCtx, s.store, *session.AppID)
	// Missing or tampered bundles abort callback discovery without persisting tokens.
	if reqErr != nil || !found || manifest == nil {
		return plan, connectRuntimeHTTPError{status: http.StatusServiceUnavailable, code: "connect_hook_bundle_unavailable", message: "connect lifecycle hook bundle is unavailable"}
	}
	binding, err := findPinnedConnectLifecycleBinding(manifest, session.ServiceID, session.ConnectHookEntryID)
	// Abort if the manifest no longer matches the session's pinned hook entry.
	if err != nil {
		return plan, err
	}
	allowedOps, err := resolveConnectHookAllowedOperations(hookCtx, manifest, binding, session, req.ServiceMeta, req.Verifier)
	// Abort before launching QuickJS if any granted operation pin cannot be verified.
	if err != nil {
		return plan, err
	}
	inputJSON, err := buildConnectHookInput(session, req.Token)
	// Stop before launching QuickJS if credential-free input marshaling fails.
	if err != nil {
		return plan, connectRuntimeHTTPError{status: http.StatusInternalServerError, code: "connect_hook_input_invalid", message: "connect lifecycle hook input is invalid"}
	}
	controls, err := sandbox.NewCapabilityDeterminism()
	// Fail closed when replay/sandbox entropy controls cannot be initialized.
	if err != nil {
		return plan, connectRuntimeHTTPError{status: http.StatusServiceUnavailable, code: "connect_hook_unavailable", message: "connect lifecycle hook runtime is unavailable"}
	}
	cacheMeta := buildManifestOperationCacheMeta(manifest)
	host := &connectHookHost{
		store:       s.store,
		masterKey:   s.masterKey,
		accountID:   app.AccountID,
		appID:       *session.AppID,
		session:     session,
		metadata:    req.ServiceMeta,
		token:       req.Token,
		allowedOps:  allowedOps,
		cacheMeta:   cacheMeta,
		pinnedBase:  parseOptionalURL(req.ServiceMeta.BaseURL),
		allowedHost: connectHookAllowedHosts(req.ServiceMeta),
	}
	identity := auth.RuntimeIdentity{
		AccountID:   app.AccountID,
		AppFamilyID: *session.AppFamilyID,
		AppID:       *session.AppID,
		AppVersion:  app.Version,
		Kind:        store.AppKindUnifiedApp,
	}
	rawOutput, runErr := s.runUnifiedAppWorker(hookCtx, identity, []byte(bundle.BundleJS), session.ConnectHookEntryID, inputJSON, host, controls)
	// Discard provisional token and avoid leaking JS errors or secrets on timeout or runtime failure.
	if runErr != nil {
		return plan, connectRuntimeHTTPError{status: http.StatusBadGateway, code: "connect_hook_failed", message: "connect lifecycle hook execution failed"}
	}
	validated, err := decodeAndValidateConnectHookOutput(rawOutput, session, req.ServiceMeta, req.Token)
	if err != nil {
		var httpErr connectRuntimeHTTPError
		// Preserve the distinct hook_rejected status when the hook explicitly refused the account.
		if errors.As(err, &httpErr) && httpErr.code == "connect_hook_rejected" {
			plan.validationStatus = "hook_rejected"
		} else {
			plan.validationStatus = "hook_output_invalid"
		}
		return plan, err
	}
	return callbackResourcePlan{
		reconcile:        true,
		resources:        validated,
		validationStatus: "hook_validated",
		discoveredCount:  len(validated),
		matchedCount:     len(validated),
	}, nil
}

// verifyConnectHookDeploymentAuthority verifies the family traffic pointer, app row, family row,
// and runtime row. Pass uuid.Nil for expectedAppID at start admission to resolve the current
// promoted target, or pass the pinned appID on callback to detect mid-handoff drift.
func verifyConnectHookDeploymentAuthority(ctx context.Context, s store.Store, familyID, expectedAppID uuid.UUID) (*store.App, *store.AppRuntime, error) {
	targets, ok := s.(unifiedAppTrafficReader)
	// Fail closed when live promotion authority cannot be queried.
	if !ok {
		return nil, nil, connectRuntimeHTTPError{status: http.StatusServiceUnavailable, code: "connect_hook_authority_unavailable", message: "unified app deployment authority is unavailable"}
	}
	notActiveCode := "connect_hook_authority_changed"
	// Distinguish start-admission "not promoted" from mid-handoff drift on callback.
	if expectedAppID == uuid.Nil {
		notActiveCode = "connect_app_family_not_promoted"
	}
	activeAppID, err := targets.UnifiedAppTrafficTarget(ctx, familyID)
	// A missing, cleared, or drifted promotion pointer invalidates hook execution.
	if err != nil || activeAppID == uuid.Nil || (expectedAppID != uuid.Nil && activeAppID != expectedAppID) {
		msg := "unified app deployment changed during authorization"
		if expectedAppID == uuid.Nil {
			msg = "unified app family has no active promoted version"
		}
		return nil, nil, connectRuntimeHTTPError{status: http.StatusConflict, code: notActiveCode, message: msg}
	}
	app, err := s.GetApp(ctx, activeAppID)
	// Require the promoted/pinned app version to remain active and bound to the same family.
	if err != nil || app == nil || app.AppFamilyID != familyID || app.Status != store.AppStatusActive {
		return nil, nil, connectRuntimeHTTPError{status: http.StatusConflict, code: notActiveCode, message: "unified app version is no longer active"}
	}
	family, err := s.GetAppFamily(ctx, familyID)
	// Guard against kind or account drift on the family record.
	if err != nil || family == nil || family.AccountID != app.AccountID || family.Kind != store.AppKindUnifiedApp {
		return nil, nil, connectRuntimeHTTPError{status: http.StatusConflict, code: notActiveCode, message: "unified app family is no longer active"}
	}
	rt, err := s.GetAppRuntime(ctx, activeAppID)
	// Runtime deactivation or missing scope row blocks hook binding/execution even if app metadata lags.
	if err != nil || rt == nil || rt.Status != store.AppStatusActive {
		return nil, nil, connectRuntimeHTTPError{status: http.StatusConflict, code: notActiveCode, message: "unified app runtime is no longer active"}
	}
	return app, rt, nil
}

// findPinnedConnectLifecycleBinding confirms the session's pinned entry still matches the sole
// Manifest v2 connect binding for the session's target service.
func findPinnedConnectLifecycleBinding(manifest *UnifiedAppManifestV2, serviceID uuid.UUID, entryID string) (ManifestV2LifecycleBinding, error) {
	binding, err := findUniqueConnectLifecycleBinding(manifest, serviceID)
	// Propagate missing or ambiguous connect hook binding errors unchanged.
	if err != nil {
		return ManifestV2LifecycleBinding{}, err
	}
	// Reject sessions whose pinned entry ID no longer matches the manifest binding.
	if binding.HandlerEntryID != entryID {
		return ManifestV2LifecycleBinding{}, connectRuntimeHTTPError{status: http.StatusConflict, code: "connect_hook_authority_changed", message: "connect lifecycle hook binding changed"}
	}
	return binding, nil
}

type connectHookOperation struct {
	pin      ManifestV2OperationPin
	endpoint *fusedobject.Endpoint
}

// resolveConnectHookAllowedOperations materializes ONLY the operations explicitly granted
// on the connect lifecycle binding and verifies each stays pinned to the connecting service version.
func resolveConnectHookAllowedOperations(ctx context.Context, manifest *UnifiedAppManifestV2, binding ManifestV2LifecycleBinding, session *store.ConnectSession, metadata *fusedobject.ServiceMetadata, verifier ServiceVerifier) (map[string]connectHookOperation, error) {
	allowed := make(map[string]connectHookOperation, len(binding.OperationIDs))
	// Fast-return empty allowlist for hooks that inspect only OIDC claims without outbound calls.
	if len(binding.OperationIDs) == 0 {
		return allowed, nil
	}
	discoveryVerifier, ok := verifier.(connectionDiscoveryVerifier)
	// Endpoint contract lookup is mandatory before sending any provisional token outbound.
	if !ok {
		return nil, connectRuntimeHTTPError{status: http.StatusServiceUnavailable, code: "connect_hook_endpoint_unavailable", message: "service endpoint verifier is unavailable"}
	}
	opsByID := indexOperationsByID(manifest.Operations)
	for _, opID := range binding.OperationIDs {
		pin, exists := opsByID[opID]
		// Dangling manifest references never silently widen or drop approved capabilities.
		if !exists {
			return nil, connectRuntimeHTTPError{status: http.StatusServiceUnavailable, code: "connect_hook_operation_invalid", message: "connect lifecycle operation pin is invalid"}
		}
		// Never attach a service's provisional OAuth token to operations targeting a different service or version.
		if !strings.EqualFold(pin.ServiceID, session.ServiceID.String()) || !strings.EqualFold(pin.ServiceVersionID, session.ServiceVersionID.String()) {
			return nil, connectRuntimeHTTPError{status: http.StatusForbidden, code: "connect_hook_operation_forbidden", message: "connect lifecycle operation must match the connected service version"}
		}
		endpoint, err := discoveryVerifier.FetchEndpointByName(ctx, session.ServiceID, metadata.ServiceVersionID.String(), pin.Operation)
		// Fail closed when the current endpoint contract cannot be loaded from the Registry.
		if err != nil || endpoint == nil {
			return nil, connectRuntimeHTTPError{status: http.StatusServiceUnavailable, code: "connect_hook_endpoint_unavailable", message: "connect lifecycle operation contract is unavailable"}
		}
		// Whenever the manifest pins an endpoint UUID, require the verifier to return the exact matching UUID.
		if pin.EndpointID != "" && (endpoint.ID == uuid.Nil || !strings.EqualFold(pin.EndpointID, endpoint.ID.String())) {
			return nil, connectRuntimeHTTPError{status: http.StatusConflict, code: "connect_hook_operation_changed", message: "connect lifecycle operation contract changed"}
		}
		allowed[executionOperationKey(pin.Service, pin.Operation)] = connectHookOperation{pin: pin, endpoint: endpoint}
	}
	return allowed, nil
}

// buildConnectHookInput constructs the bounded, credential-free payload passed into the JS connect handler.
// Provisional access, refresh, and ID tokens are strictly excluded.
func buildConnectHookInput(session *store.ConnectSession, token oauthTokenResponse) (json.RawMessage, error) {
	claims := connectauth.OIDCClaims(token.IDToken)
	scopeSet := connectauth.TokenScopeMetadata(token, session.RequestedScopes, "request")
	scopes := scopeSet.Scopes
	// Serialize an empty array rather than null so authored handlers can iterate scopes safely.
	if scopes == nil {
		scopes = []string{}
	}
	payload := struct {
		EndUserRef string   `json:"endUserRef"`
		Scopes     []string `json:"scopes"`
		Issuer     string   `json:"issuer"`
		Subject    string   `json:"subject"`
	}{
		EndUserRef: session.EndUserRef,
		Scopes:     scopes,
		Issuer:     connectauth.ClaimString(claims, "iss"),
		Subject:    connectauth.ClaimString(claims, "sub"),
	}
	return json.Marshal(payload)
}

type connectHookHost struct {
	store       store.Store
	masterKey   []byte
	accountID   uuid.UUID
	appID       uuid.UUID
	session     *store.ConnectSession
	metadata    *fusedobject.ServiceMetadata
	token       oauthTokenResponse
	allowedOps  map[string]connectHookOperation
	cacheMeta   map[string]operationCacheMeta
	pinnedBase  *url.URL
	allowedHost []string
	mu          sync.Mutex
	callCount   int
}

// Fetch executes only operations listed on the connect lifecycle binding while keeping
// the provisional OAuth access token strictly inside Go.
func (h *connectHookHost) Fetch(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	request, err := decodeLifecycleHookOperationRequest(raw, "connect hook")
	// Reject non-operation host channels and malformed requests before checking allowlists.
	if err != nil {
		return nil, err
	}
	op, allowed := h.allowedOps[executionOperationKey(request.Service, request.Operation)]
	// Block any operation outside the connect lifecycle entry's approved operationIds before network dispatch.
	if !allowed {
		return nil, errors.New("connect hook operation is not approved")
	}
	h.mu.Lock()
	h.callCount++
	calls := h.callCount
	h.mu.Unlock()
	// Bound outbound requests per OAuth callback to keep hook execution fast and predictable.
	if calls > maxConnectHookCalls {
		return nil, errors.New("connect hook operation limit exceeded")
	}
	callCtx := attachManifestPinExecutionMeta(ctx, h.appID, h.cacheMeta, op.pin, h.masterKey)
	return h.dispatchApprovedOperation(callCtx, op.endpoint, request.Input)
}

// DBGet rejects durable state reads because connect hooks execute strictly before connection persistence.
func (h *connectHookHost) DBGet(context.Context) (json.RawMessage, error) {
	return nil, errors.New("connect hook cannot access durable state")
}

// DBSet rejects durable state writes because connect hooks execute strictly before connection persistence.
func (h *connectHookHost) DBSet(context.Context, json.RawMessage) error {
	return errors.New("connect hook cannot access durable state")
}

// dispatchApprovedOperation resolves the pinned endpoint contract, enforces Manifest v2 service/operation
// policies (AuthPolicy, DefaultHeaders, DynamicHeaders, TimeoutMs, RetryConfig), validates the target origin,
// applies the provisional OAuth token via connectresource placement, and returns bounded JSON.
func (h *connectHookHost) dispatchApprovedOperation(ctx context.Context, endpoint *fusedobject.Endpoint, input map[string]any) (json.RawMessage, error) {
	// Refuse dispatch if the service lacks a pinned base URL or endpoint method.
	if h.metadata == nil || strings.TrimSpace(h.metadata.BaseURL) == "" || strings.TrimSpace(endpoint.Method) == "" {
		return nil, errors.New("connect hook service endpoint is invalid")
	}
	execPolicy := sandbox.ManifestOperationExecutionPolicyFromContext(ctx)
	var wsOverride *store.WorkspaceExecutionPolicyOverride
	// Consult any workspace operator execution policy override without mutating h.metadata.
	if h.session != nil {
		wsOverride = sandbox.LookupWorkspaceExecutionPolicyOverride(ctx, h.store, h.session.ServiceID, h.session.ServiceVersionID.String())
	}
	// Verify the connect session's provisional OAuth/OIDC scheme satisfies any Manifest v2 service AuthPolicy.
	if execPolicy != nil && h.session != nil {
		if err := sandbox.ValidateManifestAuthPolicyForScheme(h.metadata.AuthConfigs, endpoint.SecurityRequirements, execPolicy, h.session.AuthType, h.session.AuthName); err != nil {
			return nil, errors.New("connect hook auth policy incompatible with session scheme")
		}
	}
	effectiveHeaders, dynamicValues, err := h.prepareConnectHookHeaders(ctx, execPolicy, wsOverride)
	// Abort before URL construction or token injection when authored/dynamic headers fail validation.
	if err != nil {
		return nil, err
	}
	var rawPolicyTimeout *int
	// Extract any authored service or per-operation timeout budget from the manifest overlay.
	if execPolicy != nil {
		rawPolicyTimeout = execPolicy.TimeoutMs
	}
	effectiveTimeoutMs, err := sandbox.ResolveEffectiveManifestTimeoutMs(rawPolicyTimeout, wsOverride)
	// Reject out-of-range manifest timeout declarations fail-closed.
	if err != nil {
		return nil, err
	}
	// Bound per-call execution deadline by min(effectiveTimeoutMs, connectHookTimeout) and remaining parent ctx deadline.
	if effectiveTimeoutMs != nil && *effectiveTimeoutMs > 0 {
		budget := time.Duration(*effectiveTimeoutMs) * time.Millisecond
		if budget > connectHookTimeout {
			budget = connectHookTimeout
		}
		var cancelCall context.CancelFunc
		ctx, cancelCall = context.WithTimeout(ctx, budget)
		defer cancelCall()
	}
	effectiveRetry, err := sandbox.ResolveEffectiveManifestRetryConfig(*endpoint, effectiveTimeoutMs, execPolicy, wsOverride)
	// Reject malformed manifest retry policies fail-closed before network dispatch.
	if err != nil {
		return nil, err
	}

	renderedPath, queryValues, bodyBytes, err := buildConnectHookRequestParts(endpoint, input)
	// Stop before URL resolution when required params or traversal checks fail.
	if err != nil {
		return nil, err
	}
	resolvedURL, err := connectresource.ResolveOperationURL(h.metadata.BaseURL, renderedPath)
	// Reject unresolvable endpoint templates before attaching credentials.
	if err != nil {
		return nil, errors.New("connect hook endpoint URL is invalid")
	}
	parsedURL, err := url.Parse(resolvedURL)
	// Confirm the resolved URL remains within the pinned service origin before attaching credentials.
	if err != nil || validateConnectHookOutboundURL(parsedURL, h.pinnedBase, h.allowedHost) != nil {
		return nil, errors.New("connect hook outbound URL origin is not allowed")
	}
	// Reuse mergeQuery so endpoint-declared query params cleanly override matching base URL defaults.
	if len(queryValues) > 0 {
		parsedURL.RawQuery = mergeQuery(parsedURL.Query(), queryValues).Encode()
	}
	authName := ""
	// Read the pinned session scheme name for connectresource token placement lookup.
	if h.session != nil {
		authName = h.session.AuthName
	}
	// Reuse connectresource token placement so custom OAuth delivery rules match standard discovery.
	placement, err := connectresource.DiscoveryTokenPlacement(h.metadata, authName)
	// Abort if the service profile defines an unsupported or missing token placement.
	if err != nil {
		return nil, errors.New("connect hook token placement is unavailable")
	}

	targetURL := parsedURL.String()
	client := connectresource.DiscoveryHTTPClient(parsedURL)
	return executeConnectHookAttempts(ctx, effectiveRetry, endpoint.Method, endpoint.OperationKind, func(attemptCtx context.Context) (int, []byte, error) {
		var bodyReader io.Reader
		// Allocate a fresh body reader on every attempt so safe retries never send an exhausted reader.
		if len(bodyBytes) > 0 {
			bodyReader = bytes.NewReader(bodyBytes)
		}
		httpReq, reqErr := http.NewRequestWithContext(attemptCtx, endpoint.Method, targetURL, bodyReader)
		// Guard against invalid HTTP methods or URL syntax after query merging.
		if reqErr != nil {
			return 0, nil, errors.New("connect hook request is invalid")
		}
		// Apply resolved DynamicHeaders first so explicit static/operator DefaultHeaders retain precedence.
		for _, bv := range dynamicValues {
			if bv.Location == "header" && len(httpReq.Header.Values(bv.KeyName)) == 0 {
				httpReq.Header.Set(bv.KeyName, bv.Value)
			}
		}
		// Apply immutable merged DefaultHeaders (Registry + Manifest v2 + workspace operator overrides).
		for key, value := range effectiveHeaders {
			// Preserve headers already populated by DynamicHeaders when not overridden by operator policy.
			if len(httpReq.Header.Values(key)) == 0 {
				httpReq.Header.Set(key, value)
			}
		}
		// Label JSON request bodies explicitly so strict provider APIs parse them properly.
		if len(bodyBytes) > 0 {
			httpReq.Header.Set("Content-Type", "application/json")
		}
		// Fail before dispatch if provisional token injection cannot complete cleanly.
		if applyErr := placement.Apply(httpReq, h.token.AccessToken, connectresource.DefaultTokenType(h.token.TokenType)); applyErr != nil {
			return 0, nil, errors.New("connect hook token application failed")
		}
		resp, doErr := client.Do(httpReq)
		// Return a static transport error so diagnostics never expose provisional tokens or internal hosts.
		if doErr != nil {
			return 0, nil, errConnectHookTransport
		}
		defer resp.Body.Close()
		// Skip reading error response bodies on non-2xx outcomes so provider error details remain private.
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return resp.StatusCode, nil, nil
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxConnectHookResponseBytes+1))
		// Bound response memory identically to standard resource discovery.
		if readErr != nil || len(body) > maxConnectHookResponseBytes {
			return resp.StatusCode, nil, errors.New("connect hook response exceeded size limit")
		}
		return resp.StatusCode, body, nil
	})
}

var errConnectHookTransport = errors.New("connect hook outbound request failed")

// prepareConnectHookHeaders builds an immutable per-call DefaultHeaders map (with workspace operator
// override precedence) and resolves any Manifest v2 DynamicHeaders against the authorized bucket.
func (h *connectHookHost) prepareConnectHookHeaders(
	ctx context.Context,
	execPolicy *sandbox.ManifestOperationExecutionPolicy,
	wsOverride *store.WorkspaceExecutionPolicyOverride,
) (map[string]string, []store.BucketValue, error) {
	effective, err := sandbox.ResolveEffectiveManifestDefaultHeaders(h.metadata.DefaultHeaders, execPolicy, wsOverride)
	// Reject connect hook execution fail-closed when authored static DefaultHeaders fail validation.
	if err != nil {
		return nil, nil, err
	}
	// Resolve optional Manifest v2 DynamicHeaders against the session's (or service BucketRef's) bucket.
	if execPolicy == nil || len(execPolicy.DynamicHeaders) == 0 {
		return effective, nil, nil
	}
	bucketID := uuid.Nil
	serviceID := uuid.Nil
	serviceVersionID := uuid.Nil
	familyID := uuid.Nil
	// Extract target service and default bucket coordinates from the pinned connect session.
	if h.session != nil {
		bucketID = h.session.BucketID
		serviceID = h.session.ServiceID
		serviceVersionID = h.session.ServiceVersionID
		// Preserve the owning family UUID when present so effective-family bucket RBAC runs.
		if h.session.AppFamilyID != nil {
			familyID = *h.session.AppFamilyID
		}
	}
	// Honor per-service Manifest v2 BucketRef (with live owner bucket.use check) when specified.
	if strings.TrimSpace(execPolicy.BucketRef) != "" {
		resolvedBucket, err := sandbox.ResolveAndAuthorizeManifestBucketRef(ctx, h.store, h.accountID, familyID, h.appID, uuid.Nil, execPolicy.BucketRef, false)
		// Abort hook header resolution fail-closed when the authored BucketRef is missing or unauthorized.
		if err != nil {
			return nil, nil, err
		}
		bucketID = resolvedBucket
	}
	dynValues, err := sandbox.ResolveLifecycleDynamicHeaders(ctx, h.store, h.masterKey, bucketID, serviceID, serviceVersionID, nil, execPolicy.DynamicHeaders)
	// Fail closed when a referenced bucket value/secret or pre-persistence resource attribute is missing or invalid.
	if err != nil {
		return nil, nil, err
	}
	return effective, dynValues, nil
}

// executeConnectHookAttempts executes attemptFn with optional retrypolicy.Config retries while
// respecting HTTP method idempotency safety (never retrying rules requiring an Idempotency-Key).
func executeConnectHookAttempts(
	ctx context.Context,
	retryCfg *retrypolicy.Config,
	rawMethod, rawOpKind string,
	attemptFn func(context.Context) (int, []byte, error),
) (json.RawMessage, error) {
	method := strings.ToUpper(strings.TrimSpace(rawMethod))
	opKind := retrypolicy.OperationKind(strings.ToLower(strings.TrimSpace(rawOpKind)))
	started := time.Now()
	for attempt := 1; ; attempt++ {
		status, body, err := attemptFn(ctx)
		// Non-transport deterministic validation errors (bad request, oversized body) abort without retry.
		if err != nil && !errors.Is(err, errConnectHookTransport) {
			return nil, err
		}
		// Successful 2xx responses validate JSON once and return immediately.
		if err == nil && status >= 200 && status < 300 {
			// Require valid JSON so malformed provider payloads fail before entering the JS handler.
			if !json.Valid(body) {
				return nil, errors.New("connect hook response is not valid JSON")
			}
			return json.RawMessage(body), nil
		}
		delay, shouldRetry := matchConnectHookRetryRule(retryCfg, method, opKind, status, errors.Is(err, errConnectHookTransport), attempt, time.Since(started))
		// Stop retrying once no safe retry rule permits another attempt or the parent context expired.
		if !shouldRetry || ctx.Err() != nil {
			// Return a sanitized transport failure rather than exposing raw network error internals.
			if err != nil {
				return nil, errors.New("connect hook outbound request failed")
			}
			return nil, fmt.Errorf("connect hook operation returned status %d", status)
		}
		// Wait for the bounded backoff interval while respecting hook deadline cancellation.
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, errors.New("connect hook outbound request failed")
			case <-timer.C:
			}
		}
	}
}

// matchConnectHookRetryRule evaluates retryCfg rules for a keyless connect hook call, never matching
// rules with IdempotencyKeyRequired so non-idempotent POST/PUT/PATCH/mutations are never retried.
func matchConnectHookRetryRule(
	cfg *retrypolicy.Config,
	method string,
	opKind retrypolicy.OperationKind,
	status int,
	isTransportErr bool,
	attempt int,
	elapsed time.Duration,
) (time.Duration, bool) {
	// Disabled or absent retry policies stop after the initial attempt.
	if cfg == nil || len(cfg.Rules) == 0 {
		return 0, false
	}
	for _, rule := range cfg.Rules {
		// Connect hook calls carry no Idempotency-Key, so rules requiring one never match.
		if rule.Predicates.IdempotencyKey.Requirement == retrypolicy.IdempotencyKeyRequired {
			continue
		}
		// Enforce HTTP method predicates case-insensitively when declared on the rule.
		if len(rule.Predicates.Methods) > 0 && !slices.ContainsFunc(rule.Predicates.Methods, func(item string) bool {
			return strings.EqualFold(strings.TrimSpace(item), method)
		}) {
			continue
		}
		// Enforce operation-kind predicates when both rule and endpoint specify one.
		if len(rule.Predicates.OperationKinds) > 0 && opKind != "" && !slices.Contains(rule.Predicates.OperationKinds, opKind) {
			continue
		}
		matchedOutcome := false
		// Match either transport error kinds or HTTP status ranges according to the observed failure.
		if isTransportErr {
			matchedOutcome = len(rule.Predicates.Errors) > 0
		} else if status > 0 {
			for _, sr := range rule.Predicates.Statuses {
				// Stop scanning once any inclusive status range matches the observed HTTP status code.
				if status >= sr.Min && status <= sr.Max {
					matchedOutcome = true
					break
				}
			}
		}
		// Skip rules whose failure predicates did not match this attempt's outcome.
		if !matchedOutcome {
			continue
		}
		// Enforce both MaxAttempts and MaxElapsedMs ceilings before scheduling another attempt.
		if attempt >= rule.Action.MaxAttempts || elapsed.Milliseconds() >= rule.Action.MaxElapsedMs {
			return 0, false
		}
		delayMs := rule.Action.Backoff.BaseDelayMs
		// Scale exponential backoff bounded by MaxDelayMs and remaining MaxElapsedMs budget.
		if rule.Action.Backoff.Strategy == retrypolicy.BackoffExponential && attempt > 1 {
			shift := min(attempt-1, 10)
			delayMs = min(delayMs*(int64(1)<<shift), rule.Action.Backoff.MaxDelayMs)
		}
		remainingMs := rule.Action.MaxElapsedMs - elapsed.Milliseconds()
		// Clamp sleep delay to the remaining MaxElapsedMs budget so retries never exceed rule bounds.
		if delayMs > remainingMs {
			delayMs = max(int64(0), remainingMs)
		}
		return time.Duration(delayMs) * time.Millisecond, true
	}
	return 0, false
}

// buildConnectHookRequestParts renders path placeholders, declared query params, and optional JSON body
// from the authored operation input without permitting arbitrary URL overrides or path traversal.
func buildConnectHookRequestParts(endpoint *fusedobject.Endpoint, input map[string]any) (string, url.Values, []byte, error) {
	path := endpoint.Path
	pathParams := inputStringMap(input, "path")
	// Substitute every {name} placeholder using traversal-checked, escaped scalar values.
	for _, param := range endpoint.Parameters {
		// First pass substitutes only path placeholders declared in the endpoint contract.
		if param.In != "path" {
			continue
		}
		raw, ok := lookupConnectHookParam(input, pathParams, param.Name)
		// Missing required path params fail immediately; optional ones remain untouched.
		if !ok {
			if param.Required {
				return "", nil, nil, fmt.Errorf("missing required path parameter %q", param.Name)
			}
			continue
		}
		// Block dot-segments and encoded separators before escaping/ResolveReference to prevent path traversal.
		if err := validateConnectHookPathParam(raw); err != nil {
			return "", nil, nil, fmt.Errorf("invalid path parameter %q: %w", param.Name, err)
		}
		path = strings.ReplaceAll(path, "{"+param.Name+"}", url.PathEscape(raw))
	}
	queryValues := url.Values{}
	queryParams := inputStringMap(input, "query")
	for _, param := range endpoint.Parameters {
		// Second pass forwards only query params declared in the endpoint contract.
		if param.In != "query" {
			continue
		}
		// Omit absent optional query params rather than sending empty keys.
		if raw, ok := lookupConnectHookParam(input, queryParams, param.Name); ok {
			queryValues.Set(param.Name, raw)
		}
	}
	var bodyBytes []byte
	method := strings.ToUpper(strings.TrimSpace(endpoint.Method))
	// Attach JSON bodies only for methods that carry request payloads.
	if method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch {
		var bodyValue any
		// Prefer an explicit body envelope, falling back to top-level input fields.
		if explicit, ok := input["body"]; ok {
			bodyValue = explicit
		} else if len(input) > 0 {
			bodyValue = input
		}
		// Serialize non-nil request payloads as JSON for write methods.
		if bodyValue != nil {
			encoded, err := json.Marshal(bodyValue)
			// Reject unserializable payloads before building the HTTP request.
			if err != nil {
				return "", nil, nil, errors.New("connect hook request body is invalid")
			}
			bodyBytes = encoded
		}
	}
	return path, queryValues, bodyBytes, nil
}

// validateConnectHookPathParam rejects dot-segments and literal or encoded path separators
// before PathEscape and URL resolution so same-origin traversal cannot redirect provisional tokens.
func validateConnectHookPathParam(raw string) error {
	// Reject literal dot segments and separators before escaping or normalization.
	if raw == "." || raw == ".." || strings.ContainsAny(raw, "/\\") {
		return errors.New("connect hook path parameter contains disallowed traversal characters")
	}
	lower := strings.ToLower(raw)
	// Reject percent-encoded dots and separators even when mixed with literal characters.
	if strings.Contains(lower, "%2e") || strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
		return errors.New("connect hook path parameter contains disallowed encoded characters")
	}
	// Iteratively unescape to catch double-encoded dot segments or separators.
	decoded := raw
	for i := 0; i < 3; i++ {
		next, err := url.PathUnescape(decoded)
		// Reject malformed percent-encoding to avoid parser differentials at the provider.
		if err != nil {
			return errors.New("connect hook path parameter has invalid percent-encoding")
		}
		// Stop early once the string stabilizes.
		if next == decoded {
			break
		}
		// Re-check decoded content against literal dot segments and separators.
		if next == "." || next == ".." || strings.ContainsAny(next, "/\\") {
			return errors.New("connect hook path parameter contains disallowed traversal characters")
		}
		nextLower := strings.ToLower(next)
		// Re-check decoded content against further encoded traversal sequences.
		if strings.Contains(nextLower, "%2e") || strings.Contains(nextLower, "%2f") || strings.Contains(nextLower, "%5c") {
			return errors.New("connect hook path parameter contains disallowed encoded characters")
		}
		decoded = next
	}
	return nil
}

// inputStringMap extracts optional nested path/query parameter maps from JS operation input.
func inputStringMap(input map[string]any, key string) map[string]any {
	nested, ok := input[key].(map[string]any)
	// Treat absent or non-object nested param sections as empty.
	if !ok {
		return nil
	}
	return nested
}

// lookupConnectHookParam reads one scalar parameter from either a nested section or the top-level input object.
func lookupConnectHookParam(input, nested map[string]any, name string) (string, bool) {
	// Prefer explicit section-scoped params (path/query) over top-level aliases.
	if nested != nil {
		// Ignore explicit nulls so unset optional fields are not stringified to "<nil>".
		if val, ok := nested[name]; ok && val != nil {
			return fmt.Sprint(val), true
		}
	}
	// Fall back to top-level scalar fields for flat authored inputs.
	if val, ok := input[name]; ok && val != nil {
		return fmt.Sprint(val), true
	}
	return "", false
}

type connectHookRejection struct {
	Rejected bool   `json:"rejected"`
	Reason   string `json:"reason,omitempty"`
}

type connectHookResourceDescriptor struct {
	ID       string         `json:"id"`
	Name     string         `json:"name"`
	Type     string         `json:"type,omitempty"`
	BaseURL  string         `json:"baseUrl,omitempty"`
	Metadata map[string]any `json:"metadata,omitempty"`
	Scopes   []string       `json:"scopes,omitempty"`
}

// decodeAndValidateConnectHookOutput enforces either a bounded explicit rejection object
// or a strict, origin-validated array of resource descriptors with zero echoed OAuth secrets.
func decodeAndValidateConnectHookOutput(raw json.RawMessage, session *store.ConnectSession, metadata *fusedobject.ServiceMetadata, token oauthTokenResponse) ([]connectresource.Resource, error) {
	trimmed := bytes.TrimSpace(raw)
	// Reject empty or malformed JSON before interpreting hook decisions.
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return nil, connectRuntimeHTTPError{status: http.StatusBadGateway, code: "connect_hook_output_invalid", message: "connect lifecycle hook returned invalid output"}
	}
	// Reject the entire payload before decoding if raw JSON echoes provisional access or refresh tokens.
	if connectHookContainsSecret(string(trimmed), token.AccessToken, token.RefreshToken) {
		return nil, connectRuntimeHTTPError{status: http.StatusBadGateway, code: "connect_hook_output_invalid", message: "connect lifecycle hook output contained sensitive material"}
	}
	// An object root is accepted exclusively when it expresses an explicit account rejection.
	if trimmed[0] == '{' {
		var rejection connectHookRejection
		// Reject unknown fields or objects where rejected is not explicitly true.
		if err := strictjson.Decode(trimmed, &rejection, "connect hook rejection"); err != nil || !rejection.Rejected {
			return nil, connectRuntimeHTTPError{status: http.StatusBadGateway, code: "connect_hook_output_invalid", message: "connect lifecycle hook returned invalid output"}
		}
		// Reject decoded rejection reasons that echo tokens via JSON unicode escaping.
		if connectHookContainsSecret(rejection.Reason, token.AccessToken, token.RefreshToken) {
			return nil, connectRuntimeHTTPError{status: http.StatusBadGateway, code: "connect_hook_output_invalid", message: "connect lifecycle hook output contained sensitive material"}
		}
		reason := sanitizeConnectHookReason(rejection.Reason, token.AccessToken)
		return nil, connectRuntimeHTTPError{status: http.StatusForbidden, code: "connect_hook_rejected", message: reason, publicMessage: reason}
	}
	var descriptors []connectHookResourceDescriptor
	// Strict array decoding rejects unknown fields and non-array outputs before validation.
	if err := strictjson.Decode(trimmed, &descriptors, "connect hook resources"); err != nil || descriptors == nil {
		return nil, connectRuntimeHTTPError{status: http.StatusBadGateway, code: "connect_hook_output_invalid", message: "connect lifecycle hook must return a resource array"}
	}
	// Cap resource count per connection to bound transaction size and prevent abuse.
	if len(descriptors) > maxConnectHookResources {
		return nil, connectRuntimeHTTPError{status: http.StatusBadGateway, code: "connect_hook_output_invalid", message: "connect lifecycle hook returned too many resources"}
	}
	pinnedBase := parseOptionalURL(metadata.BaseURL)
	allowedHosts := connectHookAllowedHosts(metadata)
	resources := make([]connectresource.Resource, 0, len(descriptors))
	for i, desc := range descriptors {
		resource, err := validateConnectHookDescriptor(desc, session, metadata, pinnedBase, allowedHosts, token.AccessToken, token.RefreshToken)
		// Attribute descriptor validation errors to their array index for diagnostics.
		if err != nil {
			return nil, fmt.Errorf("resource[%d]: %w", i, err)
		}
		resources = append(resources, resource)
	}
	return resources, nil
}

// validateConnectHookDescriptor checks bounds, identity fields, secret redaction, and origin allowlists for one resource row.
func validateConnectHookDescriptor(desc connectHookResourceDescriptor, session *store.ConnectSession, metadata *fusedobject.ServiceMetadata, pinnedBase *url.URL, allowedHosts []string, secrets ...string) (connectresource.Resource, error) {
	id := strings.TrimSpace(desc.ID)
	name := strings.TrimSpace(desc.Name)
	// Resource identity and display label are mandatory for reconciliation and operator visibility.
	if id == "" || len(id) > maxConnectHookIDBytes || name == "" || len(name) > maxConnectHookNameBytes {
		return connectresource.Resource{}, connectRuntimeHTTPError{status: http.StatusBadGateway, code: "connect_hook_output_invalid", message: "connect hook resource id and name are required"}
	}
	resType := strings.TrimSpace(desc.Type)
	// Bound optional resource type labels before persisting rows.
	if len(resType) > maxConnectHookTypeBytes {
		return connectresource.Resource{}, connectRuntimeHTTPError{status: http.StatusBadGateway, code: "connect_hook_output_invalid", message: "connect hook resource type is too long"}
	}
	baseURL := strings.TrimSpace(desc.BaseURL)
	// Derive fallback routing URL from resource_input when omitted; otherwise verify explicit origins.
	if baseURL == "" {
		derived, err := deriveConnectHookFallbackBaseURL(session, metadata)
		if err != nil {
			return connectresource.Resource{}, err
		}
		baseURL = derived
	} else if err := validateConnectHookResourceBaseURL(baseURL, pinnedBase, allowedHosts); err != nil {
		return connectresource.Resource{}, err
	}
	// Reject decoded scalar descriptor fields that echo provisional OAuth tokens (e.g. via JSON unicode escapes).
	if connectHookContainsSecret(id, secrets...) || connectHookContainsSecret(name, secrets...) || connectHookContainsSecret(resType, secrets...) || connectHookContainsSecret(baseURL, secrets...) {
		return connectresource.Resource{}, connectRuntimeHTTPError{status: http.StatusBadGateway, code: "connect_hook_output_invalid", message: "connect hook resource descriptor contained sensitive material"}
	}
	var metaBytes []byte
	// Persist metadata only when provided and bounded within maxConnectHookMetaBytes.
	if desc.Metadata != nil {
		encoded, err := json.Marshal(desc.Metadata)
		// Reject unserializable or oversized metadata payloads before database writes.
		if err != nil || len(encoded) > maxConnectHookMetaBytes {
			return connectresource.Resource{}, connectRuntimeHTTPError{status: http.StatusBadGateway, code: "connect_hook_output_invalid", message: "connect hook resource metadata is invalid"}
		}
		// Inspect both decoded values and marshaled JSON so HTML escaping cannot hide echoed secrets.
		if connectHookValueContainsSecret(desc.Metadata, secrets...) || connectHookContainsSecret(string(encoded), secrets...) {
			return connectresource.Resource{}, connectRuntimeHTTPError{status: http.StatusBadGateway, code: "connect_hook_output_invalid", message: "connect hook resource descriptor contained sensitive material"}
		}
		metaBytes = encoded
	}
	// Cap scope annotations per resource descriptor to keep stored rows bounded.
	if len(desc.Scopes) > maxConnectHookScopes {
		return connectresource.Resource{}, connectRuntimeHTTPError{status: http.StatusBadGateway, code: "connect_hook_output_invalid", message: "connect hook resource scopes exceeded limit"}
	}
	// Reject any scope entry echoing provisional OAuth tokens.
	for _, scope := range desc.Scopes {
		if connectHookContainsSecret(scope, secrets...) {
			return connectresource.Resource{}, connectRuntimeHTTPError{status: http.StatusBadGateway, code: "connect_hook_output_invalid", message: "connect hook resource descriptor contained sensitive material"}
		}
	}
	return connectresource.Resource{
		ProviderID: id,
		Type:       resType,
		Name:       name,
		BaseURL:    baseURL,
		Metadata:   metaBytes,
		Scopes:     desc.Scopes,
	}, nil
}

// connectHookContainsSecret reports whether value embeds any non-empty provisional OAuth secret.
func connectHookContainsSecret(value string, secrets ...string) bool {
	// Skip scanning empty strings since they cannot contain a non-empty secret.
	if value == "" {
		return false
	}
	for _, secret := range secrets {
		// Ignore empty secrets so absent refresh tokens never match arbitrary values.
		if secret != "" && strings.Contains(value, secret) {
			return true
		}
	}
	return false
}

// connectHookValueContainsSecret recursively checks decoded JSON keys and strings so
// HTML-escaped characters in re-marshaled metadata cannot hide echoed provisional tokens.
func connectHookValueContainsSecret(v any, secrets ...string) bool {
	switch typed := v.(type) {
	case string:
		return connectHookContainsSecret(typed, secrets...)
	case []any:
		for _, item := range typed {
			if connectHookValueContainsSecret(item, secrets...) {
				return true
			}
		}
	case map[string]any:
		for k, item := range typed {
			if connectHookContainsSecret(k, secrets...) || connectHookValueContainsSecret(item, secrets...) {
				return true
			}
		}
	}
	return false
}

// deriveConnectHookFallbackBaseURL computes a template base URL via connectresource.FromInput when
// the hook omits baseUrl on a service configured with resource_input; otherwise it leaves BaseURL empty.
func deriveConnectHookFallbackBaseURL(session *store.ConnectSession, metadata *fusedobject.ServiceMetadata) (string, error) {
	// Services without resource_input rely on their static default origin.
	if metadata == nil || metadata.ConnectConfig == nil || metadata.ConnectConfig.ResourceInput == nil {
		return "", nil
	}
	values, err := connectSessionResourceInput(session)
	// Ignore absent resource input so services using a static default origin keep working.
	if err != nil || len(values) == 0 {
		return "", nil
	}
	derived, err := connectresource.FromInput(metadata.ConnectConfig.ResourceInput, values)
	// Fail closed when stored session input cannot produce a valid allowlisted fallback URL.
	if err != nil {
		return "", connectRuntimeHTTPError{status: http.StatusBadGateway, code: "connect_hook_output_invalid", message: "connect hook fallback resource input is invalid"}
	}
	return derived.BaseURL, nil
}

// validateConnectHookResourceBaseURL validates a hook-supplied resource URL against scheme,
// userinfo, query/fragment, port, and pinned origin allowlist rules.
func validateConnectHookResourceBaseURL(raw string, pinnedBase *url.URL, allowedHosts []string) error {
	parsed, err := url.Parse(raw)
	// Reject opaque URLs, missing hosts, userinfo, queries, and fragments on persisted routing origins.
	if err != nil || parsed.Opaque != "" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return connectRuntimeHTTPError{status: http.StatusBadGateway, code: "connect_hook_origin_forbidden", message: "connect hook resource baseUrl is invalid"}
	}
	// Plain HTTP is allowed only on loopback when the pinned service origin itself uses loopback HTTP.
	if parsed.Scheme != "https" && !(parsed.Scheme == "http" && connectresource.IsLocalHost(parsed.Hostname()) && isLoopbackHTTPOrigin(pinnedBase)) {
		return connectRuntimeHTTPError{status: http.StatusBadGateway, code: "connect_hook_origin_forbidden", message: "connect hook resource baseUrl must use https"}
	}
	// Translate internal origin errors into the public 502 origin-forbidden contract.
	if err := validateConnectHookOutboundURL(parsed, pinnedBase, allowedHosts); err != nil {
		return connectRuntimeHTTPError{status: http.StatusBadGateway, code: "connect_hook_origin_forbidden", message: "connect hook resource baseUrl origin is not allowed"}
	}
	return nil
}

// validateConnectHookOutboundURL reuses connectresource.ValidateBaseURL and additionally enforces
// loopback-HTTP symmetry and pinned-port equality when falling back to the service's own host.
func validateConnectHookOutboundURL(parsed *url.URL, pinnedBase *url.URL, explicitAllowed []string) error {
	// Reject hostless or userinfo-bearing URLs before allowlist checks.
	if parsed == nil || parsed.Hostname() == "" || parsed.User != nil {
		return errors.New("outbound URL is invalid")
	}
	// Prevent downgrading an HTTPS service to plain loopback HTTP.
	if parsed.Scheme == "http" && !isLoopbackHTTPOrigin(pinnedBase) {
		return errors.New("outbound HTTP downgrade blocked")
	}
	effectiveHosts := explicitAllowed
	usingPinnedFallback := len(effectiveHosts) == 0 && pinnedBase != nil && pinnedBase.Hostname() != ""
	// Fall back to the service's own hostname when the profile defines no explicit allowlist.
	if usingPinnedFallback {
		effectiveHosts = []string{strings.ToLower(pinnedBase.Hostname())}
	}
	// Reuse connectresource.ValidateBaseURL as the single host allowlist and transport guard.
	if err := connectresource.ValidateBaseURL(parsed.String(), effectiveHosts); err != nil {
		return err
	}
	// When no explicit AllowedHosts override was declared, keep the port pinned to the service origin.
	if usingPinnedFallback && pinnedBase.Port() != parsed.Port() {
		return errors.New("outbound port does not match pinned service origin")
	}
	return nil
}

// connectHookAllowedHosts extracts any explicit host allowlist declared on the service's connect profile.
func connectHookAllowedHosts(metadata *fusedobject.ServiceMetadata) []string {
	// Absent connect profiles leave callers on the pinned service origin fallback.
	if metadata == nil || metadata.ConnectConfig == nil {
		return nil
	}
	// Prefer discovery allowlists because connect hooks replace standard resource discovery.
	if metadata.ConnectConfig.ResourceDiscovery != nil && len(metadata.ConnectConfig.ResourceDiscovery.AllowedHosts) > 0 {
		return metadata.ConnectConfig.ResourceDiscovery.AllowedHosts
	}
	// Fall back to resource_input allowlists for templated multi-tenant providers.
	if metadata.ConnectConfig.ResourceInput != nil && len(metadata.ConnectConfig.ResourceInput.AllowedHosts) > 0 {
		return metadata.ConnectConfig.ResourceInput.AllowedHosts
	}
	return nil
}

// parseOptionalURL parses a service base URL, returning nil when blank or malformed.
func parseOptionalURL(raw string) *url.URL {
	trimmed := strings.TrimSpace(raw)
	// Treat blank URLs as absent so origin guards fail closed downstream.
	if trimmed == "" {
		return nil
	}
	parsed, err := url.Parse(trimmed)
	// Discard malformed URLs rather than exposing unparseable origin state.
	if err != nil {
		return nil
	}
	return parsed
}

// isLoopbackHTTPOrigin reports whether a pinned origin is explicitly an HTTP loopback test/dev server.
func isLoopbackHTTPOrigin(origin *url.URL) bool {
	return origin != nil && strings.EqualFold(origin.Scheme, "http") && connectresource.IsLocalHost(origin.Hostname())
}

// sanitizeConnectHookReason strips control characters/newlines, bounds length to 256 UTF-8 bytes,
// and ensures the provisional access token can never surface in a rejection message.
func sanitizeConnectHookReason(raw, accessToken string) string {
	const fallback = "account connection rejected"
	// Collapse any reason containing the provisional access token to the static fallback.
	if connectHookContainsSecret(raw, accessToken) {
		return fallback
	}
	cleaned := strings.Map(func(r rune) rune {
		// Replace control chars and line breaks so reasons stay single-line and log-safe.
		if r == '\r' || r == '\n' || r == '\t' || unicode.IsControl(r) {
			return ' '
		}
		return r
	}, raw)
	cleaned = strings.TrimSpace(cleaned)
	// Collapse blank reasons to a safe static message.
	if cleaned == "" {
		return fallback
	}
	// Truncate strictly on a UTF-8 rune boundary to stay within maxConnectHookReasonBytes.
	if len(cleaned) > maxConnectHookReasonBytes {
		cut := maxConnectHookReasonBytes
		for cut > 0 && !utf8.RuneStart(cleaned[cut]) {
			cut--
		}
		cleaned = strings.TrimSpace(cleaned[:cut])
	}
	// Ensure truncation leaving only whitespace still returns a readable fallback.
	if cleaned == "" {
		return fallback
	}
	return cleaned
}

// connectHookHTTPError preserves preclassified hook errors while hiding unexpected internal text.
func connectHookHTTPError(err error) error {
	var httpErr connectRuntimeHTTPError
	// Pass through reviewed connectRuntimeHTTPError statuses and codes unchanged.
	if errors.As(err, &httpErr) {
		return httpErr
	}
	return connectRuntimeHTTPError{status: http.StatusBadGateway, code: "connect_hook_failed", message: "connect lifecycle hook failed"}
}
