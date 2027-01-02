package fused

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	maxEventConsumerLength = 64
	minEventAckWait        = 5 * time.Second
	maxEventAckWait        = 5 * time.Minute
	maxEventNackDelay      = 5 * time.Minute
	maxEventAckTokenLength = 4096
)

// StreamEvent represents one Server-Sent Event frame received from GET /v1/events/stream.
type StreamEvent struct {
	ID    string
	Event string
	Data  string
}

type streamEventsFilterOption struct {
	events []string
}

// applyStreamEvents records explicit event filter patterns for GET /v1/events/stream.
func (o streamEventsFilterOption) applyStreamEvents(cfg *streamEventsConfig) {
	cfg.events = append([]string(nil), o.events...)
	cfg.hasEvents = true
}

// WithStreamEvents restricts a StreamEvents subscription to specific flat event identifiers via `?events=...`.
func WithStreamEvents(events ...string) StreamEventsOption {
	return streamEventsFilterOption{events: events}
}

type streamLastEventIDOption struct {
	id string
}

// applyStreamEvents records an SSE resumption cursor for the Last-Event-ID header.
func (o streamLastEventIDOption) applyStreamEvents(cfg *streamEventsConfig) {
	cfg.lastEventID = o.id
	cfg.hasLastEvent = true
}

// WithLastEventID attaches an explicit Last-Event-ID header to GET /v1/events/stream.
func WithLastEventID(id string) StreamEventsOption {
	return streamLastEventIDOption{id: id}
}

type streamAuthOption struct {
	provider TokenProvider
}

// applyStreamEvents attaches a per-stream dynamic TokenProvider override to StreamEvents.
func (o streamAuthOption) applyStreamEvents(cfg *streamEventsConfig) {
	cfg.authOverride = o.provider
	cfg.hasAuth = true
}

// WithStreamAuth overrides the TokenProvider used for this GET /v1/events/stream subscription.
func WithStreamAuth(provider TokenProvider) StreamEventsOption {
	return streamAuthOption{provider: provider}
}

type streamConsumerOption struct {
	name string
}

// applyStreamEvents records a named durable JetStream consumer for GET /v1/events/stream.
func (o streamConsumerOption) applyStreamEvents(cfg *streamEventsConfig) {
	cfg.consumer = o.name
	cfg.hasConsumer = true
}

// WithStreamConsumer binds GET /v1/events/stream to a named durable JetStream consumer (`?consumer=...`).
func WithStreamConsumer(name string) StreamEventsOption {
	return streamConsumerOption{name: name}
}

type streamAckWaitOption struct {
	wait time.Duration
}

// applyStreamEvents records the durable consumer redelivery timeout (`?ack_wait_ms=...`).
func (o streamAckWaitOption) applyStreamEvents(cfg *streamEventsConfig) {
	cfg.ackWait = o.wait
	cfg.hasAckWait = true
}

// WithStreamAckWait sets the durable consumer ack timeout (`5s..5m`) via `?ack_wait_ms=...`.
func WithStreamAckWait(wait time.Duration) StreamEventsOption {
	return streamAckWaitOption{wait: wait}
}

type streamDeliverOption struct {
	policy StreamDeliverPolicy
}

// applyStreamEvents records the initial delivery policy (`?deliver=new|all`).
func (o streamDeliverOption) applyStreamEvents(cfg *streamEventsConfig) {
	cfg.deliver = o.policy
	cfg.hasDeliver = true
}

// WithStreamDeliver selects the initial delivery position (`StreamDeliverNew` or `StreamDeliverAll`) via `?deliver=...`.
func WithStreamDeliver(policy StreamDeliverPolicy) StreamEventsOption {
	return streamDeliverOption{policy: policy}
}

type nackDelayOption struct {
	delay time.Duration
}

// applyNackEvent records an optional redelivery delay for POST /v1/events/nack.
func (o nackDelayOption) applyNackEvent(cfg *nackEventConfig) {
	cfg.delay = o.delay
	cfg.hasDelay = true
}

