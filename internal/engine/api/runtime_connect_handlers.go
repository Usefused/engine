package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/connectauth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

const (
	maxRuntimeConnectBodyBytes = 32 << 10
	runtimeActionOAuthConnect  = "oauth_connect"
)

// RuntimeActionRequired carries actionable end-user remediation (such as an in-band OAuth connect link)
// on an execution receipt or MCP tool result without exposing internal bucket, grant, or service UUIDs.
type RuntimeActionRequired struct {
	Type         string `json:"type"`
	Reason       string `json:"reason"`
	Service      string `json:"service"`
	AuthName     string `json:"auth_name,omitempty"`
	AuthorizeURL string `json:"authorize_url"`
	ExpiresAt    string `json:"expires_at"`
}

// RuntimeConnectDeps bundles runtime dependencies needed to mint end-user OAuth connect sessions
// and inspect connection readiness strictly within an Execution Token's authorized scope.
type RuntimeConnectDeps struct {
	Store          store.Store
	AccountID      uuid.UUID
	Verifier       ServiceVerifier
	MasterKey      []byte
	ManagedConnect connectauth.DelegatedOAuth
	RedirectURI    string
	Validator      auth.ExecutionTokenValidator
	Now            func() time.Time
}

// RuntimeConnectSessionRequest is the JSON request body for POST /v1/connect/sessions.
type RuntimeConnectSessionRequest struct {
	Service       string            `json:"service"`
	EndUserRef    string            `json:"end_user_ref"`
	AuthType      string            `json:"auth_type,omitempty"`
	AuthName      string            `json:"auth_name,omitempty"`
	ReturnURL     string            `json:"return_url,omitempty"`
	Scopes        []string          `json:"scopes,omitempty"`
	ResourceInput map[string]string `json:"resource_input,omitempty"`
}

// RuntimeConnectSessionResponse is the secret-free response returned by POST /v1/connect/sessions.
type RuntimeConnectSessionResponse struct {
	Service      string `json:"service"`
	AuthName     string `json:"auth_name,omitempty"`
	AuthorizeURL string `json:"authorize_url"`
	ExpiresAt    string `json:"expires_at"`
}

// RuntimeConnectStatusResponse reports whether an end_user_ref has an active OAuth connection
// for a service inside the presenting Execution Token's bound bucket (zero internal IDs leaked).
type RuntimeConnectStatusResponse struct {
	Service    string `json:"service"`
	EndUserRef string `json:"end_user_ref"`
	Connected  bool   `json:"connected"`
	Status     string `json:"status"`
	AuthName   string `json:"auth_name,omitempty"`
}

// RuntimeConnectService owns both automatic in-band OAuth connect link generation (when an execution
// hits ConnectionRequiredError / ReconnectRequiredError) and explicit runtime /v1/connect/* routes.
type RuntimeConnectService struct {
	store          store.Store
	verifier       ServiceVerifier
	masterKey      []byte
	managedConnect connectauth.DelegatedOAuth
	redirectURI    string
	validator      auth.ExecutionTokenValidator
	now            func() time.Time
}

// NewRuntimeConnectService constructs a RuntimeConnectService from Engine's shared connect dependencies.
func NewRuntimeConnectService(deps RuntimeConnectDeps) *RuntimeConnectService {
	nowFn := deps.Now
	// Default to wall clock when callers omit a custom clock.
	if nowFn == nil {
		nowFn = time.Now
	}
	return &RuntimeConnectService{
		store:          deps.Store,
		verifier:       deps.Verifier,
		masterKey:      append([]byte(nil), deps.MasterKey...),
		managedConnect: deps.ManagedConnect,
		redirectURI:    strings.TrimSpace(deps.RedirectURI),
		validator:      deps.Validator,
		now:            nowFn,
	}
}

