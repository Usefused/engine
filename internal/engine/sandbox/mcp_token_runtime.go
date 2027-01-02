package sandbox

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

const (
	defaultTokenMCPProtocolVersion = "2025-03-26"
	tokenMCPDefaultSearchLimit     = 25
	tokenMCPMaxSearchLimit         = 100
	tokenMCPServerName             = "fused"
	tokenMCPServerVersion          = "1.0.0"
	defaultTokenMCPMaxSessions     = 4096
	defaultTokenMCPIdleTimeout     = 30 * time.Minute
	maxTokenMCPIdempotencyKeyBytes = 256
	maxTokenMCPSelectorFieldBytes  = 255

	// JSON-RPC application error codes aligned with MCP transport conventions.
	mcpRPCUnauthorized      = -32001
	mcpRPCForbidden         = -32003
	mcpRPCNotFound          = -32004
	mcpRPCRateLimited       = -32029
	mcpRPCInvalidRequest    = -32600
	mcpRPCMethodNotFound    = -32601
	mcpRPCInvalidParams     = -32602
	mcpRPCInternalError     = -32603
	mcpRPCParseError        = -32700
	mcpRPCUnavailableStatus = -32002
)

// tokenMCPSession tracks one live Streamable HTTP MCP session bound strictly to a token, optional parent lineage, and optional Grant.
type tokenMCPSession struct {
	sessionID       string
	tokenID         uuid.UUID
	parentTokenID   uuid.UUID
	grantID         uuid.UUID
	protocolVersion string
	expiresAt       *time.Time
	lastActivity    time.Time
	ctx             context.Context
	cancel          context.CancelFunc
	timer           *time.Timer
	closed          bool
}

// purgedMCPSession records a removed session's (tokenID, sessionID) pair for post-lock PII vault cleanup.
type purgedMCPSession struct {
	tokenID   uuid.UUID
	sessionID string
}

// MCPActionRequired captures secret-free end-user remediation metadata (such as an in-band OAuth connect URL)
// returned inside MCP tools/call responses when an operation requires user authorization before continuing.
type MCPActionRequired struct {
	Type         string `json:"type"`
	Reason       string `json:"reason"`
	Service      string `json:"service"`
	AuthName     string `json:"auth_name,omitempty"`
	AuthorizeURL string `json:"authorize_url"`
	ExpiresAt    string `json:"expires_at"`
}

// MCPConnectActionMinter mints an in-band OAuth connect link when an MCP tool call hits a missing/expired connection.
type MCPConnectActionMinter func(
	ctx context.Context,
	execErr error,
	fallbackServiceSlug string,
	selector TokenExecutionSelector,
) (*MCPActionRequired, bool)

// TokenMCPHandler serves the single workspace Streamable HTTP JSON-RPC endpoint at POST /mcp.
// It authenticates strictly via Execution Tokens, shares TokenRuntimeExecutor and TokenQuotaLimiter
// with POST /v1/execute, and terminates active parent+child sessions immediately on revocation or expiry.
type TokenMCPHandler struct {
	validator   auth.ExecutionTokenValidator
	executor    *TokenRuntimeExecutor
	now         func() time.Time
	maxSessions int
	idleTimeout time.Duration

	mu                sync.RWMutex
	sessions          map[string]*tokenMCPSession
	piiVault          *PIIVault
	executionRequests store.ExecutionRequestRepository
	connectMinter     MCPConnectActionMinter
}

// NewTokenMCPHandler constructs a production workspace POST /mcp handler using the system clock.
func NewTokenMCPHandler(validator auth.ExecutionTokenValidator, executor *TokenRuntimeExecutor) *TokenMCPHandler {
	return NewTokenMCPHandlerWithClock(validator, executor, time.Now)
}

// NewTokenMCPHandlerWithClock constructs a workspace POST /mcp handler with an injectable clock for deterministic tests.
func NewTokenMCPHandlerWithClock(
	validator auth.ExecutionTokenValidator,
	executor *TokenRuntimeExecutor,
	now func() time.Time,
) *TokenMCPHandler {
	// Fall back to system wall clock when callers omit a custom test clock.
	if now == nil {
		now = time.Now
	}
	return &TokenMCPHandler{
		validator:   validator,
		executor:    executor,
		now:         now,
		maxSessions: defaultTokenMCPMaxSessions,
		idleTimeout: defaultTokenMCPIdleTimeout,
		sessions:    make(map[string]*tokenMCPSession),
	}
}

// SetSessionLimits overrides the bounded active session cap and idle timeout (intended for tests or custom sizing).
func (h *TokenMCPHandler) SetSessionLimits(maxSessions int, idleTimeout time.Duration) {
	// Guard against nil receivers defensively.
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	// Apply positive session capacity limits; non-positive values keep the safe default cap.
	if maxSessions > 0 {
		h.maxSessions = maxSessions
	}
	// Apply positive idle timeout durations; non-positive values keep the safe default timeout.
	if idleTimeout > 0 {
		h.idleTimeout = idleTimeout
	}
}

// SetPIIVault attaches an ephemeral PII vault so every MCP session close, expiry, or eviction path
// immediately purges session-scoped PII tokens from memory.
func (h *TokenMCPHandler) SetPIIVault(vault *PIIVault) {
	// Guard against nil receivers defensively.
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.piiVault = vault
}

// SetExecutionRequests attaches durable execution-request storage so every MCP tools/call execution
// records an inspectable execution log row (without leaking bucket or grant IDs to the LLM caller).
func (h *TokenMCPHandler) SetExecutionRequests(repo store.ExecutionRequestRepository) {
	// Guard against nil receivers defensively.
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.executionRequests = repo
}

// SetConnectActionMinter attaches an in-band OAuth connect link minter so MCP tool calls that require
// end-user authorization return a structured action_required link the agent can present to the user.
func (h *TokenMCPHandler) SetConnectActionMinter(minter MCPConnectActionMinter) {
	// Guard against nil receivers defensively.
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.connectMinter = minter
}

// purgeVaultSessions removes every terminated MCP session's ephemeral PII tokens outside the handler lock.
func purgeVaultSessions(vault *PIIVault, sessions []purgedMCPSession) {
	// Skip work cleanly when no vault is configured or no sessions were evicted.
	if vault == nil || len(sessions) == 0 {
		return
	}
	for _, s := range sessions {
		vault.PurgeSession(s.tokenID, s.sessionID)
	}
}

// MountTokenMCPRoutes registers the single workspace /mcp endpoint on a chi router.
func MountTokenMCPRoutes(r chi.Router, handler *TokenMCPHandler) {
	// Refuse mounting when router or handler is missing so unconfigured /mcp never accepts traffic.
	if r == nil || handler == nil {
		return
	}
	r.Post("/mcp", handler.ServeHTTP)
	r.Delete("/mcp", handler.ServeHTTP)
}

// ServeHTTP handles Streamable HTTP JSON-RPC requests and explicit session deletions at /mcp.
func (h *TokenMCPHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.sandbox.mcp.token_runtime")
	defer span.End()
	span.SetAttributes(attribute.String("http.request.method", r.Method))

	// Reject cross-origin browser requests before parsing credentials or reading request bodies.
	if !admitMCPRequestOrigin(w, r) {
		recordMCPTransportOutcome(span, "origin_denied", true)
		return
	}
	// Admit only Streamable HTTP POST (JSON-RPC) and DELETE (session termination) on /mcp.
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		w.Header().Set("Allow", "POST, DELETE")
		writeTokenMCPError(w, nil, mcpRPCInvalidRequest, "method not allowed", http.StatusMethodNotAllowed)
		recordMCPTransportOutcome(span, "method_not_allowed", true)
		return
	}

	rawToken, ok := extractStrictBearerToken(r)
	// Authenticate strictly via Authorization: Bearer Execution Token with zero control-plane API key fallback.
	if !ok || h == nil || h.validator == nil {
		writeTokenMCPErrorData(w, nil, mcpRPCUnauthorized, "authentication_required", http.StatusUnauthorized, map[string]any{"code": "authentication_required"})
		recordMCPTransportOutcome(span, "unauthorized", true)
		return
	}

	identity, err := h.validator.ValidateExecutionToken(ctx, rawToken)
	// Collapse missing, malformed, revoked, or expired tokens into a uniform 401 denial.
	if err != nil {
		writeTokenMCPErrorData(w, nil, mcpRPCUnauthorized, "invalid_execution_token", http.StatusUnauthorized, map[string]any{"code": "invalid_execution_token"})
		recordMCPTransportOutcome(span, "unauthorized", true)
		return
	}
	// Enforce effective min(ExpiresAt, ParentExpiresAt) against the handler clock before admitting any MCP action.
	effectiveExp := effectiveTokenExpiry(identity)
	// Reject and tear down expired tokens even if a validator cache entry has not yet swept.
	if effectiveExp != nil && !h.now().Before(*effectiveExp) {
		h.InvalidateToken(identity.TokenID)
		writeTokenMCPErrorData(w, nil, mcpRPCUnauthorized, "token_expired", http.StatusUnauthorized, map[string]any{"code": "token_expired"})
		recordMCPTransportOutcome(span, "expired", true)
		return
	}
	// Enforce explicit "mcp" transport grant fail-closed.
	if !identity.AllowsTransport(auth.ExecutionTransportMCP) {
		writeTokenMCPErrorData(w, nil, mcpRPCForbidden, "token_transport_forbidden", http.StatusForbidden, map[string]any{"code": "token_transport_forbidden"})
		recordMCPTransportOutcome(span, "transport_forbidden", true)
		return
	}

	// Record secret-free token lineage on the MCP span (never plaintext tokens, hashes, or allowlists).
	span.SetAttributes(attribute.String("token.id", identity.TokenID.String()))
	// Include parent token UUID on substitute sessions for end-to-end audit correlation.
	if identity.ParentTokenID != nil && *identity.ParentTokenID != uuid.Nil {
		span.SetAttributes(attribute.String("token.parent_id", identity.ParentTokenID.String()))
	}

	// Handle explicit Streamable HTTP session termination.
	if r.Method == http.MethodDelete {
		h.handleDeleteSession(w, r, identity)
		recordMCPTransportOutcome(span, "session_deleted", false)
		return
	}

	body, err := readBoundedMCPMessageBody(w, r)
	// Bound request body size before decoding JSON-RPC envelopes.
	if err != nil {
		recordMCPTransportOutcome(span, "invalid", true)
		return
	}
	request, err := parseMCPJSONRPCRequest(body)
	// Reject malformed JSON-RPC 2.0 envelopes cleanly with -32700 parse error.
	if err != nil {
		writeTokenMCPError(w, nil, mcpRPCParseError, "invalid JSON-RPC request", http.StatusBadRequest)
		recordMCPTransportOutcome(span, "invalid", true)
		return
	}

	span.SetAttributes(attribute.String("mcp.method", request.Method))
	h.dispatchJSONRPC(ctx, w, r, rawToken, identity, effectiveExp, request)
}

