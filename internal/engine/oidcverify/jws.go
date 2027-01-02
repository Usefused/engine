package oidcverify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	// MaxAssertionBytes caps raw inbound OIDC JWS assertion size at 16 KiB.
	MaxAssertionBytes = 16 << 10

	// DefaultMaxClockSkewSec is the recommended default clock skew tolerance in seconds.
	DefaultMaxClockSkewSec = 30

	// MaxAllowedClockSkewSec caps permitted clock skew tolerance to 60 seconds.
	MaxAllowedClockSkewSec = 60

	// DefaultMaxAssertionTTLSec caps accepted (exp - iat) assertion lifetime at 24 hours by default.
	DefaultMaxAssertionTTLSec = 86400

	// MaxAllowedAssertionTTLSec is the hard upper bound on accepted assertion lifetime (24 hours).
	MaxAllowedAssertionTTLSec = 86400

	// maxHeaderKIDBytes bounds JWS header kid length to prevent unbounded key-lookup inputs.
	maxHeaderKIDBytes = 256
)

var (
	// ErrMalformedJWS indicates invalid compact JWS framing, size, whitespace, or JSON structure.
	ErrMalformedJWS = errors.New("malformed JWS")

	// ErrForbiddenHeader indicates a prohibited JWS header field (jwk, jku, x5u, x5c, or crit).
	ErrForbiddenHeader = errors.New("forbidden JWS header field")

	// ErrUnknownKeyID indicates no compatible key in the provider JWKS matched the JWS header.
	ErrUnknownKeyID = errors.New("no matching JWK for assertion")

	// ErrInvalidClaims indicates missing, mistyped, or mismatched standard OIDC claims.
	ErrInvalidClaims = errors.New("invalid OIDC assertion claims")

	// ErrAssertionExpired indicates the assertion exp claim is in the past beyond allowed clock skew.
	ErrAssertionExpired = errors.New("OIDC assertion expired")

	// ErrAssertionNotYetValid indicates the assertion nbf claim is in the future beyond allowed clock skew.
	ErrAssertionNotYetValid = errors.New("OIDC assertion not yet valid")

	// ErrAssertionIssuedInFuture indicates the assertion iat claim is in the future beyond allowed clock skew.
	ErrAssertionIssuedInFuture = errors.New("OIDC assertion issued in the future")

	// ErrAssertionTTLTooLong indicates (exp - iat) exceeds the configured max assertion TTL.
	ErrAssertionTTLTooLong = errors.New("OIDC assertion lifetime exceeds maximum TTL")
)

// forbiddenJWSHeaders enumerates JWS header keys that enable key-injection or critical-extension bypass attacks.
var forbiddenJWSHeaders = []string{"jwk", "jku", "x5u", "x5c", "crit"}

// ProviderConfig defines the verification policy, trust boundaries, and network settings for one OIDC provider.
type ProviderConfig struct {
	ID                 string
	Issuer             string
	JWKSURI            string
	DiscoveryURI       string
	ExpectedAudience   string
	AllowedAlgs        []string
	NetworkPolicy      string
	CABundlePEM        string
	StaticJWKS         []byte
	MaxClockSkewSec    int
	JWKSCacheTTLSec    int
	MaxAssertionTTLSec int
	AllowLoopbackHTTP  bool
}

// VerifiedAssertion contains the validated metadata and full UseNumber-preserved claims from a verified OIDC JWS.
type VerifiedAssertion struct {
	Issuer    string
	Subject   string
	Audiences []string
	JTI       string
	IssuedAt  time.Time
	ExpiresAt time.Time
	Claims    map[string]any
	KeyID     string
	Algorithm string
}

// parsedJWS holds the pre-validated wire parts and parsed header of a compact JWS before signature verification.
type parsedJWS struct {
	headerB64    string
	payloadB64   string
	signingInput []byte
	payloadBytes []byte
	sigBytes     []byte
	alg          string
	kid          string
	typ          string
}

// Verifier verifies inbound OIDC assertions using a bounded singleflight JWKSCache.
type Verifier struct {
	cache *JWKSCache
	now   func() time.Time
}