// MountRoutes registers POST /v1/connect/sessions and GET /v1/connect/status authenticated strictly by Execution Token.
func (s *RuntimeConnectService) MountRoutes(r chi.Router) {
	// Refuse mounting when service or router is nil.
	if s == nil || r == nil {
		return
	}
	r.Post("/v1/connect/sessions", s.handleStartConnectSession)
	r.Get("/v1/connect/status", s.handleConnectStatus)
}

// MintActionForExecutionError inspects execErr for missing/expired end-user OAuth connections and,
// whenever a concrete end_user_ref is present, mints a one-time OAuth connect session URL in-band
// so the caller or AI agent can guide the user through authorization and resume cleanly.
func (s *RuntimeConnectService) MintActionForExecutionError(
	ctx context.Context,
	execErr error,
	fallbackServiceSlug string,
	selectorAuthType string,
	selectorAuthName string,
	returnURL string,
) (*RuntimeActionRequired, bool) {
	// Skip in-band connect link minting when runtime connect service is unconfigured or no error occurred.
	if s == nil || s.store == nil || execErr == nil {
		return nil, false
	}
	bucketID, serviceID, endUserRef, authType, authName, reason, ok := extractOAuthActionFromError(execErr, selectorAuthType, selectorAuthName)
	// Require concrete bucket, service, and end_user_ref identity before minting a connect link.
	if !ok || bucketID == uuid.Nil || serviceID == uuid.Nil || strings.TrimSpace(endUserRef) == "" {
		return nil, false
	}

	safeReturnURL := strings.TrimSpace(returnURL)
	// Drop malformed return URLs rather than blocking connect-link generation or introducing open redirects.
	if safeReturnURL != "" && !isAbsoluteHTTPURL(safeReturnURL) {
		safeReturnURL = ""
	}

	resp, resolvedAuthName, err := s.startSessionForResolvedTarget(ctx, bucketID, serviceID, endUserRef, authType, authName, safeReturnURL, nil, nil)
	// Log a sanitized warning and fall back to standard connection_required failure if provider OAuth config is incomplete.
	if err != nil {
		slog.WarnContext(ctx, "In-band OAuth connect session creation unavailable",
			slog.String("error_code", "runtime_connect_inband_failed"),
			slog.String("reason", reason),
		)
		return nil, false
	}

	serviceSlug := s.resolvePublicServiceSlug(ctx, serviceID, fallbackServiceSlug)
	return &RuntimeActionRequired{
		Type:         runtimeActionOAuthConnect,
		Reason:       reason,
		Service:      serviceSlug,
		AuthName:     resolvedAuthName,
		AuthorizeURL: resp.AuthorizeURL,
		ExpiresAt:    resp.ExpiresAt.UTC().Format(time.RFC3339),
	}, true
}

// MintMCPConnectAction adapts MintActionForExecutionError to sandbox.TokenMCPHandler's callback contract
// without introducing a circular import between sandbox and api.
func (s *RuntimeConnectService) MintMCPConnectAction(
	ctx context.Context,
	execErr error,
	fallbackServiceSlug string,
	selector sandbox.TokenExecutionSelector,
) (*sandbox.MCPActionRequired, bool) {
	action, ok := s.MintActionForExecutionError(ctx, execErr, fallbackServiceSlug, selector.AuthType, selector.AuthName, selector.ReturnURL)
	// Propagate nil cleanly when the error does not support in-band OAuth connect.
	if !ok || action == nil {
		return nil, false
	}
	return &sandbox.MCPActionRequired{
		Type:         action.Type,
		Reason:       action.Reason,
		Service:      action.Service,
		AuthName:     action.AuthName,
		AuthorizeURL: action.AuthorizeURL,
		ExpiresAt:    action.ExpiresAt,
	}, true
}