// InvalidateToken immediately terminates every active MCP session bound to tokenID OR whose
// parentTokenID equals tokenID, cancelling any in-flight tool call contexts.
func (h *TokenMCPHandler) InvalidateToken(tokenID uuid.UUID) int {
	// Ignore nil handlers or nil token IDs defensively.
	if h == nil || tokenID == uuid.Nil {
		return 0
	}
	h.mu.Lock()
	vault := h.piiVault
	var victimCancels []context.CancelFunc
	var purged []purgedMCPSession
	for sid, sess := range h.sessions {
		// Evict both direct sessions for this token and every child session derived from this parent token.
		if sess.tokenID == tokenID || sess.parentTokenID == tokenID {
			sess.closed = true
			// Stop pending expiry timers immediately so revoked sessions do not retain timer closures.
			if sess.timer != nil {
				sess.timer.Stop()
			}
			victimCancels = append(victimCancels, sess.cancel)
			purged = append(purged, purgedMCPSession{tokenID: sess.tokenID, sessionID: sid})
			delete(h.sessions, sid)
		}
	}
	h.mu.Unlock()

	// Cancel session contexts outside the map lock so in-flight handlers cannot deadlock on re-entry.
	for _, cancel := range victimCancels {
		// Guard defensively against sessions constructed without a cancel func.
		if cancel != nil {
			cancel()
		}
	}
	purgeVaultSessions(vault, purged)
	return len(victimCancels)
}

// InvalidateGrant immediately terminates every active MCP session bound to grantID,
// stopping expiry timers and cancelling in-flight tool call contexts on Grant revocation or revision bump.
func (h *TokenMCPHandler) InvalidateGrant(grantID uuid.UUID, _ int64) int {
	// Ignore nil handlers or nil Grant IDs defensively.
	if h == nil || grantID == uuid.Nil {
		return 0
	}
	h.mu.Lock()
	vault := h.piiVault
	var victimCancels []context.CancelFunc
	var purged []purgedMCPSession
	for sid, sess := range h.sessions {
		// Evict every live MCP session issued under this Execution Grant.
		if sess.grantID == grantID {
			sess.closed = true
			// Stop pending expiry timers immediately so revoked sessions do not retain timer closures.
			if sess.timer != nil {
				sess.timer.Stop()
			}
			victimCancels = append(victimCancels, sess.cancel)
			purged = append(purged, purgedMCPSession{tokenID: sess.tokenID, sessionID: sid})
			delete(h.sessions, sid)
		}
	}
	h.mu.Unlock()

	// Cancel session contexts outside the map lock so in-flight handlers cannot deadlock on re-entry.
	for _, cancel := range victimCancels {
		// Guard defensively against sessions constructed without a cancel func.
		if cancel != nil {
			cancel()
		}
	}
	purgeVaultSessions(vault, purged)
	return len(victimCancels)
}

// SweepExpiredSessions closes and removes every session whose min(ExpiresAt, ParentExpiresAt)
// or configured idle timeout has elapsed.
func (h *TokenMCPHandler) SweepExpiredSessions() int {
	// Tolerate nil handler defensively.
	if h == nil {
		return 0
	}
	now := h.now()
	h.mu.Lock()
	vault := h.piiVault
	expiredCancels, purged := h.sweepExpiredLocked(now)
	h.mu.Unlock()

	for _, cancel := range expiredCancels {
		// Cancel in-flight request contexts associated with expired sessions outside the lock.
		if cancel != nil {
			cancel()
		}
	}
	purgeVaultSessions(vault, purged)
	return len(expiredCancels)
}

// sweepExpiredLocked evicts token-expired and idle-expired sessions while holding h.mu,
// returning their cancel functions and session keys to purge after releasing the lock.
func (h *TokenMCPHandler) sweepExpiredLocked(now time.Time) ([]context.CancelFunc, []purgedMCPSession) {
	var expiredCancels []context.CancelFunc
	var purged []purgedMCPSession
	for sid, sess := range h.sessions {
		expired, _ := h.isSessionExpiredLocked(sess, now)
		// Terminate sessions immediately once either token/parent deadline or idle timeout elapses.
		if expired {
			sess.closed = true
			// Disarm expiry timer before discarding the session.
			if sess.timer != nil {
				sess.timer.Stop()
			}
			expiredCancels = append(expiredCancels, sess.cancel)
			purged = append(purged, purgedMCPSession{tokenID: sess.tokenID, sessionID: sid})
			delete(h.sessions, sid)
		}
	}
	return expiredCancels, purged
}

// isSessionExpiredLocked reports whether sess has passed its effective token expiry or idle timeout.
func (h *TokenMCPHandler) isSessionExpiredLocked(sess *tokenMCPSession, now time.Time) (expired bool, tokenExpired bool) {
	// Enforce effective token/parent expiry strictly before idle timeout so token deadlines take precedence.
	if sess.expiresAt != nil && !now.Before(*sess.expiresAt) {
		return true, true
	}
	// Evict abandoned sessions whose idle timeout has elapsed to bound memory across non-expiring tokens.
	if h.idleTimeout > 0 && !sess.lastActivity.IsZero() && !now.Before(sess.lastActivity.Add(h.idleTimeout)) {
		return true, false
	}
	return false, false
}

// ActiveSessionCount returns the current number of active, non-expired MCP sessions tracked by this handler.
func (h *TokenMCPHandler) ActiveSessionCount() int {
	// Return zero safely on nil receivers.
	if h == nil {
		return 0
	}
	h.SweepExpiredSessions()
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.sessions)
}

// HasSession reports whether sessionID is currently active and unexpired.
func (h *TokenMCPHandler) HasSession(sessionID string) bool {
	// Treat nil handlers and blank session IDs as absent.
	if h == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	h.SweepExpiredSessions()
	h.mu.RLock()
	defer h.mu.RUnlock()
	sess, ok := h.sessions[sessionID]
	return ok && !sess.closed
}

// Close terminates every active session and stops all pending expiry timers during shutdown or test cleanup.
func (h *TokenMCPHandler) Close() {
	// Ignore nil receivers cleanly during teardown.
	if h == nil {
		return
	}
	h.mu.Lock()
	vault := h.piiVault
	cancels := make([]context.CancelFunc, 0, len(h.sessions))
	purged := make([]purgedMCPSession, 0, len(h.sessions))
	for sid, sess := range h.sessions {
		sess.closed = true
		// Stop every pending expiry timer so process shutdown leaks no background timers.
		if sess.timer != nil {
			sess.timer.Stop()
		}
		cancels = append(cancels, sess.cancel)
		purged = append(purged, purgedMCPSession{tokenID: sess.tokenID, sessionID: sid})
		delete(h.sessions, sid)
	}
	h.mu.Unlock()

	for _, cancel := range cancels {
		// Cancel active tool-call contexts outside the session map lock.
		if cancel != nil {
			cancel()
		}
	}
	purgeVaultSessions(vault, purged)
}

