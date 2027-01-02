package cmd

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/browserauth"
)

var controlPlanePrefixes = []string{
	"/bridges",
	"/auth",
	"/graphql",
	"/integrations",
	"/apps",
	"/app-families",
	"/audit",
	"/account",
	"/credits",
	"/leads",
	"/workspace",
	// Published service extension plan/publish mutations authenticate via control-plane credentials.
	"/services",
	// Agent sessions carry user identity; they are never public runtime endpoints.
	"/agent",
	"/config",
	// Capability App and declarative Execution Grant plan/apply use the control-plane credential boundary.
	"/unified-app-config",
	"/grant-config",
	"/engine/graphql",
	// Only /oauth/connected-apps/* actually resolves here: the protocol
	// endpoints under the same prefix (/oauth/authorize, /oauth/token, ...)
	// are excluded first by isRuntimeControlExclusion, which classifyEngineRequest
	// checks before this prefix match.
	"/oauth",
	// Execution token revocation uses control credentials;
	// POST /v1/tokens/{substitute,exchange,revoke} are excluded first by isRuntimeControlExclusion.
	"/v1/tokens",
	// Trusted OIDC provider, Execution Grant, and Engine signing key mutations authenticate via control-plane credentials.
	"/v1/oidc-providers",
	"/v1/grants",
	"/v1/signing-keys",
	// Bucket-owned named webhook registrations and decoupled triggers use control-plane credentials.
	"/v1/buckets",
	"/v1/triggers",
}

var publicEngineRoutes = map[string]struct{}{
	"/bridges/discovery":     {},
	"/health":                {},
	"/auth/managed/start":    {},
	"/auth/managed/poll":     {},
	"/auth/session":          {},
	"/auth/license/exchange": {},
	"/auth/api-key/exchange": {},
	"/auth/logout":           {},
	"/auth/cli/start":        {},
	"/auth/cli/poll":         {},
	"/auth/cli/approve":      {},
	// RFC 8414 discovery metadata and RFC 7517 public JWKS must be fetchable
	// with no credential at all, like every other .well-known route.
	"/.well-known/oauth-authorization-server": {},
	"/.well-known/jwks.json":                  {},
}

type engineRequestClass string

const (
	requestClassPublic          engineRequestClass = "public"
	requestClassRuntimeExcluded engineRequestClass = "runtime_excluded"
	requestClassControl         engineRequestClass = "control"
	requestClassUnclassified    engineRequestClass = "unclassified"
)

func controlActorMiddlewareWithAudit(authenticator *accesscontrol.Authenticator, recorder accesscontrol.AuditRecorder, cookieManagers ...*browserauth.CookieManager) func(http.Handler) http.Handler {
	cookies := firstCookieManager(cookieManagers)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !isControlPlaneRequest(r) {
				next.ServeHTTP(w, r)
				return
			}
			auditPath := controlAuditRouteFamily(r.URL.Path)
			credential, source, credentialErr := browserauth.CredentialFromRequest(r, cookies)
			if credentialErr != nil {
				recordControlAudit(r.Context(), recorder, newControlAuditEvent(r, accesscontrol.Actor{}, "control.authenticate", auditPath, nil, accesscontrol.AuditDenied, http.StatusUnauthorized, "ambiguous_credentials"))
				accesscontrol.WriteAuthorizationError(w, accesscontrol.ErrAuthenticationRequired)
				return
			}
			if authenticator == nil {
				recordControlAudit(r.Context(), recorder, newControlAuditEvent(r, accesscontrol.Actor{}, "control.authenticate", auditPath, nil, accesscontrol.AuditDenied, http.StatusUnauthorized, "authenticator_unavailable"))
				accesscontrol.WriteAuthorizationError(w, accesscontrol.ErrAuthenticationRequired)
				return
			}

			started := time.Now()
			actor, err := authenticator.AuthenticateControlCredential(r.Context(), credential)
			w.Header().Add("Server-Timing", fmt.Sprintf("engine_authn;dur=%.3f", float64(time.Since(started).Microseconds())/1000))
			if err != nil {
				recordControlAudit(r.Context(), recorder, newControlAuditEvent(r, accesscontrol.Actor{}, "control.authenticate", auditPath, nil, accesscontrol.AuditDenied, http.StatusUnauthorized, "authentication_failed"))
				accesscontrol.WriteAuthorizationError(w, err)
				return
			}
			if denial := validateCookieAuthentication(r, cookies, actor, source, credential); denial != nil {
				recordControlAudit(r.Context(), recorder, newControlAuditEvent(r, actor, denial.action, auditPath, nil, accesscontrol.AuditDenied, denial.status, denial.reason))
				accesscontrol.WriteAuthorizationError(w, denial.err)
				return
			}
			authenticated := r.Clone(accesscontrol.ContextWithActor(r.Context(), actor))
			if source == browserauth.CredentialSourceCookie || source == browserauth.CredentialSourceBearer {
				// Existing handlers consume this internal header shape. Populating it
				// only after cookie or bearer authentication avoids a second
				// authorization code path and lets downstream plan/apply resolve the
				// same credential that produced the actor.
				authenticated.Header = r.Header.Clone()
				authenticated.Header.Set("X-API-Key", credential)
			}
			next.ServeHTTP(w, authenticated)
		})
	}
}