// handleStartConnectSession handles POST /v1/connect/sessions using only a Bearer Execution Token,
// deriving the bucket from the token's bound scope without exposing bucket_id or requiring admin credentials.
func (s *RuntimeConnectService) handleStartConnectSession(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.runtime.connect.start")
	defer span.End()

	identity, ok := s.authenticateConnectToken(ctx, w, r)
	// Reject invalid, revoked, or expired Execution Tokens fail-closed.
	if !ok {
		return
	}
	recordRuntimeTokenSpanAttrs(span, identity)

	var req RuntimeConnectSessionRequest
	// Strictly decode one bounded JSON body without unknown fields.
	if err := decodeOneStrictJSON(http.MaxBytesReader(w, r.Body, maxRuntimeConnectBodyBytes), &req); err != nil {
		writeRuntimeExecuteError(w, http.StatusBadRequest, "invalid_connect_request", "The connect session request body is invalid.", false)
		return
	}

	serviceRef := strings.TrimSpace(req.Service)
	endUserRef := strings.TrimSpace(req.EndUserRef)
	returnURL := strings.TrimSpace(req.ReturnURL)
	// Require a target service identifier before resolving scope or bindings.
	if serviceRef == "" {
		writeRuntimeExecuteError(w, http.StatusBadRequest, "invalid_connect_request", "service is required.", false)
		return
	}
	// Reject oversized or control-character end_user_ref values.
	if len(endUserRef) > 255 || containsRuntimeControlChars(endUserRef) {
		writeRuntimeExecuteError(w, http.StatusBadRequest, "invalid_connect_request", "end_user_ref is invalid.", false)
		return
	}
	// Enforce absolute HTTP(S) return URLs when supplied.
	if returnURL != "" && !isAbsoluteHTTPURL(returnURL) {
		writeRuntimeExecuteError(w, http.StatusBadRequest, "invalid_connect_return_url", "return_url must be an absolute http or https URL.", false)
		return
	}
	// Verified actor-bound tokens cannot initiate connect sessions for arbitrary caller-supplied end_user_ref values.
	if strings.TrimSpace(identity.VerifiedActorFingerprint) != "" {
		writeRuntimeExecuteError(w, http.StatusForbidden, "actor_binding_mismatch", "Verified actor-bound tokens cannot supply arbitrary end_user_ref values.", false)
		return
	}

	serviceID, serviceSlug, bucketID, statusCode, errCode, errMsg := s.resolveAuthorizedServiceAndBucket(ctx, identity, serviceRef)
	// Fail closed when the service is unknown, outside token scope, or lacks a bound bucket.
	if errCode != "" {
		span.SetStatus(codes.Error, errCode)
		writeRuntimeExecuteError(w, statusCode, errCode, errMsg, false)
		return
	}

	resolvedEndUserRef, resolvedAuthHint, statusCode, errCode, errMsg := s.resolveAuthorizedConnectEndUserRef(ctx, identity, bucketID, serviceID, endUserRef, req.AuthName)
	// Fail closed when dynamic callers omit end_user_ref or fixed-binding tokens attempt cross-user access.
	if errCode != "" {
		span.SetStatus(codes.Error, errCode)
		writeRuntimeExecuteError(w, statusCode, errCode, errMsg, false)
		return
	}

	resp, authName, err := s.startSessionForResolvedTarget(ctx, bucketID, serviceID, resolvedEndUserRef, req.AuthType, resolvedAuthHint, returnURL, req.ResourceInput, req.Scopes)
	// Surface reviewed validation/configuration errors cleanly without leaking internal UUIDs or OAuth client secrets.
	if err != nil {
		var rtErr connectRuntimeHTTPError
		if errors.As(err, &rtErr) {
			code := strings.TrimSpace(rtErr.code)
			if code == "" {
				code = "connect_session_failed"
			}
			span.SetStatus(codes.Error, code)
			writeRuntimeExecuteError(w, rtErr.status, code, rtErr.message, rtErr.status >= 500)
			return
		}
		span.SetStatus(codes.Error, "connect_session_failed")
		slog.ErrorContext(ctx, "Failed to start runtime connect session", slog.String("error_code", "runtime_connect_start_failed"))
		writeRuntimeExecuteError(w, http.StatusInternalServerError, "connect_session_failed", "The Engine could not start an OAuth connect session.", true)
		return
	}

	span.SetAttributes(attribute.String("service.slug", serviceSlug))
	writeRESTExecutionJSON(w, http.StatusOK, RuntimeConnectSessionResponse{
		Service:      serviceSlug,
		AuthName:     authName,
		AuthorizeURL: resp.AuthorizeURL,
		ExpiresAt:    resp.ExpiresAt.UTC().Format(time.RFC3339),
	})
}