// WithNackDelay sets an optional redelivery delay (`0..5m`) on POST /v1/events/nack.
func WithNackDelay(delay time.Duration) NackEventOption {
	return nackDelayOption{delay: delay}
}

// applyNackEventOptions collects NackEventOption functional options into a nackEventConfig.
func applyNackEventOptions(opts []NackEventOption) nackEventConfig {
	var cfg nackEventConfig
	for _, opt := range opts {
		// Ignore nil options defensively so optional slices never panic.
		if opt != nil {
			opt.applyNackEvent(&cfg)
		}
	}
	return cfg
}

// applyStreamEventsOptions collects StreamEventsOption functional options into a streamEventsConfig.
func applyStreamEventsOptions(opts []StreamEventsOption) streamEventsConfig {
	var cfg streamEventsConfig
	for _, opt := range opts {
		// Ignore nil options defensively so optional slices never panic.
		if opt != nil {
			opt.applyStreamEvents(&cfg)
		}
	}
	return cfg
}

// EventStream reads bounded Server-Sent Events from an accepted GET /v1/events/stream response.
type EventStream struct {
	status        int
	maxEventBytes int64
	body          io.ReadCloser
	reader        *bufio.Reader
	cancel        context.CancelFunc
	closeOnce     sync.Once
	closeErr      error
}

// Close terminates the SSE connection and releases the underlying HTTP response body.
func (s *EventStream) Close() error {
	// Guard nil stream handles cleanly.
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		// Cancel the stream's request context so any in-flight transport read unblocks immediately.
		if s.cancel != nil {
			s.cancel()
		}
		// Release the underlying HTTP response body socket once.
		if s.body != nil {
			s.closeErr = s.body.Close()
		}
	})
	return s.closeErr
}

// Next blocks until the next SSE event frame arrives, the stream ends (io.EOF), or ctx is cancelled.
func (s *EventStream) Next(ctx context.Context) (StreamEvent, error) {
	var zero StreamEvent
	// Guard against nil stream pointers cleanly.
	if s == nil || s.reader == nil {
		return zero, io.EOF
	}
	// Reject nil contexts explicitly before registering cancellation hooks.
	if ctx == nil {
		return zero, errors.New("Fused context is required")
	}
	// Fail fast when the caller context has already been cancelled or timed out.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return zero, classifyTransportError(ctx, ctx, ctxErr)
	}

	// Unblock buffered reads immediately if ctx cancels while waiting on a quiet SSE stream.
	stopAfter := context.AfterFunc(ctx, func() {
		_ = s.Close()
	})
	defer stopAfter()

	var eventID, eventName string
	var dataLines []string
	var frameBytes int64

	for {
		rawLine, err := readBoundedSSELine(s.reader, s.maxEventBytes-frameBytes)
		// Handle clean EOF or transport error before parsing the line.
		if err != nil {
			if errors.Is(err, io.EOF) {
				// Emit any buffered event data received immediately prior to EOF.
				if len(dataLines) > 0 {
					return StreamEvent{ID: eventID, Event: eventName, Data: strings.Join(dataLines, "\n")}, nil
				}
				return zero, io.EOF
			}
			var rtErr *RuntimeError
			// Preserve already-sanitized RuntimeErrors (such as oversized SSE frame bounds).
			if errors.As(err, &rtErr) {
				return zero, err
			}
			return zero, classifyTransportError(ctx, ctx, err)
		}
		frameBytes += int64(len(rawLine))
		// Enforce per-frame memory ceiling strictly.
		if frameBytes > s.maxEventBytes {
			return zero, newRuntimeError(CodeResponseTooLarge, s.status, false, "")
		}
		// Reject invalid UTF-8 bytes in SSE frames fail-closed.
		if !utf8.Valid(rawLine) {
			return zero, newRuntimeError(CodeResponseInvalid, s.status, false, "")
		}

		line := strings.TrimRight(string(rawLine), "\r\n")
		// Blank line terminates the current SSE event block.
		if line == "" {
			if len(dataLines) > 0 {
				return StreamEvent{ID: eventID, Event: eventName, Data: strings.Join(dataLines, "\n")}, nil
			}
			eventID = ""
			eventName = ""
			frameBytes = 0
			continue
		}
		// Skip SSE comment / keepalive lines beginning with ':'.
		if strings.HasPrefix(line, ":") {
			continue
		}
		fieldName := line
		value := ""
		// Split SSE `field: value` lines while treating colon-less lines as empty-value fields.
		if colonIdx := strings.IndexByte(line, ':'); colonIdx != -1 {
			fieldName = line[:colonIdx]
			value = line[colonIdx+1:]
			// Strip a single optional leading space after ':' per the WHATWG EventSource spec.
			if strings.HasPrefix(value, " ") {
				value = value[1:]
			}
		}
		// Capture standard SSE fields while ignoring unknown extension fields.
		switch fieldName {
		case "id":
			eventID = value
		case "event":
			eventName = value
		case "data":
			dataLines = append(dataLines, value)
		}
	}
}

