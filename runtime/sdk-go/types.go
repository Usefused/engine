package fused

import (
	"errors"
	"fmt"
	"net/http"
	"time"
)

// redactSecret masks any non-empty sensitive credential or read handle during formatted output.
func redactSecret(value string) string {
	// Return an empty string when unset so formatting distinguishes absent from redacted secrets.
	if value == "" {
		return ""
	}
	return "[REDACTED]"
}

// RuntimeTransport identifies one of Fused's three supported runtime transport planes.
type RuntimeTransport string

const (
	TransportRuntime  RuntimeTransport = "runtime"
	TransportMCP      RuntimeTransport = "mcp"
	TransportWebhooks RuntimeTransport = "webhooks"
)

// Config configures a zero-dependency Fused Engine HTTP runtime client.
type Config struct {
	// EngineURL is the Fused Engine HTTP(S) origin. HTTPS is required except for explicit 127.x.x.x and ::1 IPs.
	EngineURL string
	// Token is the static workspace Execution Token sent via Authorization: Bearer <token> (mutually exclusive with Auth).
	Token string
	// Auth supplies dynamic token acquisition such as OIDC(...) or CLIDevAuth(...) (mutually exclusive with Token).
	Auth TokenProvider
	// Timeout sets the default per-request deadline (1ns..600s; defaults to 30s when zero).
	Timeout time.Duration
	// MaxResponseBytes bounds response body reads (1..64 MiB; defaults to 4 MiB when zero).
	MaxResponseBytes int64
	// MaxIdleConnsPerHost bounds idle keep-alive connections kept per Engine host (1..256; defaults to 64 when zero; ignored when HTTPClient.Transport is set).
	MaxIdleConnsPerHost int
	// HTTPClient optionally supplies custom transport settings; CheckRedirect is always overridden fail-closed.
	HTTPClient *http.Client
}

// authStatusLabel returns a secret-free summary label for Config.Auth formatting.
func authStatusLabel(provider TokenProvider) string {
	// Avoid calling fmt on arbitrary TokenProvider implementations that might contain credential fields.
	if provider == nil {
		return "<nil>"
	}
	return "<configured>"
}

// String redacts Config.Token and Config.Auth so %v/%+v/%s formatting never leaks bearer credentials into logs.
func (c Config) String() string {
	return fmt.Sprintf(
		"fused.Config{EngineURL:%q, Token:%q, Auth:%s, Timeout:%s, MaxResponseBytes:%d}",
		c.EngineURL,
		redactSecret(c.Token),
		authStatusLabel(c.Auth),
		c.Timeout,
		c.MaxResponseBytes,
	)
}

// GoString redacts Config.Token and Config.Auth so %#v formatting never leaks bearer credentials into debug output.
func (c Config) GoString() string {
	return fmt.Sprintf(
		"fused.Config{EngineURL:%q, Token:%q, Auth:%s, Timeout:%d, MaxResponseBytes:%d}",
		c.EngineURL,
		redactSecret(c.Token),
		authStatusLabel(c.Auth),
		c.Timeout,
		c.MaxResponseBytes,
	)
}

// Selector carries non-secret connection routing selectors evaluated inside the token's bound scope.
type Selector struct {
	EndUserRef  string
	AuthType    string
	AuthName    string
	ResourceID  string
	Environment string
	// ReturnURL specifies an optional browser return URL when Engine generates an in-band OAuth connect link.
	ReturnURL string
}

// Pagination carries a provider-neutral page ceiling forwarded to Engine's policy-bounded paginator.
type Pagination struct {
	MaxPages int
}

// Canonical execution lifecycle status strings returned on ExecutionReceipt.Status.
const (
	StatusCompleted      = "completed"
	StatusSucceeded      = "succeeded"
	StatusActionRequired = "action_required"
	StatusPending        = "pending"
	StatusQueued         = "queued"
	StatusRunning        = "running"
	StatusFailed         = "failed"
	StatusCancelled      = "cancelled"
	StatusIndeterminate  = "indeterminate"
)