// handleConnectStatus handles GET /v1/connect/status?service=<slug>&end_user_ref=<ref>[&auth_name=<name>]
// so callers and frontends can check whether a user's OAuth connection is active without admin keys or bucket IDs.
func (s *RuntimeConnectService) handleConnectStatus(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.runtime.connect.status")
	defer span.End()

	identity, ok := s.authenticateConnectToken(ctx, w, r)
	// Reject invalid, revoked, or expired Execution Tokens fail-closed.
	if !ok {
		return
	}
	recordRuntimeTokenSpanAttrs(span, identity)

	serviceRef := strings.TrimSpace(r.URL.Query().Get("service"))
	endUserRef := strings.TrimSpace(r.URL.Query().Get("end_user_ref"))
	authNameFilter := strings.TrimSpace(r.URL.Query().Get("auth_name"))
	// Require a target service query parameter before resolving scope or bindings.
	if serviceRef == "" {
		writeRuntimeExecuteError(w, http.StatusBadRequest, "invalid_connect_request", "service query parameter is required.", false)
		return
	}
	// Reject oversized or control-character query values.
	if len(endUserRef) > 255 || containsRuntimeControlChars(endUserRef) || containsRuntimeControlChars(authNameFilter) {
		writeRuntimeExecuteError(w, http.StatusBadRequest, "invalid_connect_request", "Query parameters contain invalid characters.", false)
		return
	}
	// Verified actor-bound tokens cannot probe arbitrary caller-supplied end_user_ref connection statuses.
	if strings.TrimSpace(identity.VerifiedActorFingerprint) != "" {
		writeRuntimeExecuteError(w, http.StatusForbidden, "actor_binding_mismatch", "Verified actor-bound tokens cannot query arbitrary end_user_ref statuses.", false)
		return
	}

	serviceID, serviceSlug, bucketID, statusCode, errCode, errMsg := s.resolveAuthorizedServiceAndBucket(ctx, identity, serviceRef)
	// Fail closed when the service is unknown, outside token scope, or lacks a bound bucket.
	if errCode != "" {
		span.SetStatus(codes.Error, errCode)
		writeRuntimeExecuteError(w, statusCode, errCode, errMsg, false)
		return
	}

	resolvedEndUserRef, resolvedAuthFilter, statusCode, errCode, errMsg := s.resolveAuthorizedConnectEndUserRef(ctx, identity, bucketID, serviceID, endUserRef, authNameFilter)
	// Fail closed when dynamic callers omit end_user_ref or fixed-binding tokens attempt cross-user status probing.
	if errCode != "" {
		span.SetStatus(codes.Error, errCode)
		writeRuntimeExecuteError(w, statusCode, errCode, errMsg, false)
		return
	}

	conns, err := s.store.ListAuthConnections(ctx, bucketID, &serviceID, resolvedEndUserRef)
	// Surface storage outages cleanly without leaking SQL details.
	if err != nil {
		span.SetStatus(codes.Error, "connect_status_failed")
		writeRuntimeExecuteError(w, http.StatusServiceUnavailable, "connect_status_unavailable", "Connection status could not be loaded.", true)
		return
	}

	resp := RuntimeConnectStatusResponse{
		Service:    serviceSlug,
		EndUserRef: resolvedEndUserRef,
		Connected:  false,
		Status:     "not_connected",
		AuthName:   resolvedAuthFilter,
	}
	// Evaluate matching connections: prefer an active connected row over a reconnect_required row.
	for _, conn := range conns {
		if resolvedAuthFilter != "" && conn.AuthName != resolvedAuthFilter {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(conn.RefreshState), "reconnect_required") {
			if !resp.Connected {
				resp.Status = "reconnect_required"
				resp.AuthName = conn.AuthName
			}
			continue
		}
		resp.Connected = true
		resp.Status = "connected"
		resp.AuthName = conn.AuthName
		break
	}
	writeRESTExecutionJSON(w, http.StatusOK, resp)
}

