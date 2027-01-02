package fused

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	defaultK8sTokenPath      = "/var/run/secrets/tokens/fused-oidc"
	fallbackK8sTokenPath     = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	gcpMetadataIdentityURL   = "http://169.254.169.254/computeMetadata/v1/instance/service-accounts/default/identity"
	maxAssertionBytes        = 8192
	maxTokenFileReadBytes    = maxAssertionBytes + 64
	maxAdapterResponseBytes  = 32 * 1024
	defaultAdapterTimeout    = 10 * time.Second
	autoDetectGCPTimeout     = 250 * time.Millisecond
	maxGrantLength           = 256
	maxAudienceLength        = 512
	maxRefreshLead           = 60 * time.Second
	maxHardFloor             = 10 * time.Second
	allowCLIDevAuthEnvVar    = "FUSED_ALLOW_CLI_DEV_AUTH"
	actionsTokenURLVar       = "ACTIONS_ID_TOKEN_REQUEST_URL"
	actionsTokenSecretVar    = "ACTIONS_ID_TOKEN_REQUEST_TOKEN"
	awsWebIdentityFileEnvVar = "AWS_WEB_IDENTITY_TOKEN_FILE"
)

// TokenProvider supplies bearer Execution Tokens for Fused Engine runtime requests.
type TokenProvider interface {
	// Token returns a valid bearer Execution Token for the request context.
	Token(ctx context.Context) (string, error)
}

// AssertionProvider supplies a short-lived workload OIDC JWT assertion for a target audience.
type AssertionProvider interface {
	// Assertion acquires a fresh workload OIDC JWT scoped to audience.
	Assertion(ctx context.Context, audience string) (string, error)
}

// ExchangeTokenBinding aliases SubstituteTokenBinding for fixed connection pins on OIDC exchanges.
type ExchangeTokenBinding = SubstituteTokenBinding

// NarrowConfig holds optional monotonic scope, transport, binding, TTL, and quota narrowing controls.
type NarrowConfig struct {
	Name             string
	Allow            []string
	VersionPins      map[string]string
	Events           []string
	Transports       []RuntimeTransport
	Bindings         []ExchangeTokenBinding
	ExpiresIn        *int
	RateLimitRPM     *int
	ConcurrencyLimit *int
}

// OIDCConfig configures OIDC auto-minting authentication against a Fused Execution Grant.
type OIDCConfig struct {
	// Grant is the target Execution Grant name or UUID.
	Grant string
	// Assertion optionally selects a workload identity adapter (defaults to auto-detection chain).
	Assertion AssertionProvider
	// ActorToken optionally provides a static end-user OIDC JWT (mutually exclusive with ActorTokenFunc).
	ActorToken string
	// ActorTokenFunc optionally supplies a dynamic end-user OIDC JWT on every exchange (mutually exclusive with ActorToken).
	ActorTokenFunc func(ctx context.Context) (string, error)
	// Narrow optionally restricts operations, events, transports, version pins, bindings, TTL, and quotas.
	Narrow *NarrowConfig
	// Audience optionally overrides the OIDC target audience (defaults to normalized EngineURL origin).
	Audience string
}

// String redacts ActorToken so %v/%+v/%s formatting never leaks end-user JWTs into logs.
func (c OIDCConfig) String() string {
	return fmt.Sprintf(
		"fused.OIDCConfig{Grant:%q, Audience:%q, ActorToken:%q, HasActorTokenFunc:%t}",
		c.Grant,
		c.Audience,
		redactSecret(c.ActorToken),
		c.ActorTokenFunc != nil,
	)
}

// GoString redacts ActorToken so %#v formatting never leaks end-user JWTs into debug output.
func (c OIDCConfig) GoString() string {
	return c.String()
}

// MintTokenRequest configures a one-off narrowed token mint via Client.MintToken.
type MintTokenRequest struct {
	// Grant optionally overrides the client's configured OIDC Grant name or UUID.
	Grant string
	// ActorToken optionally supplies a static end-user OIDC JWT for this one-off mint.
	ActorToken string
	// ActorTokenFunc optionally supplies a dynamic end-user OIDC JWT for this one-off mint.
	ActorTokenFunc   func(ctx context.Context) (string, error)
	Name             string
	Allow            []string
	VersionPins      map[string]string
	Events           []string
	Transports       []RuntimeTransport
	Bindings         []ExchangeTokenBinding
	ExpiresIn        *int
	RateLimitRPM     *int
	ConcurrencyLimit *int
}

// String redacts ActorToken so %v/%+v/%s formatting never leaks end-user JWTs into logs.
func (r MintTokenRequest) String() string {
	return fmt.Sprintf(
		"fused.MintTokenRequest{Grant:%q, Name:%q, ActorToken:%q, HasActorTokenFunc:%t}",
		r.Grant,
		r.Name,
		redactSecret(r.ActorToken),
		r.ActorTokenFunc != nil,
	)
}

// GoString redacts ActorToken so %#v formatting never leaks end-user JWTs into debug output.
func (r MintTokenRequest) GoString() string {
	return r.String()
}

// MintedToken is the parsed response envelope returned by POST /v1/tokens/exchange and Client.MintToken.
type MintedToken struct {
	AccessToken     string
	IssuedTokenType string
	TokenType       string
	ExpiresIn       int
	ExpiresAt       string
	Scope           string
	TokenID         string
	GrantID         string
	GrantRev        int64
	PrincipalID     string
	CanDelegate     bool
}

// String redacts AccessToken so %v/%+v/%s formatting never exposes minted JWT credentials.
func (m MintedToken) String() string {
	return fmt.Sprintf(
		"fused.MintedToken{AccessToken:%q, TokenType:%q, ExpiresIn:%d, TokenID:%q, GrantID:%q, GrantRev:%d, CanDelegate:%t}",
		redactSecret(m.AccessToken),
		m.TokenType,
		m.ExpiresIn,
		m.TokenID,
		m.GrantID,
		m.GrantRev,
		m.CanDelegate,
	)
}

// GoString redacts AccessToken so %#v formatting never exposes minted JWT credentials.
func (m MintedToken) GoString() string {
	return m.String()
}

// CLIDevAuthConfig configures local-development-only token minting via `fused-cli grant mint`.
type CLIDevAuthConfig struct {
	// Grant is required when passing CLIDevAuth directly as Config.Auth.
	Grant string
	// BinaryPath optionally overrides the path to the `fused-cli` binary (defaults to `"fused-cli"`).
	BinaryPath string
}

// authRuntimeBindings wires a Client's origin, timeouts, and exchange transport into a dynamic auth session.
type authRuntimeBindings struct {
	origin       string
	timeout      time.Duration
	httpClient   *http.Client
	sendExchange func(ctx context.Context, body []byte, reqCfg requestConfig) (jsonResponseEnvelope, error)
	now          func() time.Time
}

// boundAuthSession is the unexported token-lifecycle contract used inside Client and StreamEvents.
type boundAuthSession interface {
	Token(ctx context.Context) (string, error)
	invalidate(failedToken string)
	mint(ctx context.Context, req MintTokenRequest, reqCfg requestConfig) (MintedToken, error)
}

// bindableAuthProvider is implemented by built-in OIDC and CLIDevAuth providers to bind to a Client origin.
type bindableAuthProvider interface {
	bind(bindings authRuntimeBindings) (boundAuthSession, error)
}

// customTokenProviderSession wraps a caller-defined TokenProvider that does not implement bindableAuthProvider.
type customTokenProviderSession struct {
	provider TokenProvider
}

// Token delegates directly to the caller-supplied TokenProvider and validates the returned bearer token.
func (s *customTokenProviderSession) Token(ctx context.Context) (string, error) {
	tok, err := s.provider.Token(ctx)
	// Propagate provider errors directly without modifying caller error values.
	if err != nil {
		return "", err
	}
	// Reject empty, oversized, or header-breaking bearer tokens fail-closed.
	if err := validateToken(tok); err != nil {
		return "", newRuntimeError(CodeOIDCAssertionInvalid, 0, false, "")
	}
	return tok, nil
}