// ExecutionErrorDetail holds the bounded, sanitized error metadata attached to a failed or action_required receipt.
type ExecutionErrorDetail struct {
	Code      string
	Message   string
	Retryable *bool
}

// ExecutionActionRequired carries actionable end-user remediation metadata (such as an in-band OAuth link).
type ExecutionActionRequired struct {
	Type         string
	Reason       string
	Service      string
	AuthName     string
	AuthorizeURL string
	ExpiresAt    string
}

// ExecutionReceipt is the durable execution envelope returned by Call, CallRaw, Executions().Get, and Executions().Rerun.
type ExecutionReceipt[T any] struct {
	ExecutionID      string
	Operation        string
	Kind             string
	Status           string
	StatusCode       *int
	Output           T
	HasOutput        bool
	ActionRequired   *ExecutionActionRequired
	Error            *ExecutionErrorDetail
	ReadHandle       string
	BucketID         string
	TokenID          string
	ParentTokenID    *string
	AuthConnectionID string
	IdempotencyKey   string
	Replayed         *bool
	Attempt          *int
	CreatedAt        string
	CompletedAt      string
}

// ConnectStartRequest requests an end-user OAuth connect session via POST /v1/connect/sessions.
type ConnectStartRequest struct {
	Service       string
	EndUserRef    string
	AuthType      string
	AuthName      string
	ReturnURL     string
	Scopes        []string
	ResourceInput map[string]string
}

// ConnectStartResponse is returned by POST /v1/connect/sessions with a one-time browser authorization URL.
type ConnectStartResponse struct {
	Service      string
	AuthName     string
	AuthorizeURL string
	ExpiresAt    string
}

// ConnectStatusRequest queries end-user OAuth readiness via GET /v1/connect/status.
type ConnectStatusRequest struct {
	Service    string
	EndUserRef string
	AuthName   string
}

// ConnectStatusResponse is returned by GET /v1/connect/status.
type ConnectStatusResponse struct {
	Service    string
	EndUserRef string
	Connected  bool
	Status     string
	AuthName   string
}

// String redacts ReadHandle so %v/%+v/%s formatting never leaks caller-held receipt handles into logs.
func (r ExecutionReceipt[T]) String() string {
	return fmt.Sprintf(
		"fused.ExecutionReceipt{ExecutionID:%q, Operation:%q, Kind:%q, Status:%q, ReadHandle:%q, BucketID:%q, TokenID:%q}",
		r.ExecutionID,
		r.Operation,
		r.Kind,
		r.Status,
		redactSecret(r.ReadHandle),
		r.BucketID,
		r.TokenID,
	)
}

// GoString redacts ReadHandle so %#v formatting never leaks caller-held receipt handles into debug logs.
func (r ExecutionReceipt[T]) GoString() string {
	return r.String()
}

// CatalogOperationDescriptor describes one flat-catalog operation visible to the presenting Execution Token.
type CatalogOperationDescriptor struct {
	Operation     string
	Kind          string
	Target        string
	Version       string
	Description   string
	Idempotency   string
	InputSchema   map[string]any
	OutputSchema  map[string]any
	InputOptional *bool
}

// CatalogEventDescriptor describes one inbound webhook event visible to the presenting Execution Token.
type CatalogEventDescriptor struct {
	Event         string
	Service       string
	WebhookName   string
	Description   string
	PayloadSchema map[string]any
}

// CatalogResponse is the token-filtered catalog discovery envelope returned by GET /v1/catalog.
type CatalogResponse struct {
	SchemaVersion string
	Operations    []CatalogOperationDescriptor
	Events        []CatalogEventDescriptor
	Transports    []RuntimeTransport
}