// dispatchJSONRPC validates optional session ownership and routes supported MCP methods.
func (h *TokenMCPHandler) dispatchJSONRPC(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	rawToken string,
	identity auth.ExecutionTokenIdentity,
	effectiveExp *time.Time,
	request mcpJSONRPCRequest,
) {
	sessionID := strings.TrimSpace(r.Header.Get(mcpSessionIDHeader))

	// Session initialization mints a new session bound to tokenID + parentTokenID and refuses re-initialization.
	if request.Method == "initialize" {
		// Reject duplicate initialize calls on an already-established session.
		if sessionID != "" {
			writeTokenMCPError(w, request.ID, mcpRPCInvalidRequest, "session is already initialized", http.StatusBadRequest)
			return
		}
		h.handleInitialize(ctx, w, rawToken, identity, effectiveExp, request)
		return
	}

	callCtx := ctx
	// When the client supplies Mcp-Session-Id, verify session ownership, active status, and attach session cancellation.
	if sessionID != "" {
		sess, status, code, msg := h.lookupSessionForToken(sessionID, identity.TokenID)
		// Reject terminated, expired, unknown, or foreign-token sessions fail-closed.
		if sess == nil {
			writeTokenMCPErrorData(w, request.ID, mcpRPCUnauthorized, msg, status, map[string]any{"code": code})
			return
		}
		var stopCancel func() bool
		callCtx, stopCancel = deriveSessionBoundContext(ctx, sess.ctx)
		defer stopCancel()
	}

	// Route exclusively to the supported Streamable HTTP MCP JSON-RPC methods.
	switch request.Method {
	case "notifications/initialized":
		// Notifications without an ID return 202 Accepted; correlated requests return an empty result object.
		if len(request.ID) == 0 || string(compactJSON(request.ID)) == "null" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeTokenMCPResult(w, request.ID, map[string]any{})

	case "ping":
		// Health ping confirms active session and valid token authority without invoking upstream providers.
		writeTokenMCPResult(w, request.ID, map[string]any{})

	case "tools/list":
		// Advertise the two flat-catalog MCP tools without embedding secrets or model-controlled user identity args.
		writeTokenMCPResult(w, request.ID, tokenMCPToolsListResult())

	case "tools/call":
		h.handleToolsCall(callCtx, w, r, identity, sessionID, request)

	default:
		writeTokenMCPError(w, request.ID, mcpRPCMethodNotFound, "method not found", http.StatusBadRequest)
	}
}

// handleInitialize creates one token-bound session, executes a post-register revocation fence against
// racing parent/child revocations, and returns negotiated MCP server capabilities.
func (h *TokenMCPHandler) handleInitialize(
	ctx context.Context,
	w http.ResponseWriter,
	rawToken string,
	identity auth.ExecutionTokenIdentity,
	effectiveExp *time.Time,
	request mcpJSONRPCRequest,
) {
	// Require a correlated request ID before allocating session state.
	if len(request.ID) == 0 || string(compactJSON(request.ID)) == "null" {
		writeTokenMCPError(w, request.ID, mcpRPCInvalidRequest, "initialize requires a non-null request id", http.StatusBadRequest)
		return
	}
	protocolVersion := defaultTokenMCPProtocolVersion
	// Accept valid caller-proposed protocolVersion tokens while rejecting malformed header-breaking strings.
	if len(request.Params) > 0 && string(compactJSON(request.Params)) != "null" {
		var initParams struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		// Reject non-object or malformed initialize params fail-closed.
		if err := json.Unmarshal(request.Params, &initParams); err != nil {
			writeTokenMCPError(w, request.ID, mcpRPCInvalidParams, "invalid initialize params", http.StatusBadRequest)
			return
		}
		// Override the default protocol version only when a valid non-empty header-safe token is provided.
		if trimmed := strings.TrimSpace(initParams.ProtocolVersion); trimmed != "" {
			// Enforce portable HTTP header grammar on negotiated protocol versions.
			if !validMCPProtocolVersionToken(trimmed) {
				writeTokenMCPError(w, request.ID, mcpRPCInvalidParams, "invalid protocolVersion", http.StatusBadRequest)
				return
			}
			protocolVersion = trimmed
		}
	}

	sess, admitted := h.createSession(identity, protocolVersion, effectiveExp)
	// Reject new sessions fail-closed when the bounded active session cap is reached.
	if !admitted || sess == nil {
		writeTokenMCPErrorData(w, request.ID, mcpRPCUnavailableStatus, "session_capacity_exceeded", http.StatusServiceUnavailable, map[string]any{"code": "session_capacity_exceeded", "retryable": true})
		return
	}

	// Post-register revocation fence: re-validate the presenting token AFTER inserting sess into h.sessions
	// and confirm sess was not concurrently evicted by a racing parent/child InvalidateToken call.
	revalidated, valErr := h.validator.ValidateExecutionToken(ctx, rawToken)
	revalidatedExp := effectiveTokenExpiry(revalidated)
	// Verify token validity, effective expiry, and MCP transport grant remain active after registration.
	fenceFailed := valErr != nil ||
		(revalidatedExp != nil && !h.now().Before(*revalidatedExp)) ||
		!revalidated.AllowsTransport(auth.ExecutionTransportMCP)

	var abortCancel context.CancelFunc
	h.mu.Lock()
	vault := h.piiVault
	live := !sess.closed && h.sessions[sess.sessionID] == sess
	// Close and remove the session whenever either re-validation failed or a racing invalidation evicted it.
	if fenceFailed || !live {
		// Clean up the map entry only when this session pointer is still installed in h.sessions.
		if h.sessions[sess.sessionID] == sess {
			sess.closed = true
			// Stop any armed expiry/idle timer before discarding the aborted session.
			if sess.timer != nil {
				sess.timer.Stop()
			}
			abortCancel = sess.cancel
			delete(h.sessions, sess.sessionID)
		}
		h.mu.Unlock()
		// Cancel session context outside the lock so no listener holds stale references.
		if abortCancel != nil {
			abortCancel()
		}
		// Defensively purge any vault state associated with the aborted session ID.
		if vault != nil {
			vault.PurgeSession(sess.tokenID, sess.sessionID)
		}
		writeTokenMCPErrorData(w, request.ID, mcpRPCUnauthorized, "invalid_execution_token", http.StatusUnauthorized, map[string]any{"code": "invalid_execution_token"})
		return
	}
	h.mu.Unlock()

	w.Header().Set(mcpSessionIDHeader, sess.sessionID)
	w.Header().Set(mcpProtocolVersionHeader, protocolVersion)
	writeTokenMCPResult(w, request.ID, map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities": map[string]any{
			"tools": map[string]any{
				"listChanged": false,
			},
		},
		"serverInfo": map[string]any{
			"name":    tokenMCPServerName,
			"version": tokenMCPServerVersion,
		},
		"instructions": "Use search_docs to discover flat-catalog operations authorized for this token, then call execute with operation and input.",
	})
}

// handleDeleteSession removes an active session only when the caller's token owns that session.
func (h *TokenMCPHandler) handleDeleteSession(w http.ResponseWriter, r *http.Request, identity auth.ExecutionTokenIdentity) {
	sessionID := strings.TrimSpace(r.Header.Get(mcpSessionIDHeader))
	// Reject DELETE requests that omit the target session header.
	if sessionID == "" {
		writeTokenMCPError(w, nil, mcpRPCInvalidRequest, "Mcp-Session-Id header is required", http.StatusBadRequest)
		return
	}
	var cancel context.CancelFunc
	h.mu.Lock()
	vault := h.piiVault
	sess, ok := h.sessions[sessionID]
	// Only the owning token may terminate its own session; other tokens receive 404 without enumeration.
	if ok && !sess.closed && sess.tokenID == identity.TokenID {
		sess.closed = true
		// Stop expiry timer cleanly before releasing the session map entry.
		if sess.timer != nil {
			sess.timer.Stop()
		}
		cancel = sess.cancel
		delete(h.sessions, sessionID)
		h.mu.Unlock()
		// Cancel in-flight calls bound to this deleted session.
		if cancel != nil {
			cancel()
		}
		// Immediately evict this session's ephemeral PII tokens on explicit DELETE /mcp.
		if vault != nil {
			vault.PurgeSession(identity.TokenID, sessionID)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	h.mu.Unlock()
	writeTokenMCPErrorData(w, nil, mcpRPCNotFound, "session not found", http.StatusNotFound, map[string]any{"code": "session_not_found"})
}

// handleToolsCall parses tools/call parameters and routes strictly to search_docs or execute.
func (h *TokenMCPHandler) handleToolsCall(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	identity auth.ExecutionTokenIdentity,
	sessionID string,
	request mcpJSONRPCRequest,
) {
	var params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	// Reject malformed tools/call payloads fail-closed.
	if err := json.Unmarshal(request.Params, &params); err != nil {
		writeTokenMCPError(w, request.ID, mcpRPCInvalidParams, "invalid tools/call params", http.StatusBadRequest)
		return
	}
	// Default omitted arguments to an empty map for parameterless tool calls.
	if params.Arguments == nil {
		params.Arguments = map[string]any{}
	}
	// Fail closed when the shared runtime executor is unavailable.
	if h.executor == nil {
		writeTokenMCPErrorData(w, request.ID, mcpRPCUnavailableStatus, "runtime_unavailable", http.StatusServiceUnavailable, map[string]any{"code": "runtime_unavailable"})
		return
	}

	// Dispatch strictly to the two supported flat-catalog MCP tools.
	switch strings.TrimSpace(params.Name) {
	case "search_docs":
		h.handleSearchDocs(ctx, w, r, identity, request.ID, params.Arguments)
	case "execute":
		h.handleExecuteTool(ctx, w, r, identity, sessionID, request.ID, params.Arguments)
	default:
		writeTokenMCPError(w, request.ID, mcpRPCInvalidParams, "unknown MCP tool", http.StatusBadRequest)
	}
}

// handleSearchDocs charges shared parent+child quota and searches ONLY the bearer token's allowed
// flat-catalog operations (never private internal ops), narrowing OAuth MCP tools for the caller's X-Fused-End-User-Ref.
func (h *TokenMCPHandler) handleSearchDocs(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	identity auth.ExecutionTokenIdentity,
	requestID json.RawMessage,
	arguments map[string]any,
) {
	// Reject model-supplied end-user identity arguments on search_docs just like execute so LLMs cannot probe other users.
	for k := range arguments {
		if isForbiddenMCPIdentityKey(k) {
			writeTokenMCPError(w, requestID, mcpRPCInvalidParams, "end-user selectors must be passed via X-Fused-End-User-Ref / X-Fused-Resource-ID HTTP headers", http.StatusBadRequest)
			return
		}
	}
	var selector TokenExecutionSelector
	// Extract and validate optional host-supplied X-Fused-* selector headers when an HTTP request is present.
	if r != nil {
		var selErr error
		selector, selErr = ExtractHeaderTokenSelector(r.Header, identity)
		// Reject duplicate, malformed, or control-character X-Fused-* headers fail-closed.
		if selErr != nil {
			writeTokenMCPError(w, requestID, mcpRPCInvalidParams, selErr.Error(), http.StatusBadRequest)
			return
		}
	}

	query, _ := arguments["query"].(string)
	targetFilter, _ := arguments["target"].(string)
	kindFilter, _ := arguments["kind"].(string)
	limit := tokenMCPDefaultSearchLimit
	// Parse optional bounded integer limit while clamping to [1, tokenMCPMaxSearchLimit].
	if rawLimit, exists := arguments["limit"]; exists && rawLimit != nil {
		parsedLimit, ok := parseJSONInt(rawLimit)
		// Reject fractional, negative, zero, or excessive search limits.
		if !ok || parsedLimit < 1 || parsedLimit > tokenMCPMaxSearchLimit {
			writeTokenMCPError(w, requestID, mcpRPCInvalidParams, "limit must be an integer between 1 and 100", http.StatusBadRequest)
			return
		}
		limit = parsedLimit
	}

	// Charge shared parent+child execution token quota on search_docs per token-centric runtime §3.2 #3.
	release, quotaErr := h.executor.AcquireQuota(identity)
	// Reject search_docs calls with 429 when token or parent quota is exhausted.
	if quotaErr != nil {
		h.writeMCPExecuteError(w, requestID, quotaErr)
		return
	}
	defer release()

	catalog, err := h.executor.CatalogWithSelector(ctx, identity, selector)
	// Return service unavailable on catalog read errors without leaking store details.
	if err != nil {
		writeTokenMCPErrorData(w, requestID, mcpRPCUnavailableStatus, "catalog_unavailable", http.StatusServiceUnavailable, map[string]any{"code": "catalog_unavailable"})
		return
	}

	normQuery := strings.ToLower(strings.TrimSpace(query))
	normTarget := strings.ToLower(strings.TrimSpace(targetFilter))
	normKind := strings.ToLower(strings.TrimSpace(kindFilter))

	matched := make([]CatalogOperationDescriptor, 0, len(catalog.Operations))
	for _, op := range catalog.Operations {
		// Apply target filter against either the base target slug ("github-mcp") or surface-qualified prefix ("github-mcp/mcp").
		if normTarget != "" && strings.ToLower(op.Target) != normTarget && !strings.HasPrefix(strings.ToLower(op.Operation), normTarget+":") {
			continue
		}
		// Apply exact kind ("service" | "app") filter when specified.
		if normKind != "" && strings.ToLower(op.Kind) != normKind {
			continue
		}
		// Apply case-insensitive substring query across operation key, target, and description.
		if normQuery != "" &&
			!strings.Contains(strings.ToLower(op.Operation), normQuery) &&
			!strings.Contains(strings.ToLower(op.Target), normQuery) &&
			!strings.Contains(strings.ToLower(op.Description), normQuery) {
			continue
		}
		matched = append(matched, op)
	}

	total := len(matched)
	// Enforce result count ceiling deterministically.
	if len(matched) > limit {
		matched = matched[:limit]
	}

	payload := map[string]any{
		"operations": matched,
		"total":      total,
	}
	encoded, _ := json.Marshal(payload)
	writeTokenMCPResult(w, requestID, map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": string(encoded)},
		},
		"structuredContent": payload,
	})
}

