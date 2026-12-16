// Package agentgateway authorizes A2A communication before resolving upstream credentials or dispatching.
package agentgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/agentcard"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
)

var ErrInvalidMessage = errors.New("invalid A2A request")
var ErrUpstream = errors.New("agent response unavailable; the request may have been accepted, so do not automatically retry")
var ErrCapacity = errors.New("agent gateway is busy; no request was dispatched")

// Shared process admission bounds simultaneous network and response-buffer work across all gateway adapters.
var invocationSlots = make(chan struct{}, 64)

// Gateway uses one policy path for direct agents and admitted MCP/SDK consumers.
type Gateway struct {
	Repository store.AgentRepository
	Client     *http.Client
	Secret     func(context.Context, models.AgentRegistration) (string, error)
}

// NewClient bounds upstream work and prevents credentials from following redirects to another origin.
func NewClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Approved destination checks must apply to the origin rather than an environment-selected proxy.
	transport.Proxy = nil
	transport.DialContext = dialAgent
	return &http.Client{Timeout: 45 * time.Second, Transport: transport, CheckRedirect: rejectRedirect}
}

// rejectRedirect keeps the approved origin and authentication binding authoritative.
func rejectRedirect(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }

// dialAgent allows approved internal deployments while excluding link-local metadata and invalid destinations.
func dialAgent(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	// Malformed authority must not reach DNS or platform-specific dialing fallbacks.
	if err != nil {
		return nil, err
	}
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	// Name resolution failure cannot switch to a different resolver after policy validation.
	if err != nil {
		return nil, err
	}
	for _, candidate := range addresses {
		// Metadata, broadcast, and unspecified addresses are not valid agent deployments.
		if candidate.IP.IsLinkLocalUnicast() || candidate.IP.IsLinkLocalMulticast() || candidate.IP.IsMulticast() || candidate.IP.IsUnspecified() {
			return nil, errors.New("agent address is not permitted")
		}
	}
	// Dial the validated address directly so DNS rebinding cannot replace it between check and connect.
	if len(addresses) == 0 {
		return nil, errors.New("agent address unavailable")
	}
	return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, network, net.JoinHostPort(addresses[0].IP.String(), port))
}

// Authorize checks live grants and an optional immutable app binding before any metadata or secret is returned.
func (g *Gateway) Authorize(ctx context.Context, caller models.AgentCaller, targetID uuid.UUID, bindingHash string) (models.AgentRegistration, error) {
	// An absent repository must never activate a transport-only fallback.
	if g.Repository == nil {
		return models.AgentRegistration{}, store.ErrAgentUnavailable
	}
	allowed, err := g.Repository.Allowed(ctx, caller, targetID)
	// Denied discovery and invocation intentionally share a non-enumerating response.
	if err != nil || !allowed {
		return models.AgentRegistration{}, store.ErrAgentUnavailable
	}
	target, err := g.Repository.Get(ctx, caller.AccountID, targetID)
	// A changed endpoint or credential binding requires the app to be reviewed again.
	if err != nil || target.Status != "active" || (bindingHash != "" && target.BindingHash != bindingHash) {
		return models.AgentRegistration{}, store.ErrAgentUnavailable
	}
	card, err := agentcard.Decode(target.Card)
	// A protected registration may be saved before setup, but a caller grant cannot make it anonymous.
	if err != nil || !agentcard.AuthenticationReady(card, target.Upstream.SecretRef != "") {
		return models.AgentRegistration{}, store.ErrAgentUnavailable
	}
	return target, nil
}

