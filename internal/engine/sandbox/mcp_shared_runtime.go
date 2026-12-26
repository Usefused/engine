package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	enginev1 "github.com/Usefused/engine/internal/engine/grpc/v1"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authselector"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"google.golang.org/grpc/metadata"
)

// maxMCPPhysicalResultBytes bounds both buffered provider bytes and the exact
// JSON value returned to the sandboxed child runtime.
const maxMCPPhysicalResultBytes = 1 << 20

// mcpPaginationIntentUnknown fails closed if a newer Engine reason reaches an older MCP adapter.
const mcpPaginationIntentUnknown = "mcp_pagination_intent_invalid: omit pagination, then use search_docs to confirm whether this operation supports a lower pagination.maxPages bound"

// mcpCallRequest preserves params as JSON until exact catalogue kind is known,
// retaining exact input bytes until physical parameter decoding.
type mcpCallRequest struct {
	OperationID    string                       `json:"operation_id"`
	Params         json.RawMessage              `json:"params"`
	Pagination     *mcpPhysicalPaginationIntent `json:"pagination,omitempty"`
	IdempotencyKey *string                      `json:"idempotency_key,omitempty"`
}

type mcpIdempotencyKeyCtxKey struct{}

// WithMCPIdempotencyKey attaches an optional caller-supplied MCP idempotency key to ctx
// so Unified App execution enforces Phase 4 fused_app_requests write fencing across transports.
func WithMCPIdempotencyKey(ctx context.Context, idempotencyKey string) context.Context {
	return context.WithValue(ctx, mcpIdempotencyKeyCtxKey{}, idempotencyKey)
}

// MCPIdempotencyKeyFromContext extracts the MCP idempotency key attached to ctx, if any.
func MCPIdempotencyKeyFromContext(ctx context.Context) string {
	// Guard nil contexts defensively so direct callers never panic.
	if ctx == nil {
		return ""
	}
	key, _ := ctx.Value(mcpIdempotencyKeyCtxKey{}).(string)
	return key
}

// MCPUnifiedAppCallError carries a deterministic HTTP status, stable error code,
// and closed recovery metadata from Unified App request fencing back to /mcp/call.
type MCPUnifiedAppCallError struct {
	Status            int
	Code              string
	Message           string
	RecoveryAction    string
	ExecuteRequest    string
	ProviderExecution string
}

// Error formats the public error code and message for callers inspecting error text directly.
func (e *MCPUnifiedAppCallError) Error() string {
	// Return an empty string safely if a typed nil error pointer is formatted.
	if e == nil {
		return ""
	}
	// Prefix with the machine-readable code when both code and prose exist.
	if e.Code != "" && e.Message != "" {
		return e.Code + ": " + e.Message
	}
	// Fall back to whichever diagnostic string is non-empty.
	if e.Message != "" {
		return e.Message
	}
	return e.Code
}

// Unwrap maps HTTP 400/403/404/503 statuses onto the established MCP capability sentinels
// so callers using errors.Is continue matching while mapUnifiedAppMCPCallError preserves codes.
func (e *MCPUnifiedAppCallError) Unwrap() error {
	// Guard nil receivers before inspecting status codes.
	if e == nil {
		return nil
	}
	switch e.Status {
	case http.StatusBadRequest:
		return ErrMCPCapabilityInvalidInput
	case http.StatusForbidden:
		return ErrMCPCapabilityForbidden
	case http.StatusNotFound:
		return ErrMCPCapabilityNotFound
	case http.StatusServiceUnavailable:
		return ErrMCPCapabilityUnavailable
	default:
		return nil
	}
}

// mcpPhysicalPaginationIntent mirrors the generated SDK's provider-neutral page ceiling without entering provider params.
type mcpPhysicalPaginationIntent struct {
	MaxPages int `json:"maxPages"`
}

// mcpCallResponse mirrors callClient.ts's CallResponse -- exactly one of
// Result/Error is set. Result is left as json.RawMessage rather than a Go
// string so a JSON vendor response reaches the script as a parsed value,
// not a double-encoded string.
type mcpCallResponse struct {
	Result            json.RawMessage `json:"result,omitempty"`
	Error             string          `json:"error,omitempty"`
	Code              string          `json:"code,omitempty"`
	RecoveryAction    string          `json:"recovery_action,omitempty"`
	ExecuteRequest    string          `json:"execute_request,omitempty"`
	ProviderExecution string          `json:"provider_execution,omitempty"`
	AutomaticReplay   *bool           `json:"automatic_replay,omitempty"`
	AuthAction        *mcpAuthAction  `json:"auth_action,omitempty"`
}

// mcpAuthAction carries one Engine-created browser handoff without exposing
// bucket, service, user, token, or provider credential identifiers.
type mcpAuthAction struct {
	Action        string `json:"action"`
	URL           string `json:"url"`
	ElicitationID string `json:"elicitation_id"`
	ExpiresAt     string `json:"expires_at"`
}

// mcpConnectedAuthRequirement normalizes physical and Unified remediation onto one session creator.
type mcpConnectedAuthRequirement struct {
	Code, Action, BucketID, ServiceID, EndUserRef string
}