// handleExecuteTool validates headers and tool arguments, enforces token allowlist + shared parent+child quota,
// and dispatches through the exact same TokenRuntimeExecutor used by POST /v1/execute.
func (h *TokenMCPHandler) handleExecuteTool(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	identity auth.ExecutionTokenIdentity,
	sessionID string,
	requestID json.RawMessage,
	arguments map[string]any,
) {
	operation, _ := arguments["operation"].(string)
	operation = strings.TrimSpace(operation)
	// Require an explicit flat-catalog operation key on every MCP execute invocation.
	if operation == "" {
		writeTokenMCPError(w, requestID, mcpRPCInvalidParams, "operation is required", http.StatusBadRequest)
		return
	}

	input, err := extractMCPExecuteInput(arguments)
	// Reject non-object input payloads before checking quotas or contacting providers.
	if err != nil {
		writeTokenMCPError(w, requestID, mcpRPCInvalidParams, err.Error(), http.StatusBadRequest)
		return
	}

	pagination, err := extractMCPPagination(arguments)
	// Reject invalid pagination bounds before dispatch.
	if err != nil {
		writeTokenMCPError(w, requestID, mcpRPCInvalidParams, err.Error(), http.StatusBadRequest)
		return
	}

	selector, err := extractMCPSelectorFromRequest(r.Header, arguments, identity.BindingMode)
	// Reject model-supplied end_user_ref/resource_id arguments, unknown selector keys, or malformed X-Fused-* headers fail-closed.
	if err != nil {
		writeTokenMCPError(w, requestID, mcpRPCInvalidParams, err.Error(), http.StatusBadRequest)
		return
	}

	idempotencyKey, err := extractMCPIdempotencyKey(r.Header, arguments)
	// Reject duplicate headers, non-string arguments, control characters, or conflicting idempotency keys fail-closed.
	if err != nil {
		writeTokenMCPError(w, requestID, mcpRPCInvalidParams, err.Error(), http.StatusBadRequest)
		return
	}

	startedAt := h.now().UTC()
	executionID := uuid.New()
	res, execErr := h.executor.Execute(ctx, TokenExecuteRequest{
		Identity:       identity,
		Operation:      operation,
		Input:          input,
		Selector:       selector,
		Pagination:     pagination,
		IdempotencyKey: idempotencyKey,
		ExecutionID:    executionID,
		Transport:      auth.ExecutionTransportMCP,
		SessionID:      sessionID,
	})
	// Route admission denials (403/429/404/400), in-band OAuth action_required links, and runtime errors cleanly.
	if execErr != nil {
		// When end-user OAuth authorization is required, mint a one-time connect URL in-band so the agent can ask the user to connect and retry.
		if action, ok := h.tryMintMCPConnectAction(ctx, execErr, operation, res, selector); ok && action != nil {
			h.recordMCPExecutionLog(ctx, executionID, identity, operation, input, selector, pagination, res, execErr, action, startedAt)
			msg := "End-user OAuth authorization is required for " + action.Service + ". Ask the user to open this link to connect their account, then retry: " + action.AuthorizeURL
			if action.Reason == "reconnect_required" {
				msg = "End-user OAuth re-authorization is required for " + action.Service + ". Ask the user to open this link to reconnect their account, then retry: " + action.AuthorizeURL
			}
			writeTokenMCPResult(w, requestID, map[string]any{
				"isError": true,
				"content": []map[string]any{
					{"type": "text", "text": msg},
				},
				"structuredContent": map[string]any{
					"execution_id": executionID.String(),
					"operation":    firstNonEmptyMCPString(res.Operation, operation),
					"kind":         firstNonEmptyMCPString(string(res.Kind), store.ExecutionRequestKindService),
					"status":       store.ExecutionRequestStatusActionRequired,
					"error": map[string]any{
						"code":      action.Reason,
						"message":   msg,
						"retryable": true,
					},
					"action_required": action,
				},
			})
			return
		}
		// Record post-dispatch MCP failures when execution reached a resolved operation so operators can inspect them.
		if res.Operation != "" {
			h.recordMCPExecutionLog(ctx, executionID, identity, operation, input, selector, pagination, res, execErr, nil, startedAt)
		}
		h.writeMCPExecuteError(w, requestID, execErr)
		return
	}
	h.recordMCPExecutionLog(ctx, executionID, identity, operation, input, selector, pagination, res, nil, nil, startedAt)

	var decodedOutput any
	// Decode canonical JSON output for structuredContent while preserving raw JSON text for content[0].text.
	if len(res.Output) > 0 {
		_ = json.Unmarshal(res.Output, &decodedOutput)
	}
	textBody := "null"
	// Emit exact JSON text when output bytes are present.
	if len(res.Output) > 0 {
		textBody = string(res.Output)
	}
	writeTokenMCPResult(w, requestID, map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": textBody},
		},
		"structuredContent": map[string]any{
			"execution_id": executionID.String(),
			"operation":    res.Operation,
			"kind":         string(res.Kind),
			"status":       store.ExecutionRequestStatusCompleted,
			"output":       decodedOutput,
		},
	})
}

// tryMintMCPConnectAction invokes the optional connect-action minter when an MCP call fails due to missing/expired OAuth.
func (h *TokenMCPHandler) tryMintMCPConnectAction(
	ctx context.Context,
	execErr error,
	rawOperation string,
	res TokenExecuteResult,
	selector TokenExecutionSelector,
) (*MCPActionRequired, bool) {
	// Skip when handler or minter is unconfigured.
	if h == nil || execErr == nil {
		return nil, false
	}
	h.mu.RLock()
	minter := h.connectMinter
	h.mu.RUnlock()
	if minter == nil {
		return nil, false
	}
	opName := firstNonEmptyMCPString(res.Operation, rawOperation)
	fallbackSlug, ok := auth.BaseTargetFromOperation(opName)
	// Fall back to the pre-colon prefix when opName is not a canonical flat-catalog identifier.
	if !ok {
		fallbackSlug, _, _ = strings.Cut(opName, ":")
	}
	return minter(ctx, execErr, fallbackSlug, selector)
}