// invalidate is a no-op for external TokenProviders that manage their own cache internally.
func (s *customTokenProviderSession) invalidate(string) {}

// mint fails closed on non-OIDC custom TokenProviders.
func (s *customTokenProviderSession) mint(context.Context, MintTokenRequest, requestConfig) (MintedToken, error) {
	return MintedToken{}, newRuntimeError(CodeAuthMintUnsupported, 400, false, "")
}

// singleflightRefreshCall synchronizes concurrent goroutines awaiting one shared token refresh.
type singleflightRefreshCall struct {
	generation uint64
	background bool
	cancel     context.CancelFunc
	done       chan struct{}
	waiters    int
	token      string
	err        error
}

// singleflightTokenManager implements thread-safe monotonic proactive refresh and singleflight coalescing.
type singleflightTokenManager struct {
	mu          sync.Mutex
	timeout     time.Duration
	now         func() time.Time
	refreshFn   func(ctx context.Context) (MintedToken, error)
	mintFn      func(ctx context.Context, req MintTokenRequest, reqCfg requestConfig) (MintedToken, error)
	cachedToken string
	hasCached   bool
	fetchedAt   time.Time
	ttl         time.Duration
	refreshLead time.Duration
	hardFloor   time.Duration
	inFlight    *singleflightRefreshCall
	generation  uint64
}

// newSingleflightTokenManager constructs a goroutine-safe token manager with monotonic clock tracking.
func newSingleflightTokenManager(
	timeout time.Duration,
	nowFn func() time.Time,
	refreshFn func(ctx context.Context) (MintedToken, error),
	mintFn func(ctx context.Context, req MintTokenRequest, reqCfg requestConfig) (MintedToken, error),
) *singleflightTokenManager {
	// Default to Go's monotonic-clock-bearing time.Now when no deterministic test clock is injected.
	if nowFn == nil {
		nowFn = time.Now
	}
	return &singleflightTokenManager{
		timeout:   timeout,
		now:       nowFn,
		refreshFn: refreshFn,
		mintFn:    mintFn,
	}
}

// String prevents cached bearer tokens from ever appearing in formatted diagnostics.
func (m *singleflightTokenManager) String() string {
	return "fused.TokenProvider{}"
}

// GoString prevents cached bearer tokens from ever appearing in %#v dumps.
func (m *singleflightTokenManager) GoString() string {
	return "fused.TokenProvider{}"
}

// computeRefreshThresholds derives refreshLead=min(60s, floor(ttl*0.20)) and hardFloor=min(10s, floor(ttl*0.05)).
func computeRefreshThresholds(ttl time.Duration) (time.Duration, time.Duration) {
	ttlMs := ttl.Milliseconds()
	lead := time.Duration(math.Floor(float64(ttlMs)*0.20)) * time.Millisecond
	// Clamp proactive refresh lead strictly to 60 seconds.
	if lead > maxRefreshLead {
		lead = maxRefreshLead
	}
	floor := time.Duration(math.Floor(float64(ttlMs)*0.05)) * time.Millisecond
	// Clamp synchronous refresh hard floor strictly to 10 seconds.
	if floor > maxHardFloor {
		floor = maxHardFloor
	}
	return lead, floor
}

// startRefreshLocked spawns one singleflight refresh goroutine while m.mu is held.
func (m *singleflightTokenManager) startRefreshLocked(background bool) *singleflightRefreshCall {
	refreshCtx, cancel := context.WithTimeout(context.Background(), m.timeout)
	call := &singleflightRefreshCall{
		generation: m.generation,
		background: background,
		cancel:     cancel,
		done:       make(chan struct{}),
	}
	m.inFlight = call

	go func() {
		defer cancel()
		defer close(call.done)

		minted, err := m.refreshFn(refreshCtx)
		now := m.now()

		m.mu.Lock()
		// Update cache only on success and only if no newer 401 invalidation superseded this generation.
		if err == nil {
			ttl := time.Duration(minted.ExpiresIn) * time.Second
			lead, floor := computeRefreshThresholds(ttl)
			// Guard cache write against races where a 401 invalidation advanced m.generation mid-refresh.
			if m.generation == call.generation {
				m.cachedToken = minted.AccessToken
				m.hasCached = true
				m.fetchedAt = now
				m.ttl = ttl
				m.refreshLead = lead
				m.hardFloor = floor
			}
			call.token = minted.AccessToken
		} else {
			call.err = err
		}
		// Clear inFlight only when this refresh is still the active singleflight call.
		if m.inFlight == call {
			m.inFlight = nil
		}
		m.mu.Unlock()
	}()

	return call
}

// Token returns a cached token, kicks off background proactive refresh in the lead window, or coalesces via singleflight.
func (m *singleflightTokenManager) Token(ctx context.Context) (string, error) {
	// Short-circuit immediately if caller context is already cancelled or expired.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", classifyTransportError(ctx, ctx, ctxErr)
	}

	m.mu.Lock()
	// Evaluate cached token freshness strictly against monotonic elapsed time.
	if m.hasCached {
		remaining := m.ttl - m.now().Sub(m.fetchedAt)
		// Remaining TTL beyond refreshLead returns immediately without blocking or refreshing.
		if remaining > m.refreshLead {
			tok := m.cachedToken
			m.mu.Unlock()
			return tok, nil
		}
		// Inside proactive window: return cached token immediately and launch background singleflight refresh.
		if remaining > m.hardFloor {
			if m.inFlight == nil {
				m.startRefreshLocked(true)
			}
			tok := m.cachedToken
			m.mu.Unlock()
			return tok, nil
		}
	}

	// Cold start or remaining <= hardFloor: join active singleflight or start one foreground refresh.
	call := m.inFlight
	if call == nil {
		call = m.startRefreshLocked(false)
	}
	call.waiters++
	m.mu.Unlock()

	select {
	case <-call.done:
		m.mu.Lock()
		call.waiters--
		m.mu.Unlock()
		return call.token, call.err
	case <-ctx.Done():
		m.mu.Lock()
		call.waiters--
		// Cancel the shared foreground exchange only when the last waiting caller cancels,
		// and detach m.inFlight under lock so an immediately arriving caller starts a fresh refresh.
		if !call.background && call.waiters == 0 {
			if m.inFlight == call {
				m.inFlight = nil
			}
			call.cancel()
		}
		m.mu.Unlock()
		return "", classifyTransportError(ctx, ctx, ctx.Err())
	}
}

// invalidate evicts failedToken on HTTP 401 without disrupting a fresher token minted by a concurrent caller.
func (m *singleflightTokenManager) invalidate(failedToken string) {
	m.mu.Lock()
	// Only evict and bump generation if the rejected token is still the active cached token.
	if m.hasCached && m.cachedToken == failedToken {
		m.cachedToken = ""
		m.hasCached = false
		m.generation++
		// Detach any older-generation in-flight refresh so post-401 recovery fetches a fresh token.
		if m.inFlight != nil && m.inFlight.generation < m.generation {
			m.inFlight = nil
		}
	}
	m.mu.Unlock()
}

// mint delegates one-off token minting without mutating the cached session token.
func (m *singleflightTokenManager) mint(
	ctx context.Context,
	req MintTokenRequest,
	reqCfg requestConfig,
) (MintedToken, error) {
	// Reject one-off minting on non-OIDC providers such as standalone CLIDevAuth.
	if m.mintFn == nil {
		return MintedToken{}, newRuntimeError(CodeAuthMintUnsupported, 400, false, "")
	}
	return m.mintFn(ctx, req, reqCfg)
}

// validateCLIArgID validates a bounded CLI identifier and rejects leading hyphens to block flag injection.
func validateCLIArgID(value string, maxLen int, label string) (string, error) {
	valid, err := validateBoundedString(value, maxLen, label, true)
	// Reject empty, whitespace, control-bearing, or oversized identifiers locally.
	if err != nil {
		return "", err
	}
	// Reject leading hyphens so untrusted identifiers can never be parsed as CLI flags.
	if strings.HasPrefix(valid, "-") {
		return "", fmt.Errorf("Invalid Fused %s", label)
	}
	return valid, nil
}