// authenticateConnectToken validates one Execution Token bearer credential for /v1/connect/* routes.
func (s *RuntimeConnectService) authenticateConnectToken(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
) (auth.ExecutionTokenIdentity, bool) {
	rawToken, ok := strictRuntimeBearerToken(r)
	// Reject missing or malformed Authorization: Bearer credentials without control-plane fallback.
	if !ok || s.validator == nil {
		writeRuntimeExecuteError(w, http.StatusUnauthorized, "authentication_required", "A valid Execution Token bearer credential is required.", false)
		return auth.ExecutionTokenIdentity{}, false
	}
	identity, err := s.validator.ValidateExecutionToken(ctx, rawToken)
	// Collapse expired, revoked, and unknown tokens into one 401 response.
	if err != nil {
		writeRuntimeExecuteError(w, http.StatusUnauthorized, "invalid_execution_token", "The presented Execution Token is invalid or inactive.", false)
		return auth.ExecutionTokenIdentity{}, false
	}
	now := s.now().UTC()
	// Enforce effective expiry ceiling across child and parent tokens.
	if effExp := effectiveRuntimeTokenExpiry(identity); effExp != nil && !now.Before(*effExp) {
		writeRuntimeExecuteError(w, http.StatusUnauthorized, "invalid_execution_token", "The presented Execution Token has expired.", false)
		return auth.ExecutionTokenIdentity{}, false
	}
	// Require runtime or mcp transport eligibility to use runtime connect endpoints.
	if !identity.AllowsTransport(auth.ExecutionTransportRuntime) && !identity.AllowsTransport(auth.ExecutionTransportMCP) {
		writeRuntimeExecuteError(w, http.StatusForbidden, "token_transport_forbidden", "The presenting Execution Token is not authorized for runtime connect operations.", false)
		return auth.ExecutionTokenIdentity{}, false
	}
	return identity, true
}

// resolveAuthorizedServiceAndBucket resolves a caller service ref against workspace services, enforces
// that the Execution Token authorizes at least one operation on that service, and resolves its bound bucket.
func (s *RuntimeConnectService) resolveAuthorizedServiceAndBucket(
	ctx context.Context,
	identity auth.ExecutionTokenIdentity,
	serviceRef string,
) (serviceID uuid.UUID, serviceSlug string, bucketID uuid.UUID, httpStatus int, errCode, errMsg string) {
	// Fail closed when backing store is unconfigured.
	if s.store == nil {
		return uuid.Nil, "", uuid.Nil, http.StatusServiceUnavailable, "runtime_unavailable", "Workspace service storage is unavailable."
	}
	services, err := s.store.ListWorkspaceServices(ctx, nil)
	if err != nil {
		return uuid.Nil, "", uuid.Nil, http.StatusServiceUnavailable, "runtime_unavailable", "Workspace services could not be loaded."
	}
	normRef := strings.ToLower(strings.TrimSpace(serviceRef))
	var matched *store.WorkspaceService
	for i := range services {
		svc := services[i]
		canonicalSlug := strings.ToLower(strings.TrimSpace(svc.ServiceSlug))
		bareSlug := stripServiceScopePrefix(canonicalSlug)
		// Match by exact service UUID, canonical "@provider/<slug>", or bare "<slug>".
		if strings.EqualFold(svc.ServiceID.String(), normRef) || canonicalSlug == normRef || (bareSlug != "" && bareSlug == normRef) {
			copied := svc
			matched = &copied
			break
		}
	}
	// Return 403/404 cleanly when no workspace service matches serviceRef.
	if matched == nil {
		return uuid.Nil, "", uuid.Nil, http.StatusNotFound, "service_not_found", "The requested workspace service was not found."
	}
	canonicalSlug := strings.TrimSpace(matched.ServiceSlug)
	publicSlug := stripServiceScopePrefix(canonicalSlug)
	// Require the Execution Token to authorize at least one operation on this service (directly or via wildcard).
	if !executionTokenAuthorizesService(identity, canonicalSlug, publicSlug, matched.ServiceID) {
		return uuid.Nil, "", uuid.Nil, http.StatusForbidden, "token_operation_forbidden", "The presenting Execution Token does not authorize this service."
	}
	resolvedBucket, bErr := sandbox.ResolveTokenServiceBucket(identity, canonicalSlug, matched.ServiceID)
	// Fail closed when no bucket is bound or bucket overrides conflict for this service.
	if bErr != nil || resolvedBucket == uuid.Nil {
		return uuid.Nil, "", uuid.Nil, http.StatusConflict, "bucket_required", "No credential bucket is bound on this Execution Token for the requested service."
	}
	return matched.ServiceID, publicSlug, resolvedBucket, http.StatusOK, "", ""
}