// firstNonEmptyMCPString returns primary when non-blank, otherwise fallback.
func firstNonEmptyMCPString(primary, fallback string) string {
	// Prefer resolved executor metadata over raw caller arguments when present.
	if strings.TrimSpace(primary) != "" {
		return strings.TrimSpace(primary)
	}
	return strings.TrimSpace(fallback)
}

// recordMCPExecutionLog persists one settled MCP tools/call execution record to durable storage so
// operators can inspect attribution (bucket, grant, token) and gated full payloads via `fused-cli logs <execution-id>`.
func (h *TokenMCPHandler) recordMCPExecutionLog(
	ctx context.Context,
	executionID uuid.UUID,
	identity auth.ExecutionTokenIdentity,
	rawOperation string,
	input map[string]any,
	selector TokenExecutionSelector,
	pagination *engine.PaginationIntent,
	res TokenExecuteResult,
	execErr error,
	actionRequired *MCPActionRequired,
	startedAt time.Time,
) {
	// Skip persistence cleanly when no execution-request repository is wired (for example in isolated unit tests).
	if h == nil {
		return
	}
	h.mu.RLock()
	repo := h.executionRequests
	h.mu.RUnlock()
	if repo == nil || executionID == uuid.Nil {
		return
	}

	opName := strings.TrimSpace(res.Operation)
	// Fall back to the requested operation name if the executor returned an error before setting res.Operation.
	if opName == "" {
		opName = strings.TrimSpace(rawOperation)
	}
	opKind := string(res.Kind)
	// Default operation kind cleanly when an error result omitted it.
	if opKind != store.ExecutionRequestKindService && opKind != store.ExecutionRequestKindApp {
		opKind = store.ExecutionRequestKindService
	}
	serviceSlug := ""
	// Extract the base service slug prefix (stripping any /mcp or /a2a surface) for native service operations.
	if opKind == store.ExecutionRequestKindService {
		// Normalize surface-qualified operation prefixes back to their owning service slug for analytics and audit logs.
		if baseSlug, ok := auth.BaseTargetFromOperation(opName); ok {
			serviceSlug = baseSlug
		} else {
			serviceSlug, _, _ = strings.Cut(opName, ":")
		}
	}

	canonicalInput, marshalErr := json.Marshal(input)
	// Fall back to empty JSON object when input was nil or could not be marshaled.
	if marshalErr != nil || len(canonicalInput) == 0 || string(canonicalInput) == "null" {
		canonicalInput = []byte("{}")
	}
	var selectorBytes []byte
	// Persist optional selector JSON only when at least one selector field was supplied.
	if selector != (TokenExecutionSelector{}) {
		selectorBytes, _ = json.Marshal(selector)
	}
	var paginationBytes []byte
	// Persist optional pagination JSON only when pagination controls were supplied.
	if pagination != nil {
		paginationBytes, _ = json.Marshal(pagination)
	}

	scopeSum := sha256.Sum256([]byte("mcp:" + identity.PrincipalID.String() + ":" + identity.TokenID.String() + ":" + opName))
	reqSum := sha256.Sum256(append([]byte(opName+":"), canonicalInput...))
	var randBuf [32]byte
	_, _ = rand.Read(randBuf[:])
	readHandleSum := sha256.Sum256(randBuf[:])

	status := store.ExecutionRequestStatusCompleted
	statusCode := res.StatusCode
	errorCode := ""
	errorMessage := ""
	var actionRequiredBytes []byte
	// Record action_required status when an in-band OAuth connect link was returned to the MCP agent.
	if actionRequired != nil {
		status = store.ExecutionRequestStatusActionRequired
		statusCode = http.StatusConflict
		errorCode = actionRequired.Reason
		errorMessage = "End-user OAuth authorization required for " + actionRequired.Service
		actionRequiredBytes, _ = json.Marshal(actionRequired)
	} else if execErr != nil {
		status = store.ExecutionRequestStatusFailed
		errorCode = "execution_failed"
		errorMessage = execErr.Error()
		// Default failed HTTP status code when the upstream call did not produce one.
		if statusCode <= 0 {
			statusCode = http.StatusBadGateway
		}
	} else if statusCode <= 0 {
		statusCode = http.StatusOK
	}

	completedAt := h.now().UTC()
	record := store.ExecutionRequestRecord{
		ExecutionID:       executionID,
		PrincipalID:       identity.PrincipalID,
		TokenID:           identity.TokenID,
		ParentTokenID:     identity.ParentTokenID,
		GrantID:           identity.GrantID,
		Transport:         string(auth.ExecutionTransportMCP),
		ScopeFingerprint:  hex.EncodeToString(scopeSum[:]),
		Operation:         opName,
		OperationKind:     opKind,
		OperationVersion:  res.Version,
		ServiceSlug:       serviceSlug,
		RequestHash:       hex.EncodeToString(reqSum[:]),
		CanonicalInput:    canonicalInput,
		RequestSelector:   selectorBytes,
		RequestPagination: paginationBytes,
		ReadHandleHash:    hex.EncodeToString(readHandleSum[:]),
		Status:            status,
		StatusCode:        statusCode,
		OutputJSON:        res.Output,
		ActionRequired:    actionRequiredBytes,
		BucketID:          res.BucketID,
		AuthConnectionID:  res.AuthConnectionID,
		ErrorCode:         errorCode,
		ErrorMessage:      errorMessage,
		Attempt:           1,
		ProviderLatencyMs: res.ProviderLatencyMs,
		CreatedAt:         startedAt.UTC(),
		UpdatedAt:         completedAt,
		CompletedAt:       &completedAt,
	}

	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	// Log only a sanitized error code if post-execution audit persistence fails; never disrupt the MCP response.
	if err := repo.RecordCompleted(writeCtx, record); err != nil {
		slog.WarnContext(writeCtx, "Failed to record completed MCP execution log", slog.String("error_code", "mcp_execution_log_record_failed"))
	}
}

// writeMCPExecuteError maps execution admission and runtime failures onto bounded secret-free MCP responses.
func (h *TokenMCPHandler) writeMCPExecuteError(w http.ResponseWriter, requestID json.RawMessage, err error) {
	// Map each authorization, quota, catalog, and runtime error sentinel to its exact HTTP status and JSON-RPC code.
	switch {
	case errors.Is(err, ErrTokenOperationForbidden):
		// Denied or private operations always return HTTP 403 token_operation_forbidden.
		writeTokenMCPErrorData(w, requestID, mcpRPCForbidden, "token_operation_forbidden", http.StatusForbidden, map[string]any{"code": "token_operation_forbidden"})
	case errors.Is(err, auth.ErrTokenRateLimitExceeded):
		// Shared parent+child RPM exhaustion returns HTTP 429 rate_limit_exceeded.
		writeTokenMCPErrorData(w, requestID, mcpRPCRateLimited, "rate_limit_exceeded", http.StatusTooManyRequests, map[string]any{"code": "rate_limit_exceeded", "retryable": true})
	case errors.Is(err, auth.ErrTokenConcurrencyLimitExceeded):
		// Shared parent+child concurrency exhaustion returns HTTP 429 concurrency_limit_exceeded.
		writeTokenMCPErrorData(w, requestID, mcpRPCRateLimited, "concurrency_limit_exceeded", http.StatusTooManyRequests, map[string]any{"code": "concurrency_limit_exceeded", "retryable": true})
	case errors.Is(err, ErrTokenBindingModeInvalid):
		// Invalid token binding mode metadata fails closed with HTTP 400 invalid_binding_mode.
		writeTokenMCPErrorData(w, requestID, mcpRPCInvalidParams, "invalid_binding_mode", http.StatusBadRequest, map[string]any{"code": "invalid_binding_mode"})
	case errors.Is(err, ErrFlatCatalogOperationInvalid), errors.Is(err, ErrTokenSelectorInvalid), errors.Is(err, engine.ErrPaginationIntentInvalid):
		// Structural client input mistakes return HTTP 400 invalid_params.
		writeTokenMCPErrorData(w, requestID, mcpRPCInvalidParams, "invalid_execute_request", http.StatusBadRequest, map[string]any{"code": "invalid_execute_request"})
	case errors.Is(err, ErrFlatCatalogOperationNotFound), errors.Is(err, ErrFlatCatalogVersionNotFound):
		// Unknown operations or unsatisfied version pins return HTTP 404 operation_not_found.
		writeTokenMCPErrorData(w, requestID, mcpRPCNotFound, "operation_not_found", http.StatusNotFound, map[string]any{"code": "operation_not_found"})
	case errors.Is(err, ErrTokenBucketConflict):
		// Conflicting per-service bucket bindings fail closed with HTTP 409 bucket_conflict.
		writeTokenMCPErrorData(w, requestID, mcpRPCForbidden, "bucket_conflict", http.StatusConflict, map[string]any{"code": "bucket_conflict"})
	case errors.Is(err, ErrFlatCatalogTargetAmbiguous):
		// Ambiguous target slug resolution fails closed with HTTP 409 operation_ambiguous.
		writeTokenMCPErrorData(w, requestID, mcpRPCForbidden, "operation_ambiguous", http.StatusConflict, map[string]any{"code": "operation_ambiguous"})
	case errors.Is(err, ErrTokenBucketRequired), errors.Is(err, ErrTokenFixedBindingMissing):
		// Missing bucket or fixed connection binding stops pre-dispatch with HTTP 409.
		code := "bucket_required"
		// Distinguish missing fixed OAuth binding from missing bucket configuration.
		if errors.Is(err, ErrTokenFixedBindingMissing) {
			code = "fixed_binding_missing"
		}
		writeTokenMCPErrorData(w, requestID, mcpRPCForbidden, code, http.StatusConflict, map[string]any{"code": code})
	case errors.Is(err, ErrCapabilityExecutorUnavailable), errors.Is(err, ErrNativeDispatcherUnavailable), errors.Is(err, ErrFlatCatalogUnavailable):
		// Unwired runtime dependencies return HTTP 503.
		writeTokenMCPErrorData(w, requestID, mcpRPCUnavailableStatus, "runtime_unavailable", http.StatusServiceUnavailable, map[string]any{"code": "runtime_unavailable"})
	default:
		// Upstream or capability execution errors return a bounded MCP tool error payload without leaking secrets or raw bodies.
		code, message := sanitizeTokenExecutionFailure(err)
		payload := map[string]any{"error": map[string]any{"code": code, "message": message}}
		encoded, _ := json.Marshal(payload)
		writeTokenMCPResult(w, requestID, map[string]any{
			"isError": true,
			"content": []map[string]any{
				{"type": "text", "text": string(encoded)},
			},
			"structuredContent": payload,
		})
	}
}