// validateTokenFilePath verifies a local OIDC token file path is non-empty and free of NUL bytes.
func validateTokenFilePath(path string, label string) (string, error) {
	// Reject empty paths, whitespace-only strings, or NUL bytes before opening files.
	if strings.TrimSpace(path) == "" || strings.ContainsRune(path, '\x00') {
		return "", fmt.Errorf("Invalid Fused %s", label)
	}
	return path, nil
}

// validateAssertionToken checks a workload OIDC JWT or actor JWT is bounded printable ASCII (<= 8192 bytes).
func validateAssertionToken(value string, label string) (string, error) {
	// Reject empty, oversized, whitespace, control, or non-ASCII tokens without echoing secrets.
	if len(value) == 0 || len(value) > maxAssertionBytes || !isPrintableASCIIToken(value) {
		return "", fmt.Errorf("Invalid Fused %s", label)
	}
	return value, nil
}

// readTokenFileFresh reads a local projected JWT file fresh up to maxTokenFileReadBytes without caching bytes.
func readTokenFileFresh(path string) (string, error) {
	f, err := os.Open(path)
	// Propagate open/ENOENT errors so K8s fallback can distinguish missing files cleanly.
	if err != nil {
		return "", err
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, maxTokenFileReadBytes))
	// Reject unreadable files without echoing file contents.
	if err != nil {
		return "", errors.New("Invalid Fused OIDC assertion")
	}
	// Require strict UTF-8 encoding on token files.
	if !utf8.Valid(raw) {
		return "", errors.New("Invalid Fused OIDC assertion")
	}
	// Strip only surrounding CR/LF line endings emitted by projected volume writers.
	trimmed := strings.Trim(string(raw), "\r\n")
	return validateAssertionToken(trimmed, "OIDC assertion")
}

// isLoopbackOrigin checks whether a normalized origin points to 127.x.x.x, ::1, or localhost.
func isLoopbackOrigin(origin string) bool {
	parsed, err := url.Parse(origin)
	// Fail closed if the origin cannot be parsed cleanly.
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	// Recognize localhost explicitly for local CLI dev auth gating.
	if host == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(host)
	// Restrict remaining loopback origins strictly to pure IPv4 127.x.x.x or IPv6 ::1 literals.
	if err != nil || addr.Is4In6() || addr.Zone() != "" {
		return false
	}
	return addr.IsLoopback()
}

// isCLIDevAuthAllowed permits CLIDevAuth only when FUSED_ALLOW_CLI_DEV_AUTH=1 or origin is loopback.
func isCLIDevAuthAllowed(origin string) bool {
	// Block accidental production execution of local CLI dev auth unless explicitly opted in.
	return os.Getenv(allowCLIDevAuthEnvVar) == "1" || isLoopbackOrigin(origin)
}

// readBoundedAdapterBody reads an OIDC adapter HTTP response strictly within maxAdapterResponseBytes.
func readBoundedAdapterBody(resp *http.Response) ([]byte, error) {
	// Fail fast when Content-Length already exceeds the 32 KiB adapter cap.
	if resp.ContentLength > maxAdapterResponseBytes {
		return nil, errors.New("OIDC assertion response exceeded maximum size")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAdapterResponseBytes+1))
	// Fail closed on transport stream interruptions.
	if err != nil {
		return nil, errors.New("OIDC assertion response read failed")
	}
	// Reject responses exceeding the 32 KiB adapter cap.
	if len(data) > maxAdapterResponseBytes {
		return nil, errors.New("OIDC assertion response exceeded maximum size")
	}
	// Enforce strict UTF-8 encoding.
	if !utf8.Valid(data) {
		return nil, errors.New("OIDC assertion response contained invalid UTF-8")
	}
	return data, nil
}

// k8sServiceAccountAdapter reads projected Kubernetes ServiceAccount JWT files fresh on every refresh.
type k8sServiceAccountAdapter struct {
	explicitPath string
	hasExplicit  bool
	configErr    error
}

// K8sServiceAccount creates a Kubernetes projected ServiceAccount JWT assertion adapter.
// Pass zero arguments to read `/var/run/secrets/tokens/fused-oidc` (falling back to the standard SA path),
// or pass one explicit file path.
func K8sServiceAccount(paths ...string) AssertionProvider {
	// Reject ambiguous multi-path calls locally on first validation.
	if len(paths) > 1 {
		return &k8sServiceAccountAdapter{configErr: errors.New("Invalid Fused k8sServiceAccount path")}
	}
	// Honor an explicit single path override instead of default projected volume paths.
	if len(paths) == 1 {
		valid, err := validateTokenFilePath(paths[0], "k8sServiceAccount path")
		return &k8sServiceAccountAdapter{explicitPath: valid, hasExplicit: true, configErr: err}
	}
	return &k8sServiceAccountAdapter{}
}

// Assertion re-reads the projected Kubernetes ServiceAccount JWT file fresh without caching bytes.
func (a *k8sServiceAccountAdapter) Assertion(ctx context.Context, _ string) (string, error) {
	// Surface upfront configuration errors cleanly.
	if a.configErr != nil {
		return "", a.configErr
	}
	// Respect caller cancellation before touching the filesystem.
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// Honor explicit caller paths strictly without falling back to the default SA token.
	if a.hasExplicit {
		return readTokenFileFresh(a.explicitPath)
	}
	tok, err := readTokenFileFresh(defaultK8sTokenPath)
	// Fall back to the standard Kubernetes ServiceAccount mount only when the dedicated projected file is absent.
	if err != nil && errors.Is(err, os.ErrNotExist) {
		return readTokenFileFresh(fallbackK8sTokenPath)
	}
	return tok, err
}

// GitHubActionsOption configures optional parameters on GitHubActions().
type GitHubActionsOption func(*githubActionsAdapter)

// WithGitHubAudience overrides the OIDC audience query parameter requested from GitHub Actions.
func WithGitHubAudience(audience string) GitHubActionsOption {
	return func(a *githubActionsAdapter) {
		valid, err := validateBoundedString(audience, maxAudienceLength, "audience", true)
		// Capture invalid audience errors cleanly for fail-closed reporting.
		if err != nil {
			a.configErr = err
			return
		}
		a.audienceOverride = valid
	}
}

// WithGitHubHTTPClient supplies a custom transport for GitHub Actions OIDC calls (redirects remain blocked).
func WithGitHubHTTPClient(hc *http.Client) GitHubActionsOption {
	return func(a *githubActionsAdapter) {
		a.httpClient = buildFailClosedHTTPClient(hc)
	}
}

type githubActionsAdapter struct {
	audienceOverride string
	httpClient       *http.Client
	configErr        error
}

// GitHubActions creates a GitHub Actions OIDC assertion adapter using ACTIONS_ID_TOKEN_REQUEST_URL
// and ACTIONS_ID_TOKEN_REQUEST_TOKEN with strict HTTPS, no-redirect, 32 KiB cap, and 10s timeout guards.
func GitHubActions(opts ...GitHubActionsOption) AssertionProvider {
	adapter := &githubActionsAdapter{
		httpClient: buildFailClosedHTTPClient(nil),
	}
	for _, opt := range opts {
		// Ignore nil options defensively.
		if opt != nil {
			opt(adapter)
		}
	}
	return adapter
}