// readBoundedSSELine reads a single newline-delimited SSE line strictly within maxBytes.
func readBoundedSSELine(reader *bufio.Reader, maxBytes int64) ([]byte, error) {
	// Fail immediately when remaining frame budget is exhausted.
	if maxBytes <= 0 {
		return nil, newRuntimeError(CodeResponseTooLarge, 200, false, "")
	}
	var buf []byte
	for {
		fragment, err := reader.ReadSlice('\n')
		buf = append(buf, fragment...)
		// Abort before unbounded allocation when a line lacks a newline within maxBytes.
		if int64(len(buf)) > maxBytes {
			return nil, newRuntimeError(CodeResponseTooLarge, 200, false, "")
		}
		// Continue reading across bufio internal buffer boundaries when ReadSlice reports ErrBufferFull.
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		// Return trailing partial bytes on EOF so the final frame can still flush cleanly.
		if errors.Is(err, io.EOF) && len(buf) > 0 {
			return buf, nil
		}
		return buf, err
	}
}

// isValidEventConsumerName checks that a durable consumer name is 1-64 ASCII characters in [A-Za-z0-9_-].
func isValidEventConsumerName(raw string) bool {
	// Reject empty or overly long durable consumer names before contacting Engine.
	if len(raw) == 0 || len(raw) > maxEventConsumerLength {
		return false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		valid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		// Restrict consumer names strictly to safe NATS-compatible ASCII characters.
		if !valid {
			return false
		}
	}
	return true
}

// buildEventStreamPath validates stream filter and durability options and builds `/v1/events/stream[?...]`.
func buildEventStreamPath(cfg streamEventsConfig) (string, error) {
	params := url.Values{}

	// Validate and attach explicit event filters when narrowing the token's allowlist.
	if cfg.hasEvents {
		validated, err := validateGrantList(cfg.events, "event filter")
		// Reject malformed or oversized event filter strings locally.
		if err != nil {
			return "", err
		}
		// Reject explicit empty event filter lists matching Engine's invalid_event_filter contract.
		if len(validated) == 0 {
			return "", errors.New("Invalid Fused event filter")
		}
		params.Set("events", strings.Join(validated, ","))
	}

	// Validate optional named durable consumer and reject conflicts with client-side Last-Event-ID.
	if cfg.hasConsumer {
		// Enforce Engine's safe ASCII consumer identifier bounds locally.
		if !isValidEventConsumerName(cfg.consumer) {
			return "", errors.New("Invalid Fused event consumer")
		}
		// Durable server-tracked consumers cannot combine with an explicit Last-Event-ID sequence.
		if cfg.hasLastEvent {
			return "", errors.New("Cannot combine Fused event consumer with lastEventID")
		}
		params.Set("consumer", cfg.consumer)
	}

	// Validate optional ack_wait_ms strictly for durable consumers within Engine's [5s, 5m] bounds.
	if cfg.hasAckWait {
		// Reject ackWait when no durable consumer is configured so intent never silently drops.
		if !cfg.hasConsumer {
			return "", errors.New("Fused ackWait requires consumer")
		}
		// Enforce Engine's [5s, 5m] ack-wait bounds and avoid sub-millisecond truncation.
		if cfg.ackWait < minEventAckWait || cfg.ackWait > maxEventAckWait || cfg.ackWait%time.Millisecond != 0 {
			return "", errors.New("Invalid Fused ackWait")
		}
		params.Set("ack_wait_ms", strconv.FormatInt(cfg.ackWait.Milliseconds(), 10))
	}

	// Validate optional deliver policy ("new" or "all") and reject conflicts with Last-Event-ID.
	if cfg.hasDeliver {
		// Explicit deliver policy conflicts with resuming from an exact Last-Event-ID cursor.
		if cfg.hasLastEvent {
			return "", errors.New("Cannot combine Fused event deliver policy with lastEventID")
		}
		// Permit only Engine's two canonical delivery position modes.
		if cfg.deliver != StreamDeliverNew && cfg.deliver != StreamDeliverAll {
			return "", errors.New("Invalid Fused event deliver policy")
		}
		params.Set("deliver", string(cfg.deliver))
	}

	// Omit query string completely when all parameters are left at Engine defaults.
	if len(params) == 0 {
		return "/v1/events/stream", nil
	}
	return "/v1/events/stream?" + params.Encode(), nil
}