// createSession allocates a new bounded session and arms automatic teardown at the earliest of
// min(ExpiresAt, ParentExpiresAt) and idleTimeout. Returns (nil, false) when maxSessions is full.
func (h *TokenMCPHandler) createSession(
	identity auth.ExecutionTokenIdentity,
	protocolVersion string,
	effectiveExp *time.Time,
) (*tokenMCPSession, bool) {
	now := h.now()
	sessionID := uuid.NewString()
	sessCtx, cancel := context.WithCancel(context.Background())
	var parentID uuid.UUID
	// Record parent lineage when present so parent revocation immediately closes all child sessions.
	if identity.ParentTokenID != nil {
		parentID = *identity.ParentTokenID
	}
	var grantID uuid.UUID
	// Record backing Execution Grant identity when present so Grant revocation or tightening tears down live sessions.
	if identity.GrantID != nil {
		grantID = *identity.GrantID
	}
	sess := &tokenMCPSession{
		sessionID:       sessionID,
		tokenID:         identity.TokenID,
		parentTokenID:   parentID,
		grantID:         grantID,
		protocolVersion: protocolVersion,
		expiresAt:       effectiveExp,
		lastActivity:    now,
		ctx:             sessCtx,
		cancel:          cancel,
	}

	h.mu.Lock()
	vault := h.piiVault
	// Reclaim expired and idle sessions first so transient churn never starves live admissions.
	expiredCancels, purged := h.sweepExpiredLocked(now)
	// Enforce the bounded active session ceiling fail-closed without evicting another live session.
	if h.maxSessions > 0 && len(h.sessions) >= h.maxSessions {
		h.mu.Unlock()
		cancel()
		for _, expiredCancel := range expiredCancels {
			// Cancel reclaimed expired session contexts outside the lock.
			if expiredCancel != nil {
				expiredCancel()
			}
		}
		purgeVaultSessions(vault, purged)
		return nil, false
	}
	// Arm a timer for the earliest of effective token expiry and idle timeout so abandoned sessions always reclaim.
	if nextDeadline := h.sessionNextDeadlineLocked(sess); nextDeadline != nil {
		delay := nextDeadline.Sub(now)
		// Clamp non-positive delays to zero so immediately-expiring sessions tear down without delay.
		if delay < 0 {
			delay = 0
		}
		sess.timer = time.AfterFunc(delay, func() {
			h.handleSessionTimer(sessionID)
		})
	}
	h.sessions[sessionID] = sess
	h.mu.Unlock()

	for _, expiredCancel := range expiredCancels {
		// Cancel reclaimed expired session contexts outside the map lock.
		if expiredCancel != nil {
			expiredCancel()
		}
	}
	purgeVaultSessions(vault, purged)
	return sess, true
}

// sessionNextDeadlineLocked computes the earliest automatic teardown time for sess (token expiry or idle deadline).
func (h *TokenMCPHandler) sessionNextDeadlineLocked(sess *tokenMCPSession) *time.Time {
	var deadline *time.Time
	// Start with effective min(ExpiresAt, ParentExpiresAt) when present.
	if sess.expiresAt != nil {
		t := *sess.expiresAt
		deadline = &t
	}
	// Cap automatic teardown by the idle timeout window so non-expiring tokens never leak abandoned sessions.
	if h.idleTimeout > 0 && !sess.lastActivity.IsZero() {
		idleAt := sess.lastActivity.Add(h.idleTimeout)
		// Pick the earlier of token expiry and idle expiry.
		if deadline == nil || idleAt.Before(*deadline) {
			deadline = &idleAt
		}
	}
	return deadline
}

// handleSessionTimer closes an expired or idle session or re-arms the timer if recent activity extended idle time.
func (h *TokenMCPHandler) handleSessionTimer(sessionID string) {
	now := h.now()
	h.mu.Lock()
	sess, ok := h.sessions[sessionID]
	// Exit cleanly if revocation or DELETE already removed the session.
	if !ok || sess.closed {
		h.mu.Unlock()
		return
	}
	expired, _ := h.isSessionExpiredLocked(sess, now)
	// Re-arm the timer if the session had recent activity and its token deadline has not yet arrived.
	if !expired {
		// Compute the next earliest teardown deadline after accounting for refreshed lastActivity.
		if nextDeadline := h.sessionNextDeadlineLocked(sess); nextDeadline != nil {
			delay := nextDeadline.Sub(now)
			// Avoid tight spin loops when clocks report tiny remaining delays.
			if delay < time.Millisecond {
				delay = time.Millisecond
			}
			sess.timer = time.AfterFunc(delay, func() {
				h.handleSessionTimer(sessionID)
			})
		}
		h.mu.Unlock()
		return
	}
	sess.closed = true
	cancel := sess.cancel
	tokenID := sess.tokenID
	vault := h.piiVault
	delete(h.sessions, sessionID)
	h.mu.Unlock()
	// Cancel any in-flight tool call context bound to the expired or idle session.
	if cancel != nil {
		cancel()
	}
	// Purge session-scoped PII tokens as soon as the session timer fires on expiry or inactivity.
	if vault != nil {
		vault.PurgeSession(tokenID, sessionID)
	}
}

// lookupSessionForToken verifies that sessionID exists, is active, unexpired, non-idle, and belongs to tokenID.
func (h *TokenMCPHandler) lookupSessionForToken(sessionID string, tokenID uuid.UUID) (*tokenMCPSession, int, string, string) {
	now := h.now()
	h.mu.Lock()
	sess, ok := h.sessions[sessionID]
	// Missing or closed sessions (including revoked sessions) fail closed with 404.
	if !ok || sess.closed {
		h.mu.Unlock()
		return nil, http.StatusNotFound, "session_not_found", "MCP session not found or terminated"
	}
	expired, tokenExpired := h.isSessionExpiredLocked(sess, now)
	// Close and reject sessions whose effective token deadline or idle timeout has elapsed.
	if expired {
		sess.closed = true
		// Disarm timer cleanly while tearing down the expired or idle session.
		if sess.timer != nil {
			sess.timer.Stop()
		}
		cancel := sess.cancel
		ownerTokenID := sess.tokenID
		vault := h.piiVault
		delete(h.sessions, sessionID)
		h.mu.Unlock()
		// Cancel in-flight session work outside the map lock.
		if cancel != nil {
			cancel()
		}
		// Immediately evict expired session tokens from the PII vault outside the handler lock.
		if vault != nil {
			vault.PurgeSession(ownerTokenID, sessionID)
		}
		// Distinguish token expiry (401) from idle session timeout (404 session_not_found).
		if tokenExpired {
			return nil, http.StatusUnauthorized, "session_expired", "MCP session expired"
		}
		return nil, http.StatusNotFound, "session_not_found", "MCP session timed out due to inactivity"
	}
	// Prevent another token from hijacking or probing an active session belonging to a different token.
	if sess.tokenID != tokenID {
		h.mu.Unlock()
		return nil, http.StatusUnauthorized, "session_token_mismatch", "MCP session does not belong to presenting token"
	}
	sess.lastActivity = now
	h.mu.Unlock()
	return sess, http.StatusOK, "", ""
}

// extractStrictBearerToken parses exactly one Authorization: Bearer <token> header without accepting X-API-Key.
func extractStrictBearerToken(r *http.Request) (string, bool) {
	values := r.Header.Values("Authorization")
	// Reject absent or ambiguous duplicate Authorization headers fail-closed.
	if len(values) != 1 {
		return "", false
	}
	raw := strings.TrimSpace(values[0])
	// Require exact Bearer scheme prefix (case-insensitive per RFC 6750).
	if len(raw) <= len("Bearer ") || !strings.EqualFold(raw[:len("Bearer ")], "Bearer ") {
		return "", false
	}
	token := strings.TrimSpace(raw[len("Bearer "):])
	// Reject blank bearer values or whitespace-containing malformed tokens.
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", false
	}
	return token, true
}