// resolveAuthorizedConnectEndUserRef enforces token binding isolation on /v1/connect/* routes:
// fixed-binding tokens are strictly confined to their pinned AuthConnection's end_user_ref (preventing
// cross-tenant probing or connect-link minting), whereas dynamic tokens require a caller-supplied end_user_ref.
func (s *RuntimeConnectService) resolveAuthorizedConnectEndUserRef(
	ctx context.Context,
	identity auth.ExecutionTokenIdentity,
	bucketID, serviceID uuid.UUID,
	requestedEndUserRef, requestedAuthName string,
) (endUserRef, authName string, httpStatus int, errCode, errMsg string) {
	reqUser := strings.TrimSpace(requestedEndUserRef)
	reqAuth := strings.TrimSpace(requestedAuthName)

	// Fixed-binding tokens may only inspect or reconnect their own pinned connection for serviceID.
	if identity.BindingMode == store.ExecutionTokenBindingFixed {
		var matchedBinding *store.ExecutionTokenBinding
		for i := range identity.Bindings {
			b := identity.Bindings[i]
			if b.ServiceID != serviceID || b.AuthConnectionID == uuid.Nil {
				continue
			}
			// Prefer exact auth_name match when requested, or accept a service-wide binding with blank auth_name.
			if reqAuth != "" && strings.TrimSpace(b.AuthName) != "" && !strings.EqualFold(strings.TrimSpace(b.AuthName), reqAuth) {
				continue
			}
			copied := b
			matchedBinding = &copied
			break
		}
		// Reject fixed-binding tokens that do not carry a pinned connection for this service.
		if matchedBinding == nil {
			return "", "", http.StatusForbidden, "token_binding_required", "Fixed-binding tokens require a pinned service binding for connect operations."
		}
		conn, err := s.store.GetAuthConnectionByIDForBuckets(ctx, matchedBinding.AuthConnectionID, []uuid.UUID{bucketID})
		// Fail closed if the pinned connection cannot be loaded inside the token's bound bucket.
		if err != nil || conn == nil || conn.ServiceID != serviceID || strings.TrimSpace(conn.EndUserRef) == "" {
			return "", "", http.StatusForbidden, "token_binding_required", "The token's pinned connection could not be resolved in this bucket."
		}
		pinnedUser := strings.TrimSpace(conn.EndUserRef)
		// Reject any caller attempt to target a different end_user_ref than the pinned binding owner.
		if reqUser != "" && reqUser != pinnedUser {
			return "", "", http.StatusForbidden, "token_binding_mismatch", "Fixed-binding tokens may only access their pinned end_user_ref."
		}
		effectiveAuth := reqAuth
		// Narrow to the pinned auth scheme name when the caller omitted auth_name.
		if effectiveAuth == "" {
			effectiveAuth = strings.TrimSpace(matchedBinding.AuthName)
		}
		return pinnedUser, effectiveAuth, http.StatusOK, "", ""
	}

	// Dynamic tokens require an explicit caller-supplied end_user_ref.
	if reqUser == "" {
		return "", "", http.StatusBadRequest, "invalid_connect_request", "service and end_user_ref are required."
	}
	return reqUser, reqAuth, http.StatusOK, "", ""
}

