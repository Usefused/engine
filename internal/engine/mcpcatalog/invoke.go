package mcpcatalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	defaultMCPSessionPoolMaxIdle = 64
	defaultMCPSessionIdleTTL     = 2 * time.Minute
	defaultMCPSessionMaxAge      = 10 * time.Minute
	maxBoundedRPCResponseBytes   = 2 << 20
)

var ErrInvocation = errors.New("upstream MCP request failed; execution may have occurred; do not automatically retry")
var errUpstreamMCPToolError = errors.New("upstream MCP tool returned isError=true")
var errUpstreamA2AJSONRPCFailed = errors.New("upstream A2A JSON-RPC execution failed")

// pooledMCPSession wraps one credential-isolated *mcp.ClientSession and its per-checkout request budget transport.
type pooledMCPSession struct {
	key        [32]byte
	endpoint   string
	session    *mcp.ClientSession
	transport  *boundedTransport
	createdAt  time.Time
	lastUsedAt time.Time
}

// mcpSessionPool maintains a bounded, credential-isolated pool of idle MCP Streamable HTTP client sessions.
type mcpSessionPool struct {
	mu            sync.Mutex
	idleByKey     map[[32]byte][]*pooledMCPSession
	totalIdle     int
	maxIdle       int
	idleTTL       time.Duration
	maxAge        time.Duration
	baseTransport http.RoundTripper
	now           func() time.Time
}

// defaultSessionPool is the shared process-wide credential-isolated MCP session pool.
var defaultSessionPool = newMCPSessionPool(
	defaultMCPSessionPoolMaxIdle,
	defaultMCPSessionIdleTTL,
	defaultMCPSessionMaxAge,
	sharedPooledTransport,
	time.Now,
)

// newMCPSessionPool constructs a bounded credential-isolated MCP session pool with configurable clock and transport for tests.
func newMCPSessionPool(
	maxIdle int,
	idleTTL, maxAge time.Duration,
	baseTransport http.RoundTripper,
	clock func() time.Time,
) *mcpSessionPool {
	// Default invalid maxIdle bounds to the standard 64-session cap.
	if maxIdle <= 0 {
		maxIdle = defaultMCPSessionPoolMaxIdle
	}
	// Default zero or negative idle TTLs to 2 minutes.
	if idleTTL <= 0 {
		idleTTL = defaultMCPSessionIdleTTL
	}
	// Default zero or negative maximum session ages to 10 minutes.
	if maxAge <= 0 {
		maxAge = defaultMCPSessionMaxAge
	}
	// Default omitted clocks to wall-clock time.Now.
	if clock == nil {
		clock = time.Now
	}
	return &mcpSessionPool{
		idleByKey:     make(map[[32]byte][]*pooledMCPSession),
		maxIdle:       maxIdle,
		idleTTL:       idleTTL,
		maxAge:        maxAge,
		baseTransport: baseTransport,
		now:           clock,
	}
}

// acquire checks out a live idle session matching sha256(endpoint + "\x00" + canonicalSortedHeaders(headers)),
// or connects a new session outside the pool lock so concurrent calls run in parallel.
func (p *mcpSessionPool) acquire(ctx context.Context, endpoint string, headers map[string]string) (*pooledMCPSession, bool, error) {
	key := mcpSessionPoolKey(endpoint, headers)
	now := p.now()

	var (
		checkedOut *pooledMCPSession
		toClose    []*pooledMCPSession
	)
	p.mu.Lock()
	toClose = p.evictExpiredLocked(now)
	if bucket := p.idleByKey[key]; len(bucket) > 0 {
		lastIdx := len(bucket) - 1
		checkedOut = bucket[lastIdx]
		bucket[lastIdx] = nil
		bucket = bucket[:lastIdx]
		// Remove empty key buckets so map growth remains bounded to active credential keys.
		if len(bucket) == 0 {
			delete(p.idleByKey, key)
		} else {
			p.idleByKey[key] = bucket
		}
		p.totalIdle--
	}
	p.mu.Unlock()

	closePooledSessions(toClose)

	// Reuse the checked-out live session after resetting its per-invocation 220-request transport budget.
	if checkedOut != nil {
		checkedOut.transport.resetRequestBudget()
		return checkedOut, true, nil
	}

	fresh, err := p.connectFresh(ctx, key, endpoint, headers)
	// Surface negotiation failure without pooling partially initialized state.
	if err != nil {
		return nil, false, err
	}
	return fresh, false, nil
}

