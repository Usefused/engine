package oidcverify

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// NetworkPolicyPublicOnly restricts JWKS/discovery egress to public HTTPS endpoints (default).
	NetworkPolicyPublicOnly = "public_only"

	// NetworkPolicyPinnedCAPrivate permits HTTPS to private RFC1918 targets pinned to an explicit CA bundle while still blocking IMDS/link-local.
	NetworkPolicyPinnedCAPrivate = "pinned_ca_private"

	// NetworkPolicyStaticJWKS disables all outbound HTTP calls and verifies strictly from StaticJWKS JSON.
	NetworkPolicyStaticJWKS = "static_jwks"

	// MaxJWKSResponseBytes caps JWKS and OIDC discovery HTTP response bodies at 256 KiB to prevent zip-bomb/memory DoS.
	MaxJWKSResponseBytes = 256 << 10

	// maxProviderURLLen bounds issuer, discovery, and JWKS URL lengths.
	maxProviderURLLen = 4096

	// maxResponseHeaderBytes caps HTTP response headers read from external IdPs.
	maxResponseHeaderBytes = 32 << 10

	// DefaultJWKSHTTPTimeout caps end-to-end JWKS and discovery HTTP requests at 10 seconds.
	DefaultJWKSHTTPTimeout = 10 * time.Second

	// MinJWKSCacheTTL is the lower bound when clamping Cache-Control max-age (60 seconds).
	MinJWKSCacheTTL = 60 * time.Second

	// DefaultJWKSCacheTTL is the default upper TTL when provider.JWKSCacheTTLSec is unset (15 minutes).
	DefaultJWKSCacheTTL = 15 * time.Minute

	// MaxJWKSCacheTTL is the hard upper bound on JWKS caching (24 hours).
	MaxJWKSCacheTTL = 24 * time.Hour

	// DefaultMinForcedRefreshInterval throttles unknown-kid forced refreshes to at most 1 per 30 seconds per provider.
	DefaultMinForcedRefreshInterval = 30 * time.Second
)

var (
	// ErrInvalidProviderURL indicates an issuer, discovery_uri, or jwks_uri that violates Fused URL or SSRF rules.
	ErrInvalidProviderURL = errors.New("invalid OIDC provider URL")

	// ErrInvalidProviderConfig indicates an inconsistent or insecure ProviderConfig.
	ErrInvalidProviderConfig = errors.New("invalid OIDC provider configuration")

	// ErrInvalidCABundle indicates a missing or unparseable PEM CA certificate bundle.
	ErrInvalidCABundle = errors.New("invalid CA bundle PEM")

	// ErrBlockedAddress indicates a resolved IP address prohibited by the provider's egress policy.
	ErrBlockedAddress = errors.New("blocked OIDC egress address")

	// ErrRedirectBlocked indicates the remote endpoint attempted an HTTP redirect, which is strictly forbidden.
	ErrRedirectBlocked = errors.New("HTTP redirects are forbidden for OIDC discovery and JWKS fetches")

	// ErrResponseTooLarge indicates a JWKS or discovery response exceeded the 256 KiB safety limit.
	ErrResponseTooLarge = errors.New("OIDC HTTP response exceeded size limit")

	// ErrJWKSFetchFailed indicates a failed or non-200 HTTP fetch for JWKS or OIDC discovery metadata.
	ErrJWKSFetchFailed = errors.New("OIDC metadata or JWKS fetch failed")

	// ErrDiscoveryMismatch indicates the discovered issuer does not match the configured provider issuer.
	ErrDiscoveryMismatch = errors.New("OIDC discovery issuer mismatch")
)