// mcpCallHandler is call()'s only server-side entrypoint (design doc,
// "No I/O outside call()" -- the shared runtime's sandboxed process has no
// other path to a vendor API). This boundary resolves the authenticated
// session and catalogue kind, keeps physical execution controls separate
// from provider params, validates the public shape, then hands the request to
// the same engineExecuteCore path used by gRPC. Provider routing and pagination
// policy remain owned by the canonical Dispatcher.
func mcpCallHandler(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := extractBearerToken(r)
	// Only a live session identifier may reach either catalogue namespace.
	if !ok {
		writeMCPCallResult(w, http.StatusUnauthorized, mcpCallResponse{Error: "Authorization header required"})
		return
	}

	sess, ok := lookupMCPSession(sessionID)
	// Session lookup preserves the established tenant boundary for both kinds.
	if !ok {
		automaticReplay := false
		writeMCPCallResult(w, http.StatusNotFound, mcpCallResponse{
			Error: "MCP bridge session is unavailable; reinitialize the MCP connection instead of inventing a session ID",
			Code:  "MCP_BRIDGE_SESSION_UNAVAILABLE", RecoveryAction: "reinitialize_connection",
			ExecuteRequest: "reformat_if_session_state_used", ProviderExecution: "not_started", AutomaticReplay: &automaticReplay,
		})
		return
	}
	callCtx, cancel := mcpSessionRequestContext(r.Context(), sess)
	defer cancel()
	r = r.WithContext(callCtx)

	// Re-validate bearer token and active Unified App traffic target on every /mcp/call
	// so revoked tokens stop immediately and post-promotion sessions must reconnect.
	identity, err := validateMCPToken(callCtx, sess.appID, sess.token)
	// Enforce strict token ID and non-nil caller principal equality matching authenticateMCPStreamableSession.
	if err != nil || identity.TokenID != sess.tokenID || identity.PrincipalID == uuid.Nil || identity.PrincipalID != sess.principalID {
		writeMCPCallResult(w, http.StatusUnauthorized, mcpCallResponse{Error: "MCP session authorization expired or revoked; reconnect the MCP client", Code: "MCP_AUTH_INVALID"})
		return
	}

	var req mcpCallRequest
	statusCode, errorCode := decodeBoundedMCPCallRequest(w, r, &req)
	// Internal child-runtime calls share the public MCP payload budget before decoding.
	if statusCode != 0 {
		recordMCPCallLimit(r.Context(), sess, errorCode)
		writeMCPCallResult(w, statusCode, mcpCallResponse{Error: errorCode})
		return
	}

	op, ok := resolveSessionFixtureOperation(sess, req.OperationID)
	// Unknown names remain indistinguishable from entries outside this session.
	if !ok {
		// Tier-1 enforcement (design doc, Trust and Governance Model): an
		// operationId outside this server's registered set fails to resolve
		// here, before any credential or vendor is ever touched.
		slog.WarnContext(r.Context(), "mcp call() rejected: unregistered operationId",
			slog.String("operation_id", req.OperationID))
		writeMCPCallResult(w, http.StatusNotFound, mcpCallResponse{Error: fmt.Sprintf("unknown operationId %q", req.OperationID)})
		return
	}

	// Unified Apps execute strictly through the shared v2 entry dispatcher with
	// per-operation token checks and native-vs-function pagination rules.
	if identity.Kind == store.AppKindUnifiedApp {
		handleUnifiedAppMCPCall(callCtx, w, sess, identity, op, req)
		return
	}

	params, intent, statusCode, failure := decodeMCPPhysicalCallInput(op, req)
	// Provider input and execution controls must both be admitted before dispatch.
	if statusCode != 0 {
		slog.WarnContext(r.Context(), "mcp call() rejected: physical input validation failed",
			slog.String("operation_id", req.OperationID))
		writeMCPCallResult(w, statusCode, failure)
		return
	}

	result, err := dispatchMCPCall(r.Context(), sess, req.OperationID, params, intent)
	// Connected-auth failures create one browser handoff before the bounded bridge response is emitted.
	if err != nil {
		if statusCode, failure, handled := mcpConnectedAuthResponse(r.Context(), sess, err, "not_started"); handled {
			writeMCPCallResult(w, statusCode, failure)
			return
		}
		// Every other physical provider failure retains its established response path.
		statusCode, failure := boundedMCPPhysicalCallResponse(req.OperationID, err)
		recordMCPCallLimit(r.Context(), sess, failure.Error)
		writeMCPCallResult(w, statusCode, failure)
		return
	}

	writeMCPCallResult(w, http.StatusOK, mcpCallResponse{Result: result})
}

