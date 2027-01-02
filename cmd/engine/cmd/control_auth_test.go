package cmd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/api"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/browserauth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
)

type controlPrincipalLoaderStub struct {
	principal accesscontrol.ControlPrincipal
	loads     int
}

func (s *controlPrincipalLoaderStub) LoadControlPrincipal(context.Context, string) (accesscontrol.ControlPrincipal, error) {
	s.loads++
	return s.principal, nil
}

// credentialHashLoaderStub admits only the one credential whose sha256 hash
// matches, proving a Bearer token reached the authenticator with the exact value.
type credentialHashLoaderStub struct {
	wantHash  string
	principal accesscontrol.ControlPrincipal
}

func (s *credentialHashLoaderStub) LoadControlPrincipal(_ context.Context, credentialHash string) (accesscontrol.ControlPrincipal, error) {
	if credentialHash != s.wantHash {
		return accesscontrol.ControlPrincipal{}, accesscontrol.ErrAuthenticationRequired
	}
	return s.principal, nil
}

func TestControlActorMiddlewareAuthenticatesBearerToken(t *testing.T) {
	const rawToken = "fsk_bearer_token"
	loader := &credentialHashLoaderStub{
		wantHash:  accesscontrol.HashControlCredential(rawToken),
		principal: controlTestPrincipal(),
	}
	authenticator, err := accesscontrol.NewAuthenticator(loader, 1, accesscontrol.AuthenticatorOptions{})
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	handler := controlActorMiddlewareWithAudit(authenticator, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor, ok := accesscontrol.ActorFromContext(r.Context())
		if !ok || actor.SubjectID != loader.principal.SubjectID {
			t.Fatalf("request actor = %#v, %v", actor, ok)
		}
		// Downstream plan/apply handlers resolve the credential from X-API-Key;
		// the middleware must republish the bearer token there for them.
		if got := r.Header.Get("X-API-Key"); got != rawToken {
			t.Fatalf("X-API-Key = %q, want %q", got, rawToken)
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	request := httptest.NewRequest(http.MethodGet, "/workspace/services", nil)
	request.Header.Set("Authorization", "Bearer "+rawToken)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusNoContent)
	}
}

func TestControlActorMiddlewareHydratesActorAndReusesCache(t *testing.T) {
	loader := &controlPrincipalLoaderStub{principal: controlTestPrincipal()}
	authenticator, err := accesscontrol.NewAuthenticator(loader, 1, accesscontrol.AuthenticatorOptions{})
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	handler := controlActorMiddlewareWithAudit(authenticator, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor, ok := accesscontrol.ActorFromContext(r.Context())
		if !ok || actor.SubjectID != loader.principal.SubjectID || actor.WorkspaceID != loader.principal.WorkspaceID || actor.DisplayName != loader.principal.DisplayName || actor.Email != loader.principal.Email {
			t.Fatalf("request actor = %#v, %v", actor, ok)
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	for range 2 {
		request := httptest.NewRequest(http.MethodGet, "/workspace/services", nil)
		request.Header.Set("X-API-Key", "fsk_license")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want %d", response.Code, http.StatusNoContent)
		}
		if !strings.Contains(response.Header().Get("Server-Timing"), "engine_authn;dur=") {
			t.Fatalf("Server-Timing = %q", response.Header().Get("Server-Timing"))
		}
	}
	if loader.loads != 1 {
		t.Fatalf("principal loads = %d, want 1", loader.loads)
	}
}

func TestControlAuthenticationAndAuthorizationReuseOneCachedSnapshot(t *testing.T) {
	principal := controlTestPrincipal()
	principal.EffectiveGrants = append(principal.EffectiveGrants, accesscontrol.Grant{
		Permission: accesscontrol.PermissionAccountRead,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: principal.WorkspaceID},
	})
	loader := &controlPrincipalLoaderStub{principal: principal}
	authenticator, err := accesscontrol.NewAuthenticator(loader, 1, accesscontrol.AuthenticatorOptions{})
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	called := 0
	handler := controlActorMiddlewareWithAudit(authenticator, nil)(
		controlAuthorizationMiddleware(accesscontrol.SnapshotAuthorizer{})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			called++
			w.WriteHeader(http.StatusNoContent)
		})),
	)

	for range 2 {
		request := httptest.NewRequest(http.MethodGet, "/account", nil)
		request.Header.Set("X-API-Key", "fsk_license")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusNoContent {
			t.Fatalf("status = %d; body=%s", response.Code, response.Body.String())
		}
		if timing := strings.Join(response.Header().Values("Server-Timing"), ","); !strings.Contains(timing, "engine_authn") || !strings.Contains(timing, "engine_authz") {
			t.Fatalf("Server-Timing = %q", timing)
		}
	}
	if loader.loads != 1 || called != 2 {
		t.Fatalf("principal loads/handler calls = %d/%d, want 1/2", loader.loads, called)
	}
}

func TestControlActorMiddlewareRejectsMissingCredential(t *testing.T) {
	loader := &controlPrincipalLoaderStub{principal: controlTestPrincipal()}
	authenticator, _ := accesscontrol.NewAuthenticator(loader, 1, accesscontrol.AuthenticatorOptions{})
	handler := controlActorMiddlewareWithAudit(authenticator, nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("protected handler must not execute")
	}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/engine/graphql", nil))
	if response.Code != http.StatusUnauthorized || loader.loads != 0 {
		t.Fatalf("status/loads = %d/%d, want 401/0", response.Code, loader.loads)
	}
}