// effectiveTokenExpiry computes min(identity.ExpiresAt, identity.ParentExpiresAt), or nil if neither expires.
func effectiveTokenExpiry(identity auth.ExecutionTokenIdentity) *time.Time {
	var minExp *time.Time
	// Start from the token's own expiration when configured.
	if identity.ExpiresAt != nil {
		t := *identity.ExpiresAt
		minExp = &t
	}
	// Cap substitute session lifetime by its parent token's expiration so children never outlive parents.
	if identity.ParentExpiresAt != nil {
		// Select the earlier deadline between child and parent expirations.
		if minExp == nil || identity.ParentExpiresAt.Before(*minExp) {
			t := *identity.ParentExpiresAt
			minExp = &t
		}
	}
	return minExp
}

// deriveSessionBoundContext cancels reqCtx immediately if sessCtx is cancelled by token revocation or expiry.
func deriveSessionBoundContext(reqCtx, sessCtx context.Context) (context.Context, func() bool) {
	ctx, cancel := context.WithCancel(reqCtx)
	stop := context.AfterFunc(sessCtx, cancel)
	return ctx, func() bool {
		stopped := stop()
		cancel()
		return stopped
	}
}

// extractMCPExecuteInput validates the optional object input argument for MCP execute calls.
func extractMCPExecuteInput(arguments map[string]any) (map[string]any, error) {
	rawInput, exists := arguments["input"]
	// Omitted or null input defaults to an empty JSON object.
	if !exists || rawInput == nil {
		return map[string]any{}, nil
	}
	obj, ok := rawInput.(map[string]any)
	// Reject non-object inputs cleanly before invoking downstream contracts.
	if !ok {
		return nil, errors.New("input must be a JSON object")
	}
	return obj, nil
}

// extractMCPPagination extracts optional pagination.max_pages from MCP execute tool arguments.
func extractMCPPagination(arguments map[string]any) (*engine.PaginationIntent, error) {
	rawPag, exists := arguments["pagination"]
	// Omitted pagination preserves the service operation's compiled default behavior.
	if !exists || rawPag == nil {
		return nil, nil
	}
	obj, ok := rawPag.(map[string]any)
	// Reject non-object pagination arguments before reading fields.
	if !ok {
		return nil, errors.New("pagination must be an object")
	}
	rawMax, ok := obj["max_pages"]
	// Require explicit max_pages inside pagination objects.
	if !ok {
		return nil, errors.New("pagination.max_pages is required")
	}
	maxPages, valid := parseJSONInt(rawMax)
	// Enforce strictly positive integer page ceilings.
	if !valid || maxPages < 1 {
		return nil, errors.New("pagination.max_pages must be a positive integer")
	}
	return &engine.PaginationIntent{MaxPages: maxPages}, nil
}

// extractMCPSelectorFromRequest reads end-user identity selectors strictly from X-Fused-End-User-Ref / X-Fused-Resource-ID
// HTTP headers (rejecting case-insensitive model-authored identity arguments, unknown selector keys, non-string selector
// values, and duplicate/malformed headers) and strips identity headers unconditionally on fixed tokens.
func extractMCPSelectorFromRequest(
	headers http.Header,
	arguments map[string]any,
	bindingMode store.ExecutionTokenBindingMode,
) (TokenExecutionSelector, error) {
	// Reject model-supplied top-level identity arguments (case-insensitively) so LLM prompts cannot spoof end-user identity.
	for k := range arguments {
		// Fail closed on any case variation of end-user or resource identity keys.
		if isForbiddenMCPIdentityKey(k) {
			return TokenExecutionSelector{}, errors.New("end-user selectors must be passed via X-Fused-End-User-Ref / X-Fused-Resource-ID HTTP headers")
		}
	}

	sel := TokenExecutionSelector{}
	// Strictly validate optional non-identity selector fields (auth_type, auth_name, environment) from arguments.selector.
	if rawSel, exists := arguments["selector"]; exists && rawSel != nil {
		selObj, ok := rawSel.(map[string]any)
		// Reject non-object selector parameters cleanly.
		if !ok {
			return TokenExecutionSelector{}, errors.New("selector must be an object")
		}
		for k, rawVal := range selObj {
			// Reject model-supplied end-user identity inside arguments.selector case-insensitively.
			if isForbiddenMCPIdentityKey(k) {
				return TokenExecutionSelector{}, errors.New("end-user selectors must be passed via X-Fused-End-User-Ref / X-Fused-Resource-ID HTTP headers")
			}
			// Require string values for every whitelisted selector field (reject numbers, booleans, arrays, objects, nulls).
			strVal, ok := rawVal.(string)
			// Fail closed on non-string selector values so numbers/booleans/objects cannot coerce silently.
			if !ok {
				return TokenExecutionSelector{}, errors.New("selector fields must be strings")
			}
			// Reject ASCII control characters and oversized selector values before routing lookup.
			if containsControlChars(strVal) || len(strings.TrimSpace(strVal)) > maxTokenMCPSelectorFieldBytes {
				return TokenExecutionSelector{}, errors.New("selector field value is invalid")
			}
			trimmedVal := strings.TrimSpace(strVal)
			// Admit ONLY exact non-identity routing fields and fail closed on any unknown key.
			switch k {
			case "auth_type":
				sel.AuthType = trimmedVal
			case "auth_name":
				sel.AuthName = trimmedVal
			case "environment":
				sel.Environment = trimmedVal
			default:
				return TokenExecutionSelector{}, errors.New("unknown selector field")
			}
		}
	}

	headerEndUserRef, headerResourceID, headerReturnURL, err := extractTokenMCPHeaderSelectors(headers)
	// Always validate X-Fused-* headers (duplicate, uuid.Nil, control chars) even on fixed tokens.
	if err != nil {
		return TokenExecutionSelector{}, err
	}
	// Preserve host-supplied return URL even on fixed tokens so reconnect_required flows can redirect back cleanly.
	sel.ReturnURL = headerReturnURL
	// Strip caller-supplied identity header selectors unconditionally when the token uses fixed bindings.
	if bindingMode == store.ExecutionTokenBindingFixed {
		return sel, nil
	}
	sel.EndUserRef = headerEndUserRef
	sel.ResourceID = headerResourceID
	return sel, nil
}

// isForbiddenMCPIdentityKey reports whether key matches any model-forbidden end-user or resource selector name.
func isForbiddenMCPIdentityKey(key string) bool {
	// Normalize case and surrounding spaces to prevent case-bypass spoofing in JSON maps.
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "end_user_ref", "enduserref", "fused_end_user_ref", "resource_id", "resourceid", "fused_resource_id":
		return true
	default:
		return false
	}
}

// ExtractHeaderTokenSelector validates optional X-Fused-End-User-Ref, X-Fused-Resource-ID, and X-Fused-Return-URL
// HTTP headers, rejecting caller end-user overrides on verified actor tokens and stripping them on fixed tokens.
func ExtractHeaderTokenSelector(headers http.Header, identity auth.ExecutionTokenIdentity) (TokenExecutionSelector, error) {
	headerEndUserRef, headerResourceID, headerReturnURL, err := extractTokenMCPHeaderSelectors(headers)
	// Always validate X-Fused-* headers (duplicates, uuid.Nil, control chars) even on fixed tokens.
	if err != nil {
		return TokenExecutionSelector{}, err
	}
	// Verified end-user actor tokens never accept runtime caller end_user_ref header overrides.
	if strings.TrimSpace(identity.VerifiedActorFingerprint) != "" && strings.TrimSpace(headerEndUserRef) != "" {
		return TokenExecutionSelector{}, ErrTokenSelectorInvalid
	}
	sel := TokenExecutionSelector{ReturnURL: headerReturnURL}
	// Strip caller-supplied identity header selectors unconditionally when the token uses fixed bindings.
	if identity.BindingMode == store.ExecutionTokenBindingFixed {
		return sel, nil
	}
	sel.EndUserRef = headerEndUserRef
	sel.ResourceID = headerResourceID
	return sel, nil
}

// extractTokenMCPHeaderSelectors strictly validates optional X-Fused-End-User-Ref, X-Fused-Resource-ID,
// and X-Fused-Return-URL headers, rejecting duplicates, control characters, oversized values, malformed UUIDs, and uuid.Nil.
func extractTokenMCPHeaderSelectors(headers http.Header) (endUserRef string, resourceID string, returnURL string, err error) {
	endUserValues := headers.Values("X-Fused-End-User-Ref")
	// Reject ambiguous duplicate end-user headers fail-closed.
	if len(endUserValues) > 1 {
		return "", "", "", errors.New("duplicate X-Fused-End-User-Ref header")
	}
	// Validate present X-Fused-End-User-Ref header against control-character and byte-length ceilings.
	if len(endUserValues) == 1 {
		raw := endUserValues[0]
		// Reject raw control bytes before trimming so header injection fails closed.
		if containsControlChars(raw) {
			return "", "", "", errors.New("X-Fused-End-User-Ref contains invalid control characters")
		}
		trimmed := strings.TrimSpace(raw)
		// Enforce Engine's 255-byte ceiling on connected-user references.
		if len(trimmed) > maxTokenEndUserRefBytes {
			return "", "", "", errors.New("X-Fused-End-User-Ref is too long")
		}
		endUserRef = trimmed
	}

	resValues := headers.Values("X-Fused-Resource-ID")
	// Reject ambiguous duplicate resource headers fail-closed.
	if len(resValues) > 1 {
		return "", "", "", errors.New("duplicate X-Fused-Resource-ID header")
	}
	// Validate present X-Fused-Resource-ID strictly as a non-nil Engine UUID.
	if len(resValues) == 1 {
		raw := resValues[0]
		// Reject raw control bytes before UUID parsing.
		if containsControlChars(raw) {
			return "", "", "", errors.New("X-Fused-Resource-ID contains invalid control characters")
		}
		trimmed := strings.TrimSpace(raw)
		// Require strict non-nil UUID grammar when a resource selector is supplied.
		if trimmed != "" {
			parsed, parseErr := uuid.Parse(trimmed)
			// Reject invalid UUIDs and the zero UUID fail-closed.
			if parseErr != nil || parsed == uuid.Nil {
				return "", "", "", errors.New("X-Fused-Resource-ID must be a valid non-nil UUID")
			}
			resourceID = parsed.String()
		}
	}

	returnValues := headers.Values("X-Fused-Return-URL")
	// Reject ambiguous duplicate return URL headers fail-closed.
	if len(returnValues) > 1 {
		return "", "", "", errors.New("duplicate X-Fused-Return-URL header")
	}
	// Validate optional host-controlled X-Fused-Return-URL header for in-band OAuth redirects.
	if len(returnValues) == 1 {
		raw := returnValues[0]
		// Reject raw control characters or oversized return URLs before trimming.
		if containsControlChars(raw) || len(strings.TrimSpace(raw)) > 2048 {
			return "", "", "", errors.New("X-Fused-Return-URL is invalid")
		}
		returnURL = strings.TrimSpace(raw)
	}
	return endUserRef, resourceID, returnURL, nil
}

