package sandbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	mcpOriginForbiddenCode   = "mcp_origin_forbidden"
	mcpSessionIDHeader       = "Mcp-Session-Id"
	mcpProtocolVersionHeader = "MCP-Protocol-Version"
	maxMCPMessageBodyBytes   = 256 * 1024
)

// mcpJSONRPCRequest models one bounded JSON-RPC 2.0 request envelope accepted by TokenMCPHandler.
type mcpJSONRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// admitMCPRequestOrigin rejects cross-origin browser requests before token authentication or dispatch.
func admitMCPRequestOrigin(w http.ResponseWriter, r *http.Request) bool {
	// Non-browser MCP clients omit Origin and remain admitted; browser origins must match Host.
	if mcpRequestOriginAllowed(r) {
		return true
	}
	writeError(w, http.StatusForbidden, mcpOriginForbiddenCode)
	return false
}

// mcpRequestOriginAllowed admits absent Origin or a single HTTP(S) origin matching request Host.
func mcpRequestOriginAllowed(r *http.Request) bool {
	values := r.Header.Values("Origin")
	// An absent header carries no browser-controlled origin to validate.
	if len(values) == 0 {
		return true
	}
	// Duplicate or blank Origin headers are ambiguous at proxy boundaries and fail closed.
	if len(values) != 1 || strings.TrimSpace(values[0]) == "" {
		return false
	}
	origin, ok := parseMCPRequestOrigin(strings.TrimSpace(values[0]))
	// Malformed or URL-like origins cannot be trusted as serialized browser origins.
	if !ok {
		return false
	}
	// Only HTTP(S) origins can represent a same-origin MCP request.
	if !strings.EqualFold(origin.Scheme, "http") && !strings.EqualFold(origin.Scheme, "https") {
		return false
	}
	return strings.EqualFold(origin.Host, r.Host)
}

// parseMCPRequestOrigin accepts only authority-shaped Origin URLs without userinfo, path, query, or fragment.
func parseMCPRequestOrigin(raw string) (*url.URL, bool) {
	origin, err := url.Parse(raw)
	// Reject parse errors, opaque URLs, and embedded credentials.
	if err != nil || origin.Opaque != "" || origin.User != nil {
		return nil, false
	}
	// Reject URLs carrying path, query, or fragment segments beyond scheme://host.
	if origin.Host == "" || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" {
		return nil, false
	}
	return origin, true
}

// readBoundedMCPMessageBody reads one bounded JSON-RPC body and writes a stable error on oversize or read failure.
func readBoundedMCPMessageBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxMCPMessageBodyBytes))
	// Return cleanly when the full body fits within the bounded size limit.
	if err == nil {
		return body, nil
	}
	var maxErr *http.MaxBytesError
	// Distinguish payload-too-large from transport read errors for deterministic client feedback.
	if errors.As(err, &maxErr) {
		writeError(w, http.StatusRequestEntityTooLarge, "mcp_message_payload_too_large")
		return nil, err
	}
	writeError(w, http.StatusBadRequest, "mcp_message_body_read_failed")
	return nil, err
}

// parseMCPJSONRPCRequest decodes strictly one JSON-RPC 2.0 request object without trailing garbage or unknown fields.
func parseMCPJSONRPCRequest(body []byte) (mcpJSONRPCRequest, error) {
	var request mcpJSONRPCRequest
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	// Fail closed on malformed JSON or unknown top-level envelope keys.
	if err := decoder.Decode(&request); err != nil {
		return mcpJSONRPCRequest{}, err
	}
	// Reject concatenated trailing JSON values in the same HTTP body.
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return mcpJSONRPCRequest{}, errors.New("request must contain one JSON document")
	}
	// Require JSON-RPC 2.0 version and non-empty method name.
	if request.JSONRPC != "2.0" || strings.TrimSpace(request.Method) == "" {
		return mcpJSONRPCRequest{}, errors.New("invalid JSON-RPC envelope")
	}
	return request, nil
}

// compactJSON removes insignificant whitespace from raw JSON while preserving raw bytes on error.
func compactJSON(value json.RawMessage) []byte {
	var buffer bytes.Buffer
	// Fall back to the original slice only if compacting fails on non-JSON input.
	if json.Compact(&buffer, value) != nil {
		return value
	}
	return buffer.Bytes()
}

// validMCPProtocolVersionToken admits bounded header-safe protocol version strings.
func validMCPProtocolVersionToken(version string) bool {
	return version != "" && len(version) <= 32 && !strings.ContainsAny(version, " \t\r\n")
}

// mcpJSONRPCErrorEnvelope constructs a JSON-RPC 2.0 error response with optional structured data.
func mcpJSONRPCErrorEnvelope(id json.RawMessage, code int, message string, data any) map[string]any {
	// Notifications and parse failures have no request ID to echo.
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	errorBody := map[string]any{"code": code, "message": message}
	// Attach structured data only when explicitly supplied by the handler.
	if data != nil {
		errorBody["data"] = data
	}
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   errorBody,
	}
}

// recordMCPTransportOutcome records bounded OTEL transport outcomes without attaching request or response payloads.
func recordMCPTransportOutcome(span trace.Span, outcome string, failed bool) {
	span.SetAttributes(attribute.String("outcome", outcome))
	// Mark failed HTTP transport calls as span errors using the bounded outcome code.
	if failed {
		span.SetStatus(codes.Error, outcome)
	}
}