func TestControlActorMiddlewareAuthenticatesCookieAndEnforcesCSRF(t *testing.T) {
	t.Setenv("FUSED_ENV", "production")
	loader := &controlPrincipalLoaderStub{principal: controlTestPrincipal()}
	authenticator, _ := accesscontrol.NewAuthenticator(loader, 1, accesscontrol.AuthenticatorOptions{})
	cookies, err := browserauth.NewCookieManager([]byte("01234567890123456789012345678901"))
	if err != nil {
		t.Fatalf("NewCookieManager: %v", err)
	}
	cookieResponse := httptest.NewRecorder()
	cookies.SetSession(cookieResponse, "fsk_cookie_session", time.Now().Add(time.Hour))
	issued := cookieResponse.Result().Cookies()
	called := 0
	handler := controlActorMiddlewareWithAudit(authenticator, nil, cookies)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called++
		if r.Header.Get("X-API-Key") != "fsk_cookie_session" {
			t.Fatalf("internal credential projection = %q", r.Header.Get("X-API-Key"))
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	get := httptest.NewRequest(http.MethodGet, "/workspace/services", nil)
	get.AddCookie(issued[0])
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, get)
	if response.Code != http.StatusNoContent || called != 1 {
		t.Fatalf("cookie GET status/calls = %d/%d", response.Code, called)
	}

	post := httptest.NewRequest(http.MethodPost, "/workspace/services", nil)
	post.AddCookie(issued[0])
	post.AddCookie(issued[1])
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, post)
	if response.Code != http.StatusForbidden || called != 1 {
		t.Fatalf("cookie POST without CSRF status/calls = %d/%d", response.Code, called)
	}

	post = httptest.NewRequest(http.MethodPost, "/workspace/services", nil)
	post.AddCookie(issued[0])
	post.AddCookie(issued[1])
	post.Header.Set(browserauth.CSRFHeader, issued[1].Value)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, post)
	if response.Code != http.StatusNoContent || called != 2 {
		t.Fatalf("cookie POST with CSRF status/calls = %d/%d", response.Code, called)
	}
}

func TestControlActorMiddlewareRejectsHeaderAndCookieTogether(t *testing.T) {
	t.Setenv("FUSED_ENV", "production")
	loader := &controlPrincipalLoaderStub{principal: controlTestPrincipal()}
	authenticator, _ := accesscontrol.NewAuthenticator(loader, 1, accesscontrol.AuthenticatorOptions{})
	cookies, _ := browserauth.NewCookieManager([]byte("01234567890123456789012345678901"))
	handler := controlActorMiddlewareWithAudit(authenticator, nil, cookies)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("ambiguous request must not execute")
	}))
	request := httptest.NewRequest(http.MethodGet, "/workspace/services", nil)
	request.Header.Set("X-API-Key", "fsk_header")
	request.AddCookie(&http.Cookie{Name: "__Host-fused_session", Value: "fsk_cookie"})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized || loader.loads != 0 {
		t.Fatalf("ambiguous status/loads = %d/%d", response.Code, loader.loads)
	}
}

func TestControlActorMiddlewareRejectsOrdinaryCredentialCookie(t *testing.T) {
	t.Setenv("FUSED_ENV", "production")
	principal := controlTestPrincipal()
	principal.CredentialSource = "api_key"
	loader := &controlPrincipalLoaderStub{principal: principal}
	authenticator, _ := accesscontrol.NewAuthenticator(loader, 1, accesscontrol.AuthenticatorOptions{})
	cookies, _ := browserauth.NewCookieManager([]byte("01234567890123456789012345678901"))
	handler := controlActorMiddlewareWithAudit(authenticator, nil, cookies)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("ordinary API credential cookie must not execute")
	}))
	request := httptest.NewRequest(http.MethodGet, "/workspace/services", nil)
	request.AddCookie(&http.Cookie{Name: "__Host-fused_session", Value: "ordinary-api-key"})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("ordinary cookie status = %d", response.Code)
	}
}

func TestControlActorMiddlewareExcludesRuntimeAndPublicRoutes(t *testing.T) {
	loader := &controlPrincipalLoaderStub{principal: controlTestPrincipal()}
	authenticator, _ := accesscontrol.NewAuthenticator(loader, 1, accesscontrol.AuthenticatorOptions{})
	called := 0
	handler := controlActorMiddlewareWithAudit(authenticator, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called++
		w.WriteHeader(http.StatusNoContent)
	}))
	paths := []string{
		"/health",
		"/v1/events/stream",
		"/webhook/example",
		"/workspace/connect/callback",
		"/workspace/connect/input",
	}
	for _, path := range paths {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusNoContent {
			t.Fatalf("path %s status = %d", path, response.Code)
		}
	}
	if loader.loads != 0 || called != len(paths) {
		t.Fatalf("loads/calls = %d/%d, want 0/%d", loader.loads, called, len(paths))
	}
}