// connectFresh establishes a brand-new MCP Streamable HTTP session detached from caller request context values.
func (p *mcpSessionPool) connectFresh(
	ctx context.Context,
	key [32]byte,
	endpoint string,
	headers map[string]string,
) (*pooledMCPSession, error) {
	httpClient, bt := pooledSessionHTTPClient(endpoint, headers, p.baseTransport)
	// Derive connectCtx from context.Background() so caller-specific OTEL spans or actors do not stick onto a pooled session,
	// while still honoring caller cancellation and a 30s handshake deadline during Connect.
	connectCtx, cancelConnect := detachedTimeoutContext(ctx, 30*time.Second)
	defer cancelConnect()

	client := mcp.NewClient(
		&mcp.Implementation{Name: "Fused", Version: "1.0.0"},
		&mcp.ClientOptions{
			Capabilities:   &mcp.ClientCapabilities{},
			MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
			Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		},
	)
	session, err := client.Connect(connectCtx, &mcp.StreamableClientTransport{
		Endpoint:             endpoint,
		HTTPClient:           httpClient,
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
		MaxEventSize:         maxBoundedRPCResponseBytes,
	}, nil)
	// Negotiation failures never expose raw upstream diagnostics that might echo headers or URLs.
	if err != nil {
		return nil, ErrInvocation
	}
	bt.resetRequestBudget()
	createdAt := p.now()
	return &pooledMCPSession{
		key:        key,
		endpoint:   endpoint,
		session:    session,
		transport:  bt,
		createdAt:  createdAt,
		lastUsedAt: createdAt,
	}, nil
}

// release returns a healthy, non-expired session to the idle pool (evicting oldest entries past maxIdle)
// or closes and discards unhealthy/aged sessions outside the pool mutex.
func (p *mcpSessionPool) release(entry *pooledMCPSession, healthy bool) {
	// Ignore nil entries safely.
	if entry == nil || entry.session == nil {
		return
	}
	now := p.now()
	// Close and discard broken sessions or sessions that have reached maxAge outside the pool lock.
	if !healthy || now.Sub(entry.createdAt) >= p.maxAge {
		closePooledSessions([]*pooledMCPSession{entry})
		return
	}

	var toClose []*pooledMCPSession
	p.mu.Lock()
	toClose = p.evictExpiredLocked(now)
	// Evict the oldest idle sessions whenever adding this session would exceed maxIdle.
	for p.totalIdle >= p.maxIdle {
		evicted := p.evictOldestIdleLocked()
		// Break defensively if totalIdle accounting ever finds no remaining entries.
		if evicted == nil {
			break
		}
		toClose = append(toClose, evicted)
	}
	entry.lastUsedAt = now
	p.idleByKey[entry.key] = append(p.idleByKey[entry.key], entry)
	p.totalIdle++
	p.mu.Unlock()

	closePooledSessions(toClose)
}

// evictExpiredLocked removes all idle sessions exceeding idleTTL or maxAge while holding p.mu.
func (p *mcpSessionPool) evictExpiredLocked(now time.Time) []*pooledMCPSession {
	var expired []*pooledMCPSession
	for key, bucket := range p.idleByKey {
		kept := bucket[:0]
		for _, entry := range bucket {
			// Evict sessions whose idle time or total lifetime has expired.
			if now.Sub(entry.lastUsedAt) >= p.idleTTL || now.Sub(entry.createdAt) >= p.maxAge {
				expired = append(expired, entry)
				p.totalIdle--
				continue
			}
			kept = append(kept, entry)
		}
		// Clean up empty slice entries or clear trailing references for garbage collection.
		if len(kept) == 0 {
			for i := range bucket {
				bucket[i] = nil
			}
			delete(p.idleByKey, key)
		} else {
			for i := len(kept); i < len(bucket); i++ {
				bucket[i] = nil
			}
			p.idleByKey[key] = kept
		}
	}
	return expired
}