type cookieAuthenticationDenial struct {
	action string
	reason string
	status int
	err    error
}

func validateCookieAuthentication(r *http.Request, cookies *browserauth.CookieManager, actor accesscontrol.Actor, source browserauth.CredentialSource, credential string) *cookieAuthenticationDenial {
	if source != browserauth.CredentialSourceCookie {
		return nil
	}
	if !browserauth.IsBrowserSessionActor(actor) {
		return &cookieAuthenticationDenial{
			action: "control.authenticate", reason: "invalid_browser_credential",
			status: http.StatusUnauthorized, err: accesscontrol.ErrAuthenticationRequired,
		}
	}
	if browserauth.RequiresCSRF(r.Method) && !cookies.ValidateCSRF(r, credential) {
		return &cookieAuthenticationDenial{
			action: "control.csrf", reason: "csrf_denied",
			status: http.StatusForbidden, err: accesscontrol.ErrPolicyDenied,
		}
	}
	return nil
}

func firstCookieManager(managers []*browserauth.CookieManager) *browserauth.CookieManager {
	if len(managers) == 0 {
		return nil
	}
	return managers[0]
}

func controlAuditRouteFamily(path string) string {
	for _, prefix := range controlPlanePrefixes {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return prefix
		}
	}
	// Authentication runs before route policy resolution, so only a fixed
	// server-owned fallback is safe when no known control family matches.
	return "/control"
}

func isControlPlaneRequest(r *http.Request) bool {
	return classifyEngineRequest(r) == requestClassControl
}

// classifyEngineRequest separates public discovery, runtime credentials, and management authentication.
func classifyEngineRequest(r *http.Request) engineRequestClass {
	// Browser preflight and health probes cannot carry workspace credentials and
	// must stay public; business endpoints are classified below instead.
	_, publicRoute := publicEngineRoutes[r.URL.Path]
	if r.Method == http.MethodOptions || publicRoute {
		return requestClassPublic
	}
	// Execution-token runtime routes, provider webhook ingress, and OAuth protocol
	// callbacks own their own authenticators independent of control-plane auth.
	if isRuntimeControlExclusion(r) || strings.HasPrefix(r.URL.Path, "/webhook/") {
		return requestClassRuntimeExcluded
	}
	for _, prefix := range controlPlanePrefixes {
		if r.URL.Path == prefix || strings.HasPrefix(r.URL.Path, prefix+"/") {
			return requestClassControl
		}
	}
	// Unknown routes remain distinct from public routes so the coverage guard
	// can fail closed instead of accidentally treating a new endpoint as public.
	return requestClassUnclassified
}