// NewVerifier creates an OIDC assertion verifier backed by cache (or a default cache when nil).
func NewVerifier(cache *JWKSCache) *Verifier {
	// Always ensure a valid cache instance so callers cannot trigger nil-pointer panics.
	if cache == nil {
		cache = NewJWKSCache(JWKSCacheOptions{})
	}
	return &Verifier{
		cache: cache,
		now:   time.Now,
	}
}

// VerifyAssertion fetches/caches provider JWKS (with throttled unknown-kid refresh) and verifies a compact OIDC JWS.
func (v *Verifier) VerifyAssertion(ctx context.Context, raw string, provider ProviderConfig) (*VerifiedAssertion, error) {
	// Fail closed on uninitialized verifier receivers.
	if v == nil || v.cache == nil {
		return nil, ErrInvalidClaims
	}
	parsed, err := preValidateAssertion(raw, provider)
	// Reject malformed tokens, forbidden headers, disallowed algorithms, or invalid provider config before network I/O.
	if err != nil {
		return nil, err
	}

	ks, err := v.cache.GetKeySet(ctx, provider)
	// Propagate JWKS fetch, SSRF, or parse errors fail-closed.
	if err != nil {
		return nil, err
	}

	// Trigger a throttled forced refresh only when the JWS names an unknown kid on a network-backed provider.
	if parsed.kid != "" && !ks.HasKID(parsed.kid) && effectiveNetworkPolicy(provider.NetworkPolicy) != NetworkPolicyStaticJWKS {
		refreshed, _, refreshErr := v.cache.RefreshForUnknownKID(ctx, provider)
		// Only replace the key set when a fresh JWKS document was successfully retrieved.
		if refreshErr == nil && refreshed != nil {
			ks = refreshed
		}
	}

	return verifyParsedAssertionWithKeySet(parsed, provider, ks, v.currentTime())
}

// VerifyAssertionWithKeySet verifies a compact OIDC JWS directly against an already-loaded KeySet.
func VerifyAssertionWithKeySet(raw string, provider ProviderConfig, ks *KeySet, now time.Time) (*VerifiedAssertion, error) {
	parsed, err := preValidateAssertion(raw, provider)
	// Enforce framing, header, algorithm, and provider audience/issuer invariants before checking signatures.
	if err != nil {
		return nil, err
	}
	// Default zero clock values to current wall time for caller convenience.
	if now.IsZero() {
		now = time.Now()
	}
	return verifyParsedAssertionWithKeySet(parsed, provider, ks, now)
}

// currentTime returns the verifier's configured clock reading.
func (v *Verifier) currentTime() time.Time {
	// Allow deterministic clock injection in tests while defaulting to real wall time.
	if v != nil && v.now != nil {
		return v.now()
	}
	return time.Now()
}

// preValidateAssertion checks provider configuration, JWS framing, forbidden headers, and algorithm allowlists.
func preValidateAssertion(raw string, provider ProviderConfig) (*parsedJWS, error) {
	// Issuer and expected audience are mandatory to prevent cross-issuer and cross-audience token substitution.
	if strings.TrimSpace(provider.Issuer) == "" || strings.TrimSpace(provider.ExpectedAudience) == "" {
		return nil, fmt.Errorf("%w: provider issuer and expected_audience are required", ErrInvalidClaims)
	}
	allowedAlgs, err := effectiveAllowedAlgs(provider.AllowedAlgs)
	// Reject explicitly misconfigured algorithm lists (e.g. containing none or HS256) fail-closed.
	if err != nil {
		return nil, err
	}
	parsed, err := parseCompactJWS(raw, MaxAssertionBytes)
	// Reject oversized, whitespace-bearing, non-3-segment, or header-injected tokens immediately.
	if err != nil {
		return nil, err
	}
	// Verify the header alg is both in the asymmetric universe and allowed by this specific provider.
	if !IsSupportedAsymmetricAlg(parsed.alg) || !stringInSlice(parsed.alg, allowedAlgs) {
		return nil, fmt.Errorf("%w: algorithm %q is not permitted", ErrForbiddenAlgorithm, parsed.alg)
	}
	return parsed, nil
}