// evictOldestIdleLocked removes and returns the single least-recently-used idle session across all keys while holding p.mu.
func (p *mcpSessionPool) evictOldestIdleLocked() *pooledMCPSession {
	var (
		oldestKey   [32]byte
		oldestEntry *pooledMCPSession
	)
	for key, bucket := range p.idleByKey {
		// Each bucket appends newest check-ins at the tail, so bucket[0] is the oldest entry for that key.
		if len(bucket) == 0 {
			continue
		}
		candidate := bucket[0]
		// Pick the earliest lastUsedAt timestamp across all key buckets.
		if oldestEntry == nil || candidate.lastUsedAt.Before(oldestEntry.lastUsedAt) {
			oldestEntry = candidate
			oldestKey = key
		}
	}
	// Return nil when the pool holds no idle entries.
	if oldestEntry == nil {
		return nil
	}
	bucket := p.idleByKey[oldestKey]
	copy(bucket, bucket[1:])
	bucket[len(bucket)-1] = nil
	bucket = bucket[:len(bucket)-1]
	// Delete empty key slices to keep map cardinality bounded.
	if len(bucket) == 0 {
		delete(p.idleByKey, oldestKey)
	} else {
		p.idleByKey[oldestKey] = bucket
	}
	p.totalIdle--
	return oldestEntry
}

// closePooledSessions resets transport budgets (so best-effort MCP DELETE teardown can send) and closes sessions outside locks.
func closePooledSessions(entries []*pooledMCPSession) {
	for _, entry := range entries {
		// Skip nil entries safely.
		if entry == nil || entry.session == nil {
			continue
		}
		entry.transport.resetRequestBudget()
		_ = entry.session.Close()
	}
}

// detachedTimeoutContext creates a context with timeout detached from parent's values that still cancels promptly if parent cancels.
func detachedTimeoutContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	// Honor any tighter deadline already present on the caller context.
	if parent != nil {
		if deadline, ok := parent.Deadline(); ok {
			if remaining := time.Until(deadline); remaining < timeout {
				timeout = remaining
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	// Return immediately when parent cannot be canceled.
	if parent == nil || parent.Done() == nil {
		return ctx, cancel
	}
	stop := context.AfterFunc(parent, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// ValidateArguments validates the pinned JSON Schema without loading remote references.
func ValidateArguments(raw json.RawMessage, value any) error {
	var schema jsonschema.Schema
	// Only object tool contracts admitted by the provider are executable.
	if json.Unmarshal(raw, &schema) != nil || schema.Type != "object" {
		return errors.New("invalid imported MCP tool schema")
	}
	resolved, err := schema.Resolve(nil)
	// The default resolver performs no remote loads; unresolved schemas fail closed.
	if err != nil {
		return errors.New("unresolved imported MCP tool schema")
	}
	// Provider values must never appear in validation errors or telemetry.
	if resolved.Validate(value) != nil {
		return errors.New("arguments do not match the imported MCP tool schema")
	}
	return nil
}

// invokeWithClient isolates protocol traffic for local fixture tests while production remains public-HTTPS-only.
func invokeWithClient(ctx context.Context, endpoint string, httpClient *http.Client, method string, params json.RawMessage) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "Fused", Version: "1.0.0"}, &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}, MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: httpClient, MaxRetries: -1, DisableStandaloneSSE: true, MaxEventSize: 2 << 20}, nil)
	// Negotiation failures never expose provider diagnostics.
	if err != nil {
		return nil, ErrInvocation
	}
	defer session.Close()
	result, err := invokeSession(ctx, session, method, params)
	// Protocol failures carry a fixed message because remote errors can echo credentials.
	if err != nil {
		return nil, ErrInvocation
	}
	raw, err := json.Marshal(result)
	// The aggregate result is bounded in addition to each HTTP response.
	if err != nil || len(raw) > 2<<20 {
		return nil, ErrInvocation
	}
	return raw, nil
}

// invokeSession admits only the three selected capability operations, never an arbitrary JSON-RPC proxy.
func invokeSession(ctx context.Context, session *mcp.ClientSession, method string, raw json.RawMessage) (any, error) {
	// Each method retains its protocol argument type and content result shape.
	switch method {
	case "tools/call":
		var p mcp.CallToolParams
		// Malformed arguments must fail before provider execution.
		if json.Unmarshal(raw, &p) != nil {
			return nil, ErrInvocation
		}
		return session.CallTool(ctx, &p)
	case "prompts/get":
		var p mcp.GetPromptParams
		// Prompt argument values remain strings as required by MCP.
		if json.Unmarshal(raw, &p) != nil {
			return nil, ErrInvocation
		}
		return session.GetPrompt(ctx, &p)
	case "resources/read":
		var p mcp.ReadResourceParams
		// Resource URIs have already been checked against immutable membership.
		if json.Unmarshal(raw, &p) != nil {
			return nil, ErrInvocation
		}
		return session.ReadResource(ctx, &p)
	default:
		return nil, ErrInvocation
	}
}