// SubstituteTokenBinding requests a fixed end-user OAuth/OIDC connection binding on a substitute token.
type SubstituteTokenBinding struct {
	Service    string
	AuthName   string
	EndUserRef string
	ResourceID string
}

// CreateSubstituteTokenRequest requests a depth-1 narrowed substitute token from a delegable root token.
type CreateSubstituteTokenRequest struct {
	Name             string
	Allow            []string
	VersionPins      map[string]string
	Events           []string
	Transports       []RuntimeTransport
	Bindings         []SubstituteTokenBinding
	ExpiresIn        *int
	ExpiresAt        string
	RateLimitRPM     *int
	ConcurrencyLimit *int
}

// CreateSubstituteTokenResponse is the one-time response returned by POST /v1/tokens/substitute.
type CreateSubstituteTokenResponse struct {
	Token            string
	TokenID          string
	ParentTokenID    string
	Name             string
	Allow            []string
	VersionPins      map[string]string
	Events           []string
	Transports       []RuntimeTransport
	ExpiresAt        string
	RateLimitRPM     *int
	ConcurrencyLimit *int
	// CanDelegate enforces the depth-1 invariant and is always false for substitute tokens.
	CanDelegate bool
}

// String redacts the one-time plaintext Token so %v/%+v/%s formatting never exposes substitute secrets.
func (r CreateSubstituteTokenResponse) String() string {
	return fmt.Sprintf(
		"fused.CreateSubstituteTokenResponse{Token:%q, TokenID:%q, ParentTokenID:%q, Name:%q, ExpiresAt:%q, CanDelegate:%t}",
		redactSecret(r.Token),
		r.TokenID,
		r.ParentTokenID,
		r.Name,
		r.ExpiresAt,
		r.CanDelegate,
	)
}

// GoString redacts the one-time plaintext Token so %#v formatting never exposes substitute secrets.
func (r CreateSubstituteTokenResponse) GoString() string {
	return r.String()
}

// CallOption configures POST /v1/execute invocations via Call and CallRaw.
type CallOption interface {
	applyCall(*callConfig)
}

// ExecutionGetOption configures GET /v1/executions/{id} invocations.
type ExecutionGetOption interface {
	applyExecutionGet(*executionGetConfig)
}

// ExecutionRerunOption configures POST /v1/executions/{id}/rerun invocations.
type ExecutionRerunOption interface {
	applyExecutionRerun(*executionRerunConfig)
}

// RequestOption configures request-level controls on Catalog, MintToken, and Tokens().CreateSubstitute.
type RequestOption interface {
	applyRequest(*requestConfig)
}

// StreamDeliverPolicy selects the initial delivery position on GET /v1/events/stream.
type StreamDeliverPolicy string

const (
	// StreamDeliverNew starts streaming from events published after the subscription opens.
	StreamDeliverNew StreamDeliverPolicy = "new"
	// StreamDeliverAll replays all retained webhook events from the beginning of the stream.
	StreamDeliverAll StreamDeliverPolicy = "all"
)

// StreamEventsOption configures GET /v1/events/stream SSE subscriptions.
type StreamEventsOption interface {
	applyStreamEvents(*streamEventsConfig)
}

// NackEventOption configures POST /v1/events/nack redelivery requests.
type NackEventOption interface {
	applyNackEvent(*nackEventConfig)
}

type streamEventsConfig struct {
	requestConfig
	events       []string
	hasEvents    bool
	lastEventID  string
	hasLastEvent bool
	consumer     string
	hasConsumer  bool
	ackWait      time.Duration
	hasAckWait   bool
	deliver      StreamDeliverPolicy
	hasDeliver   bool
	authOverride TokenProvider
	hasAuth      bool
}

type nackEventConfig struct {
	requestConfig
	delay    time.Duration
	hasDelay bool
}

type requestConfig struct {
	timeout    time.Duration
	hasTimeout bool
	optionErr  error
}