// TestClassifyEngineRequest keeps public, runtime, control, and unknown authentication boundaries disjoint.
func TestClassifyEngineRequest(t *testing.T) {
	tests := []struct {
		method string
		path   string
		want   engineRequestClass
	}{
		{method: http.MethodGet, path: "/health", want: requestClassPublic},
		{method: http.MethodPost, path: "/auth/managed/start", want: requestClassPublic},
		{method: http.MethodPost, path: "/auth/managed/poll", want: requestClassPublic},
		{method: http.MethodGet, path: "/auth/session", want: requestClassPublic},
		{method: http.MethodPost, path: "/auth/license/exchange", want: requestClassPublic},
		{method: http.MethodPost, path: "/auth/api-key/exchange", want: requestClassPublic},
		{method: http.MethodPost, path: "/auth/logout", want: requestClassPublic},
		{method: http.MethodPost, path: "/auth/cli/start", want: requestClassPublic},
		{method: http.MethodPost, path: "/auth/cli/poll", want: requestClassPublic},
		{method: http.MethodPost, path: "/auth/cli/approve", want: requestClassPublic},
		{method: http.MethodGet, path: "/auth/whoami", want: requestClassControl},
		{method: http.MethodPost, path: "/auth/cli/logout", want: requestClassControl},
		{method: http.MethodDelete, path: "/app-families/" + uuid.NewString(), want: requestClassControl},
		{method: http.MethodOptions, path: "/workspace/services", want: requestClassPublic},
		// Legacy per-app MCP and execution paths are retired and must remain unclassified.
		{method: http.MethodPost, path: "/mcp/example", want: requestClassUnclassified},
		{method: http.MethodPost, path: "/workspace/connect/callback", want: requestClassRuntimeExcluded},
		{method: http.MethodGet, path: "/workspace/connect/input", want: requestClassRuntimeExcluded},
		{method: http.MethodPost, path: "/workspace/connect/input", want: requestClassRuntimeExcluded},
		{method: http.MethodPost, path: "/v1/apps/" + uuid.NewString() + "/executions", want: requestClassUnclassified},
		{method: http.MethodGet, path: "/v1/apps/" + uuid.NewString() + "/executions", want: requestClassUnclassified},
		{method: http.MethodPost, path: "/v1/apps/" + uuid.NewString() + "/executions/", want: requestClassUnclassified},
		{method: http.MethodPost, path: "/v1/apps/" + uuid.NewString() + "/executions/extra", want: requestClassUnclassified},
		{method: http.MethodPost, path: "/v1/apps/" + uuid.NewString() + "/tokens", want: requestClassUnclassified},
		// Single workspace execution runtime and /mcp routes authenticate exclusively via Bearer Execution Tokens.
		{method: http.MethodPost, path: "/v1/execute", want: requestClassRuntimeExcluded},
		{method: http.MethodGet, path: "/v1/execute", want: requestClassUnclassified},
		{method: http.MethodPost, path: "/v1/execute/extra", want: requestClassUnclassified},
		{method: http.MethodGet, path: "/v1/catalog", want: requestClassRuntimeExcluded},
		{method: http.MethodPost, path: "/v1/catalog", want: requestClassUnclassified},
		{method: http.MethodGet, path: "/v1/executions/" + uuid.NewString(), want: requestClassRuntimeExcluded},
		{method: http.MethodPost, path: "/v1/executions/" + uuid.NewString(), want: requestClassUnclassified},
		{method: http.MethodGet, path: "/v1/executions/" + uuid.NewString() + "/", want: requestClassUnclassified},
		{method: http.MethodPost, path: "/v1/executions/" + uuid.NewString() + "/rerun", want: requestClassRuntimeExcluded},
		{method: http.MethodGet, path: "/v1/executions/" + uuid.NewString() + "/rerun", want: requestClassUnclassified},
		{method: http.MethodPost, path: "/v1/executions/" + uuid.NewString() + "/rerun/", want: requestClassUnclassified},
		{method: http.MethodPost, path: "/mcp", want: requestClassRuntimeExcluded},
		{method: http.MethodDelete, path: "/mcp", want: requestClassRuntimeExcluded},
		{method: http.MethodGet, path: "/mcp", want: requestClassUnclassified},
		// Substitute derivation uses ONLY a parent Execution Token; other /v1/tokens, /v1/grants, and /grant-config routes use control auth.
		{method: http.MethodPost, path: "/v1/tokens/substitute", want: requestClassRuntimeExcluded},
		{method: http.MethodGet, path: "/v1/tokens/substitute", want: requestClassControl},
		{method: http.MethodPost, path: "/v1/tokens/substitute/extra", want: requestClassControl},
		{method: http.MethodGet, path: "/v1/tokens", want: requestClassControl},
		{method: http.MethodGet, path: "/v1/tokens/" + uuid.NewString(), want: requestClassControl},
		{method: http.MethodDelete, path: "/v1/tokens/" + uuid.NewString(), want: requestClassControl},
		{method: http.MethodPost, path: "/v1/grants/" + uuid.NewString() + "/tokens", want: requestClassControl},
		{method: http.MethodGet, path: "/v1/grants/" + uuid.NewString() + "/tokens", want: requestClassControl},
		{method: http.MethodPost, path: "/v1/grants/" + uuid.NewString() + "/approvals/approve", want: requestClassControl},
		{method: http.MethodPost, path: "/grant-config/plan", want: requestClassControl},
		{method: http.MethodPost, path: "/grant-config/apply", want: requestClassControl},
		// Retired standalone agent registry prefix must remain unclassified (separate from /agent AI assistant sessions).
		{method: http.MethodGet, path: "/agents", want: requestClassUnclassified},
		{method: http.MethodPost, path: "/agents/" + uuid.NewString() + "/tokens", want: requestClassUnclassified},
		// Retired split policy, token-request, and /v1/services prefixes must remain unclassified.
		{method: http.MethodPost, path: "/v1/token-policies", want: requestClassUnclassified},
		{method: http.MethodGet, path: "/v1/token-policies", want: requestClassUnclassified},
		{method: http.MethodGet, path: "/v1/token-requests", want: requestClassUnclassified},
		{method: http.MethodGet, path: "/v1/services/acme-billing/owner", want: requestClassUnclassified},
		{method: http.MethodPost, path: "/workspace/buckets/" + uuid.NewString() + "/services/" + uuid.NewString() + "/connect/sessions", want: requestClassControl},
		{method: http.MethodGet, path: "/workspace/services", want: requestClassControl},
		{method: http.MethodGet, path: "/audit/export", want: requestClassControl},
		{method: http.MethodGet, path: "/not-an-api-route", want: requestClassUnclassified},
	}
	for _, test := range tests {
		request := httptest.NewRequest(test.method, test.path, nil)
		if got := classifyEngineRequest(request); got != test.want {
			t.Fatalf("%s %s class = %q, want %q", test.method, test.path, got, test.want)
		}
	}
}