// unconditionalBlockedPrefixes are denied under EVERY network policy (including pinned_ca_private) to neutralize IMDS and link-local SSRF.
var unconditionalBlockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("100.100.100.200/32"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("fd00:ec2::254/128"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("fec0::/10"),
	netip.MustParsePrefix("ff00::/8"),
}

// publicOnlyBlockedPrefixes are additionally denied in public_only mode on top of IsGlobalUnicast/IsPrivate/IsLoopback checks.
var publicOnlyBlockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

// effectiveNetworkPolicy normalizes an empty network policy to the secure public_only default.
func effectiveNetworkPolicy(policy string) string {
	// Default omitted policy strictly to public_only.
	if policy == "" {
		return NetworkPolicyPublicOnly
	}
	return policy
}

// isValidNetworkPolicy reports whether policy is one of the three supported OIDC network modes.
func isValidNetworkPolicy(policy string) bool {
	// Restrict network_policy to the closed set enforced by the database schema.
	switch policy {
	case NetworkPolicyPublicOnly, NetworkPolicyPinnedCAPrivate, NetworkPolicyStaticJWKS:
		return true
	default:
		return false
	}
}

// ValidateProviderURL validates an issuer, discovery_uri, or jwks_uri against Fused URL and network-policy rules.
func ValidateProviderURL(rawURL, networkPolicy string, allowLoopbackHTTP bool) error {
	policy := effectiveNetworkPolicy(networkPolicy)
	// Reject unknown network policies fail-closed.
	if !isValidNetworkPolicy(policy) {
		return fmt.Errorf("%w: unsupported network policy %q", ErrInvalidProviderConfig, policy)
	}
	// Reject empty, oversized, or whitespace/control-bearing URLs before parsing.
	if rawURL == "" || len(rawURL) > maxProviderURLLen || strings.ContainsAny(rawURL, " \t\r\n\x00") || containsControlChar(rawURL) {
		return ErrInvalidProviderURL
	}
	parsed, err := url.Parse(rawURL)
	// Reject URLs carrying userinfo, query strings, fragments, opaque paths, or missing hostnames.
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.Opaque != "" {
		return ErrInvalidProviderURL
	}
	// Enforce HTTPS strictly, allowing plain HTTP only for literal loopback targets when AllowLoopbackHTTP is explicitly set outside pinned_ca_private.
	if !isAllowedScheme(parsed.Scheme, parsed.Hostname(), policy, allowLoopbackHTTP) {
		return ErrInvalidProviderURL
	}
	// If the hostname is a literal IP, reject zone qualifiers everywhere and enforce egress IP policy for network-backed modes.
	if addr, parseErr := netip.ParseAddr(parsed.Hostname()); parseErr == nil {
		// Reject IPv6 scope zones on all provider URLs.
		if addr.Zone() != "" {
			return ErrBlockedAddress
		}
		// Enforce egress IP policy up front whenever the provider performs outbound HTTP calls.
		if policy != NetworkPolicyStaticJWKS && !isAddressAllowed(addr, policy, allowLoopbackHTTP) {
			return ErrBlockedAddress
		}
	}
	return nil
}

// isAllowedScheme checks whether scheme is permitted for host under policy and allowLoopbackHTTP.
func isAllowedScheme(scheme, host, policy string, allowLoopbackHTTP bool) bool {
	// HTTPS is always valid for every network policy.
	if scheme == "https" {
		return true
	}
	// Plain HTTP is strictly limited to loopback targets (127.0.0.1 / [::1]) in dev/test mode under non-pinned-CA policies.
	if scheme == "http" && allowLoopbackHTTP && policy != NetworkPolicyPinnedCAPrivate && isStrictLoopbackLiteral(host) {
		return true
	}
	return false
}

// isStrictLoopbackLiteral reports whether host is a literal IPv4 or IPv6 loopback IP (such as 127.0.0.1 or ::1).
func isStrictLoopbackLiteral(host string) bool {
	addr, err := netip.ParseAddr(host)
	// Require an exact unzoned loopback IP literal rather than an arbitrary hostname.
	if err != nil || addr.Zone() != "" {
		return false
	}
	return addr.Unmap().IsLoopback()
}

// ValidateProviderConfig validates all security, network, CA, and static-JWKS invariants of a ProviderConfig.
func ValidateProviderConfig(provider ProviderConfig) error {
	policy := effectiveNetworkPolicy(provider.NetworkPolicy)
	// Reject unknown network policies immediately.
	if !isValidNetworkPolicy(policy) {
		return fmt.Errorf("%w: unsupported network_policy %q", ErrInvalidProviderConfig, provider.NetworkPolicy)
	}
	// Issuer and expected_audience must always be non-empty.
	if strings.TrimSpace(provider.Issuer) == "" || strings.TrimSpace(provider.ExpectedAudience) == "" {
		return fmt.Errorf("%w: issuer and expected_audience are required", ErrInvalidProviderConfig)
	}
	// Validate issuer URL against strict no-userinfo/no-query/no-fragment and scheme rules.
	if err := ValidateProviderURL(provider.Issuer, policy, provider.AllowLoopbackHTTP); err != nil {
		return fmt.Errorf("%w: invalid issuer: %v", ErrInvalidProviderConfig, err)
	}
	// Validate explicitly supplied algorithm lists strictly against the asymmetric universe.
	if len(provider.AllowedAlgs) > 0 {
		if err := ValidateAllowedAlgs(provider.AllowedAlgs); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidProviderConfig, err)
		}
	}
	// Validate clock skew and TTL bounds against schema limits.
	if provider.MaxClockSkewSec < 0 || provider.MaxClockSkewSec > MaxAllowedClockSkewSec {
		return fmt.Errorf("%w: max_clock_skew_sec must be between 0 and %d", ErrInvalidProviderConfig, MaxAllowedClockSkewSec)
	}
	if provider.JWKSCacheTTLSec != 0 && (provider.JWKSCacheTTLSec < int(MinJWKSCacheTTL.Seconds()) || provider.JWKSCacheTTLSec > int(MaxJWKSCacheTTL.Seconds())) {
		return fmt.Errorf("%w: jwks_cache_ttl_sec must be between 60 and 86400", ErrInvalidProviderConfig)
	}
	if provider.MaxAssertionTTLSec != 0 && (provider.MaxAssertionTTLSec < 60 || provider.MaxAssertionTTLSec > MaxAllowedAssertionTTLSec) {
		return fmt.Errorf("%w: max_assertion_ttl_sec must be between 60 and 86400", ErrInvalidProviderConfig)
	}
	return validateProviderPolicyRequirements(provider, policy)
}

