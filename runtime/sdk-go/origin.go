package fused

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

const (
	errInvalidOriginMsg = "Invalid Fused Engine origin"
	errHTTPSRequiredMsg = "Fused Engine requires HTTPS; plaintext HTTP is restricted to loopback IPs"
)

// ValidateEngineOrigin validates and normalizes a Fused Engine HTTP(S) origin.
//
// Enforces HTTPS everywhere except explicit IPv4 127.x.x.x and IPv6 ::1 loopback IP literals,
// rejecting http://localhost, embedded credentials, queries, fragments, control chars, and non-root paths.
func ValidateEngineOrigin(raw string) (string, error) {
	// Reject empty strings, surrounding whitespace, control characters, and URL pollution markers upfront.
	if raw == "" || strings.TrimSpace(raw) != raw || hasForbiddenOriginChar(raw) {
		return "", errors.New(errInvalidOriginMsg)
	}
	schemeSep := strings.Index(raw, "://")
	// Require an explicit scheme separator so raw path segments are checked prior to URL normalization.
	if schemeSep <= 0 {
		return "", errors.New(errInvalidOriginMsg)
	}
	scheme := strings.ToLower(raw[:schemeSep])
	// Restrict the HTTP client strictly to http and https schemes.
	if scheme != "http" && scheme != "https" {
		return "", errors.New(errInvalidOriginMsg)
	}

	afterScheme := raw[schemeSep+3:]
	firstSlash := strings.IndexByte(afterScheme, '/')
	// Reject any non-root path segment (including /foo/.., /./, or //) before normalization can collapse it.
	if firstSlash != -1 && firstSlash != len(afterScheme)-1 {
		return "", errors.New(errInvalidOriginMsg)
	}

	authority := afterScheme
	// Strip an optional single trailing root slash before parsing host[:port].
	if firstSlash != -1 {
		authority = afterScheme[:firstSlash]
	}

	host, port, isLoopback, err := parseOriginAuthority(authority)
	// Surface malformed host or port syntax as a fixed error without echoing caller input.
	if err != nil {
		return "", errors.New(errInvalidOriginMsg)
	}

	// Cross-check with net/url as defense-in-depth against URL parser differentials.
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Opaque != "" {
		return "", errors.New(errInvalidOriginMsg)
	}
	// Guarantee parsed path remains strictly root or empty.
	if parsed.Path != "" && parsed.Path != "/" {
		return "", errors.New(errInvalidOriginMsg)
	}

	// Confine plaintext HTTP strictly to explicit loopback IPs so bearer tokens never traverse remote links unencrypted.
	if scheme == "http" && !isLoopback {
		return "", errors.New(errHTTPSRequiredMsg)
	}

	// Strip default ports (443 for HTTPS, 80 for HTTP) to match canonical WHATWG origin serialization.
	if (scheme == "https" && port == 443) || (scheme == "http" && port == 80) {
		port = 0
	}
	// Emit canonical scheme://host or scheme://host:port without any trailing slash.
	if port > 0 {
		return fmt.Sprintf("%s://%s:%d", scheme, host, port), nil
	}
	return fmt.Sprintf("%s://%s", scheme, host), nil
}

// hasForbiddenOriginChar checks for control bytes, whitespace, backslashes, queries, fragments, credentials, or escapes.
func hasForbiddenOriginChar(raw string) bool {
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		// Reject ASCII control chars, whitespace, DEL, and URL pollution delimiters.
		if b <= 0x20 || b == 0x7f || b == '\\' || b == '?' || b == '#' || b == '@' || b == '%' {
			return true
		}
	}
	return false
}