// Assertion fetches a fresh GitHub Actions OIDC JWT scoped to the target audience.
func (a *githubActionsAdapter) Assertion(ctx context.Context, audience string) (string, error) {
	// Surface option validation errors immediately.
	if a.configErr != nil {
		return "", a.configErr
	}
	rawURL := os.Getenv(actionsTokenURLVar)
	rawToken := os.Getenv(actionsTokenSecretVar)
	// Fail closed when GitHub Actions OIDC environment credentials are missing.
	if rawURL == "" || rawToken == "" {
		return "", errors.New("GitHub Actions OIDC environment variables are not configured")
	}
	reqToken, err := validateAssertionToken(rawToken, "GitHub Actions request token")
	// Reject malformed or oversized request tokens before creating HTTP headers.
	if err != nil {
		return "", err
	}
	parsedURL, err := url.Parse(rawURL)
	// Strictly require HTTPS and forbid embedded userinfo credentials on the GitHub Actions OIDC URL.
	if err != nil || strings.ToLower(parsedURL.Scheme) != "https" || parsedURL.Host == "" || parsedURL.User != nil {
		return "", errors.New("GitHub Actions OIDC request URL must use HTTPS without credentials")
	}

	targetAudience := a.audienceOverride
	// Fall back to the Exchange audience (normalized Engine origin) when no adapter override is set.
	if targetAudience == "" {
		targetAudience, err = validateBoundedString(audience, maxAudienceLength, "audience", true)
		// Reject malformed or overly long fallback audience values locally.
		if err != nil {
			return "", err
		}
	}
	query := parsedURL.Query()
	query.Set("audience", targetAudience)
	parsedURL.RawQuery = query.Encode()

	reqCtx, cancel := context.WithTimeout(ctx, defaultAdapterTimeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, parsedURL.String(), nil)
	// Collapse request creation failures without leaking URL query tokens.
	if err != nil {
		return "", errors.New("GitHub Actions OIDC request construction failed")
	}
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+reqToken)

	resp, err := a.httpClient.Do(httpReq)
	// Always close the response body socket whenever a non-nil response is returned.
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	// Reject redirects and transport failures without leaking bearer tokens or request URLs.
	if err != nil {
		// Distinguish blocked 3xx redirects from generic transport failures.
		if errors.Is(err, ErrRedirectRejected) {
			return "", errors.New("GitHub Actions OIDC endpoint attempted redirect")
		}
		return "", errors.New("GitHub Actions OIDC request failed")
	}
	// Fail closed on 3xx responses returned directly by custom RoundTrippers.
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return "", errors.New("GitHub Actions OIDC endpoint attempted redirect")
	}
	// Fail closed on any non-2xx GitHub Actions OIDC status without echoing upstream bodies.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("GitHub Actions OIDC request failed with status %d", resp.StatusCode)
	}

	body, err := readBoundedAdapterBody(resp)
	// Propagate 32 KiB cap or UTF-8 validation errors directly.
	if err != nil {
		return "", err
	}
	obj, ok := decodeStrictJSONObject(body)
	// Require a plain JSON object containing a bounded printable-ASCII `value` JWT.
	if !ok {
		return "", errors.New("GitHub Actions OIDC response was malformed")
	}
	jwtVal, ok := decodeStrictJSONString(obj["value"])
	// Require a JSON string `value` field matching the GitHub Actions OIDC wire schema.
	if !ok {
		return "", errors.New("GitHub Actions OIDC response missing value")
	}
	return validateAssertionToken(jwtVal, "GitHub Actions OIDC token")
}

// GCPMetadataOption configures optional parameters on GCPMetadata().
type GCPMetadataOption func(*gcpMetadataAdapter)

// WithGCPAudience overrides the OIDC audience query parameter requested from the GCP metadata server.
func WithGCPAudience(audience string) GCPMetadataOption {
	return func(a *gcpMetadataAdapter) {
		valid, err := validateBoundedString(audience, maxAudienceLength, "audience", true)
		// Capture invalid audience errors cleanly for fail-closed reporting.
		if err != nil {
			a.configErr = err
			return
		}
		a.audienceOverride = valid
	}
}

// WithGCPHTTPClient supplies a custom transport for GCP metadata requests (redirects remain blocked).
func WithGCPHTTPClient(hc *http.Client) GCPMetadataOption {
	return func(a *gcpMetadataAdapter) {
		a.httpClient = buildFailClosedHTTPClient(hc)
	}
}

type gcpMetadataAdapter struct {
	audienceOverride string
	timeout          time.Duration
	httpClient       *http.Client
	configErr        error
}

// buildDirectIMDSHTTPClient creates a fail-closed HTTP client that bypasses ambient HTTP_PROXY for link-local IMDS.
func buildDirectIMDSHTTPClient() *http.Client {
	var transport http.RoundTripper
	// Clone http.DefaultTransport when available so dial/TLS defaults stay intact while disabling ambient proxies.
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
		cloned := base.Clone()
		cloned.Proxy = nil
		transport = cloned
	} else {
		transport = &http.Transport{Proxy: nil}
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return ErrRedirectRejected
		},
	}
}

// GCPMetadata creates a GCP Cloud Run / GKE / GCE metadata identity token adapter targeting the hardcoded
// link-local metadata IP `169.254.169.254` with `Metadata-Flavor: Google`, no redirects, direct proxy bypass, and 32 KiB cap.
func GCPMetadata(opts ...GCPMetadataOption) AssertionProvider {
	adapter := &gcpMetadataAdapter{
		timeout:    defaultAdapterTimeout,
		httpClient: buildDirectIMDSHTTPClient(),
	}
	for _, opt := range opts {
		// Ignore nil options defensively.
		if opt != nil {
			opt(adapter)
		}
	}
	return adapter
}

// Assertion fetches a signed identity JWT from hardcoded GCP metadata `169.254.169.254`.
func (a *gcpMetadataAdapter) Assertion(ctx context.Context, audience string) (string, error) {
	// Surface option validation errors upfront.
	if a.configErr != nil {
		return "", a.configErr
	}
	targetAudience := a.audienceOverride
	// Fall back to the Exchange audience (normalized Engine origin) when no adapter override is set.
	if targetAudience == "" {
		var err error
		targetAudience, err = validateBoundedString(audience, maxAudienceLength, "audience", true)
		// Reject malformed fallback audience values locally.
		if err != nil {
			return "", err
		}
	}
	// Keep the GCP metadata IP and path hardcoded so no config or env var can introduce SSRF.
	endpoint := gcpMetadataIdentityURL + "?audience=" + url.QueryEscape(targetAudience) + "&format=full"
	reqCtx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	// Fail cleanly if request construction fails.
	if err != nil {
		return "", errors.New("GCP metadata request construction failed")
	}
	httpReq.Header.Set("Metadata-Flavor", "Google")

	resp, err := a.httpClient.Do(httpReq)
	// Always release the metadata response body socket when non-nil.
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	// Fail closed on redirects and transport failures.
	if err != nil {
		// Distinguish blocked redirects from general transport failures.
		if errors.Is(err, ErrRedirectRejected) {
			return "", errors.New("GCP metadata endpoint attempted redirect")
		}
		return "", errors.New("GCP metadata identity request failed")
	}
	// Fail closed on 3xx responses returned directly by custom RoundTrippers.
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return "", errors.New("GCP metadata endpoint attempted redirect")
	}
	// Fail closed on any non-2xx metadata status without echoing response bodies.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("GCP metadata request failed with status %d", resp.StatusCode)
	}
	body, err := readBoundedAdapterBody(resp)
	// Propagate 32 KiB cap or UTF-8 decode failures directly.
	if err != nil {
		return "", err
	}
	trimmed := strings.Trim(string(body), "\r\n")
	return validateAssertionToken(trimmed, "GCP metadata identity token")
}

type awsWebIdentityAdapter struct {
	explicitFile string
	hasExplicit  bool
	configErr    error
}

// AWSWebIdentity creates an AWS EKS Pod Identity / IRSA token file assertion adapter.
// Pass zero arguments to read `AWS_WEB_IDENTITY_TOKEN_FILE` fresh, or pass one explicit file path.
func AWSWebIdentity(tokenFiles ...string) AssertionProvider {
	// Reject ambiguous multi-argument calls locally.
	if len(tokenFiles) > 1 {
		return &awsWebIdentityAdapter{configErr: errors.New("Invalid Fused awsWebIdentity tokenFile")}
	}
	// Honor an explicit single tokenFile override instead of AWS_WEB_IDENTITY_TOKEN_FILE.
	if len(tokenFiles) == 1 {
		valid, err := validateTokenFilePath(tokenFiles[0], "awsWebIdentity tokenFile")
		return &awsWebIdentityAdapter{explicitFile: valid, hasExplicit: true, configErr: err}
	}
	return &awsWebIdentityAdapter{}
}

