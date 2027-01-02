package mcpcatalog

import (
	"context"
	"crypto/sha256"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

var ErrEndpoint = errors.New("MCP requires a public HTTPS endpoint without credentials, a query, or a fragment")
var ErrDiscovery = errors.New("MCP discovery failed; check the endpoint and supported transport")

var ErrAuthenticatedDiscoveryUnsupported = errors.New("This server requires authentication to discover its capabilities. Select a bucket credential or connected OAuth account and retry.")
var ErrDiscoveryAuthFailed = errors.New("MCP discovery authentication failed; check the selected bucket credential or connected account")

// allowDevLoopback reports whether explicit development mode permits loopback HTTP MCP endpoints.
func allowDevLoopback() bool {
	// Only explicit development mode relaxes the HTTPS/public-IP boundary for loopback testing.
	return os.Getenv("FUSED_ENV") == "development"
}

// isLoopbackHost reports whether a URL hostname targets the local loopback interface.
func isLoopbackHost(host string) bool {
	// Accept localhost explicitly because DNS lookup has not happened during URL validation.
	if strings.EqualFold(host, "localhost") {
		return true
	}
	parsedIP := net.ParseIP(host)
	return parsedIP != nil && parsedIP.IsLoopback()
}

// ValidateEndpoint keeps credentials out of stored URLs and restricts discovery to remote HTTPS servers (or loopback HTTP in development).
func ValidateEndpoint(value string) error {
	parsed, err := url.Parse(value)
	// Query strings, userinfo, and fragments are excluded because they commonly carry provider credentials.
	if err != nil || len(value) > 4096 || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.Opaque != "" {
		return ErrEndpoint
	}
	// Accept plain HTTP only for loopback targets when FUSED_ENV=development.
	if parsed.Scheme != "https" && !(allowDevLoopback() && parsed.Scheme == "http" && isLoopbackHost(parsed.Hostname())) {
		return ErrEndpoint
	}
	return nil
}

// publicAddress excludes local, reserved, metadata, and translation ranges before dialing the resolved address.
func publicAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	// Global unicast alone still includes RFC1918 and several special-purpose ranges.
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, value := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20", "fec0::/10"} {
		// Special-purpose addresses must not bypass the egress boundary via public-looking DNS names.
		if netip.MustParsePrefix(value).Contains(ip) {
			return false
		}
	}
	return true
}

// publicDial resolves once and connects to the admitted IP, preventing a second DNS lookup from rebinding the target.
func publicDial(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	// Only normal host/port pairs supplied by the HTTP transport are accepted.
	if err != nil {
		return nil, ErrEndpoint
	}
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	// DNS failures are reported without exposing internal hostnames or resolver details.
	if err != nil || len(addresses) == 0 {
		return nil, ErrEndpoint
	}
	devLoopback := allowDevLoopback()
	for _, ip := range addresses {
		// In explicit development mode, allow pure loopback answers while keeping private and metadata ranges blocked.
		if devLoopback && ip.Unmap().IsLoopback() {
			continue
		}
		// Reject mixed public/private answers instead of choosing a potentially unsafe fallback.
		if !publicAddress(ip) {
			return nil, ErrEndpoint
		}
	}
	dialer := net.Dialer{Timeout: 5 * time.Second}
	return dialer.DialContext(ctx, network, net.JoinHostPort(addresses[0].String(), port))
}

// headerPair stores one immutable outbound HTTP header key-value pair in deterministic order.
type headerPair struct {
	key   string
	value string
}

// sharedPooledTransport provides keep-alive connection pooling across MCP and A2A JSON-RPC upstream calls
// while preserving strict publicDial SSRF enforcement and bounded response header limits.
var sharedPooledTransport = newPooledUpstreamHTTPTransport()

// newPooledUpstreamHTTPTransport constructs the shared SSRF-safe keep-alive HTTP transport for MCP and A2A JSON-RPC calls.
func newPooledUpstreamHTTPTransport() *http.Transport {
	return &http.Transport{
		DialContext:            publicDial,
		ForceAttemptHTTP2:      true,
		MaxIdleConns:           128,
		MaxIdleConnsPerHost:    16,
		IdleConnTimeout:        90 * time.Second,
		TLSHandshakeTimeout:    5 * time.Second,
		ResponseHeaderTimeout:  15 * time.Second,
		MaxResponseHeaderBytes: 32 << 10,
		DisableCompression:     true,
	}
}

type boundedTransport struct {
	base     http.RoundTripper
	headers  []headerPair
	endpoint string
	requests atomic.Int32
}

// resetRequestBudget resets the per-invocation HTTP round-trip counter when a pooled MCP session is checked out.
func (t *boundedTransport) resetRequestBudget() {
	// Guard against nil receivers before resetting the atomic request counter.
	if t != nil {
		t.requests.Store(0)
	}
}

