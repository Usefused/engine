package fused

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Client validation and transport bounds matching the canonical Fused HTTP runtime contract.
const (
	defaultTimeout             = 30 * time.Second
	maxTimeout                 = 600 * time.Second
	defaultMaxResponseBytes    = 4 * 1024 * 1024
	maxResponseBytesLimit      = 64 * 1024 * 1024
	defaultMaxIdleConns        = 128
	defaultMaxIdleConnsPerHost = 64
	maxIdleConnsPerHostLimit   = 256
	defaultIdleConnTimeout     = 90 * time.Second
	maxInputBytes           = 1024 * 1024
	maxErrorBodyBytes       = 64 * 1024
	maxWaitSeconds          = 30
	maxTokenBytes           = 8192
	maxOperationLength      = 512
	maxSelectorLength       = 512
	maxReturnURLLength      = 2048
	maxErrorMessageLength   = 512
	maxConnectScopes        = 128
	maxResourceInputEntries = 64
	maxIdempotencyKeyLength = 256
	maxExecutionIDLength    = 128
	maxSubstituteNameLength = 256
	maxTimestampLength      = 64
	maxGrantEntries         = 1000
	maxBindings             = 256
	maxInt32                = 2_147_483_647
	maxUint32               = 0xFFFFFFFF
)