// InvokeTool executes one workspace-admitted MCP contract tool over Streamable HTTP using the shared credential-isolated
// session pool and publicDial egress bounds, normalizes CallToolResult into canonical JSON, and scrubs reflected secrets.
func InvokeTool(
	ctx context.Context,
	endpoint string,
	headers map[string]string,
	secretValues []string,
	toolName string,
	arguments map[string]any,
) (json.RawMessage, error) {
	return invokeToolWithPool(ctx, defaultSessionPool, endpoint, headers, secretValues, toolName, arguments)
}

// invokeToolWithPool executes tools/call through pool, returning healthy sessions (including isError=true application errors)
// to the idle pool while closing and discarding sessions on transport/protocol failures without retrying side-effecting calls.
func invokeToolWithPool(
	ctx context.Context,
	pool *mcpSessionPool,
	endpoint string,
	headers map[string]string,
	secretValues []string,
	toolName string,
	arguments map[string]any,
) (json.RawMessage, error) {
	trimmedTool := strings.TrimSpace(toolName)
	// Reject blank tool names or unsafe header values before touching network construction.
	if trimmedTool == "" || !validHeaderMap(headers) {
		return nil, ErrInvocation
	}
	// Enforce public HTTPS (or explicit FUSED_ENV=development loopback HTTP) before attaching credentials.
	if err := ValidateEndpoint(endpoint); err != nil {
		return nil, err
	}
	// Ensure empty tool arguments serialize as JSON "{}" rather than "null" on the wire.
	if arguments == nil {
		arguments = map[string]any{}
	}

	entry, _, err := pool.acquire(ctx, endpoint, headers)
	// Surface handshake failures as fixed ErrInvocation without leaking provider diagnostics.
	if err != nil {
		return nil, ErrInvocation
	}

	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	callRes, callErr := entry.session.CallTool(callCtx, &mcp.CallToolParams{
		Name:      trimmedTool,
		Arguments: arguments,
	})
	cancel()

	// Transport or JSON-RPC protocol failures close and discard the session immediately without retrying tools/call.
	if callErr != nil || callRes == nil {
		pool.release(entry, false)
		return nil, ErrInvocation
	}
	// Return the session to the idle pool because the MCP session exchange itself succeeded cleanly.
	pool.release(entry, true)

	result, normErr := normalizeCallToolResult(callRes)
	// Propagate explicit upstream tool errors distinctly while collapsing malformed payloads to ErrInvocation.
	if normErr != nil {
		if errors.Is(normErr, errUpstreamMCPToolError) {
			return nil, normErr
		}
		return nil, ErrInvocation
	}
	// Fail closed whenever any raw or JSON-escaped credential secret appears in the serialized tool output.
	if containsReflectedSecret(result, secretValues) {
		return nil, ErrInvocation
	}
	return result, nil
}

// InvokePrompt executes prompts/get over the shared credential-isolated MCP session pool, scrubs reflected secrets,
// and normalizes GetPromptResult into {"description": ..., "text": ..., "messages": ...}.
func InvokePrompt(
	ctx context.Context,
	endpoint string,
	headers map[string]string,
	secretValues []string,
	promptName string,
	arguments map[string]string,
) (json.RawMessage, error) {
	return invokePromptWithPool(ctx, defaultSessionPool, endpoint, headers, secretValues, promptName, arguments)
}