// handleUnifiedAppMCPCall enforces token allowlists, pagination rules, output limits,
// and connected-auth elicitation for Unified App v2 public exports invoked via /mcp/call.
func handleUnifiedAppMCPCall(ctx context.Context, w http.ResponseWriter, sess *mcpSession, identity auth.RuntimeIdentity, op *FixtureOperation, req mcpCallRequest) {
	// Reject exports disallowed by the live token policy even if present in an older session fixture.
	if !identity.AllowsOperation(req.OperationID) {
		writeMCPCallResult(w, http.StatusForbidden, mcpCallResponse{Error: "token does not allow this operation", Code: "operation_not_allowed"})
		return
	}
	adapter := loadMCPCapabilityAdapter()
	// Fail closed if the shared Unified App executor is unavailable on this Engine process.
	if adapter == nil {
		writeMCPCallResult(w, http.StatusServiceUnavailable, mcpCallResponse{Error: "unified app runtime is unavailable"})
		return
	}
	var intent *engine.PaginationIntent
	var err error
	// Function exports reject pagination controls and pass raw JSON input (already validated by json.RawMessage decode) to the JS/WASM sandbox.
	if op.Kind == "function" {
		if req.Pagination != nil {
			writeMCPCallResult(w, http.StatusBadRequest, mcpCorrectArgumentsResponse("mcp_pagination_not_supported", "function exports do not support pagination"))
			return
		}
	} else {
		// Native exports reuse physical parameter validation and reject pagination on non-read methods.
		var statusCode int
		var failure mcpCallResponse
		_, intent, statusCode, failure = decodeMCPPhysicalCallInput(op, req)
		// Abort immediately on invalid physical parameters or pagination bounds.
		if statusCode != 0 {
			writeMCPCallResult(w, statusCode, failure)
			return
		}
		// Mutation exports never accept pagination even when the underlying spec declared paging metadata.
		if intent != nil && !isMCPReadMethod(op.Method) {
			writeMCPCallResult(w, http.StatusBadRequest, mcpCorrectArgumentsResponse("mcp_pagination_not_supported", "pagination is not supported for non-read operations"))
			return
		}
	}
	// Reject an explicitly empty idempotency_key string before touching Unified App admission.
	if req.IdempotencyKey != nil && *req.IdempotencyKey == "" {
		writeMCPCallResult(w, http.StatusBadRequest, mcpCorrectArgumentsResponse("invalid_request", "a valid idempotency_key is required"))
		return
	}
	rawParams := req.Params
	// Default omitted input to an empty object so downstream validators see a uniform JSON root.
	if len(rawParams) == 0 {
		rawParams = json.RawMessage(`{}`)
	}
	ctx = contextWithExecutionTransport(ctx, models.EngineExecutionTransportMCP)
	ctx = contextWithMCPConnectionSelectors(ctx)
	ctx = WithMCPAuthContext(ctx, sess.authContext)
	// Forward any caller-supplied MCP idempotency_key into Unified App request fencing.
	if req.IdempotencyKey != nil {
		ctx = WithMCPIdempotencyKey(ctx, *req.IdempotencyKey)
	}
	envelope, err := adapter.ExecuteUnifiedAppMCPOperation(ctx, identity, req.OperationID, rawParams, intent)
	// Surface connected-auth elicitation before mapping remaining failures onto bounded MCP statuses.
	if err != nil {
		// Connected-auth failures still initiate browser handoff elicitation on Unified App calls.
		if statusCode, failure, handled := mcpConnectedAuthResponse(ctx, sess, err, "not_started"); handled {
			writeMCPCallResult(w, statusCode, failure)
			return
		}
		statusCode, failure := mapUnifiedAppMCPCallError(req.OperationID, err)
		recordMCPCallLimit(ctx, sess, failure.Error)
		writeMCPCallResult(w, statusCode, failure)
		return
	}
	// Preserve the session result byte cap so Unified App outputs cannot overflow the sandbox.
	bounded, err := bufferToBoundedJSONResult(envelope, maxMCPPhysicalResultBytes)
	if err != nil {
		statusCode, failure := boundedMCPPhysicalCallResponse(req.OperationID, err)
		recordMCPCallLimit(ctx, sess, failure.Error)
		writeMCPCallResult(w, statusCode, failure)
		return
	}
	writeMCPCallResult(w, http.StatusOK, mcpCallResponse{Result: bounded})
}

// mapUnifiedAppMCPCallError maps shared adapter sentinel and fence errors onto bounded MCP HTTP statuses.
func mapUnifiedAppMCPCallError(operationID string, err error) (int, mcpCallResponse) {
	var callErr *MCPUnifiedAppCallError
	// Preserve structured fence statuses (400/403/409) and non-replayable write-fence recovery fields.
	if errors.As(err, &callErr) && callErr != nil {
		status := callErr.Status
		// Clamp invalid HTTP statuses defensively to 502 Bad Gateway.
		if status < 400 || status >= 600 {
			status = http.StatusBadGateway
		}
		msg := callErr.Message
		// Ensure the error prose is non-empty when only a code was populated.
		if msg == "" {
			msg = callErr.Code
		}
		resp := mcpCallResponse{
			Error:             msg,
			Code:              callErr.Code,
			RecoveryAction:    callErr.RecoveryAction,
			ExecuteRequest:    callErr.ExecuteRequest,
			ProviderExecution: callErr.ProviderExecution,
		}
		// Explicitly mark automatic_replay=false whenever recovery guidance is attached.
		if callErr.RecoveryAction != "" || callErr.ExecuteRequest != "" || callErr.ProviderExecution != "" {
			automaticReplay := false
			resp.AutomaticReplay = &automaticReplay
		}
		return status, resp
	}
	// Translate adapter sentinels into fixed client messages so internal runtime errors never cross the bridge.
	switch {
	case errors.Is(err, ErrMCPCapabilityForbidden):
		return http.StatusForbidden, mcpCallResponse{Error: "token does not allow this operation", Code: "operation_not_allowed"}
	case errors.Is(err, ErrMCPCapabilityNotFound):
		return http.StatusNotFound, mcpCallResponse{Error: fmt.Sprintf("unknown operationId %q", operationID)}
	case errors.Is(err, ErrMCPCapabilityInvalidInput):
		return http.StatusBadRequest, mcpCallResponse{Error: err.Error()}
	case errors.Is(err, ErrMCPCapabilityUnavailable):
		return http.StatusServiceUnavailable, mcpCallResponse{Error: "unified app is unavailable"}
	default:
		return boundedMCPPhysicalCallResponse(operationID, err)
	}
}

// mcpCorrectArgumentsResponse creates the one closed bridge recovery proven to stop before provider or coordinator execution.
func mcpCorrectArgumentsResponse(code, message string) mcpCallResponse {
	automaticReplay := false
	return mcpCallResponse{
		Error: message, Code: code, RecoveryAction: "correct_execute_arguments",
		ExecuteRequest: "correct_arguments", ProviderExecution: "not_started", AutomaticReplay: &automaticReplay,
	}
}