// Assertion re-reads AWS_WEB_IDENTITY_TOKEN_FILE (or explicit path) fresh on every exchange.
func (a *awsWebIdentityAdapter) Assertion(ctx context.Context, _ string) (string, error) {
	// Surface upfront configuration errors cleanly.
	if a.configErr != nil {
		return "", a.configErr
	}
	// Respect caller cancellation before touching the filesystem.
	if err := ctx.Err(); err != nil {
		return "", err
	}
	path := a.explicitFile
	// Read AWS_WEB_IDENTITY_TOKEN_FILE dynamically when no explicit path was configured.
	if !a.hasExplicit {
		path = os.Getenv(awsWebIdentityFileEnvVar)
		// Fail closed when AWS_WEB_IDENTITY_TOKEN_FILE is empty or unset.
		if path == "" {
			return "", errors.New("AWS_WEB_IDENTITY_TOKEN_FILE is not configured")
		}
		var err error
		path, err = validateTokenFilePath(path, awsWebIdentityFileEnvVar)
		// Reject blank or NUL-containing env var paths before opening files.
		if err != nil {
			return "", err
		}
	}
	return readTokenFileFresh(path)
}

type customAssertionAdapter struct {
	fn func(ctx context.Context, audience string) (string, error)
}

// Custom wraps a caller-supplied workload OIDC assertion callback with strict JWT validation.
func Custom(fn func(ctx context.Context, audience string) (string, error)) AssertionProvider {
	return &customAssertionAdapter{fn: fn}
}

// Assertion invokes the caller's callback and enforces bounded printable-ASCII JWT validation.
func (a *customAssertionAdapter) Assertion(ctx context.Context, audience string) (string, error) {
	// Fail closed when callers pass a nil callback.
	if a.fn == nil {
		return "", errors.New("Invalid Fused custom assertion provider")
	}
	// Respect caller cancellation before invoking user callbacks.
	if err := ctx.Err(); err != nil {
		return "", err
	}
	jwtVal, err := a.fn(ctx, audience)
	// Propagate user callback errors directly for sanitized handling upstream.
	if err != nil {
		return "", err
	}
	return validateAssertionToken(jwtVal, "OIDC assertion")
}

// validateCLIBinaryPath validates an optional executable path for fused-cli, blocking control bytes and flags.
func validateCLIBinaryPath(binaryPath string) (string, error) {
	// Reject empty, whitespace-only, invalid-UTF-8, or flag-like executable paths before exec.CommandContext.
	if strings.TrimSpace(binaryPath) == "" || !utf8.ValidString(binaryPath) || strings.HasPrefix(binaryPath, "-") {
		return "", errors.New("Invalid Fused CLIDevAuth BinaryPath")
	}
	for i := 0; i < len(binaryPath); i++ {
		// Reject ASCII control characters (including NUL, CR, LF) and DEL bytes.
		if binaryPath[i] <= 0x1f || binaryPath[i] == 0x7f {
			return "", errors.New("Invalid Fused CLIDevAuth BinaryPath")
		}
	}
	return binaryPath, nil
}

// CLIDevAuthProvider implements local-dev-only token minting via `fused-cli grant mint` without shell.
// It satisfies both TokenProvider (usable directly in Config.Auth) and AssertionProvider (usable in OIDCConfig.Assertion
// without double-exchanging via POST /v1/tokens/exchange).
type CLIDevAuthProvider struct {
	grant      string
	binaryPath string
	configErr  error
}

// CLIDevAuth creates a local-dev-only auth provider backed by `fused-cli grant mint <grant> --json`.
func CLIDevAuth(cfg CLIDevAuthConfig) *CLIDevAuthProvider {
	p := &CLIDevAuthProvider{binaryPath: "fused-cli"}
	// Validate Grant identifier upfront when provided.
	if cfg.Grant != "" {
		valid, err := validateCLIArgID(cfg.Grant, maxGrantLength, "grant")
		// Record invalid Grant syntax for fail-closed reporting during bind.
		if err != nil {
			p.configErr = err
			return p
		}
		p.grant = valid
	}
	// Validate optional BinaryPath override upfront when provided.
	if cfg.BinaryPath != "" {
		valid, err := validateCLIBinaryPath(cfg.BinaryPath)
		// Record invalid BinaryPath syntax for fail-closed reporting during bind.
		if err != nil {
			p.configErr = err
			return p
		}
		p.binaryPath = valid
	}
	return p
}

// String returns a safe label for CLIDevAuthProvider formatting.
func (p *CLIDevAuthProvider) String() string {
	return "fused.CLIDevAuthProvider{}"
}

// GoString returns a safe label for CLIDevAuthProvider %#v formatting.
func (p *CLIDevAuthProvider) GoString() string {
	return "fused.CLIDevAuthProvider{}"
}

// Token fails closed if called outside a Client binding so origin security gating is always enforced.
func (p *CLIDevAuthProvider) Token(context.Context) (string, error) {
	return "", errors.New("CLIDevAuth must be passed to Config.Auth or WithStreamAuth so origin gating is enforced")
}

// Assertion fails closed if invoked directly outside OIDC() because CLIDevAuth mints runtime tokens directly.
func (p *CLIDevAuthProvider) Assertion(context.Context, string) (string, error) {
	return "", errors.New("CLIDevAuth mints Fused runtime tokens directly and cannot be called as a standalone OIDC assertion")
}

// bind binds standalone CLIDevAuth directly to a singleflight token manager (no /v1/tokens/exchange hop).
func (p *CLIDevAuthProvider) bind(bindings authRuntimeBindings) (boundAuthSession, error) {
	// Reject nil pointer receivers cleanly.
	if p == nil {
		return nil, errors.New("A valid Fused auth provider is required")
	}
	// Surface upfront Grant/BinaryPath validation errors before binding.
	if p.configErr != nil {
		return nil, p.configErr
	}
	// Require Grant when using CLIDevAuth directly as Config.Auth.
	if p.grant == "" {
		return nil, errors.New("CLIDevAuth requires Grant when used directly as Config.Auth")
	}
	// Enforce the local-dev-only security gate immediately at Client construction time.
	if !isCLIDevAuthAllowed(bindings.origin) {
		return nil, errors.New("CLIDevAuth is disabled for non-loopback Engine origins unless FUSED_ALLOW_CLI_DEV_AUTH=1 is set")
	}
	grant := p.grant
	binaryPath := p.binaryPath
	return newSingleflightTokenManager(
		bindings.timeout,
		bindings.now,
		func(ctx context.Context) (MintedToken, error) {
			return invokeCLIDevMint(ctx, grant, binaryPath, bindings.origin)
		},
		nil,
	), nil
}

