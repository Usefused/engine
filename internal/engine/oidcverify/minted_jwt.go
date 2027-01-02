package oidcverify

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

const (
	// MintedJWTType is the mandatory JWS typ header for Engine-signed compact runtime JWTs.
	MintedJWTType = "fused-exec+jwt"

	// MintedJWTAlg is the mandatory JWS alg header for Engine-signed compact runtime JWTs.
	MintedJWTAlg = "EdDSA"

	// MaxMintedJWTBytes caps Engine-signed runtime JWTs at 4096 bytes (half of SDK MAX_TOKEN_BYTES).
	MaxMintedJWTBytes = 4096

	// signingKeyIDPrefix enforces the database check constraint ^fk_[a-zA-Z0-9_-]{8,64}$.
	signingKeyIDPrefix = "fk_"

	// signingKeyRandomBytes produces 16 base64url characters for generated fk_<id> signing key IDs.
	signingKeyRandomBytes = 12
)

var (
	// ErrInvalidSigningKey indicates a malformed Ed25519 signing key or key ID.
	ErrInvalidSigningKey = errors.New("invalid Ed25519 signing key")

	// ErrMintedJWTTooLarge indicates a signed runtime JWT exceeds the 4096-byte wire ceiling.
	ErrMintedJWTTooLarge = errors.New("minted runtime JWT exceeds 4096-byte ceiling")

	// ErrInvalidMintedJWT indicates a minted runtime JWT failed header, signature, expiry, or claim verification.
	ErrInvalidMintedJWT = errors.New("invalid minted runtime JWT")

	// ErrMintedJWTExpired indicates a minted runtime JWT (or its parent token) reached or passed exp with zero leeway.
	ErrMintedJWTExpired = errors.New("minted runtime JWT expired")

	// ErrMintedJWTNotYetValid indicates a minted runtime JWT is before its nbf timestamp.
	ErrMintedJWTNotYetValid = errors.New("minted runtime JWT not yet valid")
)

// MintedActorClaim identifies the cryptographically verified end-user actor bound to a minted runtime JWT.
type MintedActorClaim struct {
	ProviderID         string `json:"pid"`
	SubjectFingerprint string `json:"sfp"`
}

// MintedFixedBinding seals one resolved outbound auth connection (and optional resource) into a minted runtime JWT.
type MintedFixedBinding struct {
	ServiceID        string `json:"s"`
	AuthName         string `json:"a,omitempty"`
	AuthConnectionID string `json:"c"`
	ResourceID       string `json:"r,omitempty"`
}

// MintedNarrowing encodes optional monotonic scope and quota reductions relative to the backing Execution Grant.
type MintedNarrowing struct {
	Operations       []string          `json:"ops,omitempty"`
	Events           []string          `json:"ev"`
	Transports       []string          `json:"tr,omitempty"`
	VersionPins      map[string]string `json:"vp,omitempty"`
	RateLimitRPM     *int              `json:"rpm,omitempty"`
	ConcurrencyLimit *int              `json:"con,omitempty"`
}

// MintedJWTClaims holds the compact secret-free payload of a Fused Engine Ed25519 runtime JWT.
type MintedJWTClaims struct {
	Issuer                 string               `json:"iss"`
	Audience               string               `json:"aud"`
	JTI                    string               `json:"jti"`
	Subject                string               `json:"sub,omitempty"`
	GrantID                string               `json:"gid"`
	GrantRev               int64                `json:"grev"`
	PrincipalID            string               `json:"prn"`
	IssuedAt               int64                `json:"iat"`
	NotBefore              int64                `json:"nbf"`
	ExpiresAt              int64                `json:"exp"`
	CanDelegate            bool                 `json:"del"`
	Actor                  *MintedActorClaim    `json:"act,omitempty"`
	FixedBindings          []MintedFixedBinding `json:"fbd,omitempty"`
	Narrowing              *MintedNarrowing     `json:"nrw,omitempty"`
	ParentTokenID          string               `json:"ptid,omitempty"`
	ParentExpiresAt        int64                `json:"pexp,omitempty"`
	ParentRateLimitRPM     *int                 `json:"prpm,omitempty"`
	ParentConcurrencyLimit *int                 `json:"pcon,omitempty"`
}

// GeneratedSigningKey bundles a freshly generated Engine Ed25519 signing key pair with its canonical JWK JSON.
type GeneratedSigningKey struct {
	KID          string
	PublicKey    ed25519.PublicKey
	PrivateKey   ed25519.PrivateKey
	PublicKeyJWK json.RawMessage
}

