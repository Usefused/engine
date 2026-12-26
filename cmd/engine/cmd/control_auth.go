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
	"/agents",
	"/bridges",
	"/auth",
	"/graphql",
	"/integrations",
	"/sdks",
	"/apps",
	"/app-families",
	"/audit",
	"/account",
	"/credits",
	"/leads",
	"/workspace",
	// Published service extensions share the control-plane RBAC boundary.
	"/services",
	// Agent sessions carry user identity; they are never public runtime endpoints.
	"/agent",
	"/config",
	"/sdk-config",
	// Unified App plan/apply uses the same control credential boundary as SDK plans.
	"/unified-app-config",
	"/mcp-config",
	"/webhook-config",
	"/engine/graphql",
	// Only /oauth/connected-apps/* actually resolves here: the protocol
	// endpoints under the same prefix (/oauth/authorize, /oauth/token, ...)
	// are excluded first by isRuntimeControlExclusion, which classifyEngineRequest
	// checks before this prefix match.
	"/oauth",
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
	// RFC 8414 discovery metadata must be fetchable by any OAuth client
	// library with no credential at all, like every other .well-known route.
	"/.well-known/oauth-authorization-server": {},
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
	// RFC 9728 metadata and the MCP issuer must be discoverable without a control credential.
	if r.URL.Path == "/.well-known/oauth-authorization-server/mcp/oauth" || strings.HasPrefix(r.URL.Path, "/.well-known/oauth-protected-resource/mcp/") {
		return requestClassPublic
	}
	// Browser preflight and health probes cannot carry workspace credentials and
	// must stay public; business endpoints are classified below instead.
	_, publicRoute := publicEngineRoutes[r.URL.Path]
	if r.Method == http.MethodOptions || publicRoute {
		return requestClassPublic
	}
	// Runtime tokens and provider callbacks have their own authenticators. A
	// control-plane API key check here would conflate those independent trust
	// boundaries and break generated SDK/MCP traffic.
	if isRuntimeControlExclusion(r) || strings.HasPrefix(r.URL.Path, "/mcp/") || strings.HasPrefix(r.URL.Path, "/webhook/") {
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
	// Exact app-agent discovery still validates the path's app ID against its family token.
	parts := strings.Split(strings.Trim(request.URL.Path, "/"), "/")
	if request.Method == http.MethodGet && len(parts) == 4 && parts[0] == "v1" && parts[1] == "apps" && parts[2] != "" && parts[3] == "agents" {
		return true
	}
	// Registered-agent runtime routes authenticate deployment credentials independently of management.
	if request.Method == http.MethodGet && (request.URL.Path == "/v1/agents/discover" || len(parts) == 4 && parts[0] == "v1" && parts[1] == "agents" && parts[2] != "" && parts[3] == "card") {
		return true
	}
	// Only the finite mounted A2A methods own deployment-token authentication.
	if len(parts) >= 3 && parts[0] == "a2a" && parts[1] != "" {
		return len(parts) == 3 && parts[2] == "message:send" && request.Method == http.MethodPost || len(parts) == 4 && parts[2] == "tasks" && parts[3] != "" && (request.Method == http.MethodGet || request.Method == http.MethodPost && strings.HasSuffix(parts[3], ":cancel"))
	}
	// Provider callbacks and one-time input forms authenticate with opaque
	// browser state, so requiring a control credential would expose or break the
	// generated SDK connect flow. App execution similarly authenticates only an
	// exact family token at its dedicated runtime boundary.
	path := request.URL.Path
	// App deployment owns a family-scoped bearer authenticator; no neighboring path or other method is excluded.
	if path == "/oauth/runtime/deploy" {
		return request.Method == http.MethodPost
	}
	if path == "/workspace/connect/callback" || path == "/workspace/connect/input" {
		return true
	}
	// The authorize/consent pair authenticates a browser session directly
	// (it needs a login redirect on failure, not a JSON 401) and token/revoke
	// authenticate a third-party client credential, never a Fused control
	// credential -- all four are excluded from the /oauth control-plane prefix.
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
	const prefix = "/v1/apps/"
	if !strings.HasPrefix(path, prefix) {
		return false
	}
	parts = strings.Split(strings.TrimPrefix(path, prefix), "/")
	return len(parts) == 2 && parts[0] != "" && parts[1] == "executions"
}

// isOAuthProviderProtocolRoute keeps issuer endpoints outside management bearer authorization.
func isOAuthProviderProtocolRoute(path string) bool {
	switch path {
	// Each exact runtime path owns its browser or confidential-client authentication.
	case "/oauth/runtime/register", "/oauth/runtime/authorize", "/oauth/runtime/authorize/consent", "/oauth/runtime/token", "/oauth/runtime/revoke":
		return true
	case "/oauth/authorize", "/oauth/authorize/consent", "/oauth/token", "/oauth/revoke", "/oauth/register":
		return true
	default:
		return false
	}
}