// decodeMCPPhysicalCallInput admits provider params and the Engine-owned pagination option as separate concerns.
func decodeMCPPhysicalCallInput(operation *FixtureOperation, request mcpCallRequest) (map[string]any, *engine.PaginationIntent, int, mcpCallResponse) {
	// Imported MCP tools have no HTTP pagination policy and must not silently ignore caller controls.
	if len(operation.ImportedInputSchema) > 0 && request.Pagination != nil {
		return nil, nil, http.StatusBadRequest, mcpCallResponse{Error: "imported MCP tools do not support Engine pagination"}
	}
	var params map[string]any
	// Physical params preserve their flat-map contract while Unified input remains exact raw JSON.
	if len(request.Params) != 0 {
		// A present physical payload must be a JSON object before schema validation.
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, nil, http.StatusBadRequest, mcpCallResponse{Error: "invalid request body"}
		}
	}
	// Canonical provider schema validation remains independent from execution policy controls.
	if err := validateCallParams(operation, params); err != nil {
		return nil, nil, http.StatusBadRequest, mcpCallResponse{Error: err.Error()}
	}
	intent, err := decodeMCPPhysicalPaginationIntent(request.Pagination)
	// Invalid public controls stop before exact Engine resolution can trigger provider work.
	if err != nil {
		statusCode, failure := boundedMCPPhysicalCallResponse(request.OperationID, err)
		return nil, nil, statusCode, failure
	}
	return params, intent, 0, mcpCallResponse{}
}

// decodeMCPPhysicalPaginationIntent converts the public camelCase option into the canonical bounded Engine control.
func decodeMCPPhysicalPaginationIntent(value *mcpPhysicalPaginationIntent) (*engine.PaginationIntent, error) {
	// Omission preserves the operation's complete reviewed pagination policy.
	if value == nil {
		return nil, nil
	}
	intent := &engine.PaginationIntent{MaxPages: value.MaxPages}
	// Shared validation keeps MCP aligned with REST, gRPC, and Unified callers.
	if err := engine.ValidatePaginationIntent(intent); err != nil {
		return nil, err
	}
	return intent, nil
}

// decodeBoundedMCPCallRequest admits one child-runtime envelope only when its
// complete encoded body fits the same fixed budget as external MCP messages.
func decodeBoundedMCPCallRequest(w http.ResponseWriter, r *http.Request, request *mcpCallRequest) (int, string) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxMCPMessageBodyBytes))
	// Oversized bodies receive a stable code distinct from malformed envelopes.
	if err != nil {
		var maxBytesError *http.MaxBytesError
		// Only the typed limit failure may be classified as a payload rejection.
		if errors.As(err, &maxBytesError) {
			return http.StatusRequestEntityTooLarge, "mcp_call_payload_too_large"
		}
		return http.StatusBadRequest, "invalid request body"
	}
	// Unmarshal requires exactly one JSON document and rejects trailing data.
	if err := json.Unmarshal(body, request); err != nil {
		return http.StatusBadRequest, "invalid request body"
	}
	return 0, ""
}

// mcpSessionRequestContext binds bridge calls and SSE streams to session cancellation,
// preserving caller deadlines without inventing a maximum age for active sessions.
func mcpSessionRequestContext(parent context.Context, sess *mcpSession) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	// Directly constructed test sessions may rely solely on the caller's cancellation.
	if sess.lifecycleCtx == nil {
		return ctx, cancel
	}
	stopCancellation := context.AfterFunc(sess.lifecycleCtx, cancel)
	// AfterFunc runs asynchronously, so an already-ended session must fail closed immediately.
	if sess.lifecycleCtx.Err() != nil {
		cancel()
	}
	// Removing the callback avoids retaining completed calls until session teardown.
	return ctx, func() {
		stopCancellation()
		cancel()
	}
}

// mcpConnectedAuthResponse recognizes only Engine-owned typed failures and leaves every other error unchanged.
func mcpConnectedAuthResponse(ctx context.Context, sess *mcpSession, err error, providerExecution string) (int, mcpCallResponse, bool) {
	requirement, ok := mcpConnectedAuthRequirementFromError(err)
	// Provider and transport errors must never manufacture a browser-auth action from prose.
	if !ok {
		return 0, mcpCallResponse{}, false
	}
	statusCode, response := startMCPConnectedAuthResponse(ctx, sess, requirement, providerExecution)
	return statusCode, response, true
}

// mcpConnectedAuthRequirementFromError projects only trusted connection routing from typed resolver errors.
func mcpConnectedAuthRequirementFromError(err error) (mcpConnectedAuthRequirement, bool) {
	var required *ConnectionRequiredError
	// A missing connection always begins a fresh consent session.
	if errors.As(err, &required) {
		candidate := mcpConnectedAuthRequirement{Code: required.Code, Action: "connect", BucketID: required.BucketID, ServiceID: required.ServiceID, EndUserRef: required.EndUserRef}
		return candidate, validMCPConnectedAuthRequirement(candidate)
	}
	var reconnect *ReconnectRequiredError
	// An unusable stored connection uses the same consent creator with clearer client copy.
	if errors.As(err, &reconnect) {
		candidate := mcpConnectedAuthRequirement{Code: reconnect.Code, Action: "reconnect", BucketID: reconnect.BucketID, ServiceID: reconnect.ServiceID, EndUserRef: reconnect.EndUserRef}
		return candidate, validMCPConnectedAuthRequirement(candidate)
	}
	return mcpConnectedAuthRequirement{}, false
}

