package mcpcatalog

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Discover performs anonymous Streamable HTTP MCP discovery using a bounded HTTPS client.
func Discover(ctx context.Context, endpoint string) (Catalog, error) {
	return DiscoverWithHeaders(ctx, endpoint, nil)
}

// DiscoverWithHeaders negotiates MCP capabilities with optional transient outbound headers and scrubs reflected secrets.
func DiscoverWithHeaders(ctx context.Context, endpoint string, headers map[string]string) (Catalog, error) {
	// Reject unsafe endpoints before constructing network connections.
	if err := ValidateEndpoint(endpoint); err != nil {
		return Catalog{}, err
	}
	// Reject empty header names, control characters, or oversized header values before transport creation.
	if !validHeaderMap(headers) {
		return Catalog{}, ErrDiscovery
	}
	client, closeIdle := discoveryHTTPClientWithHeaders(endpoint, headers)
	defer closeIdle()
	return discoverWithClientAndHeaders(ctx, endpoint, client, headers)
}

// DiscoverToolNames lists ONLY the live advertised tool names for runtime OAuth intersection narrowing.
func DiscoverToolNames(ctx context.Context, endpoint string, headers map[string]string) (map[string]struct{}, error) {
	// Reject unsafe endpoints before opening any outbound connection.
	if err := ValidateEndpoint(endpoint); err != nil {
		return nil, err
	}
	// Enforce header safety rules before attaching caller OAuth headers.
	if !validHeaderMap(headers) {
		return nil, ErrDiscovery
	}
	client, closeIdle := discoveryHTTPClientWithHeaders(endpoint, headers)
	defer closeIdle()
	return discoverToolNamesWithClient(ctx, endpoint, client, headers)
}

// discoverWithClient runs anonymous discovery against an injected HTTP client for local unit tests.
func discoverWithClient(ctx context.Context, endpoint string, httpClient *http.Client) (Catalog, error) {
	return discoverWithClientAndHeaders(ctx, endpoint, httpClient, nil)
}