var (
	rfc3339TimestampPattern    = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$`)
	defaultPooledTransportOnce sync.Once
	defaultPooledTransport     *http.Transport
)

// Client is a zero-dependency, goroutine-safe HTTP runtime client for Fused Engine.
// It never exposes the bearer Execution Token and never auto-retries ambiguous network failures.
type Client struct {
	origin           string
	token            string
	auth             boundAuthSession
	authProviderRef  TokenProvider
	authBindings     authRuntimeBindings
	timeout          time.Duration
	maxResponseBytes int64
	httpClient       *http.Client
	executions       ExecutionsClient
	tokens           TokensClient
	connect          ConnectClient
}

// ExecutionsClient exposes durable execution inspection and replay operations scoped to the token.
type ExecutionsClient struct {
	client *Client
}

// TokensClient exposes depth-1 substitute token derivation available to delegable root tokens.
type TokensClient struct {
	client *Client
}

// ConnectClient exposes runtime end-user OAuth connect session creation and readiness checks.
type ConnectClient struct {
	client *Client
}

type jsonResponseEnvelope struct {
	status  int
	payload map[string]json.RawMessage
}

// oneShotBody hides bytes.Reader from net/http so Request.GetBody stays nil and Transport never auto-retries POSTs.
type oneShotBody struct {
	io.Reader
}

// New validates Config and constructs an immutable, fail-closed Fused runtime client.
func New(cfg Config) (*Client, error) {
	return newClientWithClock(cfg, time.Now)
}

// newClientWithClock builds a validated Client using an explicit monotonic clock source (time.Now in production).
func newClientWithClock(cfg Config, nowFn func() time.Time) (*Client, error) {
	origin, err := ValidateEngineOrigin(cfg.EngineURL)
	// Reject non-HTTPS remote origins and URL pollution before allocating transport state.
	if err != nil {
		return nil, err
	}
	// Enforce strict mutual exclusion between static Token and dynamic Auth providers.
	if cfg.Token != "" && cfg.Auth != nil {
		return nil, errors.New("Cannot specify both Token and Auth")
	}
	if cfg.Token == "" && cfg.Auth == nil {
		return nil, errors.New("A valid Fused execution token or auth provider is required")
	}
	// Validate static bearer token as bounded printable ASCII without echoing the secret.
	if cfg.Token != "" {
		if err := validateToken(cfg.Token); err != nil {
			return nil, err
		}
	}
	timeout, err := validateTimeout(cfg.Timeout, defaultTimeout)
	// Reject negative or excessively large default deadlines.
	if err != nil {
		return nil, err
	}
	maxBytes, err := validateMaxResponseBytes(cfg.MaxResponseBytes)
	// Reject negative or unbounded memory ceilings upfront.
	if err != nil {
		return nil, err
	}
	// Reject negative or excessive per-host idle connection limits before constructing transport pools.
	if cfg.MaxIdleConnsPerHost < 0 || cfg.MaxIdleConnsPerHost > maxIdleConnsPerHostLimit {
		return nil, errors.New("Invalid Fused max idle connections")
	}

	httpClient := buildFailClosedHTTPClientWithPool(cfg.HTTPClient, cfg.MaxIdleConnsPerHost)
	client := &Client{
		origin:           origin,
		token:            cfg.Token,
		authProviderRef:  cfg.Auth,
		timeout:          timeout,
		maxResponseBytes: maxBytes,
		httpClient:       httpClient,
	}
	client.authBindings = authRuntimeBindings{
		origin:     origin,
		timeout:    timeout,
		httpClient: httpClient,
		sendExchange: func(ctx context.Context, body []byte, reqCfg requestConfig) (jsonResponseEnvelope, error) {
			return client.sendUnauthenticatedJSONRequest(ctx, http.MethodPost, "/v1/tokens/exchange", body, reqCfg)
		},
		now: nowFn,
	}
	// Bind dynamic auth provider upfront so invalid OIDC configs or production CLIDevAuth fail fast.
	if cfg.Auth != nil {
		bound, err := bindTokenProvider(cfg.Auth, client.authBindings)
		if err != nil {
			return nil, err
		}
		client.auth = bound
	}
	client.executions = ExecutionsClient{client: client}
	client.tokens = TokensClient{client: client}
	client.connect = ConnectClient{client: client}
	return client, nil
}

// String returns a safe label so %v/%+v/%s logging never prints the unexported bearer token.
func (c *Client) String() string {
	// Format nil pointers explicitly rather than pretending a valid client exists.
	if c == nil {
		return "(*fused.Client)(nil)"
	}
	return "fused.Client{}"
}

// GoString returns a safe label so %#v formatting never dumps the unexported bearer token field.
func (c *Client) GoString() string {
	// Format nil pointers explicitly rather than pretending a valid client exists.
	if c == nil {
		return "(*fused.Client)(nil)"
	}
	return "fused.Client{}"
}

// CloseIdleConnections closes any idle keep-alive sockets currently held by this client's HTTP transport.
func (c *Client) CloseIdleConnections() {
	// Guard nil clients or uninitialized transports defensively.
	if c == nil || c.httpClient == nil {
		return
	}
	c.httpClient.CloseIdleConnections()
}

// Executions returns the execution inspection and rerun sub-client.
func (c *Client) Executions() *ExecutionsClient {
	// Guard against nil clients so callers receive an explicit error on method invocation rather than a panic.
	if c == nil {
		return &ExecutionsClient{}
	}
	return &c.executions
}

// Tokens returns the depth-1 substitute token derivation sub-client.
func (c *Client) Tokens() *TokensClient {
	// Guard against nil clients so callers receive an explicit error on method invocation rather than a panic.
	if c == nil {
		return &TokensClient{}
	}
	return &c.tokens
}

// Connect returns the runtime end-user OAuth connect session and readiness sub-client.
func (c *Client) Connect() *ConnectClient {
	// Guard against nil clients so callers receive an explicit error on method invocation rather than a panic.
	if c == nil {
		return &ConnectClient{}
	}
	return &c.connect
}

// MintToken mints a one-off narrowed token using the client's OIDC assertion without mutating its cached token.
func (c *Client) MintToken(ctx context.Context, req MintTokenRequest, opts ...RequestOption) (MintedToken, error) {
	var zero MintedToken
	// Guard against nil clients or nil contexts before dispatching any request.
	if err := validateClientAndContext(c, ctx); err != nil {
		return zero, err
	}
	cfg := applyRequestOptions(opts)
	// Surface option validation errors locally.
	if cfg.optionErr != nil {
		return zero, cfg.optionErr
	}
	// Reject one-off OIDC minting on static-token clients fail-closed.
	if c.auth == nil {
		return zero, newRuntimeError(CodeAuthMintUnsupported, 400, false, "")
	}
	return c.auth.mint(ctx, req, cfg)
}

// Call executes a flat-catalog operation via POST /v1/execute and returns the full typed ExecutionReceipt[Out].
func Call[In, Out any](ctx context.Context, c *Client, operation string, input In, opts ...CallOption) (ExecutionReceipt[Out], error) {
	var zero ExecutionReceipt[Out]
	httpStatus, rawReceipt, err := executeRawEnvelope(ctx, c, operation, input, opts...)
	// Propagate validation, transport, or envelope parsing errors directly.
	if err != nil {
		return zero, err
	}
	return convertReceiptOutput[Out](rawReceipt, httpStatus)
}

// GetExecution retrieves an execution receipt by ID and decodes its output payload into Out.
func GetExecution[Out any](ctx context.Context, c *Client, executionID string, opts ...ExecutionGetOption) (ExecutionReceipt[Out], error) {
	var zero ExecutionReceipt[Out]
	httpStatus, rawReceipt, err := getExecutionEnvelope(ctx, c, executionID, opts...)
	// Propagate validation, transport, or envelope parsing errors directly.
	if err != nil {
		return zero, err
	}
	return convertReceiptOutput[Out](rawReceipt, httpStatus)
}

// RerunExecution re-runs an execution by ID and decodes its output payload into Out.
func RerunExecution[Out any](ctx context.Context, c *Client, executionID string, opts ...ExecutionRerunOption) (ExecutionReceipt[Out], error) {
	var zero ExecutionReceipt[Out]
	httpStatus, rawReceipt, err := rerunExecutionEnvelope(ctx, c, executionID, opts...)
	// Propagate validation, transport, or envelope parsing errors directly.
	if err != nil {
		return zero, err
	}
	return convertReceiptOutput[Out](rawReceipt, httpStatus)
}

// CallRaw executes a flat-catalog operation dynamically and returns the full ExecutionReceipt[json.RawMessage].
func (c *Client) CallRaw(ctx context.Context, operation string, input any, opts ...CallOption) (ExecutionReceipt[json.RawMessage], error) {
	_, receipt, err := executeRawEnvelope(ctx, c, operation, input, opts...)
	// Propagate validation, transport, or envelope parsing errors directly.
	if err != nil {
		return ExecutionReceipt[json.RawMessage]{}, err
	}
	return receipt, nil
}

// Catalog fetches the token-filtered flat-catalog operations and webhook events from GET /v1/catalog.
func (c *Client) Catalog(ctx context.Context, opts ...RequestOption) (CatalogResponse, error) {
	var zero CatalogResponse
	// Guard against nil clients or nil contexts before dispatching any request.
	if err := validateClientAndContext(c, ctx); err != nil {
		return zero, err
	}
	cfg := applyRequestOptions(opts)
	// Surface option arity or validation errors locally.
	if cfg.optionErr != nil {
		return zero, cfg.optionErr
	}
	envelope, err := c.sendJSONRequest(ctx, http.MethodGet, "/v1/catalog", nil, nil, cfg)
	// Propagate transport or HTTP errors directly.
	if err != nil {
		return zero, err
	}
	return parseCatalogResponse(envelope.payload, envelope.status)
}

// Get fetches an execution receipt by ID, forwarding an optional read handle header.
func (e *ExecutionsClient) Get(ctx context.Context, executionID string, opts ...ExecutionGetOption) (ExecutionReceipt[json.RawMessage], error) {
	// Guard against nil sub-client receivers cleanly.
	if e == nil {
		return ExecutionReceipt[json.RawMessage]{}, errors.New("Fused client is required")
	}
	_, receipt, err := getExecutionEnvelope(ctx, e.client, executionID, opts...)
	return receipt, err
}

// Rerun re-runs an existing durable execution by ID with optional read handle, idempotency, and Prefer headers.
func (e *ExecutionsClient) Rerun(ctx context.Context, executionID string, opts ...ExecutionRerunOption) (ExecutionReceipt[json.RawMessage], error) {
	// Guard against nil sub-client receivers cleanly.
	if e == nil {
		return ExecutionReceipt[json.RawMessage]{}, errors.New("Fused client is required")
	}
	_, receipt, err := rerunExecutionEnvelope(ctx, e.client, executionID, opts...)
	return receipt, err
}

// CreateSubstitute mints a depth-1 narrowed substitute token from a delegable root Execution Token.
func (t *TokensClient) CreateSubstitute(ctx context.Context, req CreateSubstituteTokenRequest, opts ...RequestOption) (CreateSubstituteTokenResponse, error) {
	var zero CreateSubstituteTokenResponse
	// Guard against nil sub-client receivers cleanly.
	if t == nil {
		return zero, errors.New("Fused client is required")
	}
	// Guard against nil parent clients or nil contexts before validating payloads.
	if err := validateClientAndContext(t.client, ctx); err != nil {
		return zero, err
	}
	cfg := applyRequestOptions(opts)
	// Surface option errors before serialization.
	if cfg.optionErr != nil {
		return zero, cfg.optionErr
	}
	body, err := serializeSubstituteRequest(req)
	// Fail locally on invalid delegation requests before hitting Engine.
	if err != nil {
		return zero, err
	}
	envelope, err := t.client.sendJSONRequest(ctx, http.MethodPost, "/v1/tokens/substitute", body, nil, cfg)
	// Propagate sanitized HTTP or transport errors (including 403 token_delegation_forbidden).
	if err != nil {
		return zero, err
	}
	return parseSubstituteTokenResponse(envelope.payload, envelope.status)
}

// Start creates an end-user OAuth connect session via POST /v1/connect/sessions scoped to the presenting token.
func (cc *ConnectClient) Start(ctx context.Context, req ConnectStartRequest, opts ...RequestOption) (ConnectStartResponse, error) {
	var zero ConnectStartResponse
	// Guard against nil sub-client receivers cleanly.
	if cc == nil {
		return zero, errors.New("Fused client is required")
	}
	// Guard against nil parent clients or nil contexts before validating payloads.
	if err := validateClientAndContext(cc.client, ctx); err != nil {
		return zero, err
	}
	cfg := applyRequestOptions(opts)
	// Surface option errors before serialization.
	if cfg.optionErr != nil {
		return zero, cfg.optionErr
	}
	body, err := serializeConnectStartRequest(req)
	// Reject invalid connect request fields locally before sending.
	if err != nil {
		return zero, err
	}
	envelope, err := cc.client.sendJSONRequest(ctx, http.MethodPost, "/v1/connect/sessions", body, nil, cfg)
	// Propagate transport or HTTP errors directly.
	if err != nil {
		return zero, err
	}
	return parseConnectStartResponse(envelope.payload, envelope.status)
}

// Status checks whether an end-user reference currently has an active OAuth connection via GET /v1/connect/status.
func (cc *ConnectClient) Status(ctx context.Context, req ConnectStatusRequest, opts ...RequestOption) (ConnectStatusResponse, error) {
	var zero ConnectStatusResponse
	// Guard against nil sub-client receivers cleanly.
	if cc == nil {
		return zero, errors.New("Fused client is required")
	}
	// Guard against nil parent clients or nil contexts before building query paths.
	if err := validateClientAndContext(cc.client, ctx); err != nil {
		return zero, err
	}
	cfg := applyRequestOptions(opts)
	// Surface option errors before dispatching.
	if cfg.optionErr != nil {
		return zero, cfg.optionErr
	}
	path, err := buildConnectStatusPath(req)
	// Reject invalid connect status query parameters locally.
	if err != nil {
		return zero, err
	}
	envelope, err := cc.client.sendJSONRequest(ctx, http.MethodGet, path, nil, nil, cfg)
	// Propagate transport or HTTP errors directly.
	if err != nil {
		return zero, err
	}
	return parseConnectStatusResponse(envelope.payload, envelope.status)
}

// newPooledHTTPTransport clones http.DefaultTransport with an explicit per-host idle keep-alive ceiling
// and automatic HTTP/2 over TLS so workloads can tune socket reuse without reimplementing transport defaults.
func newPooledHTTPTransport(maxIdlePerHost int) *http.Transport {
	maxIdleTotal := defaultMaxIdleConns
	// Keep aggregate idle capacity at least twice the per-host cap so high custom ceilings are not clipped.
	if maxIdlePerHost*2 > maxIdleTotal {
		maxIdleTotal = maxIdlePerHost * 2
	}
	// Clone http.DefaultTransport when available so dialer, TLS, and proxy defaults stay intact.
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
		cloned := base.Clone()
		cloned.MaxIdleConns = maxIdleTotal
		cloned.MaxIdleConnsPerHost = maxIdlePerHost
		cloned.IdleConnTimeout = defaultIdleConnTimeout
		cloned.ForceAttemptHTTP2 = true
		return cloned
	}
	return &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		MaxIdleConns:        maxIdleTotal,
		MaxIdleConnsPerHost: maxIdlePerHost,
		IdleConnTimeout:     defaultIdleConnTimeout,
		ForceAttemptHTTP2:   true,
	}
}

// sharedPooledHTTPTransport returns the lazily initialized default pooled http.Transport (64 idle conns/host).
func sharedPooledHTTPTransport() *http.Transport {
	defaultPooledTransportOnce.Do(func() {
		defaultPooledTransport = newPooledHTTPTransport(defaultMaxIdleConnsPerHost)
	})
	return defaultPooledTransport
}

// buildFailClosedHTTPClient clones any custom *http.Client without mutating it and forces fail-closed redirects.
func buildFailClosedHTTPClient(custom *http.Client) *http.Client {
	return buildFailClosedHTTPClientWithPool(custom, 0)
}

// buildFailClosedHTTPClientWithPool builds a fail-closed *http.Client honoring an optional per-host idle pool cap.
func buildFailClosedHTTPClientWithPool(custom *http.Client, maxIdlePerHost int) *http.Client {
	var copied http.Client
	// Preserve caller-provided Transport; otherwise use a custom-sized pool or the shared default pool.
	if custom != nil && custom.Transport != nil {
		copied.Transport = custom.Transport
	} else if maxIdlePerHost > 0 {
		copied.Transport = newPooledHTTPTransport(maxIdlePerHost)
	} else {
		copied.Transport = sharedPooledHTTPTransport()
	}
	// Always block HTTP 3xx redirects so Authorization headers can never be forwarded or downgraded.
	copied.CheckRedirect = func(*http.Request, []*http.Request) error {
		return ErrRedirectRejected
	}
	return &copied
}

// validateClientAndContext guards every entry point against nil Client pointers or nil contexts.
func validateClientAndContext(c *Client, ctx context.Context) error {
	// Reject nil client handles explicitly rather than dereferencing nil.
	if c == nil {
		return errors.New("Fused client is required")
	}
	// Reject nil contexts explicitly before building HTTP requests.
	if ctx == nil {
		return errors.New("Fused context is required")
	}
	return nil
}

// validateToken verifies a bearer Execution Token is bounded printable ASCII suitable for Authorization headers.
func validateToken(token string) error {
	// Reject empty, oversized, or non-printable-ASCII tokens without echoing the secret value.
	if len(token) == 0 || len(token) > maxTokenBytes || !isPrintableASCIIToken(token) {
		return errors.New("A valid Fused execution token is required")
	}
	return nil
}

// validateTimeout checks that a positive duration stays within the 600s safety ceiling.
func validateTimeout(timeout time.Duration, fallback time.Duration) (time.Duration, error) {
	// Apply the fallback duration when unspecified (zero).
	if timeout == 0 {
		return fallback, nil
	}
	// Reject negative or excessive deadlines that would disable timeout protection.
	if timeout < 0 || timeout > maxTimeout {
		return 0, errors.New("Invalid Fused timeout")
	}
	return timeout, nil
}

// validateOverrideTimeout checks an explicit per-request timeout override (disallowing zero).
func validateOverrideTimeout(cfg requestConfig, fallback time.Duration) (time.Duration, error) {
	// Use the client default when the caller did not supply WithTimeout.
	if !cfg.hasTimeout {
		return fallback, nil
	}
	// Reject zero, negative, or oversized per-request timeouts explicitly.
	if cfg.timeout <= 0 || cfg.timeout > maxTimeout {
		return 0, errors.New("Invalid Fused timeout")
	}
	return cfg.timeout, nil
}

// validateMaxResponseBytes validates the response body memory ceiling in bytes.
func validateMaxResponseBytes(limit int64) (int64, error) {
	// Apply the conservative 4 MiB default ceiling when omitted.
	if limit == 0 {
		return defaultMaxResponseBytes, nil
	}
	// Reject negative or excessive memory bounds before making HTTP calls.
	if limit < 0 || limit > maxResponseBytesLimit {
		return 0, errors.New("Invalid Fused response limit")
	}
	return limit, nil
}

// validateHeaderToken validates a bounded printable-ASCII header value (0x21..0x7e).
func validateHeaderToken(value string, maxLength int, label string) (string, error) {
	// Reject empty, oversized, whitespace, control, or non-ASCII header tokens locally.
	if len(value) == 0 || len(value) > maxLength || !isPrintableASCIIToken(value) {
		return "", fmt.Errorf("Invalid Fused %s", label)
	}
	return value, nil
}

// validateBoundedString validates a non-empty bounded UTF-8 string, rejecting control bytes and optional spaces.
func validateBoundedString(value string, maxLength int, label string, forbidWhitespace bool) (string, error) {
	// Require a non-empty valid UTF-8 string within the declared rune/character ceiling.
	if value == "" || !utf8.ValidString(value) || utf8.RuneCountInString(value) > maxLength {
		return "", fmt.Errorf("Invalid Fused %s", label)
	}
	for i := 0; i < len(value); i++ {
		b := value[i]
		// Reject control characters (and space for strict identifiers) across wire boundaries.
		if (forbidWhitespace && (b <= 0x20 || b == 0x7f)) || (!forbidWhitespace && (b <= 0x1f || b == 0x7f)) {
			return "", fmt.Errorf("Invalid Fused %s", label)
		}
	}
	// Reject whitespace-only labels even when inner spaces are permitted.
	if !forbidWhitespace && strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("Invalid Fused %s", label)
	}
	return value, nil
}

// validatePositiveInt32 enforces positive 32-bit integer ceilings for TTL, RPM, and concurrency controls.
func validatePositiveInt32(value int, label string) (int, error) {
	// Reject zero, negative, or overflowing 32-bit values before contacting Engine.
	if value < 1 || value > maxInt32 {
		return 0, fmt.Errorf("Invalid Fused %s", label)
	}
	return value, nil
}

// validateExecutionID checks that a path-bound execution ID matches the bounded safe identifier grammar.
func validateExecutionID(executionID string) (string, error) {
	valid, err := validateBoundedString(executionID, maxExecutionIDLength, "executionID", true)
	// Reject control chars, spaces, or oversized strings upfront.
	if err != nil {
		return "", err
	}
	// Enforce the exact safe identifier grammar used across receipts and sanitized errors.
	if !safeExecutionIDPattern.MatchString(valid) {
		return "", errors.New("Invalid Fused executionID")
	}
	return valid, nil
}

// generateUUIDv4 generates a cryptographically random RFC 4122 version 4 UUID string.
func generateUUIDv4() (string, error) {
	var raw [16]byte
	// Fail closed if OS cryptographic entropy is unavailable rather than emitting predictable keys.
	if _, err := rand.Read(raw[:]); err != nil {
		return "", errors.New("failed to generate Fused idempotency key")
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16]), nil
}

// resolveIdempotencyKey validates or generates the Idempotency-Key header for execute and rerun calls.
func resolveIdempotencyKey(disable bool, hasKey bool, explicitKey string) (string, bool, error) {
	// Explicit opt-out omits the header while rejecting contradictory explicit key options.
	if disable {
		// Prevent silent intent loss when callers combine WithoutIdempotency with WithIdempotencyKey.
		if hasKey {
			return "", false, errors.New("Cannot specify idempotencyKey when idempotency is disabled")
		}
		return "", false, nil
	}
	// Validate caller-supplied idempotency keys as bounded printable-ASCII header tokens.
	if hasKey {
		valid, err := validateHeaderToken(explicitKey, maxIdempotencyKeyLength, "idempotency key")
		// Reject non-ASCII or oversized caller keys before touching the network.
		if err != nil {
			return "", false, err
		}
		return valid, true, nil
	}
	// Auto-generate a unique RFC 4122 UUIDv4 per invocation by default.
	generated, err := generateUUIDv4()
	// Propagate entropy failure rather than sending a predictable key.
	if err != nil {
		return "", false, err
	}
	return generated, true, nil
}

// buildPreferHeader formats the RFC 7240 Prefer header for respond-async and bounded wait budgets.
func buildPreferHeader(async bool, hasWait bool, waitSeconds int) (string, error) {
	parts := make([]string, 0, 2)
	// Include respond-async when callers request non-blocking durable receipts.
	if async {
		parts = append(parts, "respond-async")
	}
	// Validate Engine's 0..30 second bounded wait window locally before transmitting.
	if hasWait {
		// Reject negative or excessive wait budgets that violate Engine's Prefer cap.
		if waitSeconds < 0 || waitSeconds > maxWaitSeconds {
			return "", errors.New("Invalid Fused waitSeconds")
		}
		parts = append(parts, fmt.Sprintf("wait=%d", waitSeconds))
	}
	return strings.Join(parts, ", "), nil
}

// applyRequestOptions collects RequestOption functional options into a requestConfig.
func applyRequestOptions(opts []RequestOption) requestConfig {
	var cfg requestConfig
	for _, opt := range opts {
		// Ignore nil options defensively so optional slices never panic.
		if opt != nil {
			opt.applyRequest(&cfg)
		}
	}
	return cfg
}

// applyCallOptions collects CallOption functional options into a callConfig.
func applyCallOptions(opts []CallOption) callConfig {
	var cfg callConfig
	for _, opt := range opts {
		// Ignore nil options defensively so optional slices never panic.
		if opt != nil {
			opt.applyCall(&cfg)
		}
	}
	return cfg
}

// applyExecutionGetOptions collects ExecutionGetOption functional options into an executionGetConfig.
func applyExecutionGetOptions(opts []ExecutionGetOption) executionGetConfig {
	var cfg executionGetConfig
	for _, opt := range opts {
		// Ignore nil options defensively so optional slices never panic.
		if opt != nil {
			opt.applyExecutionGet(&cfg)
		}
	}
	return cfg
}

// applyExecutionRerunOptions collects ExecutionRerunOption functional options into an executionRerunConfig.
func applyExecutionRerunOptions(opts []ExecutionRerunOption) executionRerunConfig {
	var cfg executionRerunConfig
	for _, opt := range opts {
		// Ignore nil options defensively so optional slices never panic.
		if opt != nil {
			opt.applyExecutionRerun(&cfg)
		}
	}
	return cfg
}

// normalizeExecuteInput serializes operation input to JSON, normalizing nil/typed-nil maps or pointers to `{}`.
func normalizeExecuteInput(input any) ([]byte, error) {
	// Default bare nil input to an empty JSON object for parameterless operations.
	if input == nil {
		return []byte("{}"), nil
	}
	rv := reflect.ValueOf(input)
	// Normalize nil map or nil pointer inputs to `{}` so callers can omit input structs idiomatically.
	if (rv.Kind() == reflect.Ptr || rv.Kind() == reflect.Map) && rv.IsNil() {
		return []byte("{}"), nil
	}
	encoded, err := json.Marshal(input)
	// Reject non-serializable inputs (such as channels, functions, or NaN/Inf floats) locally.
	if err != nil {
		return nil, errors.New("Invalid Fused operation input")
	}
	// Enforce the 1 MiB UTF-8 serialized input payload ceiling before sending over the network.
	if len(encoded) > maxInputBytes {
		return nil, errors.New("Oversized Fused operation input")
	}
	return encoded, nil
}

// serializeSelector validates and converts a Selector into Engine's bounded snake_case wire map.
func serializeSelector(selector *Selector) (map[string]string, error) {
	// Omit selector when unspecified so Engine uses default token bindings.
	if selector == nil {
		return nil, nil
	}
	fields := []struct {
		key    string
		value  string
		maxLen int
	}{
		{"end_user_ref", selector.EndUserRef, maxSelectorLength},
		{"auth_type", selector.AuthType, maxSelectorLength},
		{"auth_name", selector.AuthName, maxSelectorLength},
		{"resource_id", selector.ResourceID, maxSelectorLength},
		{"environment", selector.Environment, maxSelectorLength},
		{"return_url", selector.ReturnURL, maxReturnURLLength},
	}
	wire := make(map[string]string, len(fields))
	for _, field := range fields {
		// Validate each non-empty selector field while ignoring unset fields.
		if field.value == "" {
			continue
		}
		valid, err := validateBoundedString(field.value, field.maxLen, "selector", false)
		// Reject control characters or overly long selector values locally.
		if err != nil {
			return nil, err
		}
		wire[field.key] = valid
	}
	// Omit empty selector objects so Engine treats the call as using default bindings.
	if len(wire) == 0 {
		return nil, nil
	}
	return wire, nil
}

// serializePagination validates and converts Pagination into Engine's bounded snake_case wire map.
func serializePagination(pagination *Pagination) (map[string]int, error) {
	// Omit pagination when unspecified so Engine applies compiled service defaults.
	if pagination == nil {
		return nil, nil
	}
	// Enforce positive 32-bit unsigned page bounds matching Engine limits.
	if pagination.MaxPages < 1 || int64(pagination.MaxPages) > maxUint32 {
		return nil, errors.New("Invalid Fused pagination bound")
	}
	return map[string]int{"max_pages": pagination.MaxPages}, nil
}

// serializeExecuteBody validates and marshals the POST /v1/execute JSON body.
func serializeExecuteBody(operation string, input any, cfg callConfig) ([]byte, error) {
	validOp, err := validateBoundedString(operation, maxOperationLength, "operation", true)
	// Reject malformed or oversized flat-catalog operation identifiers locally.
	if err != nil {
		return nil, err
	}
	encodedInput, err := normalizeExecuteInput(input)
	// Reject unserializable or oversized inputs before transmitting.
	if err != nil {
		return nil, err
	}
	wireSelector, err := serializeSelector(cfg.selector)
	// Reject control characters or oversized selector fields locally.
	if err != nil {
		return nil, err
	}
	wirePagination, err := serializePagination(cfg.pagination)
	// Reject out-of-range pagination ceilings locally.
	if err != nil {
		return nil, err
	}

	payload := struct {
		Operation  string            `json:"operation"`
		Input      json.RawMessage   `json:"input"`
		Selector   map[string]string `json:"selector,omitempty"`
		Pagination map[string]int    `json:"pagination,omitempty"`
	}{
		Operation:  validOp,
		Input:      json.RawMessage(encodedInput),
		Selector:   wireSelector,
		Pagination: wirePagination,
	}
	return json.Marshal(payload)
}

// serializeSubstituteBinding validates and encodes one fixed connection binding to snake_case wire JSON.
func serializeSubstituteBinding(binding SubstituteTokenBinding) (map[string]string, error) {
	service, err := validateBoundedString(binding.Service, maxOperationLength, "binding service", true)
	// Every binding must specify a valid service target slug.
	if err != nil {
		return nil, err
	}
	wire := map[string]string{"service": service}
	hasTarget := false
	targets := [][3]string{
		{"auth_name", binding.AuthName, "binding authName"},
		{"end_user_ref", binding.EndUserRef, "binding endUserRef"},
		{"resource_id", binding.ResourceID, "binding resourceId"},
	}
	for _, field := range targets {
		// Skip unset optional narrowing fields.
		if field[1] == "" {
			continue
		}
		valid, err := validateBoundedString(field[1], maxSelectorLength, field[2], false)
		// Reject control characters or oversized binding target values locally.
		if err != nil {
			return nil, err
		}
		wire[field[0]] = valid
		hasTarget = true
	}
	// Fail closed if no authName, endUserRef, or resourceId was provided to narrow the connection.
	if !hasTarget {
		return nil, errors.New("Invalid Fused substitute token binding")
	}
	return wire, nil
}

// validateGrantList validates a bounded list of operation or webhook event grant strings.
func validateGrantList(values []string, label string) ([]string, error) {
	// Enforce the maximum grant entry ceiling locally.
	if len(values) > maxGrantEntries {
		return nil, fmt.Errorf("Invalid Fused %s", label)
	}
	validated := make([]string, 0, len(values))
	for _, entry := range values {
		valid, err := validateBoundedString(entry, maxOperationLength, label, true)
		// Reject blank, whitespace-containing, or oversized grant entries locally.
		if err != nil {
			return nil, err
		}
		validated = append(validated, valid)
	}
	return validated, nil
}

// isAllowedTransport confirms whether a transport matches runtime, mcp, or webhooks.
func isAllowedTransport(transport RuntimeTransport) bool {
	// Permit only Fused's three canonical runtime transport planes.
	switch transport {
	case TransportRuntime, TransportMCP, TransportWebhooks:
		return true
	default:
		return false
	}
}

// validateTransports validates an explicit non-empty list of runtime transports.
func validateTransports(transports []RuntimeTransport) ([]RuntimeTransport, error) {
	// Reject explicit empty transport lists so tokens never silently disable every plane.
	if len(transports) == 0 {
		return nil, errors.New("Invalid Fused transports")
	}
	validated := make([]RuntimeTransport, 0, len(transports))
	for _, transport := range transports {
		// Reject unrecognized transport literals before contacting Engine.
		if !isAllowedTransport(transport) {
			return nil, errors.New("Invalid Fused transport")
		}
		validated = append(validated, transport)
	}
	return validated, nil
}

// serializeVersionPins validates and encodes per-target version pins (`version_pins`).
func serializeVersionPins(pins map[string]string) (map[string]string, error) {
	// Keep version pin maps bounded locally to match binding ceilings.
	if len(pins) > maxBindings {
		return nil, errors.New("Invalid Fused versionPins")
	}
	wire := make(map[string]string, len(pins))
	for target, version := range pins {
		validTarget, err := validateBoundedString(target, maxOperationLength, "versionPins target", true)
		// Reject malformed or empty version-pin target slugs locally.
		if err != nil {
			return nil, err
		}
		validVersion, err := validateBoundedString(version, maxOperationLength, "versionPins version", true)
		// Reject malformed or empty version strings locally.
		if err != nil {
			return nil, err
		}
		wire[validTarget] = validVersion
	}
	return wire, nil
}

// validateExpiresAt validates a strict RFC 3339 absolute expiration timestamp string.
func validateExpiresAt(raw string) (string, error) {
	valid, err := validateBoundedString(raw, maxTimestampLength, "expiresAt", true)
	// Reject empty, oversized, or whitespace-containing timestamps upfront.
	if err != nil {
		return "", err
	}
	// Require strict RFC 3339 syntax before checking calendar validity.
	if !rfc3339TimestampPattern.MatchString(valid) {
		return "", errors.New("Invalid Fused expiresAt")
	}
	// Verify the timestamp parses as a real calendar instant (e.g. rejecting Feb 30).
	if _, err := time.Parse(time.RFC3339Nano, valid); err != nil {
		return "", errors.New("Invalid Fused expiresAt")
	}
	return valid, nil
}

// attachSubstituteGrants validates and attaches allow, version_pins, events, and transports onto the wire map.
func attachSubstituteGrants(wire map[string]any, req CreateSubstituteTokenRequest) error {
	grantCount := 0
	// Validate allow list while preserving explicit empty `[]string{}` slices on the wire.
	if req.Allow != nil {
		allow, err := validateGrantList(req.Allow, "allow operation")
		// Abort serialization if any operation grant entry fails validation.
		if err != nil {
			return err
		}
		wire["allow"] = allow
		grantCount += len(allow)
	}
	// Include validated per-target version pins when explicitly supplied.
	if req.VersionPins != nil {
		pins, err := serializeVersionPins(req.VersionPins)
		// Reject malformed target/version pin pairs locally.
		if err != nil {
			return err
		}
		wire["version_pins"] = pins
	}
	// Validate event list while preserving explicit empty `[]string{}` opt-outs on the wire.
	if req.Events != nil {
		events, err := validateGrantList(req.Events, "event grant")
		// Abort serialization if any webhook event grant entry fails validation.
		if err != nil {
			return err
		}
		wire["events"] = events
		grantCount += len(events)
	}
	// Match Engine's non-empty grant invariant locally so dead tokens fail immediately.
	if grantCount == 0 {
		return errors.New("Substitute token requires at least one allowed operation or event")
	}
	// Validate transports when explicitly supplied.
	if req.Transports != nil {
		transports, err := validateTransports(req.Transports)
		// Reject empty or unknown transport planes locally.
		if err != nil {
			return err
		}
		wire["transports"] = transports
	}
	return nil
}

// serializeSubstituteRequest validates and encodes CreateSubstituteTokenRequest into Engine's §3.1 JSON.
func serializeSubstituteRequest(req CreateSubstituteTokenRequest) ([]byte, error) {
	// Reject ambiguous expiry controls when callers supply both relative TTL and absolute timestamp.
	if req.ExpiresIn != nil && req.ExpiresAt != "" {
		return nil, errors.New("Cannot specify both expiresIn and expiresAt")
	}
	name, err := validateBoundedString(req.Name, maxSubstituteNameLength, "substitute token name", false)
	// Reject blank, control-bearing, or oversized token names locally.
	if err != nil {
		return nil, err
	}
	wire := map[string]any{"name": name}
	// Validate operation/event grants, version pins, and transport subsets.
	if err := attachSubstituteGrants(wire, req); err != nil {
		return nil, err
	}
	// Validate and map fixed end-user connection bindings when supplied.
	if err := attachSubstituteBindings(wire, req.Bindings); err != nil {
		return nil, err
	}
	// Validate and attach expiry and numeric rate/concurrency controls.
	if err := attachSubstituteLimits(wire, req); err != nil {
		return nil, err
	}
	return json.Marshal(wire)
}

// attachSubstituteBindings validates and appends optional substitute-token bindings to the wire map.
func attachSubstituteBindings(wire map[string]any, bindings []SubstituteTokenBinding) error {
	// Omit bindings when nil so Engine inherits dynamic or parent bindings.
	if bindings == nil {
		return nil
	}
	// Reject oversized binding lists before network dispatch.
	if len(bindings) > maxBindings {
		return errors.New("Invalid Fused substitute token bindings")
	}
	encoded := make([]map[string]string, 0, len(bindings))
	for _, binding := range bindings {
		item, err := serializeSubstituteBinding(binding)
		// Fail closed if any binding omits narrowing targets or has malformed fields.
		if err != nil {
			return err
		}
		encoded = append(encoded, item)
	}
	wire["bindings"] = encoded
	return nil
}

// attachSubstituteLimits validates and appends optional expiry, RPM, and concurrency fields to the wire map.
func attachSubstituteLimits(wire map[string]any, req CreateSubstituteTokenRequest) error {
	// Validate absolute RFC 3339 expiry timestamp when supplied.
	if req.ExpiresAt != "" {
		validAt, err := validateExpiresAt(req.ExpiresAt)
		// Reject malformed or impossible calendar expiry timestamps locally.
		if err != nil {
			return err
		}
		wire["expires_at"] = validAt
	}
	// Validate relative TTL in positive 32-bit seconds when supplied.
	if req.ExpiresIn != nil {
		validIn, err := validatePositiveInt32(*req.ExpiresIn, "expiresIn")
		// Reject non-positive or overflowing TTL seconds locally.
		if err != nil {
			return err
		}
		wire["expires_in"] = validIn
	}
	// Validate optional per-minute rate ceiling when supplied.
	if req.RateLimitRPM != nil {
		validRPM, err := validatePositiveInt32(*req.RateLimitRPM, "rateLimitRpm")
		// Reject non-positive or overflowing RPM ceilings locally.
		if err != nil {
			return err
		}
		wire["rate_limit_rpm"] = validRPM
	}
	// Validate optional concurrency ceiling when supplied.
	if req.ConcurrencyLimit != nil {
		validConc, err := validatePositiveInt32(*req.ConcurrencyLimit, "concurrencyLimit")
		// Reject non-positive or overflowing concurrency ceilings locally.
		if err != nil {
			return err
		}
		wire["concurrency_limit"] = validConc
	}
	return nil
}

// assertJSONContentType rejects non-JSON 2xx Content-Type headers before buffering response bytes.
func assertJSONContentType(resp *http.Response) error {
	header := resp.Header.Get("Content-Type")
	// Tolerate absent Content-Type headers until JSON parsing validates the actual body bytes.
	if header == "" {
		return nil
	}
	mediaType := header
	// Strip optional charset or media parameters after the first semicolon.
	if semiIdx := strings.IndexByte(header, ';'); semiIdx != -1 {
		mediaType = header[:semiIdx]
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	// Restrict structured-syntax JSON suffixes strictly to `application/*+json` with a non-empty subtype.
	isAppStructuredJSON := strings.HasPrefix(mediaType, "application/") &&
		strings.HasSuffix(mediaType, "+json") &&
		len(mediaType) > len("application/+json")
	// Fail closed on HTML proxy pages, SSE streams, or non-application +json types.
	if mediaType != "application/json" && !isAppStructuredJSON {
		return newRuntimeError(CodeResponseNotJSON, resp.StatusCode, false, "")
	}
	return nil
}

// readBoundedResponseBody reads at most maxBytes of valid UTF-8 from resp.Body using Content-Length pre-check and io.LimitReader.
func readBoundedResponseBody(
	callerCtx context.Context,
	reqCtx context.Context,
	resp *http.Response,
	maxBytes int64,
) ([]byte, error) {
	// Fail fast when net/http already decoded a Content-Length exceeding maxBytes.
	if resp.ContentLength > maxBytes {
		return nil, newRuntimeError(CodeResponseTooLarge, resp.StatusCode, false, "")
	}
	// Also pre-check raw Content-Length header when a custom RoundTripper leaves resp.ContentLength unset.
	if clHeader := strings.TrimSpace(resp.Header.Get("Content-Length")); clHeader != "" {
		if declared, err := strconv.ParseInt(clHeader, 10, 64); err == nil && declared > maxBytes {
			return nil, newRuntimeError(CodeResponseTooLarge, resp.StatusCode, false, "")
		}
	}

	// Read at most maxBytes+1 bytes so oversized chunked bodies never buffer unboundedly in RAM.
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	// Map stream interruption to sanitized cancellation, timeout, or network error.
	if err != nil {
		return nil, classifyTransportError(callerCtx, reqCtx, err)
	}
	// Reject any payload exceeding the configured ceiling.
	if int64(len(data)) > maxBytes {
		return nil, newRuntimeError(CodeResponseTooLarge, resp.StatusCode, false, "")
	}
	// Reject invalid UTF-8 bytes explicitly because Go's json.Unmarshal replaces bad UTF-8 silently.
	if !utf8.Valid(data) {
		return nil, newRuntimeError(CodeResponseInvalid, resp.StatusCode, false, "")
	}
	return data, nil
}

// classifyTransportError maps raw net/http or context errors to bounded sanitized RuntimeErrors.
func classifyTransportError(callerCtx context.Context, reqCtx context.Context, err error) *RuntimeError {
	// Attribute caller-initiated cancellation deterministically as non-retryable.
	if callerErr := callerCtx.Err(); callerErr != nil {
		if errors.Is(callerErr, context.DeadlineExceeded) {
			return newRuntimeError(CodeTimeout, 408, true, "")
		}
		return newRuntimeError(CodeCancelled, 0, false, "")
	}
	// Attribute local request timeout expiration to retryable 408 RUNTIME_TIMEOUT.
	if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
		return newRuntimeError(CodeTimeout, 408, true, "")
	}
	var netErr net.Error
	// Classify underlying socket timeout errors as retryable 408 RUNTIME_TIMEOUT.
	if errors.As(err, &netErr) && netErr.Timeout() {
		return newRuntimeError(CodeTimeout, 408, true, "")
	}
	// Collapse all other transport errors to a fixed code so hostnames or proxies never leak.
	return newRuntimeError(CodeNetworkError, 0, true, "")
}

// parseHTTPError converts a non-2xx HTTP response into a bounded, sanitized *RuntimeError.
func parseHTTPError(
	callerCtx context.Context,
	reqCtx context.Context,
	resp *http.Response,
	maxBytes int64,
) *RuntimeError {
	fallbackCode := fmt.Sprintf("HTTP_%d", resp.StatusCode)
	defaultRetryable := defaultRetryableForStatus(resp.StatusCode)
	errorCap := maxBytes
	// Bound error body reads even lower than normal responses to defend against giant error pages.
	if errorCap > maxErrorBodyBytes {
		errorCap = maxErrorBodyBytes
	}
	body, err := readBoundedResponseBody(callerCtx, reqCtx, resp, errorCap)
	// Discard oversized, unreadable, or invalid-UTF-8 error bodies and fall back to status metadata.
	if err != nil {
		return newRuntimeError(fallbackCode, resp.StatusCode, defaultRetryable, "")
	}
	code, retryable, execID := extractErrorMetadata(body, fallbackCode, defaultRetryable)
	return newRuntimeError(code, resp.StatusCode, retryable, execID)
}

// buildJSONRequest constructs a one-shot HTTP request that disables net/http transport auto-retries.
func (c *Client) buildJSONRequest(
	reqCtx context.Context,
	method string,
	path string,
	body []byte,
	bearerToken string,
	extraHeaders map[string]string,
) (*http.Request, error) {
	var bodyReader io.Reader
	// Wrap request bodies in oneShotBody so net/http keeps GetBody == nil and never silently replays Idempotency-Key POSTs on socket drops.
	if body != nil {
		bodyReader = oneShotBody{Reader: bytes.NewReader(body)}
	}
	httpReq, err := http.NewRequestWithContext(reqCtx, method, c.origin+path, bodyReader)
	// Surface unexpected request construction failures without leaking the bearer token.
	if err != nil {
		return nil, newRuntimeError(CodeNetworkError, 0, false, "")
	}
	// Preserve explicit Content-Length while leaving GetBody nil to enforce zero transport-level retries.
	if body != nil {
		httpReq.ContentLength = int64(len(body))
		httpReq.GetBody = nil
	}
	httpReq.Header.Set("Accept", "application/json")
	// Attach Authorization strictly on authenticated runtime requests (omitted on POST /v1/tokens/exchange).
	if bearerToken != "" {
		httpReq.Header.Set("Authorization", "Bearer "+bearerToken)
	}
	// Attach JSON Content-Type only when sending a request body.
	if body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	for k, v := range extraHeaders {
		httpReq.Header.Set(k, v)
	}
	return httpReq, nil
}

// decodeJSONResponse validates status, media type, byte bounds, UTF-8, and JSON object shape on an HTTP response.
func (c *Client) decodeJSONResponse(
	callerCtx context.Context,
	reqCtx context.Context,
	resp *http.Response,
) (jsonResponseEnvelope, error) {
	var zero jsonResponseEnvelope
	// Reject any 3xx redirect returned directly by a custom RoundTripper.
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return zero, newRuntimeError(CodeRedirectRejected, resp.StatusCode, false, "")
	}
	// Translate any non-2xx HTTP status into a bounded sanitized RuntimeError.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return zero, parseHTTPError(callerCtx, reqCtx, resp, c.maxResponseBytes)
	}
	// Verify declared media type before reading response bytes.
	if err := assertJSONContentType(resp); err != nil {
		return zero, err
	}
	rawBody, err := readBoundedResponseBody(callerCtx, reqCtx, resp, c.maxResponseBytes)
	// Propagate bounded read, timeout, cancellation, or UTF-8 decode failures directly.
	if err != nil {
		return zero, err
	}
	obj, ok := decodeStrictJSONObject(rawBody)
	// Engine runtime responses are strictly JSON objects, never primitives, null, or arrays.
	if !ok {
		return zero, newRuntimeError(CodeResponseInvalid, resp.StatusCode, false, "")
	}
	return jsonResponseEnvelope{status: resp.StatusCode, payload: obj}, nil
}

// sendJSONAttempt performs a single bounded JSON HTTP round-trip and closes the response body before returning.
func (c *Client) sendJSONAttempt(
	callerCtx context.Context,
	reqCtx context.Context,
	method string,
	path string,
	body []byte,
	bearerToken string,
	extraHeaders map[string]string,
) (jsonResponseEnvelope, error) {
	var zero jsonResponseEnvelope
	httpReq, err := c.buildJSONRequest(reqCtx, method, path, body, bearerToken, extraHeaders)
	// Abort before dialing if request creation fails.
	if err != nil {
		return zero, err
	}

	resp, err := c.httpClient.Do(httpReq)
	// Always release the response body socket whenever a non-nil response is returned (including CheckRedirect errors).
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	// Translate redirect blocks and transport failures into sanitized RuntimeErrors.
	if err != nil {
		// Preserve the 3xx HTTP status reported on the blocked redirect response when available.
		if errors.Is(err, ErrRedirectRejected) {
			status := 0
			// Guard against transports returning a nil response on redirect error.
			if resp != nil {
				status = resp.StatusCode
			}
			return zero, newRuntimeError(CodeRedirectRejected, status, false, "")
		}
		return zero, classifyTransportError(callerCtx, reqCtx, err)
	}
	return c.decodeJSONResponse(callerCtx, reqCtx, resp)
}

// sendUnauthenticatedJSONRequest executes one unauthenticated JSON request (used by POST /v1/tokens/exchange).
func (c *Client) sendUnauthenticatedJSONRequest(
	ctx context.Context,
	method string,
	path string,
	body []byte,
	reqCfg requestConfig,
) (jsonResponseEnvelope, error) {
	var zero jsonResponseEnvelope
	timeout, err := validateOverrideTimeout(reqCfg, c.timeout)
	// Reject invalid per-request timeout overrides locally.
	if err != nil {
		return zero, err
	}
	// Short-circuit before dialing if the caller's context is already cancelled or expired.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return zero, classifyTransportError(ctx, ctx, ctxErr)
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return c.sendJSONAttempt(ctx, reqCtx, method, path, body, "", nil)
}

// sendJSONRequest executes one bounded authenticated JSON HTTP request against Engine.
// Static tokens execute strictly once; dynamic auth providers perform a bounded 1x 401 token refresh and retry.
func (c *Client) sendJSONRequest(
	ctx context.Context,
	method string,
	path string,
	body []byte,
	extraHeaders map[string]string,
	reqCfg requestConfig,
) (jsonResponseEnvelope, error) {
	var zero jsonResponseEnvelope
	timeout, err := validateOverrideTimeout(reqCfg, c.timeout)
	// Reject invalid per-request timeout overrides locally.
	if err != nil {
		return zero, err
	}
	// Short-circuit before dialing if the caller's context is already cancelled or expired.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return zero, classifyTransportError(ctx, ctx, ctxErr)
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Allow at most 1 retry on HTTP 401 ONLY for dynamic auth providers; static tokens never retry.
	maxAttempts := 1
	if c.auth != nil {
		maxAttempts = 2
	}
	for attempt := 0; attempt < maxAttempts; attempt++ {
		bearerToken := c.token
		// Acquire a proactively refreshed token when dynamic auth is configured.
		if c.auth != nil {
			tok, tokErr := c.auth.Token(reqCtx)
			if tokErr != nil {
				return zero, tokErr
			}
			bearerToken = tok
		}

		envelope, err := c.sendJSONAttempt(ctx, reqCtx, method, path, body, bearerToken, extraHeaders)
		if err == nil {
			return envelope, nil
		}
		var rtErr *RuntimeError
		// Bounded 1x 401 recovery: Engine rejects 401 strictly before execution, so rebuilding one fresh request is safe.
		if c.auth != nil && attempt == 0 && errors.As(err, &rtErr) && rtErr.Status == http.StatusUnauthorized {
			c.auth.invalidate(bearerToken)
			continue
		}
		return zero, err
	}
	return zero, newRuntimeError(CodeRuntimeError, 0, false, "")
}

// executeRawEnvelope validates options, dispatches POST /v1/execute, and parses the raw receipt envelope.
func executeRawEnvelope(
	ctx context.Context,
	c *Client,
	operation string,
	input any,
	opts ...CallOption,
) (int, ExecutionReceipt[json.RawMessage], error) {
	var zero ExecutionReceipt[json.RawMessage]
	// Guard against nil clients or nil contexts before validating options.
	if err := validateClientAndContext(c, ctx); err != nil {
		return 0, zero, err
	}
	cfg := applyCallOptions(opts)
	// Surface option validation errors before dispatching.
	if cfg.optionErr != nil {
		return 0, zero, cfg.optionErr
	}
	body, err := serializeExecuteBody(operation, input, cfg)
	// Fail locally on invalid operation names, inputs, selectors, or pagination limits.
	if err != nil {
		return 0, zero, err
	}
	headers := make(map[string]string, 2)
	idemKey, hasIdem, err := resolveIdempotencyKey(cfg.disableIdempotency, cfg.hasIdempotencyKey, cfg.idempotencyKey)
	// Fail locally on contradictory or non-ASCII idempotency options.
	if err != nil {
		return 0, zero, err
	}
	// Attach Idempotency-Key unless the caller explicitly disabled idempotency.
	if hasIdem {
		headers["Idempotency-Key"] = idemKey
	}
	prefer, err := buildPreferHeader(cfg.async, cfg.hasWaitSeconds, cfg.waitSeconds)
	// Reject out-of-range wait budgets before sending the request.
	if err != nil {
		return 0, zero, err
	}
	// Attach RFC 7240 Prefer header only when async or wait controls are requested.
	if prefer != "" {
		headers["Prefer"] = prefer
	}

	envelope, err := c.sendJSONRequest(ctx, http.MethodPost, "/v1/execute", body, headers, cfg.requestConfig)
	// Propagate sanitized transport or HTTP errors directly.
	if err != nil {
		return 0, zero, err
	}
	receipt, err := parseExecutionReceipt(envelope.payload, envelope.status)
	return envelope.status, receipt, err
}

// escapeExecutionIDPathSegment percent-encodes a validated execution ID as a single URL path segment,
// escaping `:` to `%3A` for parity with JavaScript encodeURIComponent.
func escapeExecutionIDPathSegment(validID string) string {
	return strings.ReplaceAll(url.PathEscape(validID), ":", "%3A")
}

// getExecutionEnvelope validates inputs, dispatches GET /v1/executions/{id}, and parses the receipt envelope.
func getExecutionEnvelope(
	ctx context.Context,
	c *Client,
	executionID string,
	opts ...ExecutionGetOption,
) (int, ExecutionReceipt[json.RawMessage], error) {
	var zero ExecutionReceipt[json.RawMessage]
	// Guard against nil clients or nil contexts before validating route parameters.
	if err := validateClientAndContext(c, ctx); err != nil {
		return 0, zero, err
	}
	cfg := applyExecutionGetOptions(opts)
	// Surface option arity or validation errors locally.
	if cfg.optionErr != nil {
		return 0, zero, cfg.optionErr
	}
	validID, err := validateExecutionID(executionID)
	// Reject unsafe or path-traversing execution IDs before constructing the route path.
	if err != nil {
		return 0, zero, err
	}
	headers := make(map[string]string, 1)
	// Forward optional read handles only after printable-ASCII header validation.
	if cfg.hasReadHandle {
		validHandle, err := validateHeaderToken(cfg.readHandle, maxIdempotencyKeyLength, "readHandle")
		// Reject control chars or non-ASCII read handles locally.
		if err != nil {
			return 0, zero, err
		}
		headers["X-Execution-Read-Handle"] = validHandle
	}
	path := "/v1/executions/" + escapeExecutionIDPathSegment(validID)
	envelope, err := c.sendJSONRequest(ctx, http.MethodGet, path, nil, headers, cfg.requestConfig)
	// Propagate sanitized transport or HTTP errors directly.
	if err != nil {
		return 0, zero, err
	}
	receipt, err := parseExecutionReceipt(envelope.payload, envelope.status)
	return envelope.status, receipt, err
}

// rerunExecutionEnvelope validates inputs, dispatches POST /v1/executions/{id}/rerun, and parses the receipt.
func rerunExecutionEnvelope(
	ctx context.Context,
	c *Client,
	executionID string,
	opts ...ExecutionRerunOption,
) (int, ExecutionReceipt[json.RawMessage], error) {
	var zero ExecutionReceipt[json.RawMessage]
	// Guard against nil clients or nil contexts before validating route parameters.
	if err := validateClientAndContext(c, ctx); err != nil {
		return 0, zero, err
	}
	cfg := applyExecutionRerunOptions(opts)
	// Surface option validation errors before checking route parameters.
	if cfg.optionErr != nil {
		return 0, zero, cfg.optionErr
	}
	validID, err := validateExecutionID(executionID)
	// Reject unsafe or path-traversing execution IDs locally.
	if err != nil {
		return 0, zero, err
	}
	headers := make(map[string]string, 3)
	// Forward optional read handles only after printable-ASCII header validation.
	if cfg.hasReadHandle {
		validHandle, err := validateHeaderToken(cfg.readHandle, maxIdempotencyKeyLength, "readHandle")
		// Reject control chars or non-ASCII read handles locally.
		if err != nil {
			return 0, zero, err
		}
		headers["X-Execution-Read-Handle"] = validHandle
	}
	idemKey, hasIdem, err := resolveIdempotencyKey(cfg.disableIdempotency, cfg.hasIdempotencyKey, cfg.idempotencyKey)
	// Fail locally on contradictory or invalid idempotency controls.
	if err != nil {
		return 0, zero, err
	}
	// Attach Idempotency-Key unless explicitly disabled by the caller.
	if hasIdem {
		headers["Idempotency-Key"] = idemKey
	}
	prefer, err := buildPreferHeader(cfg.async, cfg.hasWaitSeconds, cfg.waitSeconds)
	// Reject invalid waitSeconds bounds before transmitting.
	if err != nil {
		return 0, zero, err
	}
	// Forward RFC 7240 Prefer wait/async headers only when requested.
	if prefer != "" {
		headers["Prefer"] = prefer
	}
	path := "/v1/executions/" + escapeExecutionIDPathSegment(validID) + "/rerun"
	envelope, err := c.sendJSONRequest(ctx, http.MethodPost, path, []byte("{}"), headers, cfg.requestConfig)
	// Propagate sanitized transport or HTTP errors directly.
	if err != nil {
		return 0, zero, err
	}
	receipt, err := parseExecutionReceipt(envelope.payload, envelope.status)
	return envelope.status, receipt, err
}

// lookupRawField reads a raw JSON field preferring camelCase while falling back to snake_case.
func lookupRawField(source map[string]json.RawMessage, camelKey string, snakeKey string) (json.RawMessage, bool) {
	// Prefer camelCase when present in the JSON object.
	if raw, exists := source[camelKey]; exists {
		return raw, true
	}
	// Fall back to snake_case when supplied and present.
	if snakeKey != "" {
		if raw, exists := source[snakeKey]; exists {
			return raw, true
		}
	}
	return nil, false
}

// readOptionalString reads an optional string property accepting camelCase or snake_case keys.
func readOptionalString(source map[string]json.RawMessage, camelKey string, snakeKey string) string {
	raw, exists := lookupRawField(source, camelKey, snakeKey)
	// Return empty string when absent without coercing arbitrary JSON types.
	if !exists {
		return ""
	}
	value, ok := decodeStrictJSONString(raw)
	// Ignore non-string wire values rather than failing optional metadata decoding.
	if !ok {
		return ""
	}
	return value
}

// readOptionalIntPtr reads an optional finite integer JSON number supporting camelCase or snake_case keys.
func readOptionalIntPtr(source map[string]json.RawMessage, camelKey string, snakeKey string) *int {
	raw, exists := lookupRawField(source, camelKey, snakeKey)
	// Leave pointer nil when the optional numeric field is absent.
	if !exists {
		return nil
	}
	trimmed := bytes.TrimSpace(raw)
	// Reject strings, booleans, null, arrays, and objects before parsing numeric JSON tokens.
	if len(trimmed) == 0 || (trimmed[0] != '-' && (trimmed[0] < '0' || trimmed[0] > '9')) {
		return nil
	}
	// Parse exact decimal integers first so 64-bit values never suffer float64 precision loss or overflow.
	if parsedInt, err := strconv.ParseInt(string(trimmed), 10, 0); err == nil {
		v := int(parsedInt)
		return &v
	} else if errors.Is(err, strconv.ErrRange) {
		// Reject out-of-range decimal integers (such as 9223372036854775808) immediately without float fallback.
		return nil
	}

	var floatVal float64
	// Fall back to float64 only for whole-number floats or scientific notation (e.g. `20.0`, `1e2`).
	if err := json.Unmarshal(trimmed, &floatVal); err != nil || math.IsNaN(floatVal) || math.IsInf(floatVal, 0) {
		return nil
	}
	// Exact power-of-two upper exclusive bound (2^63 on 64-bit, 2^31 on 32-bit) prevents float64(math.MaxInt) rounding overflow.
	const maxExactIntFloat = float64(uint64(1) << (strconv.IntSize - 1))
	// Reject fractional numbers and values outside exact Go int representable bounds.
	if math.Trunc(floatVal) != floatVal || floatVal >= maxExactIntFloat || floatVal < -maxExactIntFloat {
		return nil
	}
	v := int(floatVal)
	return &v
}

// readOptionalBoolPtr reads an optional strict JSON boolean supporting camelCase or snake_case keys.
func readOptionalBoolPtr(source map[string]json.RawMessage, camelKey string, snakeKey string) *bool {
	raw, exists := lookupRawField(source, camelKey, snakeKey)
	// Leave pointer nil when the optional boolean field is absent.
	if !exists {
		return nil
	}
	b, ok := decodeStrictJSONBool(raw)
	// Ignore non-boolean values without truthy coercion.
	if !ok {
		return nil
	}
	return &b
}

// readOptionalSchema reads an optional plain JSON Schema object from a catalog descriptor.
func readOptionalSchema(source map[string]json.RawMessage, camelKey string, snakeKey string) map[string]any {
	raw, exists := lookupRawField(source, camelKey, snakeKey)
	// Return nil when no schema was supplied for the descriptor.
	if !exists {
		return nil
	}
	trimmed := bytes.TrimSpace(raw)
	// Accept only plain JSON objects as JSON Schema payloads.
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}
	var schema map[string]any
	// Discard malformed JSON Schema objects rather than panicking.
	if err := json.Unmarshal(trimmed, &schema); err != nil {
		return nil
	}
	return schema
}

// readOptionalStringSlice reads an optional JSON string array, failing closed on null or malformed items.
func readOptionalStringSlice(source map[string]json.RawMessage, key string, status int) ([]string, error) {
	raw, exists := source[key]
	// Absent optional arrays remain nil.
	if !exists {
		return nil, nil
	}
	trimmed := bytes.TrimSpace(raw)
	// Fail closed on null or non-array values (Go json.Unmarshal treats null as valid nil slice otherwise).
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, newRuntimeError(CodeResponseInvalid, status, false, "")
	}
	var items []json.RawMessage
	// Fail closed when the JSON array cannot be unmarshaled cleanly.
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, newRuntimeError(CodeResponseInvalid, status, false, "")
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, ok := decodeStrictJSONString(item)
		// Reject non-string array entries rather than coercing them.
		if !ok {
			return nil, newRuntimeError(CodeResponseInvalid, status, false, "")
		}
		out = append(out, s)
	}
	return out, nil
}

// readOptionalStringMap reads an optional string-to-string JSON object supporting camelCase or snake_case.
func readOptionalStringMap(
	source map[string]json.RawMessage,
	camelKey string,
	snakeKey string,
	status int,
) (map[string]string, error) {
	raw, exists := lookupRawField(source, camelKey, snakeKey)
	// Absent optional maps remain nil.
	if !exists {
		return nil, nil
	}
	trimmed := bytes.TrimSpace(raw)
	// Treat explicit JSON null on optional maps as nil (matching TypeScript parity).
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	obj, ok := decodeStrictJSONObject(trimmed)
	// Reject non-object values such as arrays or primitives.
	if !ok {
		return nil, newRuntimeError(CodeResponseInvalid, status, false, "")
	}
	out := make(map[string]string, len(obj))
	for k, v := range obj {
		s, ok := decodeStrictJSONString(v)
		// Reject non-string values inside version pin maps rather than coercing them.
		if !ok {
			return nil, newRuntimeError(CodeResponseInvalid, status, false, "")
		}
		out[k] = s
	}
	return out, nil
}

// sanitizeReceiptMessage strips ASCII control characters and caps receipt error explanations to bounded length.
func sanitizeReceiptMessage(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		// Replace control bytes with single spaces so receipt messages stay single-line safe.
		if ch < 0x20 || ch == 0x7f {
			b.WriteByte(' ')
		} else {
			b.WriteByte(ch)
		}
	}
	cleaned := strings.TrimSpace(b.String())
	// Enforce bounded length ceiling on human-readable receipt messages.
	if len(cleaned) > maxErrorMessageLength {
		cleaned = cleaned[:maxErrorMessageLength]
	}
	return cleaned
}

// isSafeHTTPURL reports whether candidate is a bounded absolute http:// or https:// URL.
func isSafeHTTPURL(candidate string) bool {
	// Reject empty or excessively long authorization links fail-closed.
	if candidate == "" || len(candidate) > maxReturnURLLength*2 {
		return false
	}
	parsed, err := url.Parse(candidate)
	// Restrict browser authorization links strictly to http and https schemes with a concrete host.
	if err != nil || parsed.Host == "" {
		return false
	}
	scheme := strings.ToLower(parsed.Scheme)
	return scheme == "http" || scheme == "https"
}

// parseReceiptErrorDetail parses and sanitizes an embedded receipt error object with bounded code and message.
func parseReceiptErrorDetail(
	source map[string]json.RawMessage,
	status int,
	executionID string,
) (*ExecutionErrorDetail, error) {
	raw, exists := source["error"]
	// Absent or explicit null error fields indicate no embedded failure detail.
	if !exists || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	errorObj, ok := decodeStrictJSONObject(raw)
	// Fail closed when `error` is not a plain JSON object.
	if !ok {
		return nil, newRuntimeError(CodeResponseInvalid, status, false, executionID)
	}
	code := sanitizeErrorCode(readOptionalString(errorObj, "code", ""), CodeExecutionFailed)
	return &ExecutionErrorDetail{
		Code:      code,
		Message:   sanitizeReceiptMessage(readOptionalString(errorObj, "message", "")),
		Retryable: readOptionalBoolPtr(errorObj, "retryable", ""),
	}, nil
}

// parseActionRequired parses and validates an in-band action_required payload attached to a receipt.
func parseActionRequired(
	source map[string]json.RawMessage,
	status int,
	executionID string,
) (*ExecutionActionRequired, error) {
	raw, exists := source["actionRequired"]
	// Accept Engine's snake_case wire field when camelCase is absent.
	if !exists {
		raw, exists = source["action_required"]
	}
	// Absent or explicit null action_required means no end-user remediation is required.
	if !exists || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	obj, ok := decodeStrictJSONObject(raw)
	// Fail closed when action_required is not a plain JSON object.
	if !ok {
		return nil, newRuntimeError(CodeResponseInvalid, status, false, executionID)
	}
	actionType := readOptionalString(obj, "type", "")
	reason := readOptionalString(obj, "reason", "")
	service := readOptionalString(obj, "service", "")
	authorizeURL := readOptionalString(obj, "authorizeUrl", "authorize_url")
	expiresAt := readOptionalString(obj, "expiresAt", "expires_at")
	// Require complete remediation metadata and an http(s) authorize_url (blocking javascript:/data: links).
	if actionType == "" || reason == "" || service == "" || authorizeURL == "" || expiresAt == "" || !isSafeHTTPURL(authorizeURL) {
		return nil, newRuntimeError(CodeResponseInvalid, status, false, executionID)
	}
	return &ExecutionActionRequired{
		Type:         actionType,
		Reason:       reason,
		Service:      service,
		AuthName:     readOptionalString(obj, "authName", "auth_name"),
		AuthorizeURL: authorizeURL,
		ExpiresAt:    expiresAt,
	}, nil
}

// parseExecutionReceipt validates and normalizes an Engine ExecutionReceipt envelope fail-closed.
func parseExecutionReceipt(payload map[string]json.RawMessage, status int) (ExecutionReceipt[json.RawMessage], error) {
	var zero ExecutionReceipt[json.RawMessage]
	executionID := readOptionalString(payload, "executionId", "execution_id")
	receiptStatus := readOptionalString(payload, "status", "")
	// Every valid Engine receipt must provide a safe bounded execution ID and non-empty status.
	if executionID == "" || !safeExecutionIDPattern.MatchString(executionID) || receiptStatus == "" {
		return zero, newRuntimeError(CodeResponseInvalid, status, false, "")
	}
	statusCode := readOptionalIntPtr(payload, "statusCode", "status_code")
	actionRequired, err := parseActionRequired(payload, status, executionID)
	// Fail closed if the receipt's embedded action_required payload is malformed or unsafe.
	if err != nil {
		return zero, err
	}
	errorDetail, err := parseReceiptErrorDetail(payload, status, executionID)
	// Fail closed if the receipt's embedded error field is malformed.
	if err != nil {
		return zero, err
	}

	// Enforce strict lifecycle status invariants so callers can safely switch on receipt.Status.
	switch receiptStatus {
	case StatusSucceeded, StatusCompleted:
		// Never treat a receipt carrying an error object as successful regardless of status text.
		if errorDetail != nil {
			errStatus := 500
			if statusCode != nil {
				errStatus = *statusCode
			} else if status >= 400 {
				errStatus = status
			}
			retryable := errorDetail.Retryable != nil && *errorDetail.Retryable
			return zero, newRuntimeError(errorDetail.Code, errStatus, retryable, executionID)
		}
	case StatusActionRequired:
		// Action-required receipts must include validated remediation metadata (including a safe authorize_url).
		if actionRequired == nil {
			return zero, newRuntimeError(CodeResponseInvalid, status, false, executionID)
		}
	case StatusQueued, StatusPending, StatusRunning:
		// Non-terminal receipts must not carry contradictory terminal error payloads.
		if errorDetail != nil {
			errStatus := 500
			if statusCode != nil {
				errStatus = *statusCode
			} else if status >= 400 {
				errStatus = status
			}
			retryable := errorDetail.Retryable != nil && *errorDetail.Retryable
			return zero, newRuntimeError(errorDetail.Code, errStatus, retryable, executionID)
		}
	case StatusFailed, StatusCancelled, StatusIndeterminate:
		// Guarantee terminal unsuccessful receipts always carry a bounded ExecutionErrorDetail.
		if errorDetail == nil {
			defaultCode := CodeExecutionFailed
			if receiptStatus == StatusCancelled {
				defaultCode = CodeExecutionCancelled
			} else if receiptStatus == StatusIndeterminate {
				defaultCode = CodeExecutionIndeterminate
			}
			retryableFalse := false
			errorDetail = &ExecutionErrorDetail{Code: defaultCode, Retryable: &retryableFalse}
		}
	default:
		// Fail closed on unrecognized lifecycle states rather than returning an ambiguous receipt.
		return zero, newRuntimeError(CodeResponseInvalid, status, false, executionID)
	}

	receipt := ExecutionReceipt[json.RawMessage]{
		ExecutionID:      executionID,
		Operation:        readOptionalString(payload, "operation", ""),
		Kind:             readOptionalString(payload, "kind", ""),
		Status:           receiptStatus,
		StatusCode:       statusCode,
		ActionRequired:   actionRequired,
		Error:            errorDetail,
		ReadHandle:       readOptionalString(payload, "readHandle", "read_handle"),
		BucketID:         readOptionalString(payload, "bucketId", "bucket_id"),
		TokenID:          readOptionalString(payload, "tokenId", "token_id"),
		AuthConnectionID: readOptionalString(payload, "authConnectionId", "auth_connection_id"),
		IdempotencyKey:   readOptionalString(payload, "idempotencyKey", "idempotency_key"),
		Replayed:         readOptionalBoolPtr(payload, "replayed", ""),
		Attempt:          readOptionalIntPtr(payload, "attempt", ""),
		CreatedAt:        readOptionalString(payload, "createdAt", "created_at"),
		CompletedAt:      readOptionalString(payload, "completedAt", "completed_at"),
	}
	// Preserve explicit output bytes (including falsy false, 0, "", or null) whenever `output` is present.
	if rawOutput, exists := payload["output"]; exists {
		receipt.Output = append(json.RawMessage(nil), bytes.TrimSpace(rawOutput)...)
		receipt.HasOutput = true
	}
	// Preserve string parentTokenId for substitute tokens while leaving root token nulls as nil.
	if parentID := readOptionalString(payload, "parentTokenId", "parent_token_id"); parentID != "" {
		receipt.ParentTokenID = &parentID
	}
	return receipt, nil
}

// serializeConnectStartRequest validates and marshals POST /v1/connect/sessions into snake_case wire JSON.
func serializeConnectStartRequest(req ConnectStartRequest) ([]byte, error) {
	service, err := validateBoundedString(req.Service, maxOperationLength, "connect service", true)
	// Require a bounded, whitespace-free target service identifier.
	if err != nil {
		return nil, err
	}
	endUserRef, err := validateBoundedString(req.EndUserRef, maxSelectorLength, "connect end_user_ref", false)
	// Require a bounded end_user_ref value.
	if err != nil {
		return nil, err
	}
	wire := map[string]any{
		"service":      service,
		"end_user_ref": endUserRef,
	}
	// Forward optional auth_type when supplied.
	if req.AuthType != "" {
		valid, err := validateBoundedString(req.AuthType, maxSelectorLength, "connect auth_type", false)
		if err != nil {
			return nil, err
		}
		wire["auth_type"] = valid
	}
	// Forward optional auth_name when disambiguating multi-auth services.
	if req.AuthName != "" {
		valid, err := validateBoundedString(req.AuthName, maxSelectorLength, "connect auth_name", false)
		if err != nil {
			return nil, err
		}
		wire["auth_name"] = valid
	}
	// Forward optional browser return_url up to 2048 bytes.
	if req.ReturnURL != "" {
		valid, err := validateBoundedString(req.ReturnURL, maxReturnURLLength, "connect return_url", false)
		if err != nil {
			return nil, err
		}
		wire["return_url"] = valid
	}
	// Validate optional OAuth scopes list locally before hitting Engine.
	if len(req.Scopes) > 0 {
		if len(req.Scopes) > maxConnectScopes {
			return nil, errors.New("Invalid Fused connect scopes")
		}
		scopes := make([]string, 0, len(req.Scopes))
		for _, scope := range req.Scopes {
			valid, err := validateBoundedString(scope, maxSelectorLength, "connect scope", false)
			if err != nil {
				return nil, err
			}
			scopes = append(scopes, valid)
		}
		wire["scopes"] = scopes
	}
	// Validate optional resource_input map locally before hitting Engine.
	if len(req.ResourceInput) > 0 {
		if len(req.ResourceInput) > maxResourceInputEntries {
			return nil, errors.New("Invalid Fused connect resource_input")
		}
		cleanInput := make(map[string]string, len(req.ResourceInput))
		for k, v := range req.ResourceInput {
			validKey, err := validateBoundedString(k, maxSelectorLength, "connect resource_input key", false)
			if err != nil {
				return nil, err
			}
			validVal, err := validateBoundedString(v, maxSelectorLength, "connect resource_input value", false)
			if err != nil {
				return nil, err
			}
			cleanInput[validKey] = validVal
		}
		wire["resource_input"] = cleanInput
	}
	return json.Marshal(wire)
}

// parseConnectStartResponse validates a POST /v1/connect/sessions response payload.
func parseConnectStartResponse(payload map[string]json.RawMessage, status int) (ConnectStartResponse, error) {
	var zero ConnectStartResponse
	service := readOptionalString(payload, "service", "")
	authorizeURL := readOptionalString(payload, "authorizeUrl", "authorize_url")
	expiresAt := readOptionalString(payload, "expiresAt", "expires_at")
	// Every valid connect start response must include service, a safe http(s) authorize_url, and expires_at.
	if service == "" || authorizeURL == "" || expiresAt == "" || !isSafeHTTPURL(authorizeURL) {
		return zero, newRuntimeError(CodeResponseInvalid, status, false, "")
	}
	return ConnectStartResponse{
		Service:      service,
		AuthName:     readOptionalString(payload, "authName", "auth_name"),
		AuthorizeURL: authorizeURL,
		ExpiresAt:    expiresAt,
	}, nil
}

// buildConnectStatusPath validates parameters and builds the GET /v1/connect/status query path.
func buildConnectStatusPath(req ConnectStatusRequest) (string, error) {
	service, err := validateBoundedString(req.Service, maxOperationLength, "connect service", true)
	if err != nil {
		return "", err
	}
	endUserRef, err := validateBoundedString(req.EndUserRef, maxSelectorLength, "connect end_user_ref", false)
	if err != nil {
		return "", err
	}
	params := url.Values{}
	params.Set("service", service)
	params.Set("end_user_ref", endUserRef)
	// Include optional auth_name filter when inspecting one specific auth scheme.
	if req.AuthName != "" {
		validAuth, err := validateBoundedString(req.AuthName, maxSelectorLength, "connect auth_name", false)
		if err != nil {
			return "", err
		}
		params.Set("auth_name", validAuth)
	}
	return "/v1/connect/status?" + params.Encode(), nil
}

// parseConnectStatusResponse validates a GET /v1/connect/status response payload.
func parseConnectStatusResponse(payload map[string]json.RawMessage, status int) (ConnectStatusResponse, error) {
	var zero ConnectStatusResponse
	service := readOptionalString(payload, "service", "")
	endUserRef := readOptionalString(payload, "endUserRef", "end_user_ref")
	connected := readOptionalBoolPtr(payload, "connected", "")
	connStatus := readOptionalString(payload, "status", "")
	// Every valid connect status response must carry service, end_user_ref, boolean connected, and status string.
	if service == "" || endUserRef == "" || connected == nil || connStatus == "" {
		return zero, newRuntimeError(CodeResponseInvalid, status, false, "")
	}
	return ConnectStatusResponse{
		Service:    service,
		EndUserRef: endUserRef,
		Connected:  *connected,
		Status:     connStatus,
		AuthName:   readOptionalString(payload, "authName", "auth_name"),
	}, nil
}

// decodeOutputInto unmarshals validated receipt output bytes into the caller's target type Out.
func decodeOutputInto[Out any](
	rawOutput json.RawMessage,
	hasOutput bool,
	httpStatus int,
	executionID string,
) (Out, error) {
	var out Out
	// Return zero value of Out cleanly when Engine succeeded without an output field.
	if !hasOutput {
		return out, nil
	}
	// Fail closed with RUNTIME_RESPONSE_INVALID if output JSON cannot decode into Out.
	if err := json.Unmarshal(rawOutput, &out); err != nil {
		return out, newRuntimeError(CodeResponseInvalid, httpStatus, false, executionID)
	}
	return out, nil
}

// convertReceiptOutput transforms a raw ExecutionReceipt[json.RawMessage] into ExecutionReceipt[Out].
func convertReceiptOutput[Out any](
	raw ExecutionReceipt[json.RawMessage],
	httpStatus int,
) (ExecutionReceipt[Out], error) {
	decodedOut, err := decodeOutputInto[Out](raw.Output, raw.HasOutput, httpStatus, raw.ExecutionID)
	// Fail closed when raw output bytes cannot decode into the caller's target Go type.
	if err != nil {
		return ExecutionReceipt[Out]{}, err
	}
	return ExecutionReceipt[Out]{
		ExecutionID:      raw.ExecutionID,
		Operation:        raw.Operation,
		Kind:             raw.Kind,
		Status:           raw.Status,
		StatusCode:       raw.StatusCode,
		Output:           decodedOut,
		HasOutput:        raw.HasOutput,
		ActionRequired:   raw.ActionRequired,
		Error:            raw.Error,
		ReadHandle:       raw.ReadHandle,
		BucketID:         raw.BucketID,
		TokenID:          raw.TokenID,
		ParentTokenID:    raw.ParentTokenID,
		AuthConnectionID: raw.AuthConnectionID,
		IdempotencyKey:   raw.IdempotencyKey,
		Replayed:         raw.Replayed,
		Attempt:          raw.Attempt,
		CreatedAt:        raw.CreatedAt,
		CompletedAt:      raw.CompletedAt,
	}, nil
}

// parseCatalogOperation validates one catalog operation descriptor.
func parseCatalogOperation(raw json.RawMessage, status int) (CatalogOperationDescriptor, error) {
	var zero CatalogOperationDescriptor
	obj, ok := decodeStrictJSONObject(raw)
	// Reject non-object items inside the catalog operations array.
	if !ok {
		return zero, newRuntimeError(CodeResponseInvalid, status, false, "")
	}
	operation := readOptionalString(obj, "operation", "")
	kind := readOptionalString(obj, "kind", "")
	// Every catalog operation must declare its flat key and target kind.
	if operation == "" || kind == "" {
		return zero, newRuntimeError(CodeResponseInvalid, status, false, "")
	}
	return CatalogOperationDescriptor{
		Operation:     operation,
		Kind:          kind,
		Target:        readOptionalString(obj, "target", ""),
		Version:       readOptionalString(obj, "version", ""),
		Description:   readOptionalString(obj, "description", ""),
		Idempotency:   readOptionalString(obj, "idempotency", ""),
		InputSchema:   readOptionalSchema(obj, "inputSchema", "input_schema"),
		OutputSchema:  readOptionalSchema(obj, "outputSchema", "output_schema"),
		InputOptional: readOptionalBoolPtr(obj, "inputOptional", "input_optional"),
	}, nil
}

// parseCatalogEvent validates one catalog webhook event descriptor.
func parseCatalogEvent(raw json.RawMessage, status int) (CatalogEventDescriptor, error) {
	var zero CatalogEventDescriptor
	obj, ok := decodeStrictJSONObject(raw)
	// Reject non-object items inside the catalog events array.
	if !ok {
		return zero, newRuntimeError(CodeResponseInvalid, status, false, "")
	}
	event := readOptionalString(obj, "event", "")
	// Every catalog event must declare its flat event identifier.
	if event == "" {
		return zero, newRuntimeError(CodeResponseInvalid, status, false, "")
	}
	return CatalogEventDescriptor{
		Event:         event,
		Service:       readOptionalString(obj, "service", ""),
		WebhookName:   readOptionalString(obj, "webhookName", "webhook_name"),
		Description:   readOptionalString(obj, "description", ""),
		PayloadSchema: readOptionalSchema(obj, "payloadSchema", "payload_schema"),
	}, nil
}

// parseCatalogResponse validates and normalizes a GET /v1/catalog payload.
func parseCatalogResponse(payload map[string]json.RawMessage, status int) (CatalogResponse, error) {
	var zero CatalogResponse
	rawOps, exists := payload["operations"]
	// Require an explicit operations array so non-catalog objects fail closed.
	if !exists || len(bytes.TrimSpace(rawOps)) == 0 || bytes.TrimSpace(rawOps)[0] != '[' {
		return zero, newRuntimeError(CodeResponseInvalid, status, false, "")
	}
	var opItems []json.RawMessage
	// Fail closed if the operations JSON array fails to decode.
	if err := json.Unmarshal(rawOps, &opItems); err != nil {
		return zero, newRuntimeError(CodeResponseInvalid, status, false, "")
	}

	operations := make([]CatalogOperationDescriptor, 0, len(opItems))
	for _, item := range opItems {
		parsedOp, err := parseCatalogOperation(item, status)
		// Abort catalog parsing on any malformed operation descriptor.
		if err != nil {
			return zero, err
		}
		operations = append(operations, parsedOp)
	}

	events, err := parseCatalogEvents(payload, status)
	// Abort catalog parsing on any malformed event descriptor.
	if err != nil {
		return zero, err
	}
	transports, err := parseOptionalTransports(payload, status)
	// Abort catalog parsing on unknown or non-string transport entries.
	if err != nil {
		return zero, err
	}

	return CatalogResponse{
		SchemaVersion: readOptionalString(payload, "schemaVersion", "schema_version"),
		Operations:    operations,
		Events:        events,
		Transports:    transports,
	}, nil
}

// parseCatalogEvents decodes the optional events array in GET /v1/catalog, failing closed on non-arrays.
func parseCatalogEvents(payload map[string]json.RawMessage, status int) ([]CatalogEventDescriptor, error) {
	rawEvents, exists := payload["events"]
	// Treat omitted events as an empty slice while rejecting null or non-array values.
	if !exists {
		return []CatalogEventDescriptor{}, nil
	}
	trimmed := bytes.TrimSpace(rawEvents)
	// Reject explicit null or non-array events payloads.
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, newRuntimeError(CodeResponseInvalid, status, false, "")
	}
	var eventItems []json.RawMessage
	// Fail closed if the events array cannot decode cleanly.
	if err := json.Unmarshal(trimmed, &eventItems); err != nil {
		return nil, newRuntimeError(CodeResponseInvalid, status, false, "")
	}
	events := make([]CatalogEventDescriptor, 0, len(eventItems))
	for _, item := range eventItems {
		parsedEvent, err := parseCatalogEvent(item, status)
		// Reject the entire catalog if any event descriptor is invalid.
		if err != nil {
			return nil, err
		}
		events = append(events, parsedEvent)
	}
	return events, nil
}

// parseOptionalTransports validates an optional transports string slice against Fused's allowed planes.
func parseOptionalTransports(payload map[string]json.RawMessage, status int) ([]RuntimeTransport, error) {
	rawList, err := readOptionalStringSlice(payload, "transports", status)
	// Propagate malformed array errors or return nil when transports is omitted.
	if err != nil || rawList == nil {
		return nil, err
	}
	transports := make([]RuntimeTransport, 0, len(rawList))
	for _, entry := range rawList {
		t := RuntimeTransport(entry)
		// Fail closed when a server returns unrecognized transport strings.
		if !isAllowedTransport(t) {
			return nil, newRuntimeError(CodeResponseInvalid, status, false, "")
		}
		transports = append(transports, t)
	}
	return transports, nil
}

// parseSubstituteTokenResponse parses POST /v1/tokens/substitute responses and enforces depth-1 can_delegate=false.
func parseSubstituteTokenResponse(
	payload map[string]json.RawMessage,
	status int,
) (CreateSubstituteTokenResponse, error) {
	var zero CreateSubstituteTokenResponse
	token := readOptionalString(payload, "token", "")
	// Accept tokenId/token_id or Engine's canonical ExecutionTokenResponse `id` field.
	tokenID := readOptionalString(payload, "tokenId", "token_id")
	// Fall back to canonical `id` when explicit tokenId/token_id keys are omitted.
	if tokenID == "" {
		tokenID = readOptionalString(payload, "id", "")
	}
	parentTokenID := readOptionalString(payload, "parentTokenId", "parent_token_id")
	// Every minted substitute token must return its secret, durable ID, and parent lineage ID.
	if token == "" || tokenID == "" || parentTokenID == "" {
		return zero, newRuntimeError(CodeResponseInvalid, status, false, "")
	}
	// Depth-1 invariant: fail closed if either canDelegate or can_delegate is present and not strictly boolean false.
	for _, key := range []string{"canDelegate", "can_delegate"} {
		if raw, exists := payload[key]; exists && !bytes.Equal(bytes.TrimSpace(raw), []byte("false")) {
			return zero, newRuntimeError(CodeResponseInvalid, status, false, "")
		}
	}

	allow, err := readOptionalStringSlice(payload, "allow", status)
	// Reject malformed allow arrays in substitute token responses.
	if err != nil {
		return zero, err
	}
	versionPins, err := readOptionalStringMap(payload, "versionPins", "version_pins", status)
	// Reject malformed version_pins maps in substitute token responses.
	if err != nil {
		return zero, err
	}
	events, err := readOptionalStringSlice(payload, "events", status)
	// Reject malformed events arrays in substitute token responses.
	if err != nil {
		return zero, err
	}
	transports, err := parseOptionalTransports(payload, status)
	// Reject unrecognized or non-string transport entries in substitute token responses.
	if err != nil {
		return zero, err
	}

	return CreateSubstituteTokenResponse{
		Token:            token,
		TokenID:          tokenID,
		ParentTokenID:    parentTokenID,
		Name:             readOptionalString(payload, "name", ""),
		Allow:            allow,
		VersionPins:      versionPins,
		Events:           events,
		Transports:       transports,
		ExpiresAt:        readOptionalString(payload, "expiresAt", "expires_at"),
		RateLimitRPM:     readOptionalIntPtr(payload, "rateLimitRpm", "rate_limit_rpm"),
		ConcurrencyLimit: readOptionalIntPtr(payload, "concurrencyLimit", "concurrency_limit"),
		CanDelegate:      false,
	}, nil
}