// serializeEventAckBody validates and encodes the JSON request body for POST /v1/events/ack and /nack.
func serializeEventAckBody(ackToken string, hasDelay bool, delay time.Duration) ([]byte, error) {
	validToken, err := validateHeaderToken(ackToken, maxEventAckTokenLength, "ackToken")
	// Reject empty, oversized, or whitespace/control-containing ack tokens locally.
	if err != nil {
		return nil, err
	}
	payload := struct {
		AckToken string `json:"ack_token"`
		DelayMs  *int64 `json:"delay_ms,omitempty"`
	}{
		AckToken: validToken,
	}
	// Validate optional redelivery delay against Engine's [0, 5m] window without sub-ms truncation.
	if hasDelay {
		if delay < 0 || delay > maxEventNackDelay || delay%time.Millisecond != 0 {
			return nil, errors.New("Invalid Fused nack delay")
		}
		ms := delay.Milliseconds()
		payload.DelayMs = &ms
	}
	return json.Marshal(payload)
}

// assertEventAckResponse verifies Engine's ack/nack confirmation payload carries the expected status string.
func assertEventAckResponse(payload map[string]json.RawMessage, httpStatus int, expected string) error {
	rawStatus, ok := payload["status"]
	// Fail closed when a 2xx response omits Engine's status confirmation field.
	if !ok {
		return newRuntimeError(CodeResponseInvalid, httpStatus, false, "")
	}
	var got string
	// Require an exact string status match ("acked" or "nacked").
	if err := json.Unmarshal(rawStatus, &got); err != nil || got != expected {
		return newRuntimeError(CodeResponseInvalid, httpStatus, false, "")
	}
	return nil
}

// AckEvent explicitly acknowledges a durable webhook delivery via POST /v1/events/ack.
func (c *Client) AckEvent(ctx context.Context, ackToken string, opts ...RequestOption) error {
	// Guard against nil clients or nil contexts before serializing the ack payload.
	if err := validateClientAndContext(c, ctx); err != nil {
		return err
	}
	cfg := applyRequestOptions(opts)
	// Surface option errors locally before sending any network request.
	if cfg.optionErr != nil {
		return cfg.optionErr
	}
	body, err := serializeEventAckBody(ackToken, false, 0)
	// Reject malformed ack tokens before touching the network.
	if err != nil {
		return err
	}
	envelope, err := c.sendJSONRequest(ctx, http.MethodPost, "/v1/events/ack", body, nil, cfg)
	// Propagate sanitized HTTP or transport errors directly.
	if err != nil {
		return err
	}
	return assertEventAckResponse(envelope.payload, envelope.status, "acked")
}