// invokeCLIDevMint executes `fused-cli grant mint <grant> --json` without a shell and parses bounded JSON.
func invokeCLIDevMint(ctx context.Context, grant string, binaryPath string, origin string) (MintedToken, error) {
	var zero MintedToken
	// Re-check the local-dev-only security gate at execution time as defense-in-depth.
	if !isCLIDevAuthAllowed(origin) {
		return zero, newRuntimeError(CodeCLIDevAuthForbidden, 403, false, "")
	}
	validGrant, err := validateCLIArgID(grant, maxGrantLength, "grant")
	// Reject malformed or flag-injecting Grant names before invoking exec.CommandContext.
	if err != nil {
		return zero, err
	}
	// Default empty binaryPath to fused-cli on PATH.
	if binaryPath == "" {
		binaryPath = "fused-cli"
	}
	validBinary, err := validateCLIBinaryPath(binaryPath)
	// Reject malformed or flag-like binary paths before invoking exec.CommandContext.
	if err != nil {
		return zero, err
	}
	args := []string{"grant", "mint", validGrant, "--json"}

	cmdCtx, cancel := context.WithTimeout(ctx, defaultAdapterTimeout)
	defer cancel()
	// Execute fused-cli directly via exec.CommandContext (zero shell interpretation).
	cmd := exec.CommandContext(cmdCtx, validBinary, args...)
	stdoutPipe, err := cmd.StdoutPipe()
	// Fail closed with a sanitized code if stdout piping fails.
	if err != nil {
		return zero, newRuntimeError(CodeCLIDevAuthFailed, 0, false, "")
	}
	// Fail closed if the fused-cli binary cannot be started.
	if err := cmd.Start(); err != nil {
		return zero, newRuntimeError(CodeCLIDevAuthFailed, 0, false, "")
	}
	// Bound stdout consumption strictly to 32 KiB + 1 byte before waiting for exit.
	outBytes, readErr := io.ReadAll(io.LimitReader(stdoutPipe, maxAdapterResponseBytes+1))
	// Abort oversized subprocess output immediately before cmd.Wait() so a full OS pipe buffer never blocks until timeout.
	if len(outBytes) > maxAdapterResponseBytes {
		_ = stdoutPipe.Close()
		cancel()
		_ = cmd.Wait()
		return zero, newRuntimeError(CodeResponseTooLarge, 0, false, "")
	}
	waitErr := cmd.Wait()
	// Attribute caller cancellation/deadline deterministically when ctx ended.
	if ctx.Err() != nil {
		return zero, classifyTransportError(ctx, cmdCtx, ctx.Err())
	}
	// Collapse non-zero CLI exits or pipe errors without leaking stderr text.
	if readErr != nil || waitErr != nil {
		return zero, newRuntimeError(CodeCLIDevAuthFailed, 0, false, "")
	}
	// Enforce strict UTF-8 decoding on CLI JSON output.
	if !utf8.Valid(outBytes) {
		return zero, newRuntimeError(CodeResponseInvalid, 0, false, "")
	}
	obj, ok := decodeStrictJSONObject(outBytes)
	// Require a plain JSON object from `fused-cli grant mint <grant> --json`.
	if !ok {
		return zero, newRuntimeError(CodeResponseInvalid, 0, false, "")
	}
	return parseMintedTokenPayload(obj, 200, true)
}

// attachNarrowingFields validates and serializes optional OIDC narrowing controls onto a wire map.
func attachNarrowingFields(wire map[string]any, narrow *NarrowConfig) error {
	// Omit all narrowing fields when nil so Engine mints the Grant's exact approved scope.
	if narrow == nil {
		return nil
	}
	// Validate optional human-readable token name when provided.
	if narrow.Name != "" {
		validName, err := validateBoundedString(narrow.Name, maxSubstituteNameLength, "token name", false)
		// Reject control-bearing or oversized token names locally.
		if err != nil {
			return err
		}
		wire["name"] = validName
	}
	// Validate optional operation allowlist while preserving explicit non-nil empty slices.
	if narrow.Allow != nil {
		allow, err := validateGrantList(narrow.Allow, "allow operation")
		// Abort narrowing if any operation identifier is invalid.
		if err != nil {
			return err
		}
		wire["allow"] = allow
	}
	// Validate optional per-target version pins map.
	if narrow.VersionPins != nil {
		pins, err := serializeVersionPins(narrow.VersionPins)
		// Reject invalid version pin target/version pairs locally.
		if err != nil {
			return err
		}
		wire["version_pins"] = pins
	}
	// Validate optional event allowlist while preserving explicit `[]string{}` opt-outs on the wire.
	if narrow.Events != nil {
		events, err := validateGrantList(narrow.Events, "event grant")
		// Abort narrowing if any event identifier is invalid.
		if err != nil {
			return err
		}
		wire["events"] = events
	}
	// Validate optional runtime transport planes against Fused's closed set.
	if narrow.Transports != nil {
		transports, err := validateTransports(narrow.Transports)
		// Reject empty or unknown transport lists locally.
		if err != nil {
			return err
		}
		wire["transports"] = transports
	}
	// Validate optional connection bindings list.
	if err := attachSubstituteBindings(wire, narrow.Bindings); err != nil {
		return err
	}
	// Validate optional positive int32 TTL override.
	if narrow.ExpiresIn != nil {
		validIn, err := validatePositiveInt32(*narrow.ExpiresIn, "expiresIn")
		// Reject non-positive or overflowing TTL seconds locally.
		if err != nil {
			return err
		}
		wire["expires_in"] = validIn
	}
	// Validate optional positive int32 per-minute rate ceiling.
	if narrow.RateLimitRPM != nil {
		validRPM, err := validatePositiveInt32(*narrow.RateLimitRPM, "rateLimitRpm")
		// Reject non-positive or overflowing RPM ceilings locally.
		if err != nil {
			return err
		}
		wire["rate_limit_rpm"] = validRPM
	}
	// Validate optional positive int32 concurrency ceiling.
	if narrow.ConcurrencyLimit != nil {
		validConc, err := validatePositiveInt32(*narrow.ConcurrencyLimit, "concurrencyLimit")
		// Reject non-positive or overflowing concurrency ceilings locally.
		if err != nil {
			return err
		}
		wire["concurrency_limit"] = validConc
	}
	return nil
}

// validateActorConfig validates mutually exclusive static ActorToken and dynamic ActorTokenFunc options.
func validateActorConfig(staticToken string, fn func(context.Context) (string, error)) error {
	// Reject specifying both static ActorToken and dynamic ActorTokenFunc simultaneously.
	if staticToken != "" && fn != nil {
		return errors.New("Cannot specify both ActorToken and ActorTokenFunc")
	}
	// Validate static ActorToken printable-ASCII and byte-size bounds upfront.
	if staticToken != "" {
		if _, err := validateAssertionToken(staticToken, "actorToken"); err != nil {
			return err
		}
	}
	return nil
}

// resolveActorToken acquires and validates an optional end-user actor JWT fresh for a single exchange.
func resolveActorToken(ctx context.Context, staticToken string, fn func(context.Context) (string, error)) (string, error) {
	// Return empty when no actor token is configured.
	if staticToken == "" && fn == nil {
		return "", nil
	}
	raw := staticToken
	// Invoke dynamic actor token callback fresh on every exchange attempt.
	if fn != nil {
		var err error
		raw, err = fn(ctx)
		// Sanitize actor callback failures while preserving caller cancellation attribution.
		if err != nil {
			if ctx.Err() != nil {
				return "", classifyTransportError(ctx, ctx, ctx.Err())
			}
			return "", newRuntimeError(CodeOIDCActorTokenInvalid, 0, false, "")
		}
	}
	valid, err := validateAssertionToken(raw, "actorToken")
	// Reject invalid or oversized actor JWTs fail-closed without echoing secret bytes.
	if err != nil {
		return "", newRuntimeError(CodeOIDCActorTokenInvalid, 0, false, "")
	}
	return valid, nil
}