// ed25519PublicJWK models the canonical RFC 8037 OKP public JWK exposed on /.well-known/jwks.json.
type ed25519PublicJWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	X   string `json:"x"`
}

// mintedJWTHeader models the compact protected header for Fused Ed25519 runtime JWTs.
type mintedJWTHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
	Kid string `json:"kid"`
}

// ValidateSigningKeyID verifies that kid matches ^fk_[a-zA-Z0-9_-]{8,64}$.
func ValidateSigningKeyID(kid string) error {
	// Require the exact fk_ prefix mandated by fused_signing_keys.
	if !strings.HasPrefix(kid, signingKeyIDPrefix) {
		return fmt.Errorf("%w: kid must start with %q", ErrInvalidSigningKey, signingKeyIDPrefix)
	}
	suffix := kid[len(signingKeyIDPrefix):]
	// Enforce suffix length bounds [8, 64] matching the PostgreSQL CHECK constraint.
	if len(suffix) < 8 || len(suffix) > 64 {
		return fmt.Errorf("%w: kid suffix length must be between 8 and 64", ErrInvalidSigningKey)
	}
	// Restrict suffix characters strictly to URL-safe identifier bytes [a-zA-Z0-9_-].
	if !isStrictBase64URL(suffix) {
		return fmt.Errorf("%w: kid contains invalid characters", ErrInvalidSigningKey)
	}
	return nil
}

// Ed25519PublicKeyJWK encodes an Ed25519 public key and validated kid as canonical RFC 8037 JWK JSON.
func Ed25519PublicKeyJWK(kid string, pub ed25519.PublicKey) (json.RawMessage, error) {
	// Reject invalid signing key identifiers before publishing JWK JSON.
	if err := ValidateSigningKeyID(kid); err != nil {
		return nil, err
	}
	// Require exact 32-byte Ed25519 public key material.
	if len(pub) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("%w: invalid Ed25519 public key length", ErrInvalidSigningKey)
	}
	jwk := ed25519PublicJWK{
		Kty: "OKP",
		Crv: "Ed25519",
		Use: "sig",
		Alg: MintedJWTAlg,
		Kid: kid,
		X:   base64.RawURLEncoding.EncodeToString(pub),
	}
	raw, err := json.Marshal(jwk)
	// Propagate JSON encoding errors if any occur.
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}

// ParseEd25519PublicKeyJWK strictly parses a canonical Engine Ed25519 signing key JWK into (kid, publicKey).
func ParseEd25519PublicKeyJWK(raw []byte) (string, ed25519.PublicKey, error) {
	parsed, err := ParseJWK(raw)
	// Reuse strict JWK validation to enforce OKP/Ed25519/use=sig/alg=EdDSA invariants.
	if err != nil {
		return "", nil, err
	}
	// Require a valid Engine signing key ID and Ed25519 key material.
	if err := ValidateSigningKeyID(parsed.KID); err != nil {
		return "", nil, err
	}
	pub, ok := parsed.PublicKey.(ed25519.PublicKey)
	// Guard against non-Ed25519 keys in the Engine signing key ring.
	if !ok || parsed.Alg != MintedJWTAlg || parsed.Use != "sig" {
		return "", nil, fmt.Errorf("%w: JWK is not a canonical Ed25519 signing key", ErrInvalidSigningKey)
	}
	return parsed.KID, pub, nil
}

// GenerateEd25519SigningKey creates a fresh CSPRNG Ed25519 key pair, fk_<random> kid, and canonical OKP public JWK.
func GenerateEd25519SigningKey() (*GeneratedSigningKey, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	// Fail closed if OS CSPRNG entropy generation fails.
	if err != nil {
		return nil, fmt.Errorf("generate Ed25519 signing key: %w", err)
	}
	kidBytes := make([]byte, signingKeyRandomBytes)
	// Generate 96 bits of random base64url entropy for the kid suffix (16 URL-safe chars).
	if _, err := rand.Read(kidBytes); err != nil {
		return nil, fmt.Errorf("generate signing key ID: %w", err)
	}
	kid := signingKeyIDPrefix + base64.RawURLEncoding.EncodeToString(kidBytes)
	jwk, err := Ed25519PublicKeyJWK(kid, pub)
	// Propagate canonical JWK encoding errors.
	if err != nil {
		return nil, err
	}
	return &GeneratedSigningKey{
		KID:          kid,
		PublicKey:    pub,
		PrivateKey:   priv,
		PublicKeyJWK: jwk,
	}, nil
}