// validateProviderPolicyRequirements checks policy-specific requirements for static_jwks, pinned_ca_private, and public_only.
func validateProviderPolicyRequirements(provider ProviderConfig, policy string) error {
	// Enforce each network policy's mandatory credentials and URLs.
	switch policy {
	case NetworkPolicyStaticJWKS:
		// Static JWKS mode requires a valid, non-empty asymmetric JWKS document and makes zero outbound calls.
		if len(provider.StaticJWKS) == 0 {
			return fmt.Errorf("%w: static_jwks policy requires non-empty static_jwks", ErrInvalidProviderConfig)
		}
		if _, err := ParseJWKS(provider.StaticJWKS); err != nil {
			return fmt.Errorf("%w: invalid static_jwks: %v", ErrInvalidProviderConfig, err)
		}
		return nil
	case NetworkPolicyPinnedCAPrivate:
		// Pinned-CA private mode requires both a valid PEM CA bundle and a valid HTTPS jwks_uri.
		if _, err := parseCABundlePEM(provider.CABundlePEM); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidProviderConfig, err)
		}
		if err := ValidateProviderURL(provider.JWKSURI, policy, provider.AllowLoopbackHTTP); err != nil {
			return fmt.Errorf("%w: invalid jwks_uri: %v", ErrInvalidProviderConfig, err)
		}
		return validateOptionalDiscoveryURI(provider, policy)
	case NetworkPolicyPublicOnly:
		// Public-only mode requires a valid public HTTPS jwks_uri and optional valid CA bundle if provided.
		if err := ValidateProviderURL(provider.JWKSURI, policy, provider.AllowLoopbackHTTP); err != nil {
			return fmt.Errorf("%w: invalid jwks_uri: %v", ErrInvalidProviderConfig, err)
		}
		if strings.TrimSpace(provider.CABundlePEM) != "" {
			if _, err := parseCABundlePEM(provider.CABundlePEM); err != nil {
				return fmt.Errorf("%w: %v", ErrInvalidProviderConfig, err)
			}
		}
		return validateOptionalDiscoveryURI(provider, policy)
	default:
		return ErrInvalidProviderConfig
	}
}

// validateOptionalDiscoveryURI validates provider.DiscoveryURI when explicitly populated.
func validateOptionalDiscoveryURI(provider ProviderConfig, policy string) error {
	// DiscoveryURI is optional when JWKSURI is directly configured.
	if provider.DiscoveryURI == "" {
		return nil
	}
	if err := ValidateProviderURL(provider.DiscoveryURI, policy, provider.AllowLoopbackHTTP); err != nil {
		return fmt.Errorf("%w: invalid discovery_uri: %v", ErrInvalidProviderConfig, err)
	}
	return nil
}

// parseCABundlePEM parses a non-empty PEM CA certificate bundle into an isolated x509.CertPool.
func parseCABundlePEM(pemData string) (*x509.CertPool, error) {
	// Reject empty or whitespace-only CA bundles fail-closed.
	if strings.TrimSpace(pemData) == "" {
		return nil, fmt.Errorf("%w: CA bundle is empty", ErrInvalidCABundle)
	}
	pool := x509.NewCertPool()
	// Require at least one valid X.509 certificate block in the PEM input.
	if !pool.AppendCertsFromPEM([]byte(pemData)) {
		return nil, fmt.Errorf("%w: failed to parse any PEM certificates", ErrInvalidCABundle)
	}
	return pool, nil
}

