package store

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/Usefused/engine/internal/shared/connectionprofile"
)

// publishedAuthSmugglingHeaders extends connectionprofile's protected transport headers
// with common API-key/token header names so published service policies cannot smuggle
// credentials outside reviewed auth schemes and buckets.
var publishedAuthSmugglingHeaders = map[string]bool{
	"x-api-key":      true,
	"x-auth-token":   true,
	"x-access-token": true,
}

var (
	// publishedDynamicHeaderTemplateRe enforces the closed template expression allowlist
	// for published service dynamic_headers, matching authoring-time auth_headers.ts checks.
	publishedDynamicHeaderTemplateRe = regexp.MustCompile(`^(?:bucket\.(?:values|secrets)\.[A-Za-z_][A-Za-z0-9_.-]*|resource\.[A-Za-z_][A-Za-z0-9_.-]*)$`)

	// publishedInlineSecretPatterns detects hardcoded credential literals so secrets stay
	// in Fused buckets or managed auth flows rather than static or non-template headers.
	publishedInlineSecretPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)^\s*bearer\s+[A-Za-z0-9\-._~+/=]{4,}\s*$`),
		regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9\-._~+/=]{8,}`),
		regexp.MustCompile(`(?i)^\s*basic\s+[A-Za-z0-9\-._~+/=]{8,}\s*$`),
		regexp.MustCompile(`\bsk_(?:live|test)_[A-Za-z0-9_-]{8,}`),
		regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{16,}`),
		regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{16,}`),
		regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
		regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}`),
		regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{20,}`),
		regexp.MustCompile(`\bfused-(?:tok|sub)-[A-Za-z0-9._-]{8,}`),
	}
)

// ValidatePublishedStaticHeader enforces RFC syntax, protected/auth-smuggling header blocking,
// placeholder prohibition, and inline secret detection for one static published header.
func ValidatePublishedStaticHeader(key, value string) error {
	// Reject invalid RFC tokens, CRLF injection, protected transport headers, and auth-smuggling names first.
	if err := validatePublishedHeaderBase(key, value); err != nil {
		return err
	}
	// Static default headers cannot carry template expressions; those belong exclusively in dynamic_headers.
	if strings.Contains(value, "${") {
		return errors.New("static header cannot contain template placeholders; use dynamic_headers")
	}
	// Block inline credential literals without echoing the value in error messages.
	if looksLikePublishedSecretLiteral(value) {
		return errors.New("header value appears to contain an inline secret literal; use auth or bucket templates")
	}
	return nil
}

// ValidatePublishedDynamicHeader enforces RFC syntax, protected/auth-smuggling header blocking,
// the closed ${bucket.values.*}/${bucket.secrets.*}/${resource.*} template allowlist, and
// non-template secret literal rejection for one published dynamic header.
func ValidatePublishedDynamicHeader(key, value string) error {
	// Enforce base RFC token, CRLF, protected transport, and auth-smuggling header invariants first.
	if err := validatePublishedHeaderBase(key, value); err != nil {
		return err
	}
	// Enforce the closed template allowlist and ensure non-template segments carry no inline secrets.
	return validatePublishedDynamicHeaderTemplates(value)
}

// ValidatePublishedStaticHeaders validates a static header map for case-insensitive duplicate keys
// and enforces ValidatePublishedStaticHeader on every entry in deterministic sorted key order.
func ValidatePublishedStaticHeaders(headers map[string]string, label string) error {
	keys := sortedHeaderMapKeys(headers)
	seen := make(map[string]string, len(keys))
	for _, key := range keys {
		lower := strings.ToLower(strings.TrimSpace(key))
		// Reject conflicting header casings within the same map instead of silently overwriting one entry.
		if prev, dup := seen[lower]; dup {
			return fmt.Errorf("%w: %s contains duplicate header %q (conflicts with %q)", ErrInvalidPublishedService, label, key, prev)
		}
		seen[lower] = key
		// Validate every static header entry against protected, smuggling, template, and secret rules.
		if err := ValidatePublishedStaticHeader(key, headers[key]); err != nil {
			return fmt.Errorf("%w: invalid %s header %q: %v", ErrInvalidPublishedService, label, key, err)
		}
	}
	return nil
}