// validMCPConnectedAuthRequirement admits only canonical connection routing derived from Engine-owned state.
func validMCPConnectedAuthRequirement(requirement mcpConnectedAuthRequirement) bool {
	expectedCode := ""
	// The action vocabulary determines the sole matching stable execution code.
	switch requirement.Action {
	case "connect":
		expectedCode = "connection_required"
	case "reconnect":
		expectedCode = "reconnect_required"
	default:
		return false
	}
	// Contradictory codes cannot inherit browser-navigation authority from a typed wrapper alone.
	if requirement.Code != expectedCode {
		return false
	}
	// Exact bucket identity is reauthenticated by StartConnectSession after syntactic admission.
	if _, err := uuid.Parse(requirement.BucketID); err != nil {
		return false
	}
	// Exact service identity is reauthenticated independently of the bucket value.
	if _, err := uuid.Parse(requirement.ServiceID); err != nil {
		return false
	}
	endUserRef := strings.TrimSpace(requirement.EndUserRef)
	// Empty or oversized user references cannot identify the canonical connection slot.
	return endUserRef != "" && len(endUserRef) <= 255
}

// startMCPConnectedAuthResponse creates one short-lived URL through the canonical app-authenticated mutation.
func startMCPConnectedAuthResponse(ctx context.Context, sess *mcpSession, requirement mcpConnectedAuthRequirement, providerExecution string) (int, mcpCallResponse) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.sandbox.mcp.auth_session.start")
	defer span.End()
	span.SetAttributes(attribute.String("execution.trigger", "agent"), attribute.String("auth.action", requirement.Action), attribute.String("provider.execution", providerExecution), attribute.String("outcome", "failed"))
	// URL creation is a durable auth mutation, so unsupported or legacy clients fail before Engine persists browser state they cannot complete through MCP.
	if !mcpSessionSupportsURLElicitation(sess) {
		span.SetAttributes(attribute.String("outcome", "unsupported_client"))
		return mcpAuthCapabilityRequiredResponse(requirement.Code, providerExecution)
	}
	// Startup wiring is mandatory because a fabricated fallback URL would bypass Engine OAuth state and PKCE ownership.
	if globalMCPConnectSessionStart == nil {
		span.SetStatus(otelcodes.Error, "connect session starter unavailable")
		return mcpAuthSessionUnavailableResponse(requirement.Code, providerExecution)
	}
	// Capacity is reserved before persistence so every created OAuth row has a bounded route to a completion notification.
	if !reserveMCPAuthAction(ctx, sess) {
		span.SetStatus(otelcodes.Error, "connect session capacity unavailable")
		return mcpAuthSessionUnavailableResponse(requirement.Code, providerExecution)
	}
	reservationOwned := true
	defer func() {
		// Successful correlation transfers the reservation through NATS completion and eventual Streamable GET dequeue.
		if reservationOwned {
			releaseMCPAuthAction(sess)
		}
	}()
	authCtx := metadata.NewIncomingContext(ctx, metadata.Pairs("x-app-id", sess.appID, "x-api-key", sess.token))
	response, err := globalMCPConnectSessionStart(authCtx, &enginev1.StartConnectSessionRequest{
		BucketId: requirement.BucketID, ServiceId: requirement.ServiceID,
		EndUserRef: requirement.EndUserRef, CreatedByAppId: sess.appID,
	})
	authAction, valid := mcpAuthActionFromConnectResponse(requirement.Action, response)
	// A failed or malformed handoff stays non-replayable and never exposes internal OAuth resolution details.
	if err != nil || !valid {
		span.SetStatus(otelcodes.Error, "connect session creation failed")
		return mcpAuthSessionUnavailableResponse(requirement.Code, providerExecution)
	}
	// Correlation is installed before the URL crosses the runtime boundary, so
	// even a fast browser completion can address this exact live MCP session.
	if !registerMCPAuthCorrelation(ctx, sess, authAction.ElicitationID, authAction.ExpiresAt) {
		span.SetStatus(otelcodes.Error, "connect session correlation unavailable")
		return mcpAuthSessionUnavailableResponse(requirement.Code, providerExecution)
	}
	reservationOwned = false
	span.SetAttributes(attribute.String("outcome", "success"))
	automaticReplay := false
	return http.StatusConflict, mcpCallResponse{
		Error: "Provider authentication is required to continue.", Code: requirement.Code,
		RecoveryAction: "complete_authentication", ExecuteRequest: mcpAuthExecuteRequest(providerExecution),
		ProviderExecution: providerExecution, AutomaticReplay: &automaticReplay,
		AuthAction: authAction,
	}
}

// mcpAuthExecuteRequest permits retry only when Engine proved no provider-capable work started.
func mcpAuthExecuteRequest(providerExecution string) string {
	// Unknown aggregate outcomes still require consent, but replay could duplicate earlier provider work.
	if providerExecution != "not_started" {
		return "do_not_replay"
	}
	return "retry_after_auth"
}

// mcpAuthCapabilityRequiredResponse keeps provider routing private while directing the caller to a standard-capable MCP host.
func mcpAuthCapabilityRequiredResponse(code, providerExecution string) (int, mcpCallResponse) {
	automaticReplay := false
	return http.StatusConflict, mcpCallResponse{
		Error: "Provider authentication requires an MCP client with URL elicitation support.",
		Code:  code, RecoveryAction: "do_not_replay", ExecuteRequest: "do_not_replay",
		ProviderExecution: providerExecution, AutomaticReplay: &automaticReplay,
	}
}