func controlTestPrincipal() accesscontrol.ControlPrincipal {
	workspaceID := uuid.New()
	return accesscontrol.ControlPrincipal{
		AccountID:            uuid.New(),
		WorkspaceID:          workspaceID,
		SubjectID:            uuid.New(),
		DisplayName:          "CLI User",
		Email:                "cli@example.com",
		CredentialID:         uuid.New(),
		CredentialSource:     "license_exchange",
		AuthenticationMethod: "license_key",
		Kind:                 accesscontrol.SubjectBootstrap,
		Revision:             1,
		EffectiveGrants: []accesscontrol.Grant{{
			Permission: accesscontrol.PermissionWorkspaceRead,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID},
		}},
	}
}

// multiKeyControlPrincipalLoader maps credential hashes to test control principals for E2E middleware tests.
type multiKeyControlPrincipalLoader struct {
	byHash map[string]accesscontrol.ControlPrincipal
}

// LoadControlPrincipal returns the principal registered for credentialHash or fails closed with 401.
func (l *multiKeyControlPrincipalLoader) LoadControlPrincipal(_ context.Context, credentialHash string) (accesscontrol.ControlPrincipal, error) {
	principal, ok := l.byHash[credentialHash]
	// Unknown control credentials must always fail authentication.
	if !ok {
		return accesscontrol.ControlPrincipal{}, accesscontrol.ErrAuthenticationRequired
	}
	return principal, nil
}

// recordingControlAuditStub satisfies accesscontrol.AuditRecorder in memory so audited mutations commit cleanly.
type recordingControlAuditStub struct {
	mu     sync.Mutex
	events []accesscontrol.AuditEvent
}

// RecordAuthorizationAudit appends an audit event in memory without blocking tests on external storage.
func (r *recordingControlAuditStub) RecordAuthorizationAudit(_ context.Context, event accesscontrol.AuditEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	return nil
}

// e2eExecutionTokenStore is a minimal in-memory store double for end-to-end middleware and route tests.
type e2eExecutionTokenStore struct {
	store.Store
	store.ExecutionTokenRepository
	store.ExecutionGrantStore
	mu      sync.Mutex
	buckets map[string]store.Bucket
	grants  map[string]store.ExecutionGrant
	tokens  map[uuid.UUID]store.ExecutionToken
	byHash  map[string]uuid.UUID
}

// newE2EExecutionTokenStore constructs an empty in-memory execution token fixture with one default bucket.
func newE2EExecutionTokenStore(defaultBucket store.Bucket) *e2eExecutionTokenStore {
	return &e2eExecutionTokenStore{
		buckets: map[string]store.Bucket{defaultBucket.Name: defaultBucket},
		grants:  map[string]store.ExecutionGrant{},
		tokens:  map[uuid.UUID]store.ExecutionToken{},
		byHash:  map[string]uuid.UUID{},
	}
}

// GetExecutionGrant resolves a seeded test Grant by UUID or name for Grant-backed token issuance.
func (s *e2eExecutionTokenStore) GetExecutionGrant(_ context.Context, ref string) (*store.ExecutionGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok := s.grants[ref]
	// Reject unrecognized Grant references fail-closed.
	if !ok {
		return nil, store.ErrExecutionGrantNotFound
	}
	copied := g
	return &copied, nil
}

// ExecutionTokens returns the in-memory ExecutionTokenRepository implementation.
func (s *e2eExecutionTokenStore) ExecutionTokens() store.ExecutionTokenRepository { return s }