// isUnconditionallyBlocked reports whether addr falls in IMDS, link-local, NAT64, multicast, or unspecified ranges.
func isUnconditionallyBlocked(addr netip.Addr) bool {
	// Unmap IPv4-mapped IPv6 addresses first so ::ffff:169.254.169.254 cannot bypass IPv4 rules.
	addr = addr.Unmap()
	// Reject invalid addresses, zone-qualified IPv6, unspecified, multicast, or link-local addresses everywhere.
	if !addr.IsValid() || addr.Zone() != "" || addr.IsUnspecified() || addr.IsMulticast() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() {
		return true
	}
	for _, prefix := range unconditionalBlockedPrefixes {
		// Cloud IMDS (169.254.0.0/16, fd00:ec2::254, 100.100.100.200) and NAT64 are never allowed.
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// isAddressAllowed evaluates whether a resolved IP address is permitted under policy and allowLoopbackHTTP.
func isAddressAllowed(addr netip.Addr, policy string, allowLoopbackHTTP bool) bool {
	addr = addr.Unmap()
	// Unconditionally deny IMDS, link-local, NAT64, multicast, and unspecified ranges in ALL modes.
	if isUnconditionallyBlocked(addr) {
		return false
	}
	// Loopback is blocked in production and permitted only when explicitly opted in for dev/tests.
	if addr.IsLoopback() {
		return allowLoopbackHTTP
	}
	// Dispatch remaining checks by network policy.
	switch policy {
	case NetworkPolicyPinnedCAPrivate:
		// Private RFC1918/ULA/CGNAT and global unicast targets are permitted once IMDS/link-local/loopback checks pass.
		return addr.IsGlobalUnicast() || addr.IsPrivate()
	case NetworkPolicyPublicOnly:
		// Public-only blocks RFC1918, ULA, CGNAT, documentation, benchmarking, and 6to4 ranges.
		if !addr.IsGlobalUnicast() || addr.IsPrivate() {
			return false
		}
		for _, prefix := range publicOnlyBlockedPrefixes {
			// Reject special-purpose non-public ranges before dialing.
			if prefix.Contains(addr) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// ipLookupFunc abstracts DNS resolution for deterministic SSRF testing without network access.
type ipLookupFunc func(ctx context.Context, host string) ([]netip.Addr, error)

// JWKSFetcher performs SSRF-hardened, dial-once HTTP fetches for OIDC discovery and JWKS documents.
type JWKSFetcher struct {
	timeout  time.Duration
	lookupIP ipLookupFunc
}

// NewJWKSFetcher constructs a hardened JWKSFetcher with the default 10-second timeout and system resolver.
func NewJWKSFetcher() *JWKSFetcher {
	return &JWKSFetcher{
		timeout:  DefaultJWKSHTTPTimeout,
		lookupIP: defaultLookupNetIP,
	}
}

// defaultLookupNetIP resolves host using the standard Go DNS resolver.
func defaultLookupNetIP(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// FetchJWKSResult holds a parsed KeySet and the server's Cache-Control header value from one JWKS fetch.
type FetchJWKSResult struct {
	KeySet       *KeySet
	CacheControl string
}

// FetchJWKS retrieves and strictly parses a provider's JWKS document (or static JWKS with zero HTTP I/O).
func (f *JWKSFetcher) FetchJWKS(ctx context.Context, provider ProviderConfig) (*FetchJWKSResult, error) {
	policy := effectiveNetworkPolicy(provider.NetworkPolicy)
	// Static JWKS mode never touches the network or DNS resolver.
	if policy == NetworkPolicyStaticJWKS {
		// Require non-empty static JWKS JSON.
		if len(provider.StaticJWKS) == 0 {
			return nil, fmt.Errorf("%w: static_jwks is empty", ErrInvalidProviderConfig)
		}
		ks, err := ParseJWKS(provider.StaticJWKS)
		// Propagate strict JWK/JWKS validation failures.
		if err != nil {
			return nil, err
		}
		return &FetchJWKSResult{KeySet: ks}, nil
	}
	// Validate target jwks_uri before constructing an isolated transport.
	if err := ValidateProviderURL(provider.JWKSURI, policy, provider.AllowLoopbackHTTP); err != nil {
		return nil, err
	}
	body, cacheControl, err := f.fetchJSONDocument(ctx, provider.JWKSURI, provider, policy)
	// Propagate SSRF, redirect, size-limit, or transport failures without leaking raw upstream errors.
	if err != nil {
		return nil, err
	}
	ks, err := ParseJWKS(body)
	// Strictly validate every key in the downloaded JWKS document.
	if err != nil {
		return nil, err
	}
	return &FetchJWKSResult{
		KeySet:       ks,
		CacheControl: cacheControl,
	}, nil
}

// oidcDiscoveryDoc models the subset of RFC 8414 / OIDC Discovery fields inspected during auto-discovery.
type oidcDiscoveryDoc struct {
	Issuer  string `json:"issuer"`
	JWKSURI string `json:"jwks_uri"`
}

// DiscoverJWKSURI fetches <issuer>/.well-known/openid-configuration using the provider's SSRF transport and validates issuer and jwks_uri.
func (f *JWKSFetcher) DiscoverJWKSURI(ctx context.Context, provider ProviderConfig) (string, error) {
	policy := effectiveNetworkPolicy(provider.NetworkPolicy)
	// Static JWKS providers must never perform outbound network discovery.
	if policy == NetworkPolicyStaticJWKS {
		return "", fmt.Errorf("%w: discovery is disabled for static_jwks policy", ErrInvalidProviderConfig)
	}
	// Validate issuer URL before deriving the discovery endpoint.
	if err := ValidateProviderURL(provider.Issuer, policy, provider.AllowLoopbackHTTP); err != nil {
		return "", err
	}
	discoveryURL := provider.DiscoveryURI
	// Derive standard OIDC discovery path when an explicit discovery_uri is not configured.
	if discoveryURL == "" {
		discoveryURL = strings.TrimRight(provider.Issuer, "/") + "/.well-known/openid-configuration"
	}
	// Re-validate the final discovery URL under the exact same URL and network-policy rules.
	if err := ValidateProviderURL(discoveryURL, policy, provider.AllowLoopbackHTTP); err != nil {
		return "", err
	}

	body, _, err := f.fetchJSONDocument(ctx, discoveryURL, provider, policy)
	// Propagate SSRF, redirect, TLS, or bounded-read errors fail-closed.
	if err != nil {
		return "", err
	}
	// Reject duplicate keys in the discovery document before decoding fields.
	if err := validateJSONObjectNoDuplicates(body); err != nil {
		return "", fmt.Errorf("%w: invalid discovery JSON", ErrJWKSFetchFailed)
	}
	var doc oidcDiscoveryDoc
	// Strictly decode one JSON object with no trailing data.
	if err := decodeSingleJSON(body, &doc); err != nil {
		return "", fmt.Errorf("%w: invalid discovery JSON", ErrJWKSFetchFailed)
	}
	// RFC 8414 / OIDC Discovery requires exact match between discovered issuer and configured provider issuer.
	if doc.Issuer != provider.Issuer {
		return "", ErrDiscoveryMismatch
	}
	// Validate the discovered jwks_uri against the exact same URL, scheme, and SSRF policy rules.
	if err := ValidateProviderURL(doc.JWKSURI, policy, provider.AllowLoopbackHTTP); err != nil {
		return "", fmt.Errorf("%w: discovered jwks_uri rejected: %v", ErrInvalidProviderURL, err)
	}
	return doc.JWKSURI, nil
}

// DiscoverJWKSURI is a package-level helper performing SSRF-hardened OIDC discovery with a default JWKSFetcher.
func DiscoverJWKSURI(ctx context.Context, provider ProviderConfig) (string, error) {
	return NewJWKSFetcher().DiscoverJWKSURI(ctx, provider)
}

// fetchJSONDocument executes one bounded, redirect-free, decompression-disabled HTTP GET using dial-once SSRF validation.
func (f *JWKSFetcher) fetchJSONDocument(ctx context.Context, targetURL string, provider ProviderConfig, policy string) ([]byte, string, error) {
	tlsCfg, err := buildTLSConfig(provider, policy)
	// Fail closed if pinned CA configuration is missing or unparseable.
	if err != nil {
		return nil, "", err
	}

	client, cleanup := f.buildHTTPClient(policy, provider.AllowLoopbackHTTP, tlsCfg)
	defer cleanup()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	// Reject malformed request construction.
	if err != nil {
		return nil, "", ErrInvalidProviderURL
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "identity")

	resp, err := client.Do(req)
	// Classify known security blocks (redirects, blocked IPs) cleanly without leaking internal resolver/host details.
	if err != nil {
		return nil, "", classifyFetchError(err)
	}
	defer resp.Body.Close()

	// Only HTTP 200 OK responses are accepted for JWKS and discovery metadata.
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("%w: unexpected HTTP status %d", ErrJWKSFetchFailed, resp.StatusCode)
	}

	// Enforce a strict 256 KiB read cap via both MaxBytesReader and LimitReader to neutralize memory/zip-bomb DoS.
	limited := http.MaxBytesReader(nil, resp.Body, MaxJWKSResponseBytes)
	body, readErr := io.ReadAll(io.LimitReader(limited, MaxJWKSResponseBytes+1))
	// Reject truncated or oversized payloads fail-closed.
	if readErr != nil {
		var maxErr *http.MaxBytesError
		if errors.As(readErr, &maxErr) {
			return nil, "", ErrResponseTooLarge
		}
		return nil, "", ErrJWKSFetchFailed
	}
	// Double-check byte length in case the stream delivered more than MaxJWKSResponseBytes.
	if len(body) > MaxJWKSResponseBytes {
		return nil, "", ErrResponseTooLarge
	}
	return body, resp.Header.Get("Cache-Control"), nil
}

// buildTLSConfig constructs a TLS >= 1.2 client config with optional or mandatory pinned CA roots.
func buildTLSConfig(provider ProviderConfig, policy string) (*tls.Config, error) {
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
	}
	// pinned_ca_private strictly requires a valid CA bundle and pins RootCAs exclusively to that bundle.
	if policy == NetworkPolicyPinnedCAPrivate {
		pool, err := parseCABundlePEM(provider.CABundlePEM)
		if err != nil {
			return nil, err
		}
		tlsCfg.RootCAs = pool
		return tlsCfg, nil
	}
	// In public_only mode, an optional administrator-provided CA bundle pins RootCAs if supplied.
	if strings.TrimSpace(provider.CABundlePEM) != "" {
		pool, err := parseCABundlePEM(provider.CABundlePEM)
		if err != nil {
			return nil, err
		}
		tlsCfg.RootCAs = pool
	}
	return tlsCfg, nil
}

// buildHTTPClient constructs an isolated, proxy-free, redirect-rejecting HTTP client with dial-once IP enforcement.
func (f *JWKSFetcher) buildHTTPClient(policy string, allowLoopbackHTTP bool, tlsCfg *tls.Config) (*http.Client, func()) {
	timeout := f.timeout
	// Default zero timeouts to the 10-second safety bound.
	if timeout <= 0 {
		timeout = DefaultJWKSHTTPTimeout
	}
	transport := &http.Transport{
		Proxy:                  nil,
		DialContext:            f.makeDialContext(policy, allowLoopbackHTTP),
		TLSClientConfig:        tlsCfg,
		TLSHandshakeTimeout:    5 * time.Second,
		ResponseHeaderTimeout:  timeout,
		MaxResponseHeaderBytes: maxResponseHeaderBytes,
		DisableCompression:     true,
		DisableKeepAlives:      true,
	}
	client := &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			// Unconditionally block every redirect to prevent SSRF pivots across hosts or schemes.
			return ErrRedirectBlocked
		},
	}
	return client, transport.CloseIdleConnections
}

// makeDialContext returns a dial-once DialContext that resolves DNS once, validates every IP, and dials only admitted literals.
func (f *JWKSFetcher) makeDialContext(policy string, allowLoopbackHTTP bool) func(ctx context.Context, network, address string) (net.Conn, error) {
	lookup := f.lookupIP
	// Fall back to the system resolver if the fetcher was zero-initialized.
	if lookup == nil {
		lookup = defaultLookupNetIP
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		// Require standard host:port targets produced by net/http.
		if err != nil || host == "" || port == "" {
			return nil, ErrInvalidProviderURL
		}
		addrs, err := resolveAddressesOnce(ctx, lookup, host)
		// Fail closed on DNS lookup failures or empty answer sets.
		if err != nil || len(addrs) == 0 {
			return nil, ErrJWKSFetchFailed
		}
		for _, ip := range addrs {
			// Reject mixed allowed/disallowed DNS answer sets rather than picking a fallback address.
			if !isAddressAllowed(ip, policy, allowLoopbackHTTP) {
				return nil, ErrBlockedAddress
			}
		}
		return dialValidatedAddrs(ctx, network, port, addrs)
	}
}

// resolveAddressesOnce parses a literal IP directly or executes a single DNS lookup.
func resolveAddressesOnce(ctx context.Context, lookup ipLookupFunc, host string) ([]netip.Addr, error) {
	// Avoid DNS lookups when the target host is already a literal IP address.
	if addr, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{addr}, nil
	}
	return lookup(ctx, host)
}

// dialValidatedAddrs dials the already-validated IP literals directly without any second DNS lookup.
func dialValidatedAddrs(ctx context.Context, network, port string, addrs []netip.Addr) (net.Conn, error) {
	dialer := net.Dialer{Timeout: 5 * time.Second}
	var lastErr error
	for _, ip := range addrs {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		// Return the first successfully established TCP connection to an admitted IP literal.
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// classifyFetchError preserves explicit security sentinel errors while redacting raw transport/DNS internals.
func classifyFetchError(err error) error {
	// Preserve redirect sentinel so callers and tests can detect blocked redirects cleanly.
	if errors.Is(err, ErrRedirectBlocked) {
		return ErrRedirectBlocked
	}
	// Preserve SSRF blocked-address sentinel so callers can distinguish policy blocks from transient failures.
	if errors.Is(err, ErrBlockedAddress) {
		return ErrBlockedAddress
	}
	// Preserve URL validation sentinel if triggered inside the transport.
	if errors.Is(err, ErrInvalidProviderURL) {
		return ErrInvalidProviderURL
	}
	return ErrJWKSFetchFailed
}

// JWKSCacheOptions configures singleflight JWKS caching, forced-refresh throttling, and test hooks.
type JWKSCacheOptions struct {
	MinForcedRefreshInterval time.Duration
	Fetcher                  *JWKSFetcher
	Now                      func() time.Time
}

// jwksCacheEntry stores one cached KeySet along with its provider config fingerprint and expiration time.
type jwksCacheEntry struct {
	fingerprint string
	keySet      *KeySet
	expiresAt   time.Time
}

// jwksFlight coordinates singleflight coalescing for concurrent callers fetching the same provider JWKS.
type jwksFlight struct {
	done   chan struct{}
	keySet *KeySet
	err    error
}

// JWKSCache caches validated provider KeySets with singleflight coalescing, Cache-Control clamping, and unknown-kid throttling.
type JWKSCache struct {
	fetcher                  *JWKSFetcher
	minForcedRefreshInterval time.Duration
	now                      func() time.Time

	mu                sync.Mutex
	entries           map[string]*jwksCacheEntry
	inflight          map[string]*jwksFlight
	lastForcedRefresh map[string]time.Time
}

// NewJWKSCache constructs a concurrency-safe singleflight JWKSCache.
func NewJWKSCache(opts JWKSCacheOptions) *JWKSCache {
	fetcher := opts.Fetcher
	// Default to the hardened stdlib JWKSFetcher when none is supplied.
	if fetcher == nil {
		fetcher = NewJWKSFetcher()
	}
	minRefresh := opts.MinForcedRefreshInterval
	// Enforce the 30-second forced-refresh throttle by default when unspecified or non-positive.
	if minRefresh <= 0 {
		minRefresh = DefaultMinForcedRefreshInterval
	}
	nowFn := opts.Now
	// Default to wall-clock time unless a deterministic test clock is injected.
	if nowFn == nil {
		nowFn = time.Now
	}
	return &JWKSCache{
		fetcher:                  fetcher,
		minForcedRefreshInterval: minRefresh,
		now:                      nowFn,
		entries:                  make(map[string]*jwksCacheEntry),
		inflight:                 make(map[string]*jwksFlight),
		lastForcedRefresh:        make(map[string]time.Time),
	}
}

// Invalidate evicts cached JWKS state and refresh timestamps for providerID (e.g. on provider update/delete).
func (c *JWKSCache) Invalidate(providerID string) {
	// Ignore nil caches or empty provider identifiers safely.
	if c == nil || providerID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, providerID)
	delete(c.lastForcedRefresh, providerID)
}

// DiscoverJWKSURI delegates SSRF-hardened OIDC discovery to the cache's underlying JWKSFetcher.
func (c *JWKSCache) DiscoverJWKSURI(ctx context.Context, provider ProviderConfig) (string, error) {
	return c.fetcher.DiscoverJWKSURI(ctx, provider)
}

// GetKeySet returns a cached valid KeySet or performs a singleflight-coalesced fetch for provider.
func (c *JWKSCache) GetKeySet(ctx context.Context, provider ProviderConfig) (*KeySet, error) {
	cacheKey := providerCacheKey(provider)
	fp := providerConfigFingerprint(provider)
	now := c.now()

	c.mu.Lock()
	// Serve directly from cache when config matches and TTL has not expired.
	if entry, ok := c.entries[cacheKey]; ok && entry.fingerprint == fp && now.Before(entry.expiresAt) {
		ks := entry.keySet
		c.mu.Unlock()
		return ks, nil
	}
	// Coalesce onto an already running fetch for the same provider key.
	if flight, ok := c.inflight[cacheKey]; ok {
		c.mu.Unlock()
		return waitForFlight(ctx, flight)
	}
	flight := &jwksFlight{done: make(chan struct{})}
	c.inflight[cacheKey] = flight
	c.mu.Unlock()

	return c.runFlight(ctx, cacheKey, fp, provider, flight)
}

// RefreshForUnknownKID performs a singleflight forced JWKS refresh unless throttled by MinForcedRefreshInterval.
func (c *JWKSCache) RefreshForUnknownKID(ctx context.Context, provider ProviderConfig) (*KeySet, bool, error) {
	// Static JWKS providers never execute outbound refreshes on unknown kid.
	if effectiveNetworkPolicy(provider.NetworkPolicy) == NetworkPolicyStaticJWKS {
		ks, err := c.GetKeySet(ctx, provider)
		return ks, false, err
	}

	cacheKey := providerCacheKey(provider)
	fp := providerConfigFingerprint(provider)
	now := c.now()

	c.mu.Lock()
	// Coalesce concurrent unknown-kid callers onto an already running refresh flight.
	if flight, ok := c.inflight[cacheKey]; ok {
		c.mu.Unlock()
		ks, err := waitForFlight(ctx, flight)
		return ks, err == nil, err
	}
	// Enforce at most 1 forced unknown-kid refresh per provider per MinForcedRefreshInterval (default 30s).
	if last, hasLast := c.lastForcedRefresh[cacheKey]; hasLast && now.Sub(last) < c.minForcedRefreshInterval {
		var cached *KeySet
		if entry, ok := c.entries[cacheKey]; ok && entry.fingerprint == fp {
			cached = entry.keySet
		}
		c.mu.Unlock()
		return cached, false, nil
	}
	// Record the forced-refresh timestamp BEFORE releasing the lock to prevent kid-flood races.
	c.lastForcedRefresh[cacheKey] = now
	flight := &jwksFlight{done: make(chan struct{})}
	c.inflight[cacheKey] = flight
	c.mu.Unlock()

	ks, err := c.runFlight(ctx, cacheKey, fp, provider, flight)
	return ks, err == nil, err
}

// runFlight executes one outbound/static JWKS fetch as the singleflight leader and notifies all waiters.
func (c *JWKSCache) runFlight(ctx context.Context, cacheKey, fp string, provider ProviderConfig, flight *jwksFlight) (*KeySet, error) {
	res, err := c.fetcher.FetchJWKS(ctx, provider)

	c.mu.Lock()
	// Store freshly fetched keys with Cache-Control-clamped TTL on success.
	if err == nil && res != nil && res.KeySet != nil {
		ttl := computeJWKSCacheTTL(res.CacheControl, provider.JWKSCacheTTLSec)
		c.entries[cacheKey] = &jwksCacheEntry{
			fingerprint: fp,
			keySet:      res.KeySet,
			expiresAt:   c.now().Add(ttl),
		}
		flight.keySet = res.KeySet
	} else {
		flight.err = err
	}
	delete(c.inflight, cacheKey)
	close(flight.done)
	c.mu.Unlock()

	return flight.keySet, flight.err
}

// waitForFlight waits for a coalesced singleflight result while respecting caller context cancellation.
func waitForFlight(ctx context.Context, flight *jwksFlight) (*KeySet, error) {
	select {
	case <-flight.done:
		return flight.keySet, flight.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// computeJWKSCacheTTL parses Cache-Control max-age and clamps the resulting TTL strictly to [60s, provider.JWKSCacheTTL].
func computeJWKSCacheTTL(cacheControl string, providerTTLSec int) time.Duration {
	maxTTL := effectiveProviderMaxTTL(providerTTLSec)
	maxAge, hasMaxAge, noCache := parseCacheControlMaxAge(cacheControl)
	// Treat no-store/no-cache directives as requesting the minimum safe cache duration (60s).
	if noCache {
		return MinJWKSCacheTTL
	}
	// Fall back to the provider's configured max TTL when no max-age directive is present.
	if !hasMaxAge {
		return maxTTL
	}
	// Clamp short max-age values up to 60s to prevent hot-looping external IdPs.
	if maxAge < MinJWKSCacheTTL {
		return MinJWKSCacheTTL
	}
	// Clamp long max-age values down to the provider's configured upper bound.
	if maxAge > maxTTL {
		return maxTTL
	}
	return maxAge
}

// effectiveProviderMaxTTL normalizes providerTTLSec into [MinJWKSCacheTTL, MaxJWKSCacheTTL].
func effectiveProviderMaxTTL(providerTTLSec int) time.Duration {
	// Default unset provider cache TTL to 15 minutes.
	if providerTTLSec <= 0 {
		return DefaultJWKSCacheTTL
	}
	ttl := time.Duration(providerTTLSec) * time.Second
	// Never permit a cache TTL ceiling below the 60-second floor.
	if ttl < MinJWKSCacheTTL {
		return MinJWKSCacheTTL
	}
	// Cap maximum cache lifetime at 24 hours.
	if ttl > MaxJWKSCacheTTL {
		return MaxJWKSCacheTTL
	}
	return ttl
}

// parseCacheControlMaxAge extracts the max-age duration and no-cache/no-store flags from an HTTP Cache-Control header.
func parseCacheControlMaxAge(header string) (time.Duration, bool, bool) {
	// Empty headers supply no caching directives.
	if strings.TrimSpace(header) == "" {
		return 0, false, false
	}
	var (
		maxAge    time.Duration
		hasMaxAge bool
		noCache   bool
	)
	for _, rawPart := range strings.Split(header, ",") {
		part := strings.TrimSpace(rawPart)
		// Skip empty comma-separated segments cleanly.
		if part == "" {
			continue
		}
		lower := strings.ToLower(part)
		// Note no-store / no-cache directives so they clamp to the 60-second minimum floor.
		if lower == "no-store" || lower == "no-cache" {
			noCache = true
			continue
		}
		// Extract numeric delta-seconds from max-age=<seconds>.
		if strings.HasPrefix(lower, "max-age=") {
			val := strings.Trim(strings.TrimSpace(part[len("max-age="):]), `"`)
			secs, err := strconv.ParseInt(val, 10, 64)
			// Accept only non-negative integer delta-seconds per RFC 9111.
			if err == nil && secs >= 0 {
				// Guard against time.Duration overflow on huge upstream headers before clamping.
				if secs > int64(MaxJWKSCacheTTL/time.Second) {
					secs = int64(MaxJWKSCacheTTL / time.Second)
				}
				maxAge = time.Duration(secs) * time.Second
				hasMaxAge = true
			}
		}
	}
	return maxAge, hasMaxAge, noCache
}

// providerCacheKey returns the stable cache lookup key for a ProviderConfig.
func providerCacheKey(provider ProviderConfig) string {
	// Prefer explicit database provider ID when populated.
	if provider.ID != "" {
		return provider.ID
	}
	return provider.Issuer + "|" + provider.JWKSURI + "|" + effectiveNetworkPolicy(provider.NetworkPolicy)
}

// providerConfigFingerprint hashes network and trust settings so in-place config edits never reuse stale JWKS.
func providerConfigFingerprint(provider ProviderConfig) string {
	h := sha256.New()
	_, _ = h.Write([]byte(provider.Issuer))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(provider.JWKSURI))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(effectiveNetworkPolicy(provider.NetworkPolicy)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(provider.CABundlePEM))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(provider.StaticJWKS)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strconv.Itoa(provider.JWKSCacheTTLSec)))
	// Distinguish AllowLoopbackHTTP so dev/prod config changes cannot share cached entries.
	if provider.AllowLoopbackHTTP {
		_, _ = h.Write([]byte{1})
	} else {
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}