type callConfig struct {
	requestConfig
	idempotencyKey     string
	hasIdempotencyKey  bool
	disableIdempotency bool
	selector           *Selector
	pagination         *Pagination
	waitSeconds        int
	hasWaitSeconds     bool
	async              bool
}

type executionGetConfig struct {
	requestConfig
	readHandle    string
	hasReadHandle bool
}

type executionRerunConfig struct {
	requestConfig
	readHandle         string
	hasReadHandle      bool
	idempotencyKey     string
	hasIdempotencyKey  bool
	disableIdempotency bool
	waitSeconds        int
	hasWaitSeconds     bool
	async              bool
}

type readHandleOption struct {
	handle string
}

// applyExecutionGet attaches the caller read handle to a GET execution request.
func (o readHandleOption) applyExecutionGet(cfg *executionGetConfig) {
	cfg.readHandle = o.handle
	cfg.hasReadHandle = true
}

// applyExecutionRerun attaches the caller read handle to a POST execution rerun request.
func (o readHandleOption) applyExecutionRerun(cfg *executionRerunConfig) {
	cfg.readHandle = o.handle
	cfg.hasReadHandle = true
}

// WithReadHandle forwards an explicit caller-held execution read handle via X-Execution-Read-Handle.
func WithReadHandle(handle string) interface {
	ExecutionGetOption
	ExecutionRerunOption
} {
	return readHandleOption{handle: handle}
}

type idempotencyKeyOption struct {
	key string
}

// applyCall attaches an explicit Idempotency-Key header value to an execute call.
func (o idempotencyKeyOption) applyCall(cfg *callConfig) {
	cfg.idempotencyKey = o.key
	cfg.hasIdempotencyKey = true
}

// applyExecutionRerun attaches an explicit Idempotency-Key header value to a rerun call.
func (o idempotencyKeyOption) applyExecutionRerun(cfg *executionRerunConfig) {
	cfg.idempotencyKey = o.key
	cfg.hasIdempotencyKey = true
}

// WithIdempotencyKey sets an explicit printable-ASCII Idempotency-Key header for execute or rerun calls.
func WithIdempotencyKey(key string) interface {
	CallOption
	ExecutionRerunOption
} {
	return idempotencyKeyOption{key: key}
}

type withoutIdempotencyOption struct{}

// applyCall disables automatic Idempotency-Key header emission on an execute call.
func (withoutIdempotencyOption) applyCall(cfg *callConfig) {
	cfg.disableIdempotency = true
}

// applyExecutionRerun disables automatic Idempotency-Key header emission on a rerun call.
func (withoutIdempotencyOption) applyExecutionRerun(cfg *executionRerunConfig) {
	cfg.disableIdempotency = true
}

// WithoutIdempotency omits the Idempotency-Key header for an execute or rerun call.
func WithoutIdempotency() interface {
	CallOption
	ExecutionRerunOption
} {
	return withoutIdempotencyOption{}
}

type selectorOption struct {
	selector Selector
}

// applyCall attaches a connection routing selector to an execute request body.
func (o selectorOption) applyCall(cfg *callConfig) {
	s := o.selector
	cfg.selector = &s
}

// WithSelector attaches non-secret connection routing selectors to an execute call.
func WithSelector(selector Selector) CallOption {
	return selectorOption{selector: selector}
}

type paginationOption struct {
	pagination Pagination
}

// applyCall attaches a provider-neutral pagination ceiling to an execute request body.
func (o paginationOption) applyCall(cfg *callConfig) {
	p := o.pagination
	cfg.pagination = &p
}

// WithPagination attaches a bounded page-count ceiling to an execute call.
func WithPagination(pagination Pagination) CallOption {
	return paginationOption{pagination: pagination}
}

type waitSecondsOption struct {
	seconds int
}