// effectiveAllowedAlgs returns the provider's validated asymmetric algorithm set or the secure default set when omitted.
func effectiveAllowedAlgs(configured []string) ([]string, error) {
	// Default omitted provider allowlists strictly to the safe asymmetric baseline.
	if len(configured) == 0 {
		return DefaultAllowedAlgs(), nil
	}
	// Validate any explicitly configured list against the asymmetric-only policy.
	if err := ValidateAllowedAlgs(configured); err != nil {
		return nil, err
	}
	return configured, nil
}

// splitCompactJWS validates total byte size and splits a compact JWS into exactly 3 strict base64url segments.
func splitCompactJWS(raw string, maxBytes int) (string, string, string, error) {
	// Enforce hard wire-size ceiling before allocating split buffers.
	if raw == "" || len(raw) > maxBytes {
		return "", "", "", fmt.Errorf("%w: token length out of bounds", ErrMalformedJWS)
	}
	parts := strings.Split(raw, ".")
	// Compact JWS serialization consists strictly of header.payload.signature (3 dot-separated segments).
	if len(parts) != 3 {
		return "", "", "", fmt.Errorf("%w: expected 3 JWS segments", ErrMalformedJWS)
	}
	// Verify every segment uses strict unpadded base64url alphabet with zero whitespace.
	if !isStrictBase64URL(parts[0]) || !isStrictBase64URL(parts[1]) || !isStrictBase64URL(parts[2]) {
		return "", "", "", fmt.Errorf("%w: invalid characters or whitespace in JWS", ErrMalformedJWS)
	}
	return parts[0], parts[1], parts[2], nil
}

// parseCompactJWS decodes a compact JWS and enforces strict header security invariants.
func parseCompactJWS(raw string, maxBytes int) (*parsedJWS, error) {
	headerB64, payloadB64, sigB64, err := splitCompactJWS(raw, maxBytes)
	// Reject invalid wire framing before decoding any base64url bytes.
	if err != nil {
		return nil, err
	}
	headerBytes, err := decodeStrictBase64URL(headerB64)
	// Reject non-canonical header encoding.
	if err != nil {
		return nil, fmt.Errorf("%w: invalid header encoding", ErrMalformedJWS)
	}
	payloadBytes, err := decodeStrictBase64URL(payloadB64)
	// Reject non-canonical payload encoding.
	if err != nil {
		return nil, fmt.Errorf("%w: invalid payload encoding", ErrMalformedJWS)
	}
	sigBytes, err := decodeStrictBase64URL(sigB64)
	// Reject non-canonical or empty signature bytes.
	if err != nil || len(sigBytes) == 0 {
		return nil, fmt.Errorf("%w: invalid signature encoding", ErrMalformedJWS)
	}

	headerObj, err := decodeStrictJSONObject(headerBytes)
	// Reject non-object headers, trailing JSON, or duplicate keys that could hide injected headers.
	if err != nil {
		return nil, fmt.Errorf("%w: invalid header JSON", ErrMalformedJWS)
	}
	alg, kid, typ, err := validateJWSHeader(headerObj)
	// Reject forbidden injection headers and mistyped standard header fields.
	if err != nil {
		return nil, err
	}
	return &parsedJWS{
		headerB64:    headerB64,
		payloadB64:   payloadB64,
		signingInput: []byte(headerB64 + "." + payloadB64),
		payloadBytes: payloadBytes,
		sigBytes:     sigBytes,
		alg:          alg,
		kid:          kid,
		typ:          typ,
	}, nil
}