// Invoke sends once after checking the authenticated caller, admitted target, and conversation ownership.
func (g *Gateway) Invoke(ctx context.Context, caller models.AgentCaller, targetID uuid.UUID, bindingHash, method string, input json.RawMessage) (json.RawMessage, error) {
	// Only finite method names may enter dispatch or bounded audit metadata.
	if method != "sendMessage" && method != "getTask" && method != "cancelTask" {
		return nil, ErrInvalidMessage
	}
	// Full admission fails before dispatch so a client can distinguish overload from uncertain execution.
	select {
	case invocationSlots <- struct{}{}:
		// Every exit releases admission, including invalid input, denied access, and transport failures.
		defer func() { <-invocationSlots }()
	default:
		return nil, ErrCapacity
	}
	target, err := g.Authorize(ctx, caller, targetID, bindingHash)
	// Rejected traffic never retrieves credentials or contacts an upstream agent.
	if err != nil {
		// Unsupported storage cannot record a denial but must still fail closed without panicking.
		if g.Repository != nil {
			_ = g.Repository.Record(ctx, caller, targetID, method, "denied")
		}
		return nil, err
	}
	httpMethod, path, body, err := g.prepare(ctx, caller, target, method, input)
	// Foreign handles and malformed messages are denied before dispatch.
	if err != nil {
		_ = g.Repository.Record(ctx, caller, targetID, method, "denied")
		return nil, err
	}
	credential := ""
	// Only registered secret references may select upstream bearer credentials.
	if target.Upstream.SecretRef != "" {
		// Missing resolver is an admission failure, not permission to use anonymous upstream access.
		if g.Secret == nil {
			return nil, store.ErrAgentUnavailable
		}
		credential, err = g.Secret(ctx, target)
		// Empty, invalid, or expired credentials cannot fall back to forwarding the caller token.
		if err != nil || credential == "" || strings.ContainsAny(credential, "\r\n") {
			return nil, store.ErrAgentUnavailable
		}
	}
	request, err := http.NewRequestWithContext(ctx, httpMethod, strings.TrimRight(target.Upstream.URL, "/")+path, bytes.NewReader(body))
	// The validated deployment must still form a usable HTTP request.
	if err != nil {
		return nil, ErrInvalidMessage
	}
	request.Header.Set("Content-Type", "application/a2a+json")
	request.Header.Set("Accept", "application/a2a+json")
	request.Header.Set("A2A-Version", "1.0")
	// Caller credentials are never copied to the upstream request.
	if credential != "" {
		request.Header.Set("Authorization", "Bearer "+credential)
	}
	// Persist admission before side effects so a storage failure cannot create unaudited work.
	if err := g.Repository.Record(ctx, caller, targetID, method, "dispatched"); err != nil {
		return nil, err
	}
	client := g.Client
	// Production defaults are bounded and reject redirect-based credential forwarding.
	if client == nil {
		client = NewClient()
	}
	response, err := client.Do(request)
	// Network failure is ambiguous and must never cause an automatic retry.
	if err != nil {
		_ = g.Repository.Record(ctx, caller, targetID, method, "unknown")
		return nil, ErrUpstream
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 4<<20+1))
	// Upstream error bodies and headers can contain private routing or credential details.
	if err != nil || len(raw) > 4<<20 || response.StatusCode < 200 || response.StatusCode >= 300 {
		_ = g.Repository.Record(ctx, caller, targetID, method, "failed")
		return nil, ErrUpstream
	}
	result, err := g.project(ctx, caller, target, method, raw)
	// Invalid responses cannot leak unowned upstream task identifiers.
	if err != nil {
		return nil, ErrUpstream
	}
	// A completion receipt failure still represents accepted work and forbids blind replay.
	if err := g.Repository.Record(ctx, caller, targetID, method, "succeeded"); err != nil {
		return nil, ErrUpstream
	}
	return result, nil
}

// prepare maps the finite supported A2A methods and substitutes only caller-owned handles.
func (g *Gateway) prepare(ctx context.Context, caller models.AgentCaller, target models.AgentRegistration, method string, input json.RawMessage) (string, string, []byte, error) {
	var body map[string]any
	// Parser ambiguity cannot select a different task, context, or destination at the origin.
	if _, err := canonicaljson.Canonicalize(input); err != nil {
		return "", "", nil, ErrInvalidMessage
	}
	// Bounded object input excludes ambiguous null and arbitrary raw forwarding.
	if len(input) == 0 || len(input) > agentcard.MaxCardBytes || json.Unmarshal(input, &body) != nil || body == nil {
		return "", "", nil, ErrInvalidMessage
	}
	// Method selection never accepts an arbitrary upstream path or HTTP verb.
	switch method {
	case "sendMessage":
		// Routing tenant overrides would cross the registered deployment's authorization boundary.
		if _, exists := body["tenant"]; exists {
			return "", "", nil, ErrInvalidMessage
		}
		message, ok := body["message"].(map[string]any)
		// A caller message has a stable ID, the client role, and at least one content part.
		if !ok || !nonemptyString(message["messageId"]) || message["role"] != "ROLE_USER" {
			return "", "", nil, ErrInvalidMessage
		}
		parts, ok := message["parts"].([]any)
		// Empty messages cannot be used to probe task or conversation identifiers.
		if !ok || len(parts) == 0 {
			return "", "", nil, ErrInvalidMessage
		}
		// Push configuration is outside this gateway's supported and advertised first-release contract.
		if configuration, ok := body["configuration"].(map[string]any); ok && configuration["pushNotificationConfig"] != nil {
			return "", "", nil, ErrInvalidMessage
		}
		for key, kind := range map[string]string{"contextId": "context", "taskId": "task"} {
			// Only present handles need mapping; new conversations have neither field.
			if local, exists := message[key]; exists {
				value, ok := local.(string)
				// Non-string handles must not be coerced to an upstream identifier.
				if !ok || value == "" {
					return "", "", nil, ErrInvalidMessage
				}
				remote, err := g.Repository.ResolveObject(ctx, caller, target, kind, value)
				// Possessing an upstream or another caller's identifier conveys no ownership.
				if err != nil {
					return "", "", nil, store.ErrAgentUnavailable
				}
				message[key] = remote
			}
		}
		raw, err := json.Marshal(body)
		return http.MethodPost, "/message:send", raw, err
	// Task methods resolve opaque ownership before constructing any origin URL.
	case "getTask", "cancelTask":
		id, ok := body["id"].(string)
		// Task APIs deliberately accept no caller-supplied query or routing overrides.
		if !ok || id == "" || len(body) != 1 {
			return "", "", nil, ErrInvalidMessage
		}
		remote, err := g.Repository.ResolveObject(ctx, caller, target, "task", id)
		// Task reads and cancellation use the same ownership boundary as message follow-ups.
		if err != nil {
			return "", "", nil, store.ErrAgentUnavailable
		}
		path := "/tasks/" + url.PathEscape(remote)
		// Cancellation is an explicit mutation and is never inferred from a failed read.
		if method == "cancelTask" {
			return http.MethodPost, path + ":cancel", []byte(`{}`), nil
		}
		return http.MethodGet, path, nil, nil
	// Unadvertised protocol methods cannot be tunneled through this finite gateway.
	default:
		return "", "", nil, ErrInvalidMessage
	}
}