// mcpAuthActionFromConnectResponse validates canonical connect output before it becomes browser-navigation authority.
func mcpAuthActionFromConnectResponse(action string, response *enginev1.StartConnectSessionResponse) (*mcpAuthAction, bool) {
	// An absent response cannot prove that the connect-session mutation produced a usable handoff.
	if response == nil {
		return nil, false
	}
	authorizeURL := strings.TrimSpace(response.GetAuthorizeUrl())
	// The MCP client may open this value directly, so only bounded absolute web URLs are admitted.
	if !isMCPAbsoluteWebURL(authorizeURL, 16_384) {
		return nil, false
	}
	expiresAt := strings.TrimSpace(response.GetExpiresAt())
	// A parseable absolute expiry lets the client retire stale browser actions without guessing a lifetime.
	if _, err := time.Parse(time.RFC3339, expiresAt); err != nil {
		return nil, false
	}
	connectSessionID, err := uuid.Parse(strings.TrimSpace(response.GetConnectSessionId()))
	// The persisted callback correlation becomes the standard MCP elicitation ID; an unrelated random value could never receive completion.
	if err != nil || connectSessionID == uuid.Nil {
		return nil, false
	}
	return &mcpAuthAction{Action: action, URL: authorizeURL, ElicitationID: connectSessionID.String(), ExpiresAt: expiresAt}, true
}

// mcpAuthSessionUnavailableResponse keeps setup failures actionable without exposing provider configuration.
func mcpAuthSessionUnavailableResponse(code, providerExecution string) (int, mcpCallResponse) {
	automaticReplay := false
	return http.StatusServiceUnavailable, mcpCallResponse{
		Error: "Provider authentication could not be started. Check the MCP service OAuth setup and retry.",
		Code:  code, RecoveryAction: "do_not_replay", ExecuteRequest: "do_not_replay",
		ProviderExecution: providerExecution, AutomaticReplay: &automaticReplay,
	}
}

// resolveSessionFixtureOperation requires the app-derived session
// fixture so one tenant can never observe a process-wide operation catalog.
func resolveSessionFixtureOperation(sess *mcpSession, operationID string) (*FixtureOperation, bool) {
	if sess == nil || sess.fixture == nil {
		return nil, false
	}
	return sess.fixture.Resolve(operationID)
}

// lookupMCPSession is a read-only accessor mirroring the RLock pattern used
// throughout mcp.go (e.g. mcpMessageHandler). Kept unexported: /mcp/call is
// the only caller outside mcp.go's own handlers.
func lookupMCPSession(sessionID string) (*mcpSession, bool) {
	mcpSessions.RLock()
	defer mcpSessions.RUnlock()
	sess, ok := mcpSessions.m[sessionID]
	return sess, ok
}

// extractBearerToken reads the session ID off the Authorization header.
// Shared-runtime sessions use their MCP sessionId as this bearer value (see
// callClient.ts) -- it is not a credential, only a lookup key into
// mcpSessions, the same non-secret identifier already used in the SSE
// transport's message URL (/mcp/message?sessionId=...).
func extractBearerToken(r *http.Request) (string, bool) {
	authHeader := r.Header.Get("Authorization")
	token := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
	if token == "" {
		return "", false
	}
	return token, true
}

// dispatchMCPCall funnels one call() invocation through engineExecuteCore --
// the same credential-resolving, scope-enforcing, audited path the gRPC edge
// uses. Only non-secret user/resource selectors enter the credential envelope;
// globalSecretResolver resolves provider material server-side from the
// app scope and validated identity. The sandboxed Node process therefore
// never holds a provider credential. sess.token (not just sess.appID) remains
// required because engineExecuteCore resolves the account identity from it.
func dispatchMCPCall(ctx context.Context, sess *mcpSession, operationID string, params map[string]any, pagination *engine.PaginationIntent) (json.RawMessage, error) {
	ctx = contextWithExecutionTransport(ctx, models.EngineExecutionTransportMCP)
	// Direct physical MCP calls take connected-user routing only from the authenticated connection handshake.
	ctx = contextWithMCPConnectionSelectors(ctx)
	ctx = contextWithMCPPhysicalExecutionIdentity(ctx, params, pagination)

	// Imported tool names can only reach the Engine's scoped MCP adapter.
	if strings.HasPrefix(operationID, "mcp:") {
		return dispatchImportedMCPCall(ctx, sess, operationID, params)
	}
	buf := engine.NewBoundedBufferStream(maxMCPPhysicalResultBytes)
	err := engineExecuteCore(
		ctx, globalObjectCache, globalDispatcher, globalTokenValidator,
		sess.appID, sess.token, operationID, params, copyCredentialEnvelope(sess.authContext), "", buf,
	)
	// Canonical execution errors, including the bounded-stream sentinel, retain their identity.
	if err != nil {
		return nil, err
	}
	return mcpPhysicalBufferedResult(buf)
}

// mcpPhysicalBufferedResult keeps provider HTTP failures out of successful execute results without leaking their bodies.
func mcpPhysicalBufferedResult(buf *engine.BufferStream) (json.RawMessage, error) {
	// HTTP failure is authoritative even when the provider serializes an ordinary JSON object.
	if buf.Status() >= http.StatusBadRequest {
		return nil, fmt.Errorf("mcp_provider_http_error: provider returned HTTP %d; review the operation inputs and provider status before retrying", buf.Status())
	}
	return bufferToBoundedJSONResult(buf.Bytes(), maxMCPPhysicalResultBytes)
}