// startSessionForResolvedTarget resolves service OAuth config (inferring auth_type when only auth_name is known)
// and creates a one-time OAuth or hosted-input connect session inside bucketID.
func (s *RuntimeConnectService) startSessionForResolvedTarget(
	ctx context.Context,
	bucketID, serviceID uuid.UUID,
	endUserRef, authType, authName, returnURL string,
	resourceInput map[string]string,
	scopes []string,
) (connectSessionStartResponse, string, error) {
	call := connectAdminCall{
		bucketID:  bucketID,
		serviceID: serviceID,
		authType:  canonicalConnectAuthType(authType),
		authName:  strings.TrimSpace(authName),
	}
	// When only auth_name is known (for example from ConnectionRequiredError or a caller hint),
	// infer its canonical browser-connect auth_type from the service's AuthConfigs so resolveConnectAuthSelector succeeds cleanly.
	if call.authName != "" && call.authType == "" {
		if metadata, err := loadConnectRuntimeMetadata(ctx, s.store, s.verifier, call, "", uuid.Nil); err == nil && metadata != nil {
			if inferred := inferConnectAuthTypeForName(metadata.AuthConfigs, call.authName); inferred != "" {
				call.authType = inferred
			} else {
				// Fall back to implicit single-scheme selection if the name did not match a browser-connect config.
				call.authName = ""
			}
		} else {
			call.authName = ""
		}
	}
	resolved, err := resolveConnectRuntimeConfig(ctx, s.store, s.verifier, call, s.masterKey, s.managedConnect, s.redirectURI)
	if err != nil {
		return connectSessionStartResponse{}, "", err
	}
	resp, err := createConnectSession(ctx, s.store, call, endUserRef, uuid.Nil, returnURL, resourceInput, scopes, resolved, s.masterKey)
	if err != nil {
		return connectSessionStartResponse{}, "", err
	}
	return resp, resolved.authName, nil
}

// resolvePublicServiceSlug maps serviceID to a clean user-facing slug without exposing internal UUIDs when possible.
func (s *RuntimeConnectService) resolvePublicServiceSlug(ctx context.Context, serviceID uuid.UUID, fallback string) string {
	// Prefer exact workspace service lookup so Capability Apps failing on a downstream service report the downstream service name.
	if s != nil && s.store != nil && serviceID != uuid.Nil {
		if services, err := s.store.ListWorkspaceServices(ctx, nil); err == nil {
			for _, svc := range services {
				if svc.ServiceID == serviceID && strings.TrimSpace(svc.ServiceSlug) != "" {
					return stripServiceScopePrefix(svc.ServiceSlug)
				}
			}
		}
	}
	if clean := stripServiceScopePrefix(fallback); clean != "" {
		return clean
	}
	return serviceID.String()
}

