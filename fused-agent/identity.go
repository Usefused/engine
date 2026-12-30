// Package fusedagent verifies Engine-issued actor tokens for the embedded workspace assistant.
package fusedagent

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"
)

const (
	maxAuthorizationHeaderLength = 8192
	expectedTokenIssuer          = "fused-engine"
	expectedTokenAudience        = "fused-agent"
)

// VerifiedIdentity carries the authenticated actor and workspace scope admitted into Harnest.
type VerifiedIdentity struct {
	UserID string
	Claims map[string]any
}

// jwtHeader represents the protected JWS header verified before accepting a signature.
type jwtHeader struct {
	Algorithm string `json:"alg"`
}

// VerifyFusedBearer validates the short-lived HS256 JWT minted by the Fused Engine proxy.
func VerifyFusedBearer(authorization, key string, now time.Time) (*VerifiedIdentity, error) {
	// Refuse verification when the runtime has no signing key or the header exceeds safe bounds.
	if key == "" || authorization == "" || len(authorization) > maxAuthorizationHeaderLength {
		return nil, errors.New("a verified Fused Engine identity is required")
	}
	parts := strings.Fields(authorization)
	// Reject cookies, raw tokens, or non-Bearer authentication schemes.
	if len(parts) != 2 || !strings.EqualFold(parts[0], "bearer") {
		return nil, errors.New("a verified Fused Engine identity is required")
	}
	segments := strings.Split(parts[1], ".")
	// Compact JWS tokens must have exactly header, payload, and signature segments.
	if len(segments) != 3 {
		return nil, errors.New("a verified Fused Engine identity is required")
	}
	// Pin the signature algorithm to HS256 before trusting the MAC.
	if !verifyHS256Header(segments[0]) {
		return nil, errors.New("a verified Fused Engine identity is required")
	}
	// Verify the HMAC-SHA256 signature in constant time before decoding claims.
	if !verifyHS256Signature(segments[0]+"."+segments[1], segments[2], key) {
		return nil, errors.New("a verified Fused Engine identity is required")
	}
	return parseVerifiedClaims(segments[1], now)
}

// verifyHS256Header decodes the JWS header and confirms it explicitly specifies HS256.
func verifyHS256Header(encoded string) bool {
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	// Reject malformed base64url header segments.
	if err != nil {
		return false
	}
	var hdr jwtHeader
	// Require strict JSON decoding with the pinned HS256 algorithm identifier.
	if err := json.Unmarshal(raw, &hdr); err != nil {
		return false
	}
	return hdr.Algorithm == "HS256"
}

// verifyHS256Signature checks the detached base64url MAC over signingInput using key.
func verifyHS256Signature(signingInput, encodedSig, key string) bool {
	sig, err := base64.RawURLEncoding.DecodeString(encodedSig)
	// Reject malformed base64url signature segments.
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write([]byte(signingInput))
	return hmac.Equal(sig, mac.Sum(nil))
}

// parseVerifiedClaims decodes and validates issuer, audience, expiry, subject, and workspace scope.
func parseVerifiedClaims(encodedPayload string, now time.Time) (*VerifiedIdentity, error) {
	raw, err := base64.RawURLEncoding.DecodeString(encodedPayload)
	// Reject malformed base64url payload segments.
	if err != nil {
		return nil, errors.New("a verified Fused Engine identity is required")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var claims map[string]any
	// Reject malformed JSON claim payloads.
	if err := dec.Decode(&claims); err != nil || claims == nil {
		return nil, errors.New("a verified Fused Engine identity is required")
	}
	// Require the exact Fused Engine issuer and Fused Agent audience to prevent token confusion.
	if stringClaim(claims, "iss") != expectedTokenIssuer || stringClaim(claims, "aud") != expectedTokenAudience {
		return nil, errors.New("a verified Fused Engine identity is required")
	}
	iat, okIat := unixClaim(claims, "iat")
	exp, okExp := unixClaim(claims, "exp")
	// Require both iat and exp claims and reject expired identities.
	if !okIat || !okExp || iat <= 0 || now.Unix() >= exp {
		return nil, errors.New("a verified Fused Engine identity is required")
	}
	subject := stringClaim(claims, "sub")
	workspace := stringClaim(claims, "workspace_id")
	// Both stable actor and workspace scope are mandatory for conversation isolation.
	if strings.TrimSpace(subject) == "" || strings.TrimSpace(workspace) == "" {
		return nil, errors.New("a verified Fused Engine identity is required")
	}
	return &VerifiedIdentity{
		UserID: subject,
		Claims: map[string]any{"workspace_id": workspace},
	}, nil
}

// stringClaim extracts a string claim from a decoded JWT claim map.
func stringClaim(claims map[string]any, key string) string {
	val, ok := claims[key].(string)
	// Non-string or absent claims fail validation by returning empty string.
	if !ok {
		return ""
	}
	return val
}

// unixClaim extracts a finite integer Unix timestamp claim from a json.Number value.
func unixClaim(claims map[string]any, key string) (int64, bool) {
	num, ok := claims[key].(json.Number)
	// Reject missing or non-numeric timestamp claims.
	if !ok {
		return 0, false
	}
	// Accept exact integer epoch timestamps first.
	if i, err := num.Int64(); err == nil {
		return i, true
	}
	f, err := num.Float64()
	// Fall back to whole-number JSON floats while rejecting NaN or Infinity.
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return int64(f), true
}