// NackEvent negatively acknowledges a durable webhook delivery via POST /v1/events/nack for immediate or delayed redelivery.
func (c *Client) NackEvent(ctx context.Context, ackToken string, opts ...NackEventOption) error {
	// Guard against nil clients or nil contexts before serializing the nack payload.
	if err := validateClientAndContext(c, ctx); err != nil {
		return err
	}
	cfg := applyNackEventOptions(opts)
	// Surface option errors locally before sending any network request.
	if cfg.optionErr != nil {
		return cfg.optionErr
	}
	body, err := serializeEventAckBody(ackToken, cfg.hasDelay, cfg.delay)
	// Reject malformed ack tokens or out-of-range delays before touching the network.
	if err != nil {
		return err
	}
	envelope, err := c.sendJSONRequest(ctx, http.MethodPost, "/v1/events/nack", body, nil, cfg.requestConfig)
	// Propagate sanitized HTTP or transport errors directly.
	if err != nil {
		return err
	}
	return assertEventAckResponse(envelope.payload, envelope.status, "nacked")
}

// assertEventStreamContentType requires `text/event-stream` on an accepted SSE response.
func assertEventStreamContentType(resp *http.Response) error {
	header := resp.Header.Get("Content-Type")
	mediaType := header
	// Strip optional charset or media parameters after the first semicolon.
	if semiIdx := strings.IndexByte(header, ';'); semiIdx != -1 {
		mediaType = header[:semiIdx]
	}
	// Fail closed if Engine or a proxy serves non-SSE content on an event stream route.
	if strings.ToLower(strings.TrimSpace(mediaType)) != "text/event-stream" {
		return newRuntimeError(CodeResponseInvalid, resp.StatusCode, false, "")
	}
	return nil
}