// validateJWSHeader checks for forbidden injection fields and extracts validated alg, kid, and typ strings.
func validateJWSHeader(headerObj map[string]any) (string, string, string, error) {
	for _, forbidden := range forbiddenJWSHeaders {
		// Unconditionally reject jwk, jku, x5u, x5c, and crit regardless of their values.
		if _, present := headerObj[forbidden]; present {
			return "", "", "", fmt.Errorf("%w: %q is not allowed", ErrForbiddenHeader, forbidden)
		}
	}
	algRaw, ok := headerObj["alg"]
	// The alg header is mandatory and must be a JSON string.
	if !ok {
		return "", "", "", fmt.Errorf("%w: missing alg header", ErrForbiddenAlgorithm)
	}
	alg, ok := algRaw.(string)
	// Reject non-string alg values (such as null, arrays, or numbers).
	if !ok || alg == "" {
		return "", "", "", fmt.Errorf("%w: invalid alg header", ErrForbiddenAlgorithm)
	}

	kid, err := extractOptionalHeaderString(headerObj, "kid", maxHeaderKIDBytes)
	// Reject mistyped, control-character-bearing, or oversized kid headers.
	if err != nil {
		return "", "", "", err
	}
	typ, err := extractOptionalHeaderString(headerObj, "typ", 128)
	// Reject mistyped or control-character-bearing typ headers.
	if err != nil {
		return "", "", "", err
	}
	return alg, kid, typ, nil
}

// extractOptionalHeaderString validates an optional string header field if present in the JWS header object.
func extractOptionalHeaderString(headerObj map[string]any, field string, maxLen int) (string, error) {
	raw, present := headerObj[field]
	// Omitting optional headers like kid or typ is valid for general OIDC assertions.
	if !present {
		return "", nil
	}
	val, ok := raw.(string)
	// Reject non-string values, excessive lengths, or ASCII control characters in header metadata.
	if !ok || len(val) > maxLen || containsControlChar(val) {
		return "", fmt.Errorf("%w: invalid %s header", ErrMalformedJWS, field)
	}
	return val, nil
}

// verifyParsedAssertionWithKeySet verifies signature membership in ks and validates standard OIDC claims.
func verifyParsedAssertionWithKeySet(parsed *parsedJWS, provider ProviderConfig, ks *KeySet, now time.Time) (*VerifiedAssertion, error) {
	candidates := ks.candidateKeys(parsed.kid, parsed.alg)
	// Fail closed when no key in the JWKS matches the header kid and algorithm constraints.
	if len(candidates) == 0 {
		return nil, ErrUnknownKeyID
	}

	verifiedKey, err := verifyAgainstCandidates(candidates, parsed)
	// Reject the assertion unless at least one matching asymmetric JWK cryptographically verifies it.
	if err != nil {
		return nil, err
	}

	claims, err := decodeStrictJSONObject(parsed.payloadBytes)
	// Decode payload with UseNumber and duplicate-key rejection to preserve exact 64-bit integer precision.
	if err != nil {
		return nil, fmt.Errorf("%w: invalid payload JSON", ErrMalformedJWS)
	}
	return validateAssertionClaims(claims, provider, verifiedKey, parsed.alg, now)
}

// verifyAgainstCandidates attempts cryptographic signature verification across matching JWKs.
func verifyAgainstCandidates(candidates []VerificationKey, parsed *parsedJWS) (VerificationKey, error) {
	for _, key := range candidates {
		// Return the first compatible key whose cryptographic signature check succeeds.
		if err := key.verifySignature(parsed.alg, parsed.signingInput, parsed.sigBytes); err == nil {
			return key, nil
		}
	}
	return VerificationKey{}, ErrSignatureInvalid
}

// validateAssertionClaims checks iss, aud, exp, nbf, iat, maxAssertionTTLSec, and extracts VerifiedAssertion fields.
func validateAssertionClaims(claims map[string]any, provider ProviderConfig, key VerificationKey, alg string, now time.Time) (*VerifiedAssertion, error) {
	iss, ok := claims["iss"].(string)
	// Exact byte-for-byte issuer match prevents cross-issuer token substitution.
	if !ok || iss != provider.Issuer {
		return nil, fmt.Errorf("%w: issuer mismatch", ErrInvalidClaims)
	}

	audiences, err := parseAndMatchAudience(claims["aud"], provider.ExpectedAudience)
	// Exact byte-for-byte audience match prevents confused-deputy token replay across relying parties.
	if err != nil {
		return nil, err
	}

	sub, err := extractOptionalStringClaim(claims, "sub")
	// Reject non-string sub claims to avoid type confusion downstream.
	if err != nil {
		return nil, err
	}
	jti, err := extractOptionalStringClaim(claims, "jti")
	// Reject non-string jti claims to avoid type confusion downstream.
	if err != nil {
		return nil, err
	}

	expTime, iatTime, err := validateTemporalClaims(claims, provider, now)
	// Enforce mandatory exp, bounded clock skew, nbf, iat, and maximum assertion TTL invariants.
	if err != nil {
		return nil, err
	}

	return &VerifiedAssertion{
		Issuer:    iss,
		Subject:   sub,
		Audiences: audiences,
		JTI:       jti,
		IssuedAt:  iatTime,
		ExpiresAt: expTime,
		Claims:    claims,
		KeyID:     key.KID,
		Algorithm: alg,
	}, nil
}