// nonemptyString rejects missing IDs without converting untrusted input types.
func nonemptyString(value any) bool {
	text, ok := value.(string)
	return ok && len(text) > 0 && len(text) <= 512
}

// project preserves message/task structure while replacing every protocol task/context reference.
func (g *Gateway) project(ctx context.Context, caller models.AgentCaller, target models.AgentRegistration, method string, raw []byte) (json.RawMessage, error) {
	var body map[string]any
	// A success response must be an A2A object before task ownership can be established.
	if json.Unmarshal(raw, &body) != nil || body == nil {
		return nil, ErrUpstream
	}
	// SendMessage is a one-of response; task reads and cancellation return the task directly.
	if method == "sendMessage" {
		_, message := body["message"].(map[string]any)
		_, task := body["task"].(map[string]any)
		// Both or neither would make the conversation semantics ambiguous.
		if message == task {
			return nil, ErrUpstream
		}
		// Task root IDs require explicit treatment because ordinary object IDs are provider data.
		if task {
			if err := g.projectTask(ctx, caller, target, body["task"].(map[string]any)); err != nil {
				return nil, err
			}
		}
	} else {
		// Task endpoints return the task itself rather than a SendMessage response wrapper.
		if err := g.projectTask(ctx, caller, target, body); err != nil {
			return nil, err
		}
	}
	// Only protocol messages are traversed; data payloads and artifacts retain their provider meaning.
	if message, ok := body["message"].(map[string]any); ok {
		if err := g.projectMessage(ctx, caller, target, message); err != nil {
			return nil, err
		}
	}
	return json.Marshal(body)
}

// projectTask binds task identity and maps embedded protocol messages without rewriting business data.
func (g *Gateway) projectTask(ctx context.Context, caller models.AgentCaller, target models.AgentRegistration, task map[string]any) error {
	// Tasks require both identity and a context before they can become transferable handles.
	if !nonemptyString(task["id"]) || !nonemptyString(task["contextId"]) {
		return ErrUpstream
	}
	local, err := g.Repository.BindObject(ctx, caller, target, "task", task["id"].(string))
	// A failed ownership record must not expose the original upstream identifier.
	if err != nil {
		return err
	}
	task["id"] = local
	// Context ownership is independent from the task's state or completion status.
	if err := g.mapResponseID(ctx, caller, target, task, "contextId", "context"); err != nil {
		return err
	}
	// Status messages can refer to the same task and must use the gateway's handle too.
	if status, ok := task["status"].(map[string]any); ok {
		if message, ok := status["message"].(map[string]any); ok {
			// Failed ownership mapping rejects the entire response, never a partial private identifier.
			if err := g.projectMessage(ctx, caller, target, message); err != nil {
				return err
			}
		}
	}
	// History remains restricted to this caller's task and its corresponding mapped references.
	if history, ok := task["history"].([]any); ok {
		for _, item := range history {
			// History may contain only protocol message objects eligible for handle projection.
			if message, ok := item.(map[string]any); ok {
				// Every embedded message must satisfy the same conversation ownership invariant.
				if err := g.projectMessage(ctx, caller, target, message); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// projectMessage maps only A2A protocol identifiers while preserving parts and artifacts unchanged.
func (g *Gateway) projectMessage(ctx context.Context, caller models.AgentCaller, target models.AgentRegistration, message map[string]any) error {
	// Server messages need a context for safe future follow-ups.
	if !nonemptyString(message["contextId"]) {
		return ErrUpstream
	}
	for key, kind := range map[string]string{"contextId": "context", "taskId": "task"} {
		// Messages outside a task may legitimately omit taskId.
		if _, exists := message[key]; exists {
			if err := g.mapResponseID(ctx, caller, target, message, key, kind); err != nil {
				return err
			}
		}
	}
	return nil
}

// mapResponseID allocates a stable gateway handle for one protocol-owned upstream identifier.
func (g *Gateway) mapResponseID(ctx context.Context, caller models.AgentCaller, target models.AgentRegistration, object map[string]any, key, kind string) error {
	// Empty or non-string identifiers cannot be safely persisted or replayed.
	if !nonemptyString(object[key]) {
		return ErrUpstream
	}
	local, err := g.Repository.BindObject(ctx, caller, target, kind, object[key].(string))
	// Store failure leaves the entire response undisclosed instead of falling back to the remote ID.
	if err != nil {
		return err
	}
	object[key] = local
	return nil
}