// SignMintedJWT signs a compact Fused Ed25519 runtime JWT and enforces structural invariants and the 4096-byte ceiling.
func SignMintedJWT(priv ed25519.PrivateKey, kid string, claims MintedJWTClaims) (string, error) {
	// Require a full 64-byte Ed25519 private key before signing.
	if len(priv) != ed25519.PrivateKeySize {
		return "", fmt.Errorf("%w: invalid Ed25519 private key length", ErrInvalidSigningKey)
	}
	// Require a valid Engine signing key ID matching ^fk_[a-zA-Z0-9_-]{8,64}$.
	if err := ValidateSigningKeyID(kid); err != nil {
		return "", err
	}
	// Validate required claims and depth-1 invariants before emitting any signature.
	if err := validateMintedClaimsForSign(claims); err != nil {
		return "", err
	}

	headerBytes, err := json.Marshal(mintedJWTHeader{
		Alg: MintedJWTAlg,
		Typ: MintedJWTType,
		Kid: kid,
	})
	// Propagate header marshaling errors.
	if err != nil {
		return "", err
	}
	payloadBytes, err := json.Marshal(claims)
	// Propagate payload marshaling errors.
	if err != nil {
		return "", err
	}

	headerB64 := base64.RawURLEncoding.EncodeToString(headerBytes)
	payloadB64 := base64.RawURLEncoding.EncodeToString(payloadBytes)
	signingInput := headerB64 + "." + payloadB64
	sig := ed25519.Sign(priv, []byte(signingInput))
	token := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)

	// Enforce the hard 4096-byte wire cap so runtime tokens never exceed header/SDK limits.
	if len(token) > MaxMintedJWTBytes {
		return "", fmt.Errorf("%w: encoded length %d exceeds %d", ErrMintedJWTTooLarge, len(token), MaxMintedJWTBytes)
	}
	return token, nil
}

// validateMintedClaimsForSign checks required identifiers, temporal ordering, and depth-1 delegation invariants prior to signing.
func validateMintedClaimsForSign(claims MintedJWTClaims) error {
	// All core routing, revocation, and idempotency claims are mandatory on every minted JWT.
	if strings.TrimSpace(claims.Issuer) == "" || strings.TrimSpace(claims.Audience) == "" ||
		strings.TrimSpace(claims.JTI) == "" || strings.TrimSpace(claims.GrantID) == "" ||
		claims.GrantRev < 1 || strings.TrimSpace(claims.PrincipalID) == "" || claims.ExpiresAt <= 0 {
		return fmt.Errorf("%w: missing required minted JWT claims", ErrInvalidMintedJWT)
	}
	// Reject inverted temporal ranges where nbf or iat exceeds exp.
	if (claims.NotBefore > 0 && claims.NotBefore > claims.ExpiresAt) || (claims.IssuedAt > 0 && claims.IssuedAt > claims.ExpiresAt) {
		return fmt.Errorf("%w: invalid temporal claim bounds", ErrInvalidMintedJWT)
	}
	// Enforce the hard depth-1 delegation ceiling: a delegated child token (with ptid) can never delegate further.
	if claims.ParentTokenID != "" && claims.CanDelegate {
		return fmt.Errorf("%w: delegated child tokens cannot set del=true", ErrInvalidMintedJWT)
	}
	// If an actor claim is present, both provider ID and opaque subject fingerprint must be non-empty.
	if claims.Actor != nil && (strings.TrimSpace(claims.Actor.ProviderID) == "" || strings.TrimSpace(claims.Actor.SubjectFingerprint) == "") {
		return fmt.Errorf("%w: incomplete actor claim", ErrInvalidMintedJWT)
	}
	return nil
}