// extractOAuthActionFromError unwraps ConnectionRequiredError or ReconnectRequiredError into connect session coordinates.
func extractOAuthActionFromError(
	execErr error,
	fallbackAuthType string,
	fallbackAuthName string,
) (bucketID, serviceID uuid.UUID, endUserRef, authType, authName, reason string, ok bool) {
	var connReq *sandbox.ConnectionRequiredError
	// Handle missing end-user OAuth connection errors.
	if errors.As(execErr, &connReq) && connReq != nil {
		bID, bErr := uuid.Parse(strings.TrimSpace(connReq.BucketID))
		sID, sErr := uuid.Parse(strings.TrimSpace(connReq.ServiceID))
		if bErr != nil || sErr != nil {
			return uuid.Nil, uuid.Nil, "", "", "", "", false
		}
		name := strings.TrimSpace(connReq.AuthName)
		if name == "" {
			name = strings.TrimSpace(fallbackAuthName)
		}
		return bID, sID, strings.TrimSpace(connReq.EndUserRef), strings.TrimSpace(fallbackAuthType), name, "connection_required", true
	}
	var reconnReq *sandbox.ReconnectRequiredError
	// Handle expired or revoked OAuth connection errors that require re-authorization.
	if errors.As(execErr, &reconnReq) && reconnReq != nil {
		bID, bErr := uuid.Parse(strings.TrimSpace(reconnReq.BucketID))
		sID, sErr := uuid.Parse(strings.TrimSpace(reconnReq.ServiceID))
		if bErr != nil || sErr != nil {
			return uuid.Nil, uuid.Nil, "", "", "", "", false
		}
		aType := strings.TrimSpace(reconnReq.AuthType)
		if aType == "" {
			aType = strings.TrimSpace(fallbackAuthType)
		}
		aName := strings.TrimSpace(reconnReq.AuthName)
		if aName == "" {
			aName = strings.TrimSpace(fallbackAuthName)
		}
		return bID, sID, strings.TrimSpace(reconnReq.EndUserRef), aType, aName, "reconnect_required", true
	}
	return uuid.Nil, uuid.Nil, "", "", "", "", false
}

// inferConnectAuthTypeForName finds the canonical browser-connect auth_type matching authName in AuthConfigs.
func inferConnectAuthTypeForName(auths fusedobject.AuthConfigs, authName string) string {
	target := strings.TrimSpace(authName)
	for i := range auths {
		if strings.TrimSpace(auths[i].Name) == target {
			return runtimeConnectAuthType(auths[i])
		}
	}
	return ""
}

// executionTokenAuthorizesService reports whether identity allows at least one operation targeting serviceSlug or serviceID,
// including surface-qualified MCP (`<service>/mcp:<op>`) and A2A (`<service>/a2a:<action>`) grants.
func executionTokenAuthorizesService(identity auth.ExecutionTokenIdentity, canonicalSlug, bareSlug string, serviceID uuid.UUID) bool {
	normCanonical := strings.ToLower(strings.TrimSpace(canonicalSlug))
	normBare := strings.ToLower(strings.TrimSpace(bareSlug))
	normID := strings.ToLower(serviceID.String())
	for _, op := range identity.AllowedOperations {
		// Extract the canonical lowercase base target so MCP-only or A2A-only tokens authorize OAuth connect sessions.
		normTarget, ok := auth.BaseTargetFromOperation(op)
		// Skip malformed allowlist entries cleanly.
		if !ok {
			continue
		}
		// Match canonical scoped slug, unambiguous bare slug, or raw service UUID.
		if normTarget == normCanonical || (normBare != "" && normTarget == normBare) || normTarget == normID {
			return true
		}
	}
	return false
}

// stripServiceScopePrefix removes an optional "@provider/" prefix so user-facing slugs read cleanly (e.g. "github").
func stripServiceScopePrefix(slug string) string {
	trimmed := strings.TrimSpace(slug)
	// Preserve bare slugs without a scope prefix unchanged.
	if !strings.HasPrefix(trimmed, "@") {
		return trimmed
	}
	if _, bare, ok := strings.Cut(trimmed, "/"); ok && strings.TrimSpace(bare) != "" {
		return strings.TrimSpace(bare)
	}
	return trimmed
}

// containsRuntimeControlChars reports whether s contains ASCII control characters (0x00..0x1f or 0x7f).
func containsRuntimeControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}