// extractMCPIdempotencyKey validates optional Idempotency-Key HTTP headers and arguments.idempotency_key,
// rejecting duplicates, non-strings, whitespace/control chars, excessive length, and conflicting values.
func extractMCPIdempotencyKey(headers http.Header, arguments map[string]any) (string, error) {
	headerValues := headers.Values("Idempotency-Key")
	// Reject ambiguous duplicate Idempotency-Key HTTP headers fail-closed.
	if len(headerValues) > 1 {
		return "", errors.New("multiple Idempotency-Key headers")
	}
	var headerKey string
	// Validate non-empty Idempotency-Key header strictly as bounded printable ASCII without spaces.
	if len(headerValues) == 1 {
		trimmed := strings.TrimSpace(headerValues[0])
		// Reject empty or malformed explicit Idempotency-Key headers.
		if !isValidTokenMCPIdempotencyKey(trimmed) {
			return "", errors.New("Idempotency-Key header is invalid")
		}
		headerKey = trimmed
	}

	var argKey string
	// Validate optional arguments.idempotency_key when explicitly provided.
	if rawArg, exists := arguments["idempotency_key"]; exists && rawArg != nil {
		strVal, ok := rawArg.(string)
		// Reject non-string idempotency_key arguments fail-closed.
		if !ok {
			return "", errors.New("idempotency_key must be a string")
		}
		trimmed := strings.TrimSpace(strVal)
		// Reject empty, oversized, or non-printable-ASCII argument keys.
		if !isValidTokenMCPIdempotencyKey(trimmed) {
			return "", errors.New("idempotency_key is invalid")
		}
		argKey = trimmed
	}

	// Reject contradictory keys when both HTTP header and tool argument supply different values.
	if headerKey != "" && argKey != "" && headerKey != argKey {
		return "", errors.New("conflicting Idempotency-Key header and idempotency_key argument")
	}
	// Prefer explicit argument key when present, otherwise use the validated HTTP header key.
	if argKey != "" {
		return argKey, nil
	}
	return headerKey, nil
}

// isValidTokenMCPIdempotencyKey reports whether key is bounded printable ASCII (0x21..0x7e) without spaces.
func isValidTokenMCPIdempotencyKey(key string) bool {
	// Reject blank or oversized keys before inspecting characters.
	if key == "" || len(key) > maxTokenMCPIdempotencyKeyBytes {
		return false
	}
	for i := 0; i < len(key); i++ {
		// Reject whitespace, control bytes, and non-ASCII characters.
		if key[i] < 0x21 || key[i] > 0x7e {
			return false
		}
	}
	return true
}

// tokenMCPToolsListResult builds the static two-tool MCP surface (search_docs and execute) without identity fields in schema.
func tokenMCPToolsListResult() map[string]any {
	return map[string]any{
		"tools": []map[string]any{
			{
				"name":        "search_docs",
				"description": "Search flat-catalog operations and JSON Schemas authorized for this Execution Token.",
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"query": map[string]any{
							"type":        "string",
							"description": "Optional substring query matching operation names, targets, or descriptions.",
						},
						"target": map[string]any{
							"type":        "string",
							"description": "Optional service or capability app slug filter.",
						},
						"kind": map[string]any{
							"type":        "string",
							"enum":        []string{"service", "app"},
							"description": "Optional target kind filter.",
						},
						"limit": map[string]any{
							"type":        "integer",
							"minimum":     1,
							"maximum":     tokenMCPMaxSearchLimit,
							"description": "Maximum number of operations to return (default 25, max 100).",
						},
					},
				},
			},
			{
				"name":        "execute",
				"description": "Execute one authorized flat-catalog operation (service:operation or app:function).",
				"inputSchema": map[string]any{
					"type":     "object",
					"required": []string{"operation"},
					"properties": map[string]any{
						"operation": map[string]any{
							"type":        "string",
							"description": "Canonical flat-catalog operation key (<service>:<op> or <app>:<fn>).",
						},
						"input": map[string]any{
							"type":        "object",
							"description": "Operation input arguments matching its catalog input_schema.",
						},
						"selector": map[string]any{
							"type":        "object",
							"description": "Optional non-identity routing controls (auth_type, auth_name, environment).",
							"properties": map[string]any{
								"auth_type":   map[string]any{"type": "string"},
								"auth_name":   map[string]any{"type": "string"},
								"environment": map[string]any{"type": "string"},
							},
						},
						"pagination": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"max_pages": map[string]any{"type": "integer", "minimum": 1},
							},
						},
						"idempotency_key": map[string]any{
							"type":        "string",
							"description": "Optional idempotency key for safe retries.",
						},
					},
				},
			},
		},
	}
}

// sanitizeTokenExecutionFailure maps internal execution errors into bounded, secret-free public codes and messages.
func sanitizeTokenExecutionFailure(err error) (string, string) {
	var statusErr *PhysicalResponseStatusError
	// Surface only bounded upstream HTTP failure classification, never provider response bodies.
	if errors.As(err, &statusErr) {
		return "upstream_http_error", "The upstream provider returned a non-success HTTP status."
	}
	var missingCred *CredentialMaterialMissingError
	// Surface actionable static credential setup failures without exposing secret material.
	if errors.As(err, &missingCred) {
		return "bucket_credentials_missing", "Required provider credentials are not configured in the bound bucket."
	}
	var connReq *ConnectionRequiredError
	// Surface actionable OAuth/OIDC connection missing states cleanly.
	if errors.As(err, &connReq) {
		return "connection_required", "A connected OAuth/OIDC user authorization is required."
	}
	var reconnReq *ReconnectRequiredError
	// Signal interactive OAuth reauthorization without leaking token diagnostics.
	if errors.As(err, &reconnReq) {
		return "reconnect_required", "The connected OAuth/OIDC authorization must be reauthorized."
	}
	var resReq *ResourceSelectionRequiredError
	// Signal multi-resource disambiguation without leaking provider metadata.
	if errors.As(err, &resReq) {
		return "resource_selection_required", "A provider connection resource must be selected."
	}
	// Classify oversized provider payloads distinctly from generic execution errors.
	if errors.Is(err, ErrPhysicalResponseTooLarge) {
		return "upstream_response_too_large", "The upstream provider response exceeded Engine's size limit."
	}
	// Classify non-JSON upstream responses cleanly.
	if errors.Is(err, ErrPhysicalResponseNotJSON) {
		return "upstream_response_invalid", "The upstream provider returned an unsupported non-JSON response."
	}
	// Classify fail-closed PII hook rejections distinctly without leaking payload or plugin details.
	if errors.Is(err, ErrPIIHookBlocked) {
		return "pii_hook_blocked", "Execution was blocked by a post-call PII policy hook."
	}
	// Preserve timeout classification for retryable caller guidance.
	if errors.Is(err, context.DeadlineExceeded) {
		return "execution_timeout", "Execution timed out before completion."
	}
	return "execution_failed", "The operation did not complete successfully."
}

// parseJSONInt converts JSON-decoded numeric values (float64 or int) to a strict integer.
func parseJSONInt(v any) (int, bool) {
	// Accept only whole numbers decoded from JSON maps without coercing strings or booleans.
	switch n := v.(type) {
	case float64:
		// Reject fractional numbers rather than silently truncating them.
		if n != float64(int(n)) {
			return 0, false
		}
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	default:
		return 0, false
	}
}

// writeTokenMCPError writes a JSON-RPC 2.0 error envelope with non-cacheable security headers.
func writeTokenMCPError(w http.ResponseWriter, id json.RawMessage, code int, message string, status int) {
	writeTokenMCPErrorData(w, id, code, message, status, nil)
}

// writeTokenMCPErrorData writes a JSON-RPC 2.0 error envelope with optional structured data
// and strict Cache-Control: no-store and X-Content-Type-Options: nosniff security headers.
func writeTokenMCPErrorData(w http.ResponseWriter, id json.RawMessage, code int, message string, status int, data any) {
	envelope := mcpJSONRPCErrorEnvelope(id, code, message, data)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(envelope)
}

// writeTokenMCPResult writes one JSON-RPC 2.0 success envelope with strict non-cacheable headers.
func writeTokenMCPResult(w http.ResponseWriter, id json.RawMessage, result any) {
	// Default missing ID to JSON null defensively.
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
}