// VerifyMintedJWT strictly verifies a Fused Ed25519 runtime JWT with zero positive leeway past exp.
func VerifyMintedJWT(raw, expectedIssuer, expectedAudience string, lookupKey func(kid string) (ed25519.PublicKey, bool), now time.Time) (*MintedJWTClaims, error) {
	// Fail closed if verifier configuration is incomplete.
	if strings.TrimSpace(expectedIssuer) == "" || strings.TrimSpace(expectedAudience) == "" || lookupKey == nil {
		return nil, fmt.Errorf("%w: verifier requires expectedIssuer, expectedAudience, and lookupKey", ErrInvalidMintedJWT)
	}
	// Default zero clock values to current wall time.
	if now.IsZero() {
		now = time.Now()
	}

	parsed, err := parseCompactJWS(raw, MaxMintedJWTBytes)
	// Enforce <= 4096 bytes, 3 strict base64url segments, zero whitespace, and zero forbidden headers.
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidMintedJWT, err)
	}
	// Strictly require alg == "EdDSA", typ == "fused-exec+jwt", and a valid fk_ kid.
	if parsed.alg != MintedJWTAlg || parsed.typ != MintedJWTType {
		return nil, fmt.Errorf("%w: unexpected alg or typ header", ErrInvalidMintedJWT)
	}
	if err := ValidateSigningKeyID(parsed.kid); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidMintedJWT, err)
	}

	pub, ok := lookupKey(parsed.kid)
	// Reject unknown, retired, or revoked signing keys immediately.
	if !ok || len(pub) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("%w: signing key not found", ErrInvalidMintedJWT)
	}
	// Verify Ed25519 signature before trusting any payload bytes.
	if err := verifyEd25519(pub, parsed.signingInput, parsed.sigBytes); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidMintedJWT, err)
	}

	claims, err := decodeStrictMintedClaims(parsed.payloadBytes)
	// Reject duplicate keys, unknown fields, or trailing JSON in the verified payload.
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidMintedJWT, err)
	}
	// Enforce exact issuer, audience, required identifiers, depth-1 rule, and zero-leeway temporal checks.
	if err := validateVerifiedMintedClaims(claims, expectedIssuer, expectedAudience, now); err != nil {
		return nil, err
	}
	return claims, nil
}

// decodeStrictMintedClaims decodes verified payload bytes while rejecting duplicate keys, unknown fields, and trailing data.
func decodeStrictMintedClaims(payloadBytes []byte) (*MintedJWTClaims, error) {
	// Reject duplicate keys at every nesting level before struct unmarshaling.
	if err := validateJSONObjectNoDuplicates(payloadBytes); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(payloadBytes))
	dec.DisallowUnknownFields()
	var claims MintedJWTClaims
	// Decode strictly into MintedJWTClaims so unexpected payload keys fail closed.
	if err := dec.Decode(&claims); err != nil {
		return nil, err
	}
	// Reject any trailing JSON tokens past the payload object.
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing JSON data in minted JWT payload")
	}
	return &claims, nil
}

// validateVerifiedMintedClaims verifies issuer, audience, required identifiers, depth-1 invariants, and strict zero-leeway expiry.
func validateVerifiedMintedClaims(claims *MintedJWTClaims, expectedIssuer, expectedAudience string, now time.Time) error {
	// Require exact byte-for-byte issuer and audience match against Engine's canonical configured URL.
	if claims.Issuer != expectedIssuer || claims.Audience != expectedAudience {
		return fmt.Errorf("%w: issuer or audience mismatch", ErrInvalidMintedJWT)
	}
	// Enforce presence of jti, gid, grev >= 1, and prn for revocation fences, quotas, and idempotency.
	if strings.TrimSpace(claims.JTI) == "" || strings.TrimSpace(claims.GrantID) == "" ||
		claims.GrantRev < 1 || strings.TrimSpace(claims.PrincipalID) == "" {
		return fmt.Errorf("%w: missing required jti, gid, grev, or prn claim", ErrInvalidMintedJWT)
	}
	// Require mandatory exp and enforce strict now < exp with ZERO positive leeway past exp.
	if claims.ExpiresAt <= 0 {
		return fmt.Errorf("%w: missing exp claim", ErrInvalidMintedJWT)
	}
	if !now.Before(time.Unix(claims.ExpiresAt, 0)) {
		return ErrMintedJWTExpired
	}
	// Enforce nbf strictly when present (now >= nbf).
	if claims.NotBefore > 0 && now.Before(time.Unix(claims.NotBefore, 0)) {
		return ErrMintedJWTNotYetValid
	}
	// Enforce parent token expiry on depth-1 child JWTs with zero positive leeway.
	if claims.ParentExpiresAt > 0 && !now.Before(time.Unix(claims.ParentExpiresAt, 0)) {
		return ErrMintedJWTExpired
	}
	// Enforce depth-1 delegation ceiling defensively on verification as well as signing.
	if claims.ParentTokenID != "" && claims.CanDelegate {
		return fmt.Errorf("%w: delegated child token cannot have del=true", ErrInvalidMintedJWT)
	}
	// Reject incomplete actor claims if act is present.
	if claims.Actor != nil && (strings.TrimSpace(claims.Actor.ProviderID) == "" || strings.TrimSpace(claims.Actor.SubjectFingerprint) == "") {
		return fmt.Errorf("%w: incomplete actor claim", ErrInvalidMintedJWT)
	}
	return nil
}