// invokePromptWithPool executes read-only prompts/get through pool, reconnecting once only if a reused idle session failed.
func invokePromptWithPool(
	ctx context.Context,
	pool *mcpSessionPool,
	endpoint string,
	headers map[string]string,
	secretValues []string,
	promptName string,
	arguments map[string]string,
) (json.RawMessage, error) {
	trimmedPrompt := strings.TrimSpace(promptName)
	// Reject blank prompt names or unsafe header values before opening or checking out sessions.
	if trimmedPrompt == "" || !validHeaderMap(headers) {
		return nil, ErrInvocation
	}
	// Enforce public HTTPS (or explicit FUSED_ENV=development loopback HTTP) before attaching credentials.
	if err := ValidateEndpoint(endpoint); err != nil {
		return nil, err
	}
	// Normalize nil prompt arguments to an empty string map for deterministic wire serialization.
	if arguments == nil {
		arguments = map[string]string{}
	}

	entry, reused, err := pool.acquire(ctx, endpoint, headers)
	// Abort immediately when session acquisition fails.
	if err != nil {
		return nil, ErrInvocation
	}

	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	promptRes, callErr := entry.session.GetPrompt(callCtx, &mcp.GetPromptParams{
		Name:      trimmedPrompt,
		Arguments: arguments,
	})
	cancel()

	// When a reused idle session fails on read-only prompts/get and the caller context is still active,
	// discard the stale session and retry once on a freshly connected session.
	if (callErr != nil || promptRes == nil) && reused && ctx.Err() == nil {
		pool.release(entry, false)
		freshEntry, freshErr := pool.connectFresh(ctx, mcpSessionPoolKey(endpoint, headers), endpoint, headers)
		// Fail closed if fresh session reconnection also fails.
		if freshErr != nil {
			return nil, ErrInvocation
		}
		retryCtx, retryCancel := context.WithTimeout(ctx, 30*time.Second)
		promptRes, callErr = freshEntry.session.GetPrompt(retryCtx, &mcp.GetPromptParams{
			Name:      trimmedPrompt,
			Arguments: arguments,
		})
		retryCancel()
		entry = freshEntry
	}

	// Discard broken sessions on transport/protocol error; return healthy sessions to the idle pool.
	if callErr != nil || promptRes == nil {
		pool.release(entry, false)
		return nil, ErrInvocation
	}
	pool.release(entry, true)

	result, normErr := normalizeGetPromptResult(promptRes)
	// Reject oversized or unserializable prompt responses.
	if normErr != nil {
		return nil, ErrInvocation
	}
	// Fail closed whenever any raw or JSON-escaped secret value appears in the prompt output.
	if containsReflectedSecret(result, secretValues) {
		return nil, ErrInvocation
	}
	return result, nil
}

// normalizeGetPromptResult converts an MCP GetPromptResult into {"description": ..., "text": ..., "messages": ...} bounded to 2 MiB.
func normalizeGetPromptResult(res *mcp.GetPromptResult) (json.RawMessage, error) {
	texts := make([]string, 0, len(res.Messages))
	for _, msg := range res.Messages {
		// Skip nil message pointers defensively.
		if msg == nil || msg.Content == nil {
			continue
		}
		// Extract text from plain TextContent or text-bearing EmbeddedResource prompt blocks.
		switch content := msg.Content.(type) {
		case *mcp.TextContent:
			if content != nil {
				texts = append(texts, content.Text)
			}
		case *mcp.EmbeddedResource:
			if content != nil && content.Resource != nil && content.Resource.Text != "" {
				texts = append(texts, content.Resource.Text)
			}
		}
	}
	messages := res.Messages
	// Marshal nil message slices as an empty JSON array rather than null.
	if messages == nil {
		messages = []*mcp.PromptMessage{}
	}
	raw, err := json.Marshal(struct {
		Description string               `json:"description"`
		Text        string               `json:"text"`
		Messages    []*mcp.PromptMessage `json:"messages"`
	}{
		Description: res.Description,
		Text:        strings.Join(texts, "\n"),
		Messages:    messages,
	})
	// Enforce the 2 MiB aggregate response ceiling on normalized prompt payloads.
	if err != nil || len(raw) > maxBoundedRPCResponseBytes {
		return nil, ErrInvocation
	}
	return json.RawMessage(raw), nil
}

// InvokeResource executes resources/read over the shared credential-isolated MCP session pool, scrubs reflected secrets,
// and normalizes ReadResourceResult into {"text": ..., "contents": ..., "data": ... (optional parsed JSON object)}.
func InvokeResource(
	ctx context.Context,
	endpoint string,
	headers map[string]string,
	secretValues []string,
	uri string,
) (json.RawMessage, error) {
	return invokeResourceWithPool(ctx, defaultSessionPool, endpoint, headers, secretValues, uri)
}