// parseOriginAuthority parses host[:port], returning canonical host, numeric port (0 if omitted), and loopback status.
func parseOriginAuthority(authority string) (string, int, bool, error) {
	// Reject empty authorities before slicing host/port components.
	if authority == "" {
		return "", 0, false, errors.New(errInvalidOriginMsg)
	}
	// Handle RFC 3986 bracketed IPv6 literals separately from DNS / IPv4 authorities.
	if authority[0] == '[' {
		return parseBracketedIPv6Authority(authority)
	}
	// Reject stray brackets in non-IPv6 authorities.
	if strings.ContainsAny(authority, "[]") {
		return "", 0, false, errors.New(errInvalidOriginMsg)
	}

	rawHost := authority
	port := 0
	// Parse an optional single `:port` suffix while rejecting multiple colons.
	if colonIdx := strings.IndexByte(authority, ':'); colonIdx != -1 {
		// Reject multiple colons outside IPv6 brackets.
		if strings.LastIndexByte(authority, ':') != colonIdx {
			return "", 0, false, errors.New(errInvalidOriginMsg)
		}
		rawHost = authority[:colonIdx]
		parsedPort, err := parseStrictPort(authority[colonIdx+1:])
		// Reject invalid or out-of-range TCP ports.
		if err != nil {
			return "", 0, false, err
		}
		port = parsedPort
	}

	// Restrict non-IPv6 hostnames strictly to RFC 1123 characters (rejecting WHATWG-forbidden delimiters).
	if !isValidHostname(rawHost) {
		return "", 0, false, errors.New(errInvalidOriginMsg)
	}
	canonicalHost := strings.ToLower(rawHost)
	addr, err := netip.ParseAddr(canonicalHost)
	// Plaintext IPv4 loopback permits strictly canonical dotted-decimal 127.x.x.x literals (not localhost).
	isLoopback := err == nil && addr.Is4() && addr.IsLoopback()
	return canonicalHost, port, isLoopback, nil
}

// parseBracketedIPv6Authority parses `[ipv6]` or `[ipv6]:port`, compressing the IPv6 literal canonically.
func parseBracketedIPv6Authority(authority string) (string, int, bool, error) {
	closeIdx := strings.IndexByte(authority, ']')
	// Require a closing bracket enclosing a non-empty IPv6 literal.
	if closeIdx <= 1 {
		return "", 0, false, errors.New(errInvalidOriginMsg)
	}
	ipText := authority[1:closeIdx]
	remainder := authority[closeIdx+1:]

	addr, err := netip.ParseAddr(ipText)
	// Require a pure IPv6 literal without zone identifiers or IPv4-mapped 4-in-6 forms.
	if err != nil || !addr.Is6() || addr.Is4In6() || addr.Zone() != "" {
		return "", 0, false, errors.New(errInvalidOriginMsg)
	}

	port := 0
	// Validate optional `:port` suffix immediately following the closing bracket.
	if remainder != "" {
		// Require an explicit colon delimiter before the port digits.
		if remainder[0] != ':' {
			return "", 0, false, errors.New(errInvalidOriginMsg)
		}
		parsedPort, err := parseStrictPort(remainder[1:])
		// Reject malformed or out-of-range TCP ports.
		if err != nil {
			return "", 0, false, err
		}
		port = parsedPort
	}
	return "[" + addr.String() + "]", port, addr.IsLoopback(), nil
}

// parseStrictPort parses a decimal TCP port strictly within 1..65535.
func parseStrictPort(raw string) (int, error) {
	// Require 1..5 ASCII decimal digits so signs, spaces, or empty ports fail closed.
	if len(raw) == 0 || len(raw) > 5 {
		return 0, errors.New(errInvalidOriginMsg)
	}
	for i := 0; i < len(raw); i++ {
		// Reject any non-digit byte before calling strconv.Atoi.
		if raw[i] < '0' || raw[i] > '9' {
			return 0, errors.New(errInvalidOriginMsg)
		}
	}
	port, err := strconv.Atoi(raw)
	// Confine explicit TCP ports to valid dialable range 1..65535.
	if err != nil || port < 1 || port > 65535 {
		return 0, errors.New(errInvalidOriginMsg)
	}
	return port, nil
}

// isValidHostname restricts non-IPv6 hostnames strictly to RFC 1123 ASCII characters [a-zA-Z0-9._-].
func isValidHostname(host string) bool {
	// Reject empty hostnames upfront.
	if host == "" {
		return false
	}
	for i := 0; i < len(host); i++ {
		b := host[i]
		isLetter := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
		isDigit := b >= '0' && b <= '9'
		isLabelPunct := b == '.' || b == '-' || b == '_'
		// Reject WHATWG-forbidden host delimiters such as <, >, ", ;, ,, ^, and |.
		if !isLetter && !isDigit && !isLabelPunct {
			return false
		}
	}
	return true
}

// isPrintableASCIIToken returns true when every byte lies strictly within printable ASCII 0x21..0x7e.
func isPrintableASCIIToken(value string) bool {
	// Reject empty tokens upfront.
	if value == "" {
		return false
	}
	for i := 0; i < len(value); i++ {
		// Reject spaces, control bytes, DEL, and any non-ASCII UTF-8 bytes.
		if value[i] < 0x21 || value[i] > 0x7e {
			return false
		}
	}
	return true
}