// GetBucketByName resolves workspace bucket names for dynamic requirement resolution and handlers.
func (s *e2eExecutionTokenStore) GetBucketByName(_ context.Context, name string) (*store.Bucket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bucket, ok := s.buckets[name]
	// Reject unrecognized bucket names fail-closed.
	if !ok {
		return nil, store.ErrBucketNotFound
	}
	return &bucket, nil
}

// CreateRootToken stores a minted root execution token in memory.
func (s *e2eExecutionTokenStore) CreateRootToken(_ context.Context, issue store.ExecutionTokenIssue) (*store.ExecutionToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tok := issue.Token
	// Assign a token ID when omitted.
	if tok.ID == uuid.Nil {
		tok.ID = uuid.New()
	}
	// Assign a principal ID when omitted.
	if tok.PrincipalID == uuid.Nil {
		tok.PrincipalID = uuid.New()
	}
	tok.CreatedAt = time.Now().UTC()
	s.tokens[tok.ID] = tok
	s.byHash[issue.TokenHash] = tok.ID
	return &tok, nil
}

// CreateSubstituteToken verifies parent eligibility and stores a depth-1 substitute token in memory.
func (s *e2eExecutionTokenStore) CreateSubstituteToken(_ context.Context, issue store.ExecutionTokenIssue) (*store.ExecutionToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Substitute persistence requires a valid parent token ID.
	if issue.Token.ParentTokenID == nil {
		return nil, store.ErrExecutionTokenInvalid
	}
	parent, ok := s.tokens[*issue.Token.ParentTokenID]
	// Reject missing, already-delegated, non-delegable, or revoked parents.
	if !ok || parent.ParentTokenID != nil || !parent.CanDelegate || parent.RevokedAt != nil {
		return nil, store.ErrExecutionTokenDelegationForbidden
	}
	tok := issue.Token
	// Assign a token ID when omitted.
	if tok.ID == uuid.Nil {
		tok.ID = uuid.New()
	}
	tok.CreatedAt = time.Now().UTC()
	s.tokens[tok.ID] = tok
	s.byHash[issue.TokenHash] = tok.ID
	return &tok, nil
}

// AuthorizeToken authorizes a root or depth-1 substitute token by hash for ExecutionTokenValidator.
func (s *e2eExecutionTokenStore) AuthorizeToken(_ context.Context, tokenHash string) (*store.AuthorizedExecutionToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.byHash[tokenHash]
	// Reject unknown token hashes.
	if !ok {
		return nil, store.ErrExecutionTokenNotFound
	}
	tok := s.tokens[id]
	now := time.Now().UTC()
	// Reject revoked or expired tokens.
	if tok.RevokedAt != nil || (tok.ExpiresAt != nil && !tok.ExpiresAt.After(now)) {
		return nil, store.ErrExecutionTokenNotFound
	}
	authz := &store.AuthorizedExecutionToken{Token: tok}
	// Propagate active parent ceiling fields for substitute tokens.
	if tok.ParentTokenID != nil {
		parent, exists := s.tokens[*tok.ParentTokenID]
		// Reject child tokens whenever their parent token is missing, revoked, or expired.
		if !exists || parent.RevokedAt != nil || (parent.ExpiresAt != nil && !parent.ExpiresAt.After(now)) {
			return nil, store.ErrExecutionTokenNotFound
		}
		authz.ParentExpiresAt = parent.ExpiresAt
		authz.ParentRateLimitRPM = parent.RateLimitRPM
		authz.ParentConcurrencyLimit = parent.ConcurrencyLimit
	}
	return authz, nil
}