// discoverWithClientAndHeaders isolates protocol discovery with transient headers while sanitizing auth errors and reflected secrets.
func discoverWithClientAndHeaders(ctx context.Context, endpoint string, httpClient *http.Client, headers map[string]string) (catalog Catalog, err error) {
	// Validate header safety on internal test entrypoints as well.
	if !validHeaderMap(headers) {
		return Catalog{}, ErrDiscovery
	}
	observer := &discoveryAuthTransport{base: httpClient.Transport, headers: sortedNonEmptyHeaderPairs(headers)}
	clientCopy := *httpClient
	clientCopy.Transport = observer
	hasAuthHeaders := len(observer.headers) > 0
	// Preserve a specific actionable error whenever the upstream server returns HTTP 401 or 403.
	defer func() {
		// Distinguish rejected credentials from unconfigured anonymous discovery.
		if observer.required.Load() {
			if hasAuthHeaders {
				catalog, err = Catalog{}, ErrDiscoveryAuthFailed
			} else {
				catalog, err = Catalog{}, ErrAuthenticatedDiscoveryUnsupported
			}
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	client := mcp.NewClient(
		&mcp.Implementation{Name: "Fused", Version: "1.0.0"},
		&mcp.ClientOptions{
			Capabilities:   &mcp.ClientCapabilities{},
			MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
			Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		},
	)
	session, err := client.Connect(
		ctx,
		&mcp.StreamableClientTransport{
			Endpoint:             endpoint,
			HTTPClient:           &clientCopy,
			MaxRetries:           -1,
			DisableStandaloneSSE: true,
			MaxEventSize:         2 << 20,
		},
		nil,
	)
	// A failed negotiation produces no partial catalog and no provider-auth error text.
	if err != nil {
		return Catalog{}, ErrDiscovery
	}
	defer session.Close()
	initialized := session.InitializeResult()
	// Both legacy initialization and modern discovery must supply server identity and capabilities.
	if initialized == nil || initialized.Capabilities == nil || initialized.ServerInfo == nil {
		return Catalog{}, ErrDiscovery
	}
	info, caps := initialized.ServerInfo, initialized.Capabilities
	catalog = Catalog{
		ProtocolVersion: initialized.ProtocolVersion,
		Server:          ServerInfo{Name: info.Name, Version: info.Version, Title: info.Title},
		Supported: map[string]bool{
			"tools":              caps.Tools != nil,
			"prompts":            caps.Prompts != nil,
			"resources":          caps.Resources != nil,
			"resource_templates": caps.Resources != nil,
		},
		Tools:             []json.RawMessage{},
		Prompts:           []json.RawMessage{},
		Resources:         []json.RawMessage{},
		ResourceTemplates: []json.RawMessage{},
	}
	// All advertised lists complete before the snapshot is eligible for validation and persistence.
	if err = discoverCollections(ctx, session, &catalog); err != nil {
		return Catalog{}, err
	}
	// Invalid identities and oversized schemas must never reach a reviewable snapshot.
	if err = catalog.Normalize(); err != nil {
		return Catalog{}, err
	}
	// Fail closed if any transient discovery secret value was reflected inside the normalized catalog.
	if err = scrubReflectedCatalogSecrets(catalog, headers); err != nil {
		return Catalog{}, err
	}
	return catalog, nil
}

// discoverToolNamesWithClient negotiates one session and collects only tool names for runtime OAuth intersection.
func discoverToolNamesWithClient(ctx context.Context, endpoint string, httpClient *http.Client, headers map[string]string) (names map[string]struct{}, err error) {
	// Validate header safety on test seams as well.
	if !validHeaderMap(headers) {
		return nil, ErrDiscovery
	}
	observer := &discoveryAuthTransport{base: httpClient.Transport, headers: sortedNonEmptyHeaderPairs(headers)}
	clientCopy := *httpClient
	clientCopy.Transport = observer
	hasAuthHeaders := len(observer.headers) > 0
	// Map HTTP 401/403 onto distinct auth sentinels even when wrapped by the MCP SDK.
	defer func() {
		if observer.required.Load() {
			if hasAuthHeaders {
				names, err = nil, ErrDiscoveryAuthFailed
			} else {
				names, err = nil, ErrAuthenticatedDiscoveryUnsupported
			}
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	client := mcp.NewClient(
		&mcp.Implementation{Name: "Fused", Version: "1.0.0"},
		&mcp.ClientOptions{
			Capabilities:   &mcp.ClientCapabilities{},
			MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
			Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		},
	)
	session, err := client.Connect(
		ctx,
		&mcp.StreamableClientTransport{
			Endpoint:             endpoint,
			HTTPClient:           &clientCopy,
			MaxRetries:           -1,
			DisableStandaloneSSE: true,
			MaxEventSize:         2 << 20,
		},
		nil,
	)
	// Return ErrDiscovery on handshake failure without reflecting provider prose.
	if err != nil {
		return nil, ErrDiscovery
	}
	defer session.Close()
	initialized := session.InitializeResult()
	// Require valid server capabilities from initialize.
	if initialized == nil || initialized.Capabilities == nil {
		return nil, ErrDiscovery
	}
	names = make(map[string]struct{})
	// Servers that do not advertise tools expose an empty tool-name set cleanly.
	if initialized.Capabilities.Tools == nil {
		return names, nil
	}
	cursor := ""
	seenCursors := make(map[string]bool)
	for page := 0; page < 50; page++ {
		res, listErr := session.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
		// Abort on pagination errors or item count overflow.
		if listErr != nil || res == nil || len(names)+len(res.Tools) > MaxItems || len(res.NextCursor) > 8192 {
			return nil, ErrDiscovery
		}
		for _, tool := range res.Tools {
			// Record each non-empty trimmed tool name.
			if tool != nil && strings.TrimSpace(tool.Name) != "" {
				names[strings.TrimSpace(tool.Name)] = struct{}{}
			}
		}
		// Empty NextCursor signals completion of the paginated tools list.
		if res.NextCursor == "" {
			return names, nil
		}
		// Reject repeated cursors to prevent infinite pagination loops.
		if seenCursors[res.NextCursor] {
			return nil, ErrDiscovery
		}
		seenCursors[res.NextCursor] = true
		cursor = res.NextCursor
	}
	return nil, ErrDiscovery
}

// scrubReflectedCatalogSecrets verifies no non-empty discovery header value appears raw or JSON-escaped in the serialized catalog.
func scrubReflectedCatalogSecrets(catalog Catalog, headers map[string]string) error {
	// Skip marshaling when discovery ran anonymously.
	if len(headers) == 0 {
		return nil
	}
	serialized, err := json.Marshal(catalog)
	// Fail closed if catalog serialization fails unexpectedly.
	if err != nil {
		return ErrDiscovery
	}
	for _, secret := range headers {
		// Empty header values carry no secret bytes.
		if secret == "" {
			continue
		}
		// Reject catalogs reflecting the raw secret anywhere in metadata or schemas.
		if bytes.Contains(serialized, []byte(secret)) {
			return ErrDiscovery
		}
		encoded, err := json.Marshal(secret)
		// Fail closed if JSON string encoding fails unexpectedly.
		if err != nil || len(encoded) < 2 {
			return ErrDiscovery
		}
		escaped := encoded[1 : len(encoded)-1]
		// Reject catalogs reflecting the JSON-escaped secret value.
		if len(escaped) > 0 && bytes.Contains(serialized, escaped) {
			return ErrDiscovery
		}
	}
	return nil
}

// discoverCollections shares one byte budget while preserving capability absence as an empty unsupported category.
func discoverCollections(ctx context.Context, session *mcp.ClientSession, catalog *Catalog) error {
	budget := 0
	var err error
	catalog.Tools, err = collectOptional(ctx, &budget, catalog.Supported["tools"], toolPage(session))
	// Every supported list is mandatory for a complete reviewable snapshot.
	if err != nil {
		return ErrDiscovery
	}
	catalog.Prompts, err = collectOptional(ctx, &budget, catalog.Supported["prompts"], promptPage(session))
	// Prompts cannot be silently omitted when the provider advertises them.
	if err != nil {
		return ErrDiscovery
	}
	catalog.Resources, err = collectOptional(ctx, &budget, catalog.Supported["resources"], resourcePage(session))
	// Fixed resources and templates contribute independently to the catalog.
	if err != nil {
		return ErrDiscovery
	}
	var templatesSupported bool
	catalog.ResourceTemplates, templatesSupported, err = collectOptionalResourceTemplates(ctx, &budget, catalog.Supported["resource_templates"], session)
	// Non-method-not-found template errors still invalidate the preview.
	if err != nil {
		return ErrDiscovery
	}
	catalog.Supported["resource_templates"] = templatesSupported
	return nil
}

// collectOptionalResourceTemplates degrades JSON-RPC -32601 (Method not found) on optional resources/templates/list cleanly.
func collectOptionalResourceTemplates(ctx context.Context, budget *int, supported bool, session *mcp.ClientSession) ([]json.RawMessage, bool, error) {
	// Skip unadvertised resource capabilities immediately.
	if !supported {
		return []json.RawMessage{}, false, nil
	}
	firstPage := true
	items, err := collectPages(ctx, budget, func(callCtx context.Context, cursor string) ([]*mcp.ResourceTemplate, string, error) {
		res, listErr := session.ListResourceTemplates(callCtx, &mcp.ListResourceTemplatesParams{Cursor: cursor})
		// Treat initial -32601 method-not-found as an empty unsupported template list when resources/list succeeded.
		if listErr != nil {
			if firstPage && isMCPMethodNotFoundError(listErr) {
				firstPage = false
				return nil, "", errOptionalMethodUnsupported
			}
			return nil, "", listErr
		}
		firstPage = false
		return res.ResourceTemplates, res.NextCursor, nil
	})
	// Clear resource_templates support marker cleanly when the server omitted resources/templates/list.
	if err == errOptionalMethodUnsupported {
		return []json.RawMessage{}, false, nil
	}
	return items, err == nil, err
}

var errOptionalMethodUnsupported = &optionalMCPMethodUnsupportedError{}

type optionalMCPMethodUnsupportedError struct{}

// Error satisfies the error interface for internal optional-method fallback signaling.
func (*optionalMCPMethodUnsupportedError) Error() string { return "optional mcp method unsupported" }

// isMCPMethodNotFoundError reports whether an MCP SDK error represents JSON-RPC -32601 (Method not found).
func isMCPMethodNotFoundError(err error) bool {
	// Guard against nil errors defensively.
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "-32601") || strings.Contains(msg, "method not found")
}

// collectOptional avoids sending unsupported protocol methods and always returns a JSON array for the UI.
func collectOptional[T any](ctx context.Context, budget *int, supported bool, list listPage[T]) ([]json.RawMessage, error) {
	// Capability absence is a valid state, unlike a failed request for an advertised capability.
	if !supported {
		return []json.RawMessage{}, nil
	}
	return collectPages(ctx, budget, list)
}

type listPage[T any] func(context.Context, string) ([]T, string, error)

// collectPages bounds pagination, repeated cursors, definitions, and total serialized bytes across all four lists.
func collectPages[T any](ctx context.Context, budget *int, list listPage[T]) ([]json.RawMessage, error) {
	items := []json.RawMessage{}
	cursor := ""
	seen := map[string]bool{}
	for page := 0; page < 50; page++ {
		values, next, err := list(ctx, cursor)
		// Propagate optional-method fallback sentinel untouched so collectOptionalResourceTemplates can degrade cleanly.
		if err == errOptionalMethodUnsupported {
			return nil, err
		}
		// A page failure invalidates the complete preview instead of approving a partial capability set.
		if err != nil || len(items)+len(values) > MaxItems || len(next) > 8192 {
			return nil, ErrDiscovery
		}
		for _, value := range values {
			raw, err := json.Marshal(value)
			*budget += len(raw)
			// The shared budget prevents several individually small pages exhausting Engine memory.
			if err != nil || *budget > MaxCatalogBytes {
				return nil, ErrInvalidCatalog
			}
			items = append(items, raw)
		}
		// An absent cursor is the only successful end-of-list marker.
		if next == "" {
			return items, nil
		}
		// Repeated cursors otherwise keep discovery alive until its deadline with duplicate results.
		if seen[next] {
			return nil, ErrDiscovery
		}
		seen[next] = true
		cursor = next
	}
	return nil, ErrDiscovery
}

// toolPage adapts the official SDK result without projecting JSON Schema keywords into REST parameters.
func toolPage(s *mcp.ClientSession) listPage[*mcp.Tool] {
	return func(ctx context.Context, cursor string) ([]*mcp.Tool, string, error) {
		result, err := s.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
		// Do not dereference a missing result on protocol failure.
		if err != nil {
			return nil, "", err
		}
		return result.Tools, result.NextCursor, nil
	}
}

// promptPage retains prompt argument metadata without evaluating a prompt.
func promptPage(s *mcp.ClientSession) listPage[*mcp.Prompt] {
	return func(ctx context.Context, cursor string) ([]*mcp.Prompt, string, error) {
		result, err := s.ListPrompts(ctx, &mcp.ListPromptsParams{Cursor: cursor})
		// Do not dereference a missing result on protocol failure.
		if err != nil {
			return nil, "", err
		}
		return result.Prompts, result.NextCursor, nil
	}
}

// resourcePage lists resource metadata without following or reading resource URIs.
func resourcePage(s *mcp.ClientSession) listPage[*mcp.Resource] {
	return func(ctx context.Context, cursor string) ([]*mcp.Resource, string, error) {
		result, err := s.ListResources(ctx, &mcp.ListResourcesParams{Cursor: cursor})
		// Do not dereference a missing result on protocol failure.
		if err != nil {
			return nil, "", err
		}
		return result.Resources, result.NextCursor, nil
	}
}

// discoveryAuthTransport attaches any caller headers not already set on base and records HTTP 401/403 statuses.
type discoveryAuthTransport struct {
	base     http.RoundTripper
	headers  []headerPair
	required atomic.Bool
}

// RoundTrip injects transient headers for fixture clients and records HTTP 401/403 auth challenges.
func (t *discoveryAuthTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	base := t.base
	// Match net/http's default transport semantics for fixture clients with no custom transport.
	if base == nil {
		base = http.DefaultTransport
	}
	req := r
	// Clone and attach sorted transient headers when fixture HTTP clients bypassed boundedTransport.
	if len(t.headers) > 0 {
		req = r.Clone(r.Context())
		for _, pair := range t.headers {
			req.Header.Set(pair.key, pair.value)
		}
	}
	response, err := base.RoundTrip(req)
	// Include GET negotiation as well as POST lists, but exclude best-effort session teardown.
	if req.Method != http.MethodDelete && response != nil && (response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden) {
		t.required.Store(true)
	}
	return response, err
}