// invokeResourceWithPool executes read-only resources/read through pool, reconnecting once only if a reused idle session failed.
func invokeResourceWithPool(
	ctx context.Context,
	pool *mcpSessionPool,
	endpoint string,
	headers map[string]string,
	secretValues []string,
	uri string,
) (json.RawMessage, error) {
	trimmedURI := strings.TrimSpace(uri)
	// Reject blank URIs, control characters, or unsafe header maps before touching sessions.
	if trimmedURI == "" || strings.ContainsAny(trimmedURI, "\r\n\x00") || !validHeaderMap(headers) {
		return nil, ErrInvocation
	}
	// Enforce public HTTPS (or explicit FUSED_ENV=development loopback HTTP) before attaching credentials.
	if err := ValidateEndpoint(endpoint); err != nil {
		return nil, err
	}

	entry, reused, err := pool.acquire(ctx, endpoint, headers)
	// Abort immediately when session acquisition fails.
	if err != nil {
		return nil, ErrInvocation
	}

	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	resResult, callErr := entry.session.ReadResource(callCtx, &mcp.ReadResourceParams{URI: trimmedURI})
	cancel()

	// When a reused idle session fails on read-only resources/read and caller ctx is still active,
	// discard the stale session and retry once on a freshly connected session.
	if (callErr != nil || resResult == nil) && reused && ctx.Err() == nil {
		pool.release(entry, false)
		freshEntry, freshErr := pool.connectFresh(ctx, mcpSessionPoolKey(endpoint, headers), endpoint, headers)
		// Fail closed if fresh session reconnection also fails.
		if freshErr != nil {
			return nil, ErrInvocation
		}
		retryCtx, retryCancel := context.WithTimeout(ctx, 30*time.Second)
		resResult, callErr = freshEntry.session.ReadResource(retryCtx, &mcp.ReadResourceParams{URI: trimmedURI})
		retryCancel()
		entry = freshEntry
	}

	// Discard broken sessions on transport/protocol error; return healthy sessions to the idle pool.
	if callErr != nil || resResult == nil {
		pool.release(entry, false)
		return nil, ErrInvocation
	}
	pool.release(entry, true)

	result, normErr := normalizeReadResourceResult(resResult)
	// Reject oversized or unserializable resource responses.
	if normErr != nil {
		return nil, ErrInvocation
	}
	// Fail closed whenever any raw or JSON-escaped secret value appears in the resource output.
	if containsReflectedSecret(result, secretValues) {
		return nil, ErrInvocation
	}
	return result, nil
}

// normalizeReadResourceResult converts an MCP ReadResourceResult into {"text": ..., "contents": ..., "data"?: ...} bounded to 2 MiB.
func normalizeReadResourceResult(res *mcp.ReadResourceResult) (json.RawMessage, error) {
	texts := make([]string, 0, len(res.Contents))
	for _, item := range res.Contents {
		// Collect text from non-blob resource entries (preserving empty text on non-binary items).
		if item != nil && (item.Text != "" || len(item.Blob) == 0) {
			texts = append(texts, item.Text)
		}
	}
	contents := res.Contents
	// Marshal nil contents slices as an empty JSON array rather than null.
	if contents == nil {
		contents = []*mcp.ResourceContents{}
	}
	var parsedData json.RawMessage
	// Expose parsed "data" alongside "text" and "contents" when a single text resource holds one valid JSON object.
	if len(res.Contents) == 1 && res.Contents[0] != nil && len(res.Contents[0].Blob) == 0 {
		if objBytes, ok := parseSingleJSONObjectBytes([]byte(res.Contents[0].Text)); ok {
			parsedData = objBytes
		}
	}
	raw, err := json.Marshal(struct {
		Text     string                  `json:"text"`
		Contents []*mcp.ResourceContents `json:"contents"`
		Data     json.RawMessage         `json:"data,omitempty"`
	}{
		Text:     strings.Join(texts, "\n"),
		Contents: contents,
		Data:     parsedData,
	})
	// Enforce the 2 MiB aggregate response ceiling on normalized resource payloads.
	if err != nil || len(raw) > maxBoundedRPCResponseBytes {
		return nil, ErrInvocation
	}
	return json.RawMessage(raw), nil
}