// parseMintedTokenPayload validates a POST /v1/tokens/exchange or fused-cli grant mint JSON payload.
func parseMintedTokenPayload(payload map[string]json.RawMessage, status int, allowLegacyTokenKey bool) (MintedToken, error) {
	var zero MintedToken
	rawToken := readOptionalString(payload, "access_token", "")
	// Permit `token` key only when parsing local `fused-cli grant mint <grant> --json` responses.
	if rawToken == "" && allowLegacyTokenKey {
		rawToken = readOptionalString(payload, "token", "")
	}
	accessToken, err := validateAssertionToken(rawToken, "access_token")
	// Reject empty, oversized, or header-breaking minted access tokens fail-closed.
	if err != nil {
		return zero, newRuntimeError(CodeResponseInvalid, status, false, "")
	}

	tokenType := readOptionalString(payload, "token_type", "")
	// Default omitted token_type to Bearer while still enforcing Bearer when explicitly specified.
	if tokenType == "" {
		tokenType = "Bearer"
	}
	// Enforce Bearer token semantics per RFC 8693 / RFC 6750.
	if !strings.EqualFold(tokenType, "bearer") {
		return zero, newRuntimeError(CodeResponseInvalid, status, false, "")
	}

	expiresAt := readOptionalString(payload, "expires_at", "")
	expiresIn := 0
	// Prefer explicit positive integer expires_in seconds from Engine's exchange envelope.
	if rawExpIn := readOptionalIntPtr(payload, "expires_in", ""); rawExpIn != nil && *rawExpIn >= 1 {
		expiresIn = *rawExpIn
	} else if expiresAt != "" {
		// Fall back to deriving remaining seconds from expires_at when expires_in is omitted.
		if parsedAt, parseErr := time.Parse(time.RFC3339Nano, expiresAt); parseErr == nil {
			derived := int(math.Floor(time.Until(parsedAt).Seconds()))
			// Accept only future expiry timestamps yielding at least 1 second of remaining TTL.
			if derived >= 1 {
				expiresIn = derived
			}
		}
	}
	// Fail closed when neither positive expires_in nor future expires_at is returned.
	if expiresIn < 1 {
		return zero, newRuntimeError(CodeResponseInvalid, status, false, "")
	}

	var grantRev int64
	// Preserve optional monotonic Grant revision number when returned.
	if rawRev := readOptionalIntPtr(payload, "grant_rev", ""); rawRev != nil {
		grantRev = int64(*rawRev)
	}
	canDelegate := false
	// Preserve optional delegation flag when strictly boolean-typed.
	if rawDel := readOptionalBoolPtr(payload, "can_delegate", ""); rawDel != nil {
		canDelegate = *rawDel
	}

	return MintedToken{
		AccessToken:     accessToken,
		IssuedTokenType: readOptionalString(payload, "issued_token_type", ""),
		TokenType:       tokenType,
		ExpiresIn:       expiresIn,
		ExpiresAt:       expiresAt,
		Scope:           readOptionalString(payload, "scope", ""),
		TokenID:         readOptionalString(payload, "token_id", ""),
		GrantID:         readOptionalString(payload, "grant_id", ""),
		GrantRev:        grantRev,
		PrincipalID:     readOptionalString(payload, "principal_id", ""),
		CanDelegate:     canDelegate,
	}, nil
}

// localFileExists reports whether path exists on the local filesystem.
func localFileExists(path string) bool {
	info, err := os.Stat(path)
	// Confirm the target exists as a regular/readable non-directory entry.
	return err == nil && !info.IsDir()
}

// oidcAuthProvider implements TokenProvider and bindableAuthProvider for OIDC workload token exchange.
type oidcAuthProvider struct {
	grant          string
	assertion      AssertionProvider
	actorToken     string
	actorTokenFunc func(ctx context.Context) (string, error)
	narrowWire     map[string]any
	hasNarrow      bool
	audience       string
	configErr      error
}

// OIDC creates an OIDC auto-minting authentication provider for a Fused Execution Grant.
func OIDC(cfg OIDCConfig) TokenProvider {
	p := &oidcAuthProvider{
		assertion:      cfg.Assertion,
		actorToken:     cfg.ActorToken,
		actorTokenFunc: cfg.ActorTokenFunc,
		hasNarrow:      cfg.Narrow != nil,
	}
	validGrant, err := validateBoundedString(cfg.Grant, maxGrantLength, "grant", true)
	// Capture Grant validation errors upfront so New(Config) fails fast.
	if err != nil {
		p.configErr = err
		return p
	}
	p.grant = validGrant
	// Validate optional audience override upfront when supplied.
	if cfg.Audience != "" {
		validAud, err := validateBoundedString(cfg.Audience, maxAudienceLength, "audience", true)
		// Capture invalid audience override errors upfront for New().
		if err != nil {
			p.configErr = err
			return p
		}
		p.audience = validAud
	}
	// Validate mutually exclusive static/dynamic actor token options upfront.
	if err := validateActorConfig(cfg.ActorToken, cfg.ActorTokenFunc); err != nil {
		p.configErr = err
		return p
	}
	// Pre-validate static narrowing options at construction time.
	narrowWire := make(map[string]any)
	if err := attachNarrowingFields(narrowWire, cfg.Narrow); err != nil {
		p.configErr = err
		return p
	}
	p.narrowWire = narrowWire
	return p
}

// String returns a safe label that never prints actor tokens or credentials.
func (p *oidcAuthProvider) String() string {
	return "fused.OIDCProvider{}"
}

// GoString returns a safe label that never prints actor tokens or credentials.
func (p *oidcAuthProvider) GoString() string {
	return "fused.OIDCProvider{}"
}

// Token fails closed if called outside a Client binding where EngineURL and HTTP transport are known.
func (p *oidcAuthProvider) Token(context.Context) (string, error) {
	return "", errors.New("OIDC TokenProvider must be passed to Config.Auth or WithStreamAuth")
}

// autoDetectSource resolves K8s SA -> GitHub Actions -> GCP metadata -> AWS -> optional CLIDevAuth.
func autoDetectSource(
	ctx context.Context,
	grant string,
	audience string,
	allowCLIFallback bool,
	bindings authRuntimeBindings,
) (AssertionProvider, string, *MintedToken, error) {
	// 1. Check Kubernetes projected ServiceAccount token files first (local check).
	if localFileExists(defaultK8sTokenPath) || localFileExists(fallbackK8sTokenPath) {
		return K8sServiceAccount(), "", nil, nil
	}
	// 2. Check GitHub Actions OIDC environment variables next.
	if os.Getenv(actionsTokenURLVar) != "" && os.Getenv(actionsTokenSecretVar) != "" {
		return GitHubActions(WithGitHubHTTPClient(bindings.httpClient)), "", nil, nil
	}
	// 3. Probe GCP instance metadata with a direct proxy-bypass client and tight 250ms timeout.
	gcpProbe := &gcpMetadataAdapter{
		timeout:    autoDetectGCPTimeout,
		httpClient: buildDirectIMDSHTTPClient(),
	}
	if jwtVal, err := gcpProbe.Assertion(ctx, audience); err == nil {
		return GCPMetadata(), jwtVal, nil, nil
	}
	// 4. Check AWS EKS Pod Identity / IRSA token file environment variable.
	if os.Getenv(awsWebIdentityFileEnvVar) != "" {
		return AWSWebIdentity(), "", nil, nil
	}
	// 5. Fall back to local `fused-cli grant mint` ONLY when allowed in dev and no OIDC-only narrowing is requested.
	if allowCLIFallback && isCLIDevAuthAllowed(bindings.origin) {
		minted, err := invokeCLIDevMint(ctx, grant, "fused-cli", bindings.origin)
		// Propagate CLI execution or parsing errors directly when CLI dev fallback fails.
		if err != nil {
			return nil, "", nil, err
		}
		return nil, "", &minted, nil
	}
	return nil, "", nil, newRuntimeError(CodeOIDCUnavailable, 0, false, "")
}