// TestExecutionTokenControlAndRuntimeMiddlewareBoundaryEndToEnd mounts the real control authn/authz
// middleware chain alongside Grant control routes and execution token runtime routes, verifying that:
//   - POST /v1/grants/{grant_id}/tokens enforces control-plane authentication and RBAC (token.manage + bucket.use);
//   - Legacy standalone POST /v1/tokens is retired and rejected fail-closed by control authz;
//   - POST /v1/tokens/substitute bypasses control-plane auth and accepts ONLY a parent Execution Token Bearer header;
//   - Depth-2 delegation fails closed through the full router stack with 403 token_delegation_forbidden.
func TestExecutionTokenControlAndRuntimeMiddlewareBoundaryEndToEnd(t *testing.T) {
	const (
		unauthorizedAPIKey = "fsk_e2e_no_token_manage"
		authorizedAPIKey   = "fsk_e2e_admin_token_manage"
	)

	defaultBucket := store.Bucket{ID: uuid.New(), Name: "default", IsDefault: true}
	tokenStore := newE2EExecutionTokenStore(defaultBucket)
	grantID := uuid.New()
	maxChildTTL := 900
	seededGrant := store.ExecutionGrant{
		ID:                grantID,
		PrincipalID:       uuid.New(),
		Name:              "e2e-static-grant",
		ApprovalStatus:    store.ExecutionGrantApproved,
		GrantRev:          3,
		DefaultBucketID:   &defaultBucket.ID,
		AllowedOperations: []string{"acme-billing:getInvoice", "acme-billing:listInvoices"},
		AllowedTransports: []string{auth.ExecutionTransportRuntime, auth.ExecutionTransportMCP},
		BindingMode:       store.ExecutionTokenBindingDynamic,
		DefaultTTLSec:     900,
		MaxTTLSec:         3600,
		AllowStaticTokens: true,
		CanDelegate:       true,
		MaxChildTTLSec:    &maxChildTTL,
	}
	tokenStore.grants[grantID.String()] = seededGrant
	tokenStore.grants[seededGrant.Name] = seededGrant
	auditRecorder := &recordingControlAuditStub{}

	unauthorizedPrincipal := controlTestPrincipal()
	authorizedPrincipal := controlTestPrincipal()
	authorizedPrincipal.EffectiveGrants = append(authorizedPrincipal.EffectiveGrants,
		accesscontrol.Grant{
			Permission: accesscontrol.PermissionTokenManage,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: authorizedPrincipal.WorkspaceID},
		},
		accesscontrol.Grant{
			Permission: accesscontrol.PermissionBucketUse,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: defaultBucket.ID},
		},
	)

	loader := &multiKeyControlPrincipalLoader{
		byHash: map[string]accesscontrol.ControlPrincipal{
			accesscontrol.HashControlCredential(unauthorizedAPIKey): unauthorizedPrincipal,
			accesscontrol.HashControlCredential(authorizedAPIKey):   authorizedPrincipal,
		},
	}
	authenticator, err := accesscontrol.NewAuthenticator(loader, 1, accesscontrol.AuthenticatorOptions{})
	// Abort test immediately if authenticator construction fails.
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}

	validator := auth.NewExecutionTokenValidator(tokenStore)
	router := chi.NewRouter()
	router.Use(controlActorMiddlewareWithAudit(authenticator, auditRecorder))
	router.Use(controlAuthorizationMiddlewareWithAudit(
		accesscontrol.SnapshotAuthorizer{},
		newControlRequirementResolver(tokenStore, nil),
		auditRecorder,
	))
	api.MountExecutionGrantControlRoutes(router, api.ExecutionGrantControlDeps{Store: tokenStore})
	api.MountExecutionTokenControlRoutes(router, tokenStore, nil)
	api.MountExecutionTokenRuntimeRoutes(router, tokenStore, validator)

	grantTokenPath := "/v1/grants/" + grantID.String() + "/tokens"
	rootCreatePayload := `{
		"name": "e2e-root-token",
		"allow": ["acme-billing:getInvoice", "acme-billing:listInvoices"],
		"transports": ["runtime", "mcp"],
		"can_delegate": true,
		"max_child_ttl_sec": 900,
		"expires_in": 3600
	}`

	// 1. POST /v1/grants/{grant_id}/tokens without control credentials must be rejected with 401.
	noAuthRec := httptest.NewRecorder()
	router.ServeHTTP(noAuthRec, httptest.NewRequest(http.MethodPost, grantTokenPath, strings.NewReader(rootCreatePayload)))
	if noAuthRec.Code != http.StatusUnauthorized {
		t.Fatalf("POST %s without auth = %d, want 401", grantTokenPath, noAuthRec.Code)
	}

	// 2. POST /v1/grants/{grant_id}/tokens with control key lacking token.manage / bucket.use must be rejected with 403.
	noPermReq := httptest.NewRequest(http.MethodPost, grantTokenPath, strings.NewReader(rootCreatePayload))
	noPermReq.Header.Set("X-API-Key", unauthorizedAPIKey)
	noPermRec := httptest.NewRecorder()
	router.ServeHTTP(noPermRec, noPermReq)
	if noPermRec.Code != http.StatusForbidden {
		t.Fatalf("POST %s without RBAC = %d, want 403", grantTokenPath, noPermRec.Code)
	}

	// 2b. Retired standalone POST /v1/tokens must fail closed with 403 even for an authorized admin key.
	retiredReq := httptest.NewRequest(http.MethodPost, "/v1/tokens", strings.NewReader(rootCreatePayload))
	retiredReq.Header.Set("X-API-Key", authorizedAPIKey)
	retiredRec := httptest.NewRecorder()
	router.ServeHTTP(retiredRec, retiredReq)
	if retiredRec.Code != http.StatusForbidden {
		t.Fatalf("retired POST /v1/tokens = %d, want 403", retiredRec.Code)
	}

	// 3. POST /v1/grants/{grant_id}/tokens with authorized control key (token.manage + bucket.use) succeeds and mints a Grant-backed static token.
	okCreateReq := httptest.NewRequest(http.MethodPost, grantTokenPath, strings.NewReader(rootCreatePayload))
	okCreateReq.Header.Set("X-API-Key", authorizedAPIKey)
	okCreateRec := httptest.NewRecorder()
	router.ServeHTTP(okCreateRec, okCreateReq)
	if okCreateRec.Code != http.StatusCreated {
		t.Fatalf("POST %s authorized = %d, body=%s, want 201", grantTokenPath, okCreateRec.Code, okCreateRec.Body.String())
	}
	var rootResp api.ExecutionTokenResponse
	if err := json.Unmarshal(okCreateRec.Body.Bytes(), &rootResp); err != nil {
		t.Fatalf("decode root token response: %v", err)
	}
	// Verify root token carries the root prefix and inherits grant_id + grant_rev before substituting.
	if !strings.HasPrefix(rootResp.Token, auth.RootExecutionTokenPrefix) || rootResp.GrantID == nil || *rootResp.GrantID != grantID || rootResp.GrantRev == nil || *rootResp.GrantRev != 3 {
		t.Fatalf("unexpected Grant-backed root token metadata: %#v", rootResp)
	}

	// 4. POST /v1/tokens/substitute with ONLY parent Execution Token Bearer header (zero X-API-Key) succeeds with 201.
	subPayload := `{
		"name": "e2e-sub-token",
		"allow": ["acme-billing:getInvoice"],
		"transports": ["mcp"],
		"expires_in": 600
	}`
	subReq := httptest.NewRequest(http.MethodPost, "/v1/tokens/substitute", strings.NewReader(subPayload))
	subReq.Header.Set("Authorization", "Bearer "+rootResp.Token)
	subRec := httptest.NewRecorder()
	router.ServeHTTP(subRec, subReq)
	if subRec.Code != http.StatusCreated {
		t.Fatalf("POST /v1/tokens/substitute with parent Bearer only = %d, body=%s, want 201", subRec.Code, subRec.Body.String())
	}
	var subResp api.ExecutionTokenResponse
	if err := json.Unmarshal(subRec.Body.Bytes(), &subResp); err != nil {
		t.Fatalf("decode substitute token response: %v", err)
	}
	// Verify minted substitute token carries fused-sub- prefix, links parent + Grant rev, and cannot delegate further.
	if !strings.HasPrefix(subResp.Token, auth.SubstituteExecutionTokenPrefix) || subResp.ParentTokenID == nil || *subResp.ParentTokenID != rootResp.ID || subResp.GrantID == nil || *subResp.GrantID != grantID || subResp.CanDelegate {
		t.Fatalf("unexpected substitute token metadata: %#v", subResp)
	}

	// 5. POST /v1/tokens/substitute with ONLY control X-API-Key (no parent Bearer token) must fail with 401.
	apiKeySubReq := httptest.NewRequest(http.MethodPost, "/v1/tokens/substitute", strings.NewReader(subPayload))
	apiKeySubReq.Header.Set("X-API-Key", authorizedAPIKey)
	apiKeySubRec := httptest.NewRecorder()
	router.ServeHTTP(apiKeySubRec, apiKeySubReq)
	if apiKeySubRec.Code != http.StatusUnauthorized {
		t.Fatalf("POST /v1/tokens/substitute with X-API-Key only = %d, want 401", apiKeySubRec.Code)
	}

	// 6. Depth-2 delegation with the substitute token through the full stack must return 403 token_delegation_forbidden.
	depth2Req := httptest.NewRequest(http.MethodPost, "/v1/tokens/substitute", strings.NewReader(subPayload))
	depth2Req.Header.Set("Authorization", "Bearer "+subResp.Token)
	depth2Rec := httptest.NewRecorder()
	router.ServeHTTP(depth2Rec, depth2Req)
	if depth2Rec.Code != http.StatusForbidden || !strings.Contains(depth2Rec.Body.String(), "token_delegation_forbidden") {
		t.Fatalf("depth-2 substitute = %d / %s, want 403 token_delegation_forbidden", depth2Rec.Code, depth2Rec.Body.String())
	}
}