// contextWithMCPPhysicalExecutionIdentity binds pagination to replay identity and the canonical Dispatcher context.
func contextWithMCPPhysicalExecutionIdentity(ctx context.Context, params map[string]any, pagination *engine.PaginationIntent) context.Context {
	ctx = contextWithMCPIdempotencyIdentity(ctx, params)
	requestHash := engine.BindPaginationIntentRequestHash(requestBodyHashFromContext(ctx), pagination)
	ctx = contextWithExecutionIdentity(ctx, idempotencyKeyFromContext(ctx), requestHash)
	return engine.ContextWithPaginationIntent(ctx, pagination)
}

// boundedMCPPhysicalCallError projects result limits and pagination decisions into stable, actionable MCP failures.
func boundedMCPPhysicalCallError(operationID string, err error) (int, string) {
	// Provider bodies crossing the result budget never expose partial content or wrapper text.
	if errors.Is(err, engine.ErrBufferStreamLimitExceeded) {
		return http.StatusBadGateway, "mcp_call_result_too_large"
	}
	var paginationErr *engine.PaginationIntentValidationError
	// Typed caller failures include only public request and effective-limit facts safe for exact correction guidance.
	if errors.As(err, &paginationErr) {
		return http.StatusBadRequest, boundedMCPPaginationIntentError(operationID, paginationErr)
	}
	// Typed pagination failures retain a stable code and bounded recovery guidance instead of a generic wrapper.
	if code := engine.PaginationFailureCode(err); code != "" {
		return boundedMCPPaginationFailure(code)
	}
	return http.StatusBadGateway, boundedMCPCallErrorMessage(err.Error())
}

// boundedMCPPhysicalCallResponse adds closed recovery fields only when typed validation proves provider dispatch never began.
func boundedMCPPhysicalCallResponse(operationID string, err error) (int, mcpCallResponse) {
	var selectorErr *authselector.NotFoundError
	// Selector mismatches are proven pre-provider and have one safe correction: choose an operation-local pair.
	if errors.As(err, &selectorErr) {
		return http.StatusBadRequest, mcpCorrectArgumentsResponse(selectorErr.Code, selectorErr.Error())
	}
	// Missing dynamic user context is proven before provider dispatch and has one exact MCP connection correction.
	if errors.Is(err, errMCPEndUserRefRequired) {
		return http.StatusBadRequest, mcpCorrectArgumentsResponse(mcpEndUserRefRequiredCode, mcpEndUserRefRequiredMessage)
	}
	var missingCredentials *CredentialMaterialMissingError
	// Static credential resolution happens before provider dispatch, so the exact setup command may authorize one deliberate post-configuration retry.
	if errors.As(err, &missingCredentials) {
		return http.StatusConflict, mcpMissingCredentialsResponse(missingCredentials)
	}
	statusCode, message := boundedMCPPhysicalCallError(operationID, err)
	response := mcpCallResponse{Error: message}
	var paginationErr *engine.PaginationIntentValidationError
	// Provider and traversal errors retain their existing outcome-unknown envelope.
	if !errors.As(err, &paginationErr) {
		return statusCode, response
	}
	code, known := mcpPaginationIntentCode(paginationErr.Reason)
	// Unknown future reasons cannot inherit a recovery decision that has not been reviewed.
	if !known {
		return statusCode, response
	}
	return statusCode, mcpCorrectArgumentsResponse(code, message)
}

// mcpMissingCredentialsResponse preserves the value-free setup command while proving that provider execution never began.
func mcpMissingCredentialsResponse(err *CredentialMaterialMissingError) mcpCallResponse {
	automaticReplay := false
	return mcpCallResponse{
		Error: boundedMCPCallErrorMessage(err.Error()), Code: "bucket_credentials_missing",
		RecoveryAction: "complete_authentication", ExecuteRequest: "retry_after_auth",
		ProviderExecution: "not_started", AutomaticReplay: &automaticReplay,
	}
}

// mcpPaginationIntentCode maps reviewed pre-provider reasons onto stable public codes shared by prose and recovery fields.
func mcpPaginationIntentCode(reason engine.PaginationIntentErrorReason) (string, bool) {
	// Only known reasons may become machine-actionable bridge codes.
	switch reason {
	case engine.PaginationIntentInvalidValue:
		return "mcp_pagination_max_pages_invalid", true
	case engine.PaginationIntentNotSupported:
		return "mcp_pagination_not_supported", true
	case engine.PaginationIntentBoundNotLower:
		return "mcp_pagination_bound_not_lower", true
	default:
		return "", false
	}
}

// boundedMCPPaginationIntentError gives an agent an exact call() correction using only the resolved public operation ID.
func boundedMCPPaginationIntentError(operationID string, validationErr *engine.PaginationIntentValidationError) string {
	publicOperationID := fmt.Sprintf("%q", operationID)
	code, known := mcpPaginationIntentCode(validationErr.Reason)
	// Unknown future reasons cannot borrow wording or recovery from a reviewed branch.
	if !known {
		return mcpPaginationIntentUnknown
	}
	// Each reason receives a stable code so clients can recover without parsing prose.
	switch validationErr.Reason {
	case engine.PaginationIntentInvalidValue:
		// Pre-policy validation must not recommend a bound that a non-paginated operation would reject next.
		return fmt.Sprintf("%s: operation %s received an invalid pagination.maxPages; use a positive integer lower than pagination.engine_max_pages only when search_docs exact operationId detail reports pagination.caller_bound_supported=true for this operation, otherwise use call(%s, params) without a pagination option; never reuse another operation's bound", code, publicOperationID, publicOperationID)
	case engine.PaginationIntentNotSupported:
		// The two-argument form removes the unsupported Engine control while preserving provider parameters.
		return fmt.Sprintf("%s: operation %s is not paginated; use call(%s, params) without a pagination option", code, publicOperationID, publicOperationID)
	case engine.PaginationIntentBoundNotLower:
		// The effective limit determines whether any valid positive strict reduction exists.
		return boundedMCPPaginationBoundError(code, publicOperationID, validationErr.EngineMaxPages)
	default:
		return mcpPaginationIntentUnknown
	}
}