// InvokeA2AJSONRPC sends one JSON-RPC 2.0 POST request to an A2A endpoint over the shared SSRF-safe pooled HTTP transport,
// enforces a 2 MiB response cap with no redirects, validates the JSON-RPC result envelope, and scrubs reflected secrets.
func InvokeA2AJSONRPC(
	ctx context.Context,
	endpoint string,
	headers map[string]string,
	secretValues []string,
	rpcMethod string,
	params map[string]any,
) (json.RawMessage, error) {
	trimmedMethod := strings.TrimSpace(rpcMethod)
	// Reject blank JSON-RPC methods or header-unsafe values before constructing requests.
	if trimmedMethod == "" || !validHeaderMap(headers) {
		return nil, errUpstreamA2AJSONRPCFailed
	}
	// Enforce public HTTPS (or explicit FUSED_ENV=development loopback HTTP) before attaching credentials.
	if err := ValidateEndpoint(endpoint); err != nil {
		return nil, err
	}
	// Serialize nil parameter maps as "{}" rather than JSON null.
	if params == nil {
		params = map[string]any{}
	}

	reqPayload, err := json.Marshal(struct {
		JSONRPC string         `json:"jsonrpc"`
		ID      int            `json:"id"`
		Method  string         `json:"method"`
		Params  map[string]any `json:"params"`
	}{
		JSONRPC: "2.0",
		ID:      1,
		Method:  trimmedMethod,
		Params:  params,
	})
	// Reject unserializable JSON-RPC parameters before opening sockets.
	if err != nil {
		return nil, errUpstreamA2AJSONRPCFailed
	}

	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodPost, endpoint, bytes.NewReader(reqPayload))
	// Fail closed if HTTP request construction fails.
	if err != nil {
		return nil, errUpstreamA2AJSONRPCFailed
	}
	for _, pair := range sortedNonEmptyHeaderPairs(headers) {
		httpReq.Header.Set(pair.key, pair.value)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	// Set default JSON Accept header when not overridden by service DefaultHeaders.
	if httpReq.Header.Get("Accept") == "" {
		httpReq.Header.Set("Accept", "application/json")
	}

	httpClient := &http.Client{
		Timeout:       35 * time.Second,
		Transport:     sharedPooledTransport,
		CheckRedirect: rejectRedirect,
	}
	resp, err := httpClient.Do(httpReq)
	// Collapse transport and redirect failures into a secret-safe upstream A2A JSON-RPC failure.
	if err != nil {
		return nil, errUpstreamA2AJSONRPCFailed
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBoundedRPCResponseBytes+1))
	// Reject non-2xx HTTP statuses, read failures, or responses exceeding the 2 MiB ceiling.
	if readErr != nil || len(body) > maxBoundedRPCResponseBytes || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, errUpstreamA2AJSONRPCFailed
	}

	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	// Require a valid JSON-RPC response object.
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, errUpstreamA2AJSONRPCFailed
	}
	trimmedErr := bytes.TrimSpace(envelope.Error)
	// Fail closed whenever the JSON-RPC envelope carries a non-null "error" field.
	if len(trimmedErr) > 0 && !bytes.Equal(trimmedErr, []byte("null")) {
		return nil, errUpstreamA2AJSONRPCFailed
	}
	trimmedRes := bytes.TrimSpace(envelope.Result)
	// Fail closed whenever "result" is omitted, empty, or explicit JSON null.
	if len(trimmedRes) == 0 || bytes.Equal(trimmedRes, []byte("null")) {
		return nil, errUpstreamA2AJSONRPCFailed
	}

	var compact bytes.Buffer
	// Compact result JSON bytes directly so exact 64-bit integer literals are preserved without float coercion.
	if err := json.Compact(&compact, trimmedRes); err != nil || compact.Len() > maxBoundedRPCResponseBytes {
		return nil, errUpstreamA2AJSONRPCFailed
	}
	result := append(json.RawMessage(nil), compact.Bytes()...)
	// Scrub reflected secrets fail-closed before returning upstream A2A results to callers.
	if containsReflectedSecret(result, secretValues) {
		return nil, errUpstreamA2AJSONRPCFailed
	}
	return result, nil
}