// ValidatePublishedDynamicHeaders validates a dynamic header map for case-insensitive duplicate keys
// and enforces ValidatePublishedDynamicHeader on every entry in deterministic sorted key order.
func ValidatePublishedDynamicHeaders(headers map[string]string, label string) error {
	keys := sortedHeaderMapKeys(headers)
	seen := make(map[string]string, len(keys))
	for _, key := range keys {
		lower := strings.ToLower(strings.TrimSpace(key))
		// Reject conflicting header casings within dynamic_headers rather than collapsing them silently.
		if prev, dup := seen[lower]; dup {
			return fmt.Errorf("%w: %s contains duplicate header %q (conflicts with %q)", ErrInvalidPublishedService, label, key, prev)
		}
		seen[lower] = key
		// Enforce the strict template allowlist and anti-smuggling guards on every dynamic header entry.
		if err := ValidatePublishedDynamicHeader(key, headers[key]); err != nil {
			return fmt.Errorf("%w: invalid %s header %q: %v", ErrInvalidPublishedService, label, key, err)
		}
	}
	return nil
}

// validatePublishedHeaderBase runs shared RFC/CRLF/protected-header validation plus
// case-insensitive blocking of common API-key/token smuggling header names.
func validatePublishedHeaderBase(key, value string) error {
	// Reject malformed RFC 9110 tokens, CR/LF injection, and protected transport headers first.
	if err := connectionprofile.ValidateResolvedHeader(key, value); err != nil {
		return err
	}
	// Block API-key/token smuggling headers so authentication stays declared in auth schemes and buckets.
	if publishedAuthSmugglingHeaders[strings.ToLower(strings.TrimSpace(key))] {
		return errors.New("auth-smuggling header is forbidden; configure auth schemes instead")
	}
	return nil
}

// validatePublishedDynamicHeaderTemplates parses every ${...} placeholder in value, rejects unclosed
// or disallowed expressions, and scans each literal fragment outside placeholders for inline secrets.
func validatePublishedDynamicHeaderTemplates(value string) error {
	remaining := value
	for {
		start := strings.Index(remaining, "${")
		// Once no further placeholders remain, scan the trailing literal fragment for inline secrets.
		if start < 0 {
			// Reject non-template secret literals (including dynamic_headers containing no ${...} placeholder).
			if looksLikePublishedSecretLiteral(remaining) {
				return errors.New("header value appears to contain an inline secret literal; use auth or bucket templates")
			}
			return nil
		}
		// Reject hardcoded secrets placed before a valid placeholder inside the same dynamic header value.
		if looksLikePublishedSecretLiteral(remaining[:start]) {
			return errors.New("header value appears to contain an inline secret literal; use auth or bucket templates")
		}
		afterStart := remaining[start+2:]
		end := strings.IndexByte(afterStart, '}')
		// Fail closed on unclosed "${" syntax rather than treating malformed templates as raw literals.
		if end < 0 {
			return errors.New("dynamic header contains an unclosed template placeholder")
		}
		expr := strings.TrimSpace(afterStart[:end])
		// Restrict templates strictly to reviewed bucket values/secrets and resource references without echoing expr.
		if !publishedDynamicHeaderTemplateRe.MatchString(expr) {
			return errors.New("dynamic header template must reference ${bucket.values.*}, ${bucket.secrets.*}, or ${resource.*}")
		}
		remaining = afterStart[end+1:]
	}
}

// looksLikePublishedSecretLiteral reports whether value matches any known inline credential pattern.
func looksLikePublishedSecretLiteral(value string) bool {
	// Treat blank or whitespace-only strings as non-secrets before evaluating regex patterns.
	if strings.TrimSpace(value) == "" {
		return false
	}
	for _, pattern := range publishedInlineSecretPatterns {
		// Short-circuit as soon as any credential signature matches.
		if pattern.MatchString(value) {
			return true
		}
	}
	return false
}

// sortedHeaderMapKeys returns the keys of headers in lexicographical order so duplicate and
// validation error diagnostics remain deterministic across Go's randomized map iteration.
func sortedHeaderMapKeys(headers map[string]string) []string {
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