// RoundTrip binds credentials to the exact endpoint and limits every response, including SDK negotiation traffic.
func (t *boundedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	// Discovery and invocation never follow alternate URLs or issue unbounded background requests within a single invocation.
	if r.URL.String() != t.endpoint || t.requests.Add(1) > 220 {
		return nil, ErrDiscovery
	}
	req := r.Clone(r.Context())
	// Apply immutable sorted outbound headers (such as service DefaultHeaders, API keys, or OAuth headers) on every frame.
	for _, pair := range t.headers {
		req.Header.Set(pair.key, pair.value)
	}
	response, err := t.base.RoundTrip(req)
	// Provider errors can contain token-bearing URLs; callers receive a fixed safe error instead.
	if err != nil {
		return nil, ErrDiscovery
	}
	response.Body = http.MaxBytesReader(nil, response.Body, 2<<20)
	return response, nil
}

// discoveryHTTPClientWithHeaders owns an isolated transport with optional transient discovery headers and zero cookie/redirect leakage.
func discoveryHTTPClientWithHeaders(endpoint string, headers map[string]string) (*http.Client, func()) {
	transport := &http.Transport{DialContext: publicDial, TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 10 * time.Second, MaxResponseHeaderBytes: 32 << 10, DisableCompression: true}
	client := &http.Client{
		Timeout:       35 * time.Second,
		Transport:     &boundedTransport{base: transport, headers: sortedNonEmptyHeaderPairs(headers), endpoint: endpoint},
		CheckRedirect: rejectRedirect,
	}
	return client, transport.CloseIdleConnections
}

// pooledSessionHTTPClient constructs a redirect-free HTTP client backed by baseTransport (defaulting to sharedPooledTransport)
// and returns both the client and its per-session boundedTransport so checkouts can reset the per-invocation request budget.
func pooledSessionHTTPClient(endpoint string, headers map[string]string, baseTransport http.RoundTripper) (*http.Client, *boundedTransport) {
	// Default production callers to the shared pooled keep-alive transport when no test transport override is supplied.
	if baseTransport == nil {
		baseTransport = sharedPooledTransport
	}
	bt := &boundedTransport{
		base:     baseTransport,
		headers:  sortedNonEmptyHeaderPairs(headers),
		endpoint: endpoint,
	}
	client := &http.Client{
		Timeout:       35 * time.Second,
		Transport:     bt,
		CheckRedirect: rejectRedirect,
	}
	return client, bt
}

// sortedNonEmptyHeaderPairs clones non-empty header entries into a deterministic canonically sorted slice.
func sortedNonEmptyHeaderPairs(headers map[string]string) []headerPair {
	// Return nil for empty maps to avoid unnecessary allocations on unauthenticated calls.
	if len(headers) == 0 {
		return nil
	}
	pairs := make([]headerPair, 0, len(headers))
	for k, v := range headers {
		trimmedKey := strings.TrimSpace(k)
		// Copy only non-empty header pairs so caller map mutations cannot race transport execution.
		if trimmedKey != "" && v != "" {
			pairs = append(pairs, headerPair{
				key:   http.CanonicalHeaderKey(trimmedKey),
				value: v,
			})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		// Order primarily by canonical header key and break ties deterministically by exact value.
		if pairs[i].key != pairs[j].key {
			return pairs[i].key < pairs[j].key
		}
		return pairs[i].value < pairs[j].value
	})
	return pairs
}

// canonicalSortedHeaders serializes headers in sorted canonical form using NUL separators (safe because validHeaderMap forbids NUL).
func canonicalSortedHeaders(headers map[string]string) string {
	pairs := sortedNonEmptyHeaderPairs(headers)
	// Fast-return empty string when no non-empty outbound headers are present.
	if len(pairs) == 0 {
		return ""
	}
	var b strings.Builder
	for _, pair := range pairs {
		b.WriteString(pair.key)
		b.WriteByte(0)
		b.WriteString(pair.value)
		b.WriteByte(0)
	}
	return b.String()
}

// mcpSessionPoolKey computes sha256(endpoint + "\x00" + canonicalSortedHeaders(headers)) for strict credential isolation.
func mcpSessionPoolKey(endpoint string, headers map[string]string) [32]byte {
	return sha256.Sum256([]byte(endpoint + "\x00" + canonicalSortedHeaders(headers)))
}

// validHeaderMap ensures outbound header names and values contain no control characters or oversized values.
func validHeaderMap(headers map[string]string) bool {
	for k, v := range headers {
		// Reject empty names, control characters, or oversized values before constructing HTTP headers.
		if strings.TrimSpace(k) == "" || len(k) > 256 || len(v) > 16384 ||
			strings.ContainsAny(k, "\r\n\x00") || strings.ContainsAny(v, "\r\n\x00") {
			return false
		}
	}
	return true
}

// rejectRedirect prevents both SSRF through redirect targets and credential forwarding to another endpoint.
func rejectRedirect(*http.Request, []*http.Request) error { return ErrEndpoint }

// ValidToken rejects control characters before adding Engine-owned credentials to an HTTP header.
func ValidToken(token string) bool {
	return token != "" && len(token) <= 16384 && !strings.ContainsAny(token, "\r\n\x00")
}