// normalizeCallToolResult converts an MCP CallToolResult into canonical JSON bytes bounded to 2 MiB.
func normalizeCallToolResult(callRes *mcp.CallToolResult) (json.RawMessage, error) {
	// Upstream MCP tools reporting isError=true must fail execution rather than returning completed output.
	if callRes.IsError {
		return nil, errUpstreamMCPToolError
	}
	// Prefer structuredContent when provided by the MCP server.
	if callRes.StructuredContent != nil {
		structuredRaw, err := json.Marshal(callRes.StructuredContent)
		// Malformed structured payloads fail closed instead of falling back to lossy text.
		if err != nil {
			return nil, ErrInvocation
		}
		trimmed := bytes.TrimSpace(structuredRaw)
		// Non-null structured payloads return object bytes directly or wrap non-objects under {"result": ...}.
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			if trimmed[0] == '{' {
				var compact bytes.Buffer
				// Ensure compacted structured JSON object fits within the 2 MiB result cap.
				if json.Compact(&compact, trimmed) != nil || compact.Len() > 2<<20 {
					return nil, ErrInvocation
				}
				return append(json.RawMessage(nil), compact.Bytes()...), nil
			}
			wrapped, wrapErr := json.Marshal(map[string]json.RawMessage{"result": json.RawMessage(trimmed)})
			// Bound wrapped non-object structured results to 2 MiB.
			if wrapErr != nil || len(wrapped) > 2<<20 {
				return nil, ErrInvocation
			}
			return json.RawMessage(wrapped), nil
		}
	}

	texts := make([]string, 0, len(callRes.Content))
	for _, block := range callRes.Content {
		// Collect text blocks in order for single-object JSON unwrapping or joined text fallback.
		if tc, ok := block.(*mcp.TextContent); ok && tc != nil {
			texts = append(texts, tc.Text)
		}
	}
	// Unwrap a single text content block directly when its trimmed text is one valid JSON object.
	if len(texts) == 1 && len(callRes.Content) == 1 {
		if objBytes, ok := parseSingleJSONObjectBytes([]byte(texts[0])); ok {
			// Enforce the 2 MiB aggregate response ceiling on unwrapped JSON text objects.
			if len(objBytes) > 2<<20 {
				return nil, ErrInvocation
			}
			return objBytes, nil
		}
	}

	content := callRes.Content
	// Marshal nil content slices as an empty JSON array rather than null.
	if content == nil {
		content = []mcp.Content{}
	}
	raw, err := json.Marshal(struct {
		Text    string        `json:"text"`
		Content []mcp.Content `json:"content"`
	}{
		Text:    strings.Join(texts, "\n"),
		Content: content,
	})
	// Enforce the 2 MiB aggregate response ceiling on fallback text+content envelopes.
	if err != nil || len(raw) > 2<<20 {
		return nil, ErrInvocation
	}
	return json.RawMessage(raw), nil
}

// parseSingleJSONObjectBytes validates that raw contains exactly one JSON object and returns compacted bytes.
func parseSingleJSONObjectBytes(raw []byte) (json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	// Fast-reject payloads that do not begin and end with object braces.
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var obj map[string]any
	// Require the payload to decode cleanly into a non-nil JSON object.
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, false
	}
	// Reject trailing tokens (such as "{}{}") after the first JSON object.
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, false
	}
	var compact bytes.Buffer
	// Compact the original bytes so large integer literals survive without float coercion.
	if err := json.Compact(&compact, trimmed); err != nil {
		return nil, false
	}
	return append(json.RawMessage(nil), compact.Bytes()...), true
}

// containsReflectedSecret reports whether any non-empty secret (raw or JSON-escaped) appears in payload.
func containsReflectedSecret(payload []byte, secretValues []string) bool {
	for _, secret := range secretValues {
		// Ignore empty strings so blank optional fields never trigger false-positive scrubbing failures.
		if secret == "" {
			continue
		}
		// Check raw UTF-8 substring match first.
		if bytes.Contains(payload, []byte(secret)) {
			return true
		}
		encoded, err := json.Marshal(secret)
		// Check JSON-string-escaped substring match without surrounding quotes.
		if err == nil && len(encoded) >= 2 && bytes.Contains(payload, encoded[1:len(encoded)-1]) {
			return true
		}
	}
	return false
}