// StreamEvents subscribes to verified inbound provider webhook events over GET /v1/events/stream.
// Supports dynamic auth providers (client Config.Auth or WithStreamAuth) with bounded 1x 401 recovery on connect.
func (c *Client) StreamEvents(ctx context.Context, opts ...StreamEventsOption) (*EventStream, error) {
	// Guard against nil clients or nil contexts before validating stream options.
	if err := validateClientAndContext(c, ctx); err != nil {
		return nil, err
	}
	cfg := applyStreamEventsOptions(opts)
	// Surface functional option errors before constructing the stream URL.
	if cfg.optionErr != nil {
		return nil, cfg.optionErr
	}
	path, err := buildEventStreamPath(cfg)
	// Reject malformed or empty event filter slices locally.
	if err != nil {
		return nil, err
	}
	connectTimeout, err := validateOverrideTimeout(cfg.requestConfig, c.timeout)
	// Reject invalid per-stream connect timeout overrides locally.
	if err != nil {
		return nil, err
	}

	extraHeaders := make(map[string]string, 1)
	// Forward optional SSE Last-Event-ID resumption cursor after printable-ASCII validation.
	if cfg.hasLastEvent {
		validLast, err := validateHeaderToken(cfg.lastEventID, maxIdempotencyKeyLength, "lastEventID")
		// Reject control chars or non-ASCII Last-Event-ID cursors locally.
		if err != nil {
			return nil, err
		}
		extraHeaders["Last-Event-ID"] = validLast
	}

	activeAuth := c.auth
	activeStaticToken := c.token
	// Bind an optional per-stream auth override (reusing the client session when the same provider is passed).
	if cfg.hasAuth {
		if cfg.authOverride == nil {
			return nil, errors.New("A valid Fused auth provider is required")
		}
		// Reuse the client's bound auth session when the exact same provider instance is passed.
		if c.auth != nil && cfg.authOverride == c.authProviderRef {
			activeAuth = c.auth
		} else {
			bound, err := bindTokenProvider(cfg.authOverride, c.authBindings)
			// Fail fast if the per-stream auth provider has invalid config or fails origin gating.
			if err != nil {
				return nil, err
			}
			activeAuth = bound
		}
		activeStaticToken = ""
	}

	// Allow bounded 1x 401 recovery ONLY for dynamic auth providers; static tokens attempt strictly once.
	maxAttempts := 1
	if activeAuth != nil {
		maxAttempts = 2
	}

	for attempt := 0; attempt < maxAttempts; attempt++ {
		// Short-circuit before dialing if caller context is already cancelled or expired.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, classifyTransportError(ctx, ctx, ctxErr)
		}

		var bearerToken string
		// Acquire either a proactively refreshed dynamic token or the static bearer token.
		if activeAuth != nil {
			tokCtx, tokCancel := context.WithTimeout(ctx, connectTimeout)
			tok, tokErr := activeAuth.Token(tokCtx)
			tokCancel()
			// Propagate token acquisition or OIDC exchange failures directly.
			if tokErr != nil {
				return nil, tokErr
			}
			bearerToken = tok
		} else {
			bearerToken = activeStaticToken
		}

		streamCtx, streamCancel := context.WithCancel(ctx)
		var timedOut atomic.Bool
		connectTimer := time.AfterFunc(connectTimeout, func() {
			timedOut.Store(true)
			streamCancel()
		})

		httpReq, err := http.NewRequestWithContext(streamCtx, http.MethodGet, c.origin+path, nil)
		// Abort cleanly and stop the connect timer if HTTP request construction fails.
		if err != nil {
			connectTimer.Stop()
			streamCancel()
			return nil, newRuntimeError(CodeNetworkError, 0, false, "")
		}
		httpReq.Header.Set("Accept", "text/event-stream")
		httpReq.Header.Set("Authorization", "Bearer "+bearerToken)
		for k, v := range extraHeaders {
			httpReq.Header.Set(k, v)
		}

		resp, err := c.httpClient.Do(httpReq)
		// Cancel the initial connect timer immediately once headers arrive so accepted SSE streams outlive connectTimeout.
		stoppedInTime := connectTimer.Stop()
		if err != nil {
			// Release any response body returned alongside redirect or transport errors.
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			streamCancel()
			// Preserve blocked redirect status explicitly.
			if errors.Is(err, ErrRedirectRejected) {
				status := 0
				// Guard against nil responses when CheckRedirect fails.
				if resp != nil {
					status = resp.StatusCode
				}
				return nil, newRuntimeError(CodeRedirectRejected, status, false, "")
			}
			// Distinguish local connect timeout expiration from caller cancellation.
			if timedOut.Load() && ctx.Err() == nil {
				return nil, newRuntimeError(CodeTimeout, 408, true, "")
			}
			return nil, classifyTransportError(ctx, streamCtx, err)
		}
		// Handle edge case where connectTimer fired right as Do returned.
		if !stoppedInTime && timedOut.Load() {
			_ = resp.Body.Close()
			streamCancel()
			return nil, newRuntimeError(CodeTimeout, 408, true, "")
		}

		// Reject any 3xx redirect returned directly by a custom RoundTripper.
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			_ = resp.Body.Close()
			streamCancel()
			return nil, newRuntimeError(CodeRedirectRejected, resp.StatusCode, false, "")
		}
		// Handle non-2xx initial connect responses, performing bounded 1x 401 recovery for dynamic auth.
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			errCtx, errCancel := context.WithTimeout(ctx, connectTimeout)
			httpErr := parseHTTPError(ctx, errCtx, resp, c.maxResponseBytes)
			errCancel()
			_ = resp.Body.Close()
			streamCancel()
			// Bounded 1x 401 recovery on initial connect: evict stale dynamic token and retry once.
			if activeAuth != nil && attempt == 0 && httpErr.Status == 401 {
				activeAuth.invalidate(bearerToken)
				continue
			}
			return nil, httpErr
		}
		// Enforce text/event-stream media type before returning the open EventStream handle.
		if err := assertEventStreamContentType(resp); err != nil {
			_ = resp.Body.Close()
			streamCancel()
			return nil, err
		}

		return &EventStream{
			status:        resp.StatusCode,
			maxEventBytes: c.maxResponseBytes,
			body:          resp.Body,
			reader:        bufio.NewReader(resp.Body),
			cancel:        streamCancel,
		}, nil
	}
	return nil, newRuntimeError(CodeRuntimeError, 0, false, "")
}