// validateTemporalClaims validates mandatory exp, optional nbf/iat, clock skew clamping, and max assertion lifetime.
func validateTemporalClaims(claims map[string]any, provider ProviderConfig, now time.Time) (time.Time, time.Time, error) {
	skew := time.Duration(clampClockSkewSec(provider.MaxClockSkewSec)) * time.Second

	expRaw, hasExp := claims["exp"]
	// The exp claim is mandatory on every OIDC assertion so unbounded-lifetime tokens are never accepted.
	if !hasExp {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: missing exp claim", ErrInvalidClaims)
	}
	expTime, err := parseNumericDate(expRaw)
	// Reject malformed or non-numeric exp values.
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: invalid exp claim", ErrInvalidClaims)
	}
	// Allow at most bounded clock skew past exp (now <= exp + skew).
	if now.After(expTime.Add(skew)) {
		return time.Time{}, time.Time{}, ErrAssertionExpired
	}

	// Validate nbf when present (nbf <= now + skew).
	if nbfRaw, hasNBF := claims["nbf"]; hasNBF {
		nbfTime, nbfErr := parseNumericDate(nbfRaw)
		// Reject malformed or non-numeric nbf values.
		if nbfErr != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("%w: invalid nbf claim", ErrInvalidClaims)
		}
		// Reject tokens not yet active beyond allowed clock skew.
		if nbfTime.After(now.Add(skew)) {
			return time.Time{}, time.Time{}, ErrAssertionNotYetValid
		}
	}

	var iatTime time.Time
	maxTTL := effectiveMaxAssertionTTL(provider.MaxAssertionTTLSec)
	// Validate iat when present (iat <= now + skew and 0 <= exp - iat <= maxAssertionTTLSec);
	// when iat is omitted, enforce exp - now <= maxAssertionTTLSec + skew so omitting iat cannot bypass max assertion TTL.
	if iatRaw, hasIAT := claims["iat"]; hasIAT {
		parsedIAT, iatErr := parseNumericDate(iatRaw)
		// Reject malformed or non-numeric iat values.
		if iatErr != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("%w: invalid iat claim", ErrInvalidClaims)
		}
		// Reject future-dated iat values beyond allowed clock skew.
		if parsedIAT.After(now.Add(skew)) {
			return time.Time{}, time.Time{}, ErrAssertionIssuedInFuture
		}
		// Reject negative-duration or excessively long-lived assertions.
		if expTime.Before(parsedIAT) || expTime.Sub(parsedIAT) > maxTTL {
			return time.Time{}, time.Time{}, ErrAssertionTTLTooLong
		}
		iatTime = parsedIAT
	} else {
		// Enforce remaining lifetime <= maxTTL + skew when iat is omitted so long-lived assertions cannot evade TTL ceilings.
		if expTime.Sub(now) > maxTTL+skew {
			return time.Time{}, time.Time{}, ErrAssertionTTLTooLong
		}
	}
	return expTime, iatTime, nil
}

// clampClockSkewSec bounds maxClockSkewSec strictly into [0, 60].
func clampClockSkewSec(sec int) int {
	// Negative skew values are clamped to zero.
	if sec < 0 {
		return 0
	}
	// Excessive skew values are capped at 60 seconds to limit replay of expired assertions.
	if sec > MaxAllowedClockSkewSec {
		return MaxAllowedClockSkewSec
	}
	return sec
}