// TestSingleRuntimeAndMCPControlMiddlewareBoundary verifies that /v1/execute, /v1/catalog, /v1/executions/*,
// and /mcp bypass control-plane API key middleware and enforce strict Execution Token bearer authentication.
func TestSingleRuntimeAndMCPControlMiddlewareBoundary(t *testing.T) {
	const controlAPIKey = "fsk_runtime_boundary_control_key"
	defaultBucket := store.Bucket{ID: uuid.New(), Name: "default", IsDefault: true}
	tokenStore := newE2EExecutionTokenStore(defaultBucket)

	controlPrincipal := controlTestPrincipal()
	loader := &multiKeyControlPrincipalLoader{
		byHash: map[string]accesscontrol.ControlPrincipal{
			accesscontrol.HashControlCredential(controlAPIKey): controlPrincipal,
		},
	}
	authenticator, err := accesscontrol.NewAuthenticator(loader, 1, accesscontrol.AuthenticatorOptions{})
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}

	plaintext, hash, err := auth.NewRootExecutionToken()
	if err != nil {
		t.Fatalf("NewRootExecutionToken: %v", err)
	}
	_, err = tokenStore.CreateRootToken(context.Background(), store.ExecutionTokenIssue{
		Token: store.ExecutionToken{
			Name:              "runtime-boundary-token",
			DefaultBucketID:   &defaultBucket.ID,
			AllowedOperations: []string{"acme-billing:getInvoice"},
			AllowedTransports: []string{auth.ExecutionTransportRuntime, auth.ExecutionTransportMCP},
			BindingMode:       store.ExecutionTokenBindingDynamic,
		},
		TokenHash: hash,
	})
	if err != nil {
		t.Fatalf("CreateRootToken: %v", err)
	}

	validator := auth.NewExecutionTokenValidator(tokenStore)
	flatCatalog := sandbox.NewFlatCatalogResolverWithSources(nil, nil, nil, nil, nil)
	runtimeExec := sandbox.NewTokenRuntimeExecutor(flatCatalog, nil, nil, auth.NewTokenQuotaLimiter())
	mcpHandler := sandbox.NewTokenMCPHandler(validator, runtimeExec)
	defer mcpHandler.Close()

	router := chi.NewRouter()
	router.Use(controlActorMiddlewareWithAudit(authenticator, &recordingControlAuditStub{}))
	router.Use(controlAuthorizationMiddlewareWithAudit(
		accesscontrol.SnapshotAuthorizer{},
		newControlRequirementResolver(tokenStore, nil),
		&recordingControlAuditStub{},
	))
	api.MountTokenRuntimeRoutes(router, api.TokenRuntimeHandlerDeps{
		Validator: validator,
		Executor:  runtimeExec,
	})
	sandbox.MountTokenMCPRoutes(router, mcpHandler)

	// 1. Control-plane X-API-Key alone must be rejected with 401 on every single-runtime route and /mcp.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/v1/execute", `{"operation":"acme-billing:getInvoice"}`},
		{http.MethodGet, "/v1/catalog", ""},
		{http.MethodGet, "/v1/executions/" + uuid.NewString(), ""},
		{http.MethodPost, "/v1/executions/" + uuid.NewString() + "/rerun", `{}`},
		{http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("X-API-Key", controlAPIKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		// Control keys must never authenticate runtime endpoints.
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s with X-API-Key only = %d, want 401", tc.method, tc.path, rec.Code)
		}
	}

	// 2. Valid Execution Token Bearer succeeds cleanly on GET /v1/catalog and POST /mcp without any control API key.
	catReq := httptest.NewRequest(http.MethodGet, "/v1/catalog", nil)
	catReq.Header.Set("Authorization", "Bearer "+plaintext)
	catRec := httptest.NewRecorder()
	router.ServeHTTP(catRec, catReq)
	if catRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/catalog with Execution Token = %d / %s, want 200", catRec.Code, catRec.Body.String())
	}

	mcpReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	mcpReq.Header.Set("Authorization", "Bearer "+plaintext)
	mcpRec := httptest.NewRecorder()
	router.ServeHTTP(mcpRec, mcpReq)
	if mcpRec.Code != http.StatusOK {
		t.Fatalf("POST /mcp ping with Execution Token = %d / %s, want 200", mcpRec.Code, mcpRec.Body.String())
	}
}