// bind binds this OIDC provider to a Client's normalized origin and HTTP transport callbacks.
func (p *oidcAuthProvider) bind(bindings authRuntimeBindings) (boundAuthSession, error) {
	// Fail fast on upfront configuration errors.
	if p.configErr != nil {
		return nil, p.configErr
	}
	targetAudience := p.audience
	// Default OIDC audience to the normalized Fused Engine origin when unspecified.
	if targetAudience == "" {
		targetAudience = bindings.origin
	}

	// Support `OIDC(OIDCConfig{Grant: ..., Assertion: CLIDevAuth(...)})` directly without double-exchanging.
	if cliAdapter, ok := p.assertion.(*CLIDevAuthProvider); ok {
		// Reject typed-nil *CLIDevAuthProvider pointers fail-closed.
		if cliAdapter == nil {
			return nil, errors.New("Invalid Fused CLIDevAuth assertion provider")
		}
		// Surface upfront CLIDevAuth grant/binaryPath validation errors before binding.
		if cliAdapter.configErr != nil {
			return nil, cliAdapter.configErr
		}
		// Fail closed when CLIDevAuth is combined with Narrow or ActorToken rather than silently dropping them.
		if p.hasNarrow || len(p.narrowWire) > 0 || p.actorToken != "" || p.actorTokenFunc != nil {
			return nil, errors.New("CLIDevAuth does not support Narrow or ActorToken; use an OIDC AssertionProvider instead")
		}
		// Enforce the local-dev-only security gate immediately at bind time.
		if !isCLIDevAuthAllowed(bindings.origin) {
			return nil, errors.New("CLIDevAuth is disabled for non-loopback Engine origins unless FUSED_ALLOW_CLI_DEV_AUTH=1 is set")
		}
		grant := p.grant
		binaryPath := cliAdapter.binaryPath
		return newSingleflightTokenManager(
			bindings.timeout,
			bindings.now,
			func(ctx context.Context) (MintedToken, error) {
				return invokeCLIDevMint(ctx, grant, binaryPath, bindings.origin)
			},
			nil,
		), nil
	}

	var detectMu sync.Mutex
	detectedAssertion := p.assertion
	detectedCLIDev := false

	exchangeOnce := func(
		ctx context.Context,
		exchangeGrant string,
		narrowWire map[string]any,
		staticActor string,
		actorFn func(context.Context) (string, error),
		reqCfg requestConfig,
	) (MintedToken, error) {
		var zero MintedToken
		// Short-circuit immediately when the caller context is already done.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return zero, classifyTransportError(ctx, ctx, ctxErr)
		}

		allowCLIFallback := len(narrowWire) == 0 && staticActor == "" && actorFn == nil
		var subjectToken string

		detectMu.Lock()
		localAssertion := detectedAssertion
		localCLIDev := detectedCLIDev
		detectMu.Unlock()

		// Run auto-detection once on first exchange when no explicit Assertion was configured.
		if localAssertion == nil && !localCLIDev {
			resolved, firstJWT, firstMinted, err := autoDetectSource(
				ctx, exchangeGrant, targetAudience, allowCLIFallback, bindings,
			)
			// Fail closed when no workload identity source could be detected.
			if err != nil {
				return zero, err
			}
			detectMu.Lock()
			// Memoize whether auto-detection chose local CLI dev auth or an OIDC assertion provider.
			if firstMinted != nil {
				detectedCLIDev = true
			} else {
				detectedAssertion = resolved
			}
			detectMu.Unlock()
			// Use local CLI dev mint directly without double-exchanging via POST /v1/tokens/exchange.
			if firstMinted != nil {
				return *firstMinted, nil
			}
			localAssertion = resolved
			subjectToken = firstJWT
		}

		// Continue direct CLI dev minting if auto-detection selected CLI dev auth.
		if localCLIDev {
			// Refuse silent narrowing drop if a caller requests MintToken narrowing under CLI dev fallback.
			if !allowCLIFallback {
				return zero, newRuntimeError(CodeAuthMintUnsupported, 400, false, "")
			}
			return invokeCLIDevMint(ctx, exchangeGrant, "fused-cli", bindings.origin)
		}

		// Fetch a fresh workload OIDC assertion unless GCP auto-detect already retrieved one.
		if subjectToken == "" {
			rawAssertion, err := localAssertion.Assertion(ctx, targetAudience)
			// Sanitize arbitrary adapter errors while preserving cancellation and typed RuntimeErrors.
			if err != nil {
				if ctx.Err() != nil {
					return zero, classifyTransportError(ctx, ctx, ctx.Err())
				}
				var rtErr *RuntimeError
				// Preserve already-sanitized RuntimeErrors emitted by underlying transport guards.
				if errors.As(err, &rtErr) {
					return zero, err
				}
				return zero, newRuntimeError(CodeOIDCAssertionFailed, 0, false, "")
			}
			validSubject, err := validateAssertionToken(rawAssertion, "OIDC assertion")
			// Fail closed if an assertion provider returned malformed or oversized token bytes.
			if err != nil {
				return zero, newRuntimeError(CodeOIDCAssertionInvalid, 0, false, "")
			}
			subjectToken = validSubject
		}

		actorJWT, err := resolveActorToken(ctx, staticActor, actorFn)
		// Abort exchange cleanly if dynamic or static actor token resolution failed.
		if err != nil {
			return zero, err
		}

		wire := make(map[string]any, len(narrowWire)+3)
		wire["grant"] = exchangeGrant
		wire["subject_token"] = subjectToken
		// Omit actor_token on the wire when absent.
		if actorJWT != "" {
			wire["actor_token"] = actorJWT
		}
		for k, v := range narrowWire {
			wire[k] = v
		}
		body, err := json.Marshal(wire)
		// Fail closed without echoing token fields if wire JSON marshaling unexpectedly fails.
		if err != nil {
			return zero, newRuntimeError(CodeRuntimeError, 0, false, "")
		}

		envelope, err := bindings.sendExchange(ctx, body, reqCfg)
		// Propagate sanitized HTTP or transport errors from POST /v1/tokens/exchange directly.
		if err != nil {
			return zero, err
		}
		return parseMintedTokenPayload(envelope.payload, envelope.status, false)
	}

	mintOneOff := func(ctx context.Context, req MintTokenRequest, reqCfg requestConfig) (MintedToken, error) {
		var zero MintedToken
		mintGrant := p.grant
		// Validate explicit Grant override when supplied on MintTokenRequest.
		if req.Grant != "" {
			validGrant, err := validateBoundedString(req.Grant, maxGrantLength, "grant", true)
			// Reject invalid Grant override strings locally before contacting Engine.
			if err != nil {
				return zero, err
			}
			mintGrant = validGrant
		}
		// Validate mutually exclusive actor token overrides on MintTokenRequest.
		if err := validateActorConfig(req.ActorToken, req.ActorTokenFunc); err != nil {
			return zero, err
		}
		mintNarrow := make(map[string]any)
		narrowCfg := &NarrowConfig{
			Name:             req.Name,
			Allow:            req.Allow,
			VersionPins:      req.VersionPins,
			Events:           req.Events,
			Transports:       req.Transports,
			Bindings:         req.Bindings,
			ExpiresIn:        req.ExpiresIn,
			RateLimitRPM:     req.RateLimitRPM,
			ConcurrencyLimit: req.ConcurrencyLimit,
		}
		// Validate all one-off narrowing controls locally before acquiring an assertion.
		if err := attachNarrowingFields(mintNarrow, narrowCfg); err != nil {
			return zero, err
		}

		staticActor := req.ActorToken
		actorFn := req.ActorTokenFunc
		// Inherit provider-level actor token only when the one-off mint request supplies neither static nor dynamic actor.
		if staticActor == "" && actorFn == nil {
			staticActor = p.actorToken
			actorFn = p.actorTokenFunc
		}
		return exchangeOnce(ctx, mintGrant, mintNarrow, staticActor, actorFn, reqCfg)
	}

	return newSingleflightTokenManager(
		bindings.timeout,
		bindings.now,
		func(ctx context.Context) (MintedToken, error) {
			return exchangeOnce(ctx, p.grant, p.narrowWire, p.actorToken, p.actorTokenFunc, requestConfig{})
		},
		mintOneOff,
	), nil
}

// bindTokenProvider binds either a built-in bindable provider (OIDC/CLIDevAuth) or a caller-defined TokenProvider.
func bindTokenProvider(provider TokenProvider, bindings authRuntimeBindings) (boundAuthSession, error) {
	// Reject nil providers cleanly.
	if provider == nil {
		return nil, errors.New("A valid Fused auth provider is required")
	}
	// Use built-in origin-bound singleflight sessions for OIDC and CLIDevAuth.
	if bindable, ok := provider.(bindableAuthProvider); ok {
		return bindable.bind(bindings)
	}
	return &customTokenProviderSession{provider: provider}, nil
}