// boundedMCPPaginationBoundError explains whether a smaller positive caller bound exists under the Engine limit.
func boundedMCPPaginationBoundError(code, publicOperationID string, engineMaxPages int) string {
	// A one-page Engine policy has no positive strict reduction, so omission is the only valid reformat.
	if engineMaxPages <= 1 {
		return fmt.Sprintf("%s: operation %s has an Engine page limit of %d, so no lower positive pagination.maxPages exists; use call(%s, params) without a pagination option", code, publicOperationID, engineMaxPages, publicOperationID)
	}
	return fmt.Sprintf("%s: operation %s has an Engine page limit of %d; use pagination.maxPages between 1 and %d, or omit pagination", code, publicOperationID, engineMaxPages, engineMaxPages-1)
}

// boundedMCPPaginationFailure maps Engine-owned pagination codes to safe status and recovery guidance.
func boundedMCPPaginationFailure(code string) (int, string) {
	// Reviewed hard limits are actionable input/result-shape failures rather than bridge outages.
	switch code {
	case "max_pages":
		return http.StatusUnprocessableEntity, "mcp_pagination_max_pages: Engine reached the operation's page limit before provider pagination ended; narrow the query, increase the provider page size, or set a lower pagination.maxPages when partial results are sufficient"
	case "max_items":
		return http.StatusUnprocessableEntity, "mcp_pagination_max_items: Engine reached the operation's item limit before provider pagination ended; narrow the provider query"
	case "max_bytes":
		return http.StatusUnprocessableEntity, "mcp_pagination_max_bytes: Engine reached the operation's pagination byte limit; narrow the provider query or response fields"
	case "max_duration":
		return http.StatusGatewayTimeout, "mcp_pagination_max_duration: provider pagination exceeded the operation's execution duration; narrow the provider query"
	case "cycle":
		return http.StatusBadGateway, "mcp_pagination_cycle: the provider repeated a continuation value; retry only after the provider pagination state changes"
	default:
		return http.StatusBadGateway, "mcp_pagination_" + code + ": Engine could not safely continue provider pagination; review the operation pagination contract"
	}
}

// boundedMCPCallErrorMessage applies the result budget to failure text as well
// as success values without exposing any rejected provider or validation text.
func boundedMCPCallErrorMessage(message string) string {
	// Reject raw oversize before quoting can allocate an even larger error representation.
	if len(message) > maxMCPPhysicalResultBytes {
		return "mcp_call_result_too_large"
	}
	encoded, _ := json.Marshal(message)
	// Control characters and quotes can expand even a small raw failure on the JSON wire.
	if len(encoded) > maxMCPPhysicalResultBytes {
		return "mcp_call_result_too_large"
	}
	return message
}

// copyCredentialEnvelope prevents concurrent MCP calls from sharing a map
// that the secret resolver enriches with decrypted, request-local material.
func copyCredentialEnvelope(source map[string]any) map[string]any {
	if len(source) == 0 {
		return nil
	}
	out := make(map[string]any, len(source))
	for key, value := range source {
		out[key] = value
	}
	return out
}

// bufferToJSONResult forwards the vendor's response as a parsed JSON value
// when possible, so an execute script can do `const repos = await
// call(...); return repos.length` instead of having to JSON.parse a string
// itself. A non-JSON vendor response (e.g. plain text, or an empty body) is
// still returned rather than discarded or turned into an error -- as a JSON
// string -- so a shape mismatch is something the script/model can see and
// react to, not a silently eaten response.
func bufferToJSONResult(raw []byte) (json.RawMessage, error) {
	if len(raw) == 0 {
		return json.RawMessage("null"), nil
	}
	if json.Valid(raw) {
		return json.RawMessage(raw), nil
	}
	encoded, err := json.Marshal(string(raw))
	if err != nil {
		return nil, fmt.Errorf("failed to encode vendor response: %w", err)
	}
	return json.RawMessage(encoded), nil
}

// bufferToBoundedJSONResult caps the model-visible JSON after conversion
// because quoting a text response can expand beyond its provider byte count.
func bufferToBoundedJSONResult(raw []byte, maxBytes int) (json.RawMessage, error) {
	result, err := bufferToJSONResult(raw)
	// Encoding failures remain authoritative and never become limit failures.
	if err != nil {
		return nil, err
	}
	// The post-encoding check bounds the exact result placed in the call response.
	if len(result) > maxBytes {
		return nil, engine.ErrBufferStreamLimitExceeded
	}
	return result, nil
}

// writeMCPCallResult keeps the bridge's typed result-or-error envelope separate
// from the package's generic HTTP error shape. Failure text receives the same
// bounded result policy, so early validation paths cannot bypass the writer budget.
func writeMCPCallResult(w http.ResponseWriter, status int, resp mcpCallResponse) {
	resp.Error = boundedMCPCallErrorMessage(resp.Error)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(resp)
}