// TestControlAuthClassifiesBucketWebhooksTriggersAndEventStream verifies /v1/buckets and /v1/triggers
// require control credentials while exact GET /v1/events/stream uses Execution Token runtime exclusion.
func TestControlAuthClassifiesBucketWebhooksTriggersAndEventStream(t *testing.T) {
	bucketID := uuid.NewString()
	webhookID := uuid.NewString()
	triggerID := uuid.NewString()

	controlRequests := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/v1/buckets/" + bucketID + "/webhooks"},
		{http.MethodPost, "/v1/buckets/" + bucketID + "/webhooks"},
		{http.MethodDelete, "/v1/buckets/" + bucketID + "/webhooks/" + webhookID},
		{http.MethodGet, "/v1/triggers"},
		{http.MethodPost, "/v1/triggers"},
		{http.MethodGet, "/v1/triggers/" + triggerID},
		{http.MethodDelete, "/v1/triggers/" + triggerID},
	}
	for _, tc := range controlRequests {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		// Every bucket-webhook and decoupled-trigger route must stay on the control-plane auth boundary.
		if got := classifyEngineRequest(req); got != requestClassControl {
			t.Fatalf("%s %s class = %q, want %q", tc.method, tc.path, got, requestClassControl)
		}
	}

	// Exact GET /v1/events/stream is runtime-excluded (authenticated strictly via Bearer Execution Token).
	streamReq := httptest.NewRequest(http.MethodGet, "/v1/events/stream", nil)
	if got := classifyEngineRequest(streamReq); got != requestClassRuntimeExcluded {
		t.Fatalf("GET /v1/events/stream class = %q, want %q", got, requestClassRuntimeExcluded)
	}

	// Wrong methods or nested subpaths under /v1/events/stream must NOT bypass classification.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/v1/events/stream"},
		{http.MethodDelete, "/v1/events/stream"},
		{http.MethodGet, "/v1/events/stream/extra"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		// Sibling methods and subpaths must fail closed instead of inheriting SSE runtime exclusion.
		if got := classifyEngineRequest(req); got == requestClassRuntimeExcluded {
			t.Fatalf("%s %s unexpectedly classified as runtime_excluded", tc.method, tc.path)
		}
	}

	// Verify stopRuntimeWorkers cancels the shutdown context mounted onto GET /v1/events/stream.
	shutdownCtx, cancel := context.WithCancel(context.Background())
	workers := engineWorkers{eventStreamCancel: cancel}
	router := chi.NewRouter()
	mountEventStreamRoutesWithShutdown(router, nil, shutdownCtx)
	req := httptest.NewRequest(http.MethodGet, "/v1/events/stream", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	// Nil handler mounted through shutdown wrapper still fails closed with 503.
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil event stream handler status = %d, want 503", rec.Code)
	}
	workers.stopRuntimeWorkers(context.Background())
	// Stopping runtime workers must cancel the SSE shutdown context immediately.
	if shutdownCtx.Err() == nil {
		t.Fatal("expected stopRuntimeWorkers to cancel eventStreamShutdownCtx")
	}
}