// applyCall attaches a bounded Prefer: wait=<seconds> directive to an execute call.
func (o waitSecondsOption) applyCall(cfg *callConfig) {
	cfg.waitSeconds = o.seconds
	cfg.hasWaitSeconds = true
}

// applyExecutionRerun attaches a bounded Prefer: wait=<seconds> directive to a rerun call.
func (o waitSecondsOption) applyExecutionRerun(cfg *executionRerunConfig) {
	cfg.waitSeconds = o.seconds
	cfg.hasWaitSeconds = true
}

// WithWaitSeconds sets an RFC 7240 Prefer: wait=<n> budget (0..30 seconds) for execute or rerun calls.
func WithWaitSeconds(seconds int) interface {
	CallOption
	ExecutionRerunOption
} {
	return waitSecondsOption{seconds: seconds}
}

type asyncOption struct {
	enabled bool
	err     error
}

// applyCall enables or disables Prefer: respond-async on an execute call.
func (o asyncOption) applyCall(cfg *callConfig) {
	// Preserve option arity errors so invalid variadic invocations fail locally.
	if o.err != nil {
		cfg.optionErr = o.err
		return
	}
	cfg.async = o.enabled
}

// applyExecutionRerun enables or disables Prefer: respond-async on a rerun call.
func (o asyncOption) applyExecutionRerun(cfg *executionRerunConfig) {
	// Preserve option arity errors so invalid variadic invocations fail locally.
	if o.err != nil {
		cfg.optionErr = o.err
		return
	}
	cfg.async = o.enabled
}

// WithAsync requests asynchronous execution via Prefer: respond-async.
// Calling WithAsync() with no arguments enables async mode; an optional single boolean toggles it explicitly.
func WithAsync(enabled ...bool) interface {
	CallOption
	ExecutionRerunOption
} {
	// Default zero-argument WithAsync() to enabled for idiomatic Go option usage.
	if len(enabled) == 0 {
		return asyncOption{enabled: true}
	}
	// Reject ambiguous multi-argument calls locally rather than silently ignoring extra booleans.
	if len(enabled) > 1 {
		return asyncOption{err: errors.New("Invalid Fused async option")}
	}
	return asyncOption{enabled: enabled[0]}
}

type timeoutOption struct {
	timeout time.Duration
}

// applyRequest attaches a per-request deadline override to catalog or token calls.
func (o timeoutOption) applyRequest(cfg *requestConfig) {
	cfg.timeout = o.timeout
	cfg.hasTimeout = true
}

// applyCall attaches a per-request deadline override to execute calls.
func (o timeoutOption) applyCall(cfg *callConfig) {
	cfg.timeout = o.timeout
	cfg.hasTimeout = true
}

// applyExecutionGet attaches a per-request deadline override to execution get calls.
func (o timeoutOption) applyExecutionGet(cfg *executionGetConfig) {
	cfg.timeout = o.timeout
	cfg.hasTimeout = true
}

// applyExecutionRerun attaches a per-request deadline override to execution rerun calls.
func (o timeoutOption) applyExecutionRerun(cfg *executionRerunConfig) {
	cfg.timeout = o.timeout
	cfg.hasTimeout = true
}

// applyStreamEvents attaches a per-stream initial connect timeout override to StreamEvents calls.
func (o timeoutOption) applyStreamEvents(cfg *streamEventsConfig) {
	cfg.timeout = o.timeout
	cfg.hasTimeout = true
}

// applyNackEvent attaches a per-request deadline override to NackEvent calls.
func (o timeoutOption) applyNackEvent(cfg *nackEventConfig) {
	cfg.timeout = o.timeout
	cfg.hasTimeout = true
}

// WithTimeout overrides the client's default per-request timeout (1ns..600s).
func WithTimeout(timeout time.Duration) interface {
	CallOption
	ExecutionGetOption
	ExecutionRerunOption
	RequestOption
	StreamEventsOption
	NackEventOption
} {
	return timeoutOption{timeout: timeout}
}