// effectiveMaxAssertionTTL returns the bounded maximum allowed (exp - iat) duration.
func effectiveMaxAssertionTTL(sec int) time.Duration {
	// Default unset or non-positive TTL configurations to 24 hours.
	if sec <= 0 {
		return time.Duration(DefaultMaxAssertionTTLSec) * time.Second
	}
	// Never allow configurations to exceed the 24-hour hard ceiling.
	if sec > MaxAllowedAssertionTTLSec {
		return time.Duration(MaxAllowedAssertionTTLSec) * time.Second
	}
	return time.Duration(sec) * time.Second
}

// parseAndMatchAudience extracts a string or string-array aud claim and checks for an exact match with expected.
func parseAndMatchAudience(raw any, expected string) ([]string, error) {
	// Reject missing audience claims fail-closed.
	if raw == nil || expected == "" {
		return nil, fmt.Errorf("%w: missing aud claim", ErrInvalidClaims)
	}
	// Handle both single-string and string-array RFC 7519 audience encodings.
	switch aud := raw.(type) {
	case string:
		// Single string audience must be non-empty and match expected byte-for-byte.
		if aud == "" || aud != expected {
			return nil, fmt.Errorf("%w: audience mismatch", ErrInvalidClaims)
		}
		return []string{aud}, nil
	case []any:
		// Empty audience arrays never satisfy an expected audience.
		if len(aud) == 0 {
			return nil, fmt.Errorf("%w: empty aud claim", ErrInvalidClaims)
		}
		out := make([]string, 0, len(aud))
		matched := false
		for _, item := range aud {
			s, ok := item.(string)
			// Reject arrays containing non-string or empty entries rather than coercing them.
			if !ok || s == "" {
				return nil, fmt.Errorf("%w: invalid aud array element", ErrInvalidClaims)
			}
			// Record an exact byte-for-byte match against the expected audience.
			if s == expected {
				matched = true
			}
			out = append(out, s)
		}
		// Reject assertions whose audience list does not include expected.
		if !matched {
			return nil, fmt.Errorf("%w: audience mismatch", ErrInvalidClaims)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%w: invalid aud claim type", ErrInvalidClaims)
	}
}

// extractOptionalStringClaim returns a string claim if present, rejecting non-string values.
func extractOptionalStringClaim(claims map[string]any, key string) (string, error) {
	raw, present := claims[key]
	// Missing optional claims evaluate to the empty string.
	if !present {
		return "", nil
	}
	val, ok := raw.(string)
	// Reject mistyped claim values when the key is explicitly present.
	if !ok {
		return "", fmt.Errorf("%w: claim %q must be a string", ErrInvalidClaims, key)
	}
	return val, nil
}

// parseNumericDate converts an RFC 7519 NumericDate (json.Number) into a UTC time.Time.
func parseNumericDate(raw any) (time.Time, error) {
	num, ok := raw.(json.Number)
	// Only JSON numeric values are valid RFC 7519 NumericDate claims (never strings or booleans).
	if !ok {
		return time.Time{}, errors.New("not a JSON number")
	}
	s := num.String()
	// Fast path for exact integer Unix timestamps (the overwhelming standard case).
	if sec, err := strconv.ParseInt(s, 10, 64); err == nil {
		// Reject negative timestamps and far-future overflow values beyond year 9999.
		if sec < 0 || sec > 253402300799 {
			return time.Time{}, errors.New("timestamp out of range")
		}
		return time.Unix(sec, 0).UTC(), nil
	}
	// Fallback for RFC 7519 fractional seconds while rejecting NaN, Inf, and out-of-range values.
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 253402300799 {
		return time.Time{}, errors.New("invalid numeric date")
	}
	sec, frac := math.Modf(f)
	return time.Unix(int64(sec), int64(frac*float64(time.Second))).UTC(), nil
}

// containsControlChar reports whether s contains any ASCII control character (0x00..0x1f or 0x7f).
func containsControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		// Reject NUL, CR, LF, and other control bytes in header strings and identifiers.
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// stringInSlice reports whether target is strictly equal to an element in list.
func stringInSlice(target string, list []string) bool {
	for _, item := range list {
		// Use exact equality so case or whitespace variations never match.
		if item == target {
			return true
		}
	}
	return false
}