// isRuntimeControlExclusion recognizes only runtime routes that own an
// authenticator independent from the control-plane credential middleware.
func isRuntimeControlExclusion(request *http.Request) bool {
	path := request.URL.Path
	// Single workspace execution runtime and Streamable HTTP /mcp routes own strict Execution Token bearer authentication.
	if isTokenRuntimeRoute(request) {
		return true
	}
	// Substitute derivation, OIDC workload token exchange, and minted JWT self-revocation
	// authenticate via their own runtime/OIDC boundaries rather than control-plane API keys or browser cookies.
	if path == "/v1/tokens/substitute" || path == "/v1/tokens/exchange" || path == "/v1/tokens/revoke" {
		return request.Method == http.MethodPost
	}
	// Provider callbacks and one-time input forms authenticate with opaque browser state.
	if path == "/workspace/connect/callback" || path == "/workspace/connect/input" {
		return true
	}
	// The OAuth provider protocol routes authenticate browser sessions or client credentials directly.
	if isOAuthProviderProtocolRoute(path) {
		return true
	}
	if request.Method != http.MethodPost {
		return false
	}
	// Installation self-revocation authenticates its own narrowly scoped credential.
	if strings.HasPrefix(path, "/bridges/pairings/") {
		parts := strings.Split(strings.TrimPrefix(path, "/bridges/pairings/"), "/")
		return len(parts) == 2 && parts[0] != "" && parts[1] == "revoke"
	}
	return false
}

// isOAuthProviderProtocolRoute keeps issuer endpoints outside management bearer authorization.
func isOAuthProviderProtocolRoute(path string) bool {
	switch path {
	case "/oauth/authorize", "/oauth/authorize/consent", "/oauth/token", "/oauth/revoke", "/oauth/register":
		return true
	default:
		return false
	}
}

// isTokenRuntimeRoute recognizes the exact single-runtime HTTP and /mcp endpoints that
// authenticate exclusively via workspace Execution Tokens rather than control-plane credentials.
func isTokenRuntimeRoute(request *http.Request) bool {
	path := request.URL.Path
	// POST /v1/execute dispatches flat-catalog operations with Bearer Execution Token auth only.
	if path == "/v1/execute" {
		return request.Method == http.MethodPost
	}
	// GET /v1/catalog returns the token-filtered flat catalog using Bearer Execution Token auth only.
	if path == "/v1/catalog" {
		return request.Method == http.MethodGet
	}
	// POST /v1/connect/sessions and GET /v1/connect/status authenticate strictly via Bearer Execution Token.
	if path == "/v1/connect/sessions" {
		return request.Method == http.MethodPost
	}
	if path == "/v1/connect/status" {
		return request.Method == http.MethodGet
	}
	// GET /v1/events/stream authenticates strictly via Bearer Execution Token with "webhooks" transport.
	if path == "/v1/events/stream" {
		return request.Method == http.MethodGet
	}
	// POST /v1/events/ack and POST /v1/events/nack confirm or reject durable JetStream deliveries via Execution Token auth.
	if path == "/v1/events/ack" || path == "/v1/events/nack" {
		return request.Method == http.MethodPost
	}
	// Single workspace Streamable HTTP /mcp accepts only POST (JSON-RPC) and DELETE (session close).
	if path == "/mcp" {
		return request.Method == http.MethodPost || request.Method == http.MethodDelete
	}
	// Reject trailing slashes so only exact mounted execution receipt routes bypass control auth.
	if !strings.HasPrefix(path, "/v1/executions/") || strings.HasSuffix(path, "/") {
		return false
	}
	rest := strings.Split(strings.TrimPrefix(path, "/v1/executions/"), "/")
	// GET /v1/executions/{id} reads a principal-owned receipt.
	if len(rest) == 1 && rest[0] != "" {
		return request.Method == http.MethodGet
	}
	// POST /v1/executions/{id}/rerun replays a principal-owned terminal receipt.
	if len(rest) == 2 && rest[0] != "" && rest[1] == "rerun" {
		return request.Method == http.MethodPost
	}
	return false
}
