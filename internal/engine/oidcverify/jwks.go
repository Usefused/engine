package oidcverify

import (
	"bytes"
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"math/big"
)

const (
	// MaxJWKSKeys bounds the number of keys accepted in one JWKS document to prevent CPU/memory amplification.
	MaxJWKSKeys = 64

	// minRSAModulusBits enforces modern asymmetric strength for RSA verification keys.
	minRSAModulusBits = 2048

	// maxRSAModulusBits rejects oversized RSA moduli that could trigger expensive modular exponentiation DoS.
	maxRSAModulusBits = 16384

	// maxJSONDepth limits nested JSON object/array traversal to prevent stack-exhaustion DoS.
	maxJSONDepth = 32
)

var (
	// ErrInvalidJWKS indicates a malformed, oversized, or unusable JWKS document.
	ErrInvalidJWKS = errors.New("invalid JWKS document")

	// ErrInvalidJWK indicates a malformed, weak, or forbidden JWK entry.
	ErrInvalidJWK = errors.New("invalid JWK")

	// ErrForbiddenKeyType indicates a symmetric or otherwise prohibited JWK key type (such as kty=oct).
	ErrForbiddenKeyType = errors.New("forbidden JWK key type")

	// ErrForbiddenAlgorithm indicates an unsupported, symmetric, or alg=none JWS algorithm.
	ErrForbiddenAlgorithm = errors.New("forbidden JWS algorithm")

	// ErrSignatureInvalid indicates a cryptographic signature verification failure.
	ErrSignatureInvalid = errors.New("invalid JWS signature")
)

// supportedAsymmetricAlgs defines the closed universe of asymmetric JWS algorithms permitted by Fused.
var supportedAsymmetricAlgs = map[string]struct{}{
	"RS256": {},
	"RS384": {},
	"RS512": {},
	"PS256": {},
	"PS384": {},
	"PS512": {},
	"ES256": {},
	"ES384": {},
	"ES512": {},
	"EdDSA": {},
}

// DefaultAllowedAlgs returns a fresh copy of the default asymmetric JWS algorithm allowlist.
func DefaultAllowedAlgs() []string {
	return []string{"RS256", "ES256", "EdDSA"}
}

// IsSupportedAsymmetricAlg reports whether alg is within the permitted asymmetric JWS algorithm set.
func IsSupportedAsymmetricAlg(alg string) bool {
	_, ok := supportedAsymmetricAlgs[alg]
	return ok
}

// ValidateAllowedAlgs ensures an algorithm allowlist is non-empty and strictly asymmetric.
func ValidateAllowedAlgs(algs []string) error {
	// An empty algorithm set would fail to constrain verification or silently disable checks.
	if len(algs) == 0 {
		return fmt.Errorf("%w: allowed_algs must not be empty", ErrForbiddenAlgorithm)
	}
	for _, alg := range algs {
		// Reject none, HMAC (HS256/HS384/HS512), whitespace-padded, or unknown algorithms unconditionally.
		if !IsSupportedAsymmetricAlg(alg) {
			return fmt.Errorf("%w: %q is not an allowed asymmetric algorithm", ErrForbiddenAlgorithm, alg)
		}
	}
	return nil
}

// VerificationKey holds a validated asymmetric public key parsed from a JWK.
type VerificationKey struct {
	KID       string
	Kty       string
	Curve     string
	Use       string
	Alg       string
	PublicKey crypto.PublicKey
}

// KeySet holds a bounded set of validated asymmetric verification keys from a JWKS document.
type KeySet struct {
	Keys []VerificationKey
}

// rawJWKS models the wire structure of an RFC 7517 JWKS document.
type rawJWKS struct {
	Keys []json.RawMessage `json:"keys"`
}

// rawJWK models the wire fields inspected on an individual RFC 7517 JWK object.
type rawJWK struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

// ParseJWKS strictly parses and validates a JWKS JSON document into a bounded signing KeySet.
func ParseJWKS(raw []byte) (*KeySet, error) {
	// Enforce object shape and reject duplicate top-level keys before decoding the key array.
	if err := validateJSONObjectNoDuplicates(raw); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidJWKS, err)
	}
	var doc rawJWKS
	// Decode strictly with trailing-token rejection so concatenated JSON payloads cannot smuggle data.
	if err := decodeSingleJSON(raw, &doc); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidJWKS, err)
	}
	// Reject empty or oversized JWKS documents to prevent DoS and fail closed on missing keys.
	if len(doc.Keys) == 0 || len(doc.Keys) > MaxJWKSKeys {
		return nil, fmt.Errorf("%w: key count must be between 1 and %d", ErrInvalidJWKS, MaxJWKSKeys)
	}

	keys := make([]VerificationKey, 0, len(doc.Keys))
	for _, entry := range doc.Keys {
		parsed, skip, err := parseJWKSItem(entry)
		// Any forbidden key type, weak key, or malformed entry rejects the JWKS fail-closed.
		if err != nil {
			return nil, err
		}
		// Legitimate encryption-only keys published alongside signing keys are ignored rather than accepted for signatures.
		if skip {
			continue
		}
		keys = append(keys, parsed)
	}
	// Fail closed when no usable signing keys remain after excluding encryption-only keys.
	if len(keys) == 0 {
		return nil, fmt.Errorf("%w: no usable signing keys", ErrInvalidJWKS)
	}
	return &KeySet{Keys: keys}, nil
}

// ParseJWK strictly parses and validates a single signing JWK JSON object.
func ParseJWK(raw []byte) (VerificationKey, error) {
	parsed, skip, err := parseJWKSItem(raw)
	// Propagate validation errors for malformed, weak, or forbidden keys.
	if err != nil {
		return VerificationKey{}, err
	}
	// Standalone JWK parsing requires a signing key, so encryption-only keys are rejected outright.
	if skip {
		return VerificationKey{}, fmt.Errorf("%w: key use must be \"sig\"", ErrInvalidJWK)
	}
	return parsed, nil
}

// parseJWKSItem parses one JWK entry and distinguishes usable signing keys from skippable encryption keys.
func parseJWKSItem(raw []byte) (VerificationKey, bool, error) {
	// Reject duplicate JSON keys inside an individual JWK to prevent parser-differential key confusion.
	if err := validateJSONObjectNoDuplicates(raw); err != nil {
		return VerificationKey{}, false, fmt.Errorf("%w: %v", ErrInvalidJWK, err)
	}
	var item rawJWK
	// Decode strictly with no trailing JSON tokens.
	if err := decodeSingleJSON(raw, &item); err != nil {
		return VerificationKey{}, false, fmt.Errorf("%w: %v", ErrInvalidJWK, err)
	}
	// Symmetric keys ("kty": "oct") are unconditionally forbidden in every JWKS document.
	if item.Kty == "oct" {
		return VerificationKey{}, false, fmt.Errorf("%w: symmetric kty=oct is forbidden", ErrForbiddenKeyType)
	}
	// Reject explicitly forbidden symmetric or none algorithms even on encryption-marked keys.
	if isForbiddenJWKAlg(item.Alg) {
		return VerificationKey{}, false, fmt.Errorf("%w: JWK alg %q is forbidden", ErrForbiddenAlgorithm, item.Alg)
	}
	// Encryption-only keys published by multi-purpose IdPs (such as Keycloak) must never verify signatures.
	if item.Use == "enc" {
		return VerificationKey{}, true, nil
	}
	// If JWK "use" is present, it must strictly equal "sig".
	if item.Use != "" && item.Use != "sig" {
		return VerificationKey{}, false, fmt.Errorf("%w: unsupported JWK use %q", ErrInvalidJWK, item.Use)
	}
	// If JWK "alg" is present on a signing key, it must be in the permitted asymmetric algorithm set.
	if item.Alg != "" && !IsSupportedAsymmetricAlg(item.Alg) {
		return VerificationKey{}, false, fmt.Errorf("%w: unsupported JWK alg %q", ErrForbiddenAlgorithm, item.Alg)
	}

	pub, curve, err := parsePublicKeyMaterial(item)
	// Propagate cryptographic key strength and curve validation failures.
	if err != nil {
		return VerificationKey{}, false, err
	}
	key := VerificationKey{
		KID:       item.Kid,
		Kty:       item.Kty,
		Curve:     curve,
		Use:       item.Use,
		Alg:       item.Alg,
		PublicKey: pub,
	}
	// When JWK specifies an alg, verify its kty/curve matches that algorithm immediately.
	if key.Alg != "" && !key.matchesAlgorithm(key.Alg) {
		return VerificationKey{}, false, fmt.Errorf("%w: JWK alg %q incompatible with key type/curve", ErrInvalidJWK, key.Alg)
	}
	return key, false, nil
}

// isForbiddenJWKAlg reports whether a JWK alg value explicitly names none or an HMAC algorithm.
func isForbiddenJWKAlg(alg string) bool {
	// Block algorithm-confusion values regardless of key use metadata.
	switch alg {
	case "none", "HS256", "HS384", "HS512":
		return true
	default:
		return false
	}
}

// parsePublicKeyMaterial parses and validates the cryptographic public key fields of a JWK.
func parsePublicKeyMaterial(item rawJWK) (crypto.PublicKey, string, error) {
	// Dispatch strictly by allowed asymmetric key types.
	switch item.Kty {
	case "RSA":
		pub, err := parseRSAJWK(item)
		return pub, "", err
	case "EC":
		pub, err := parseECJWK(item)
		return pub, item.Crv, err
	case "OKP":
		pub, err := parseOKPJWK(item)
		return pub, item.Crv, err
	default:
		return nil, "", fmt.Errorf("%w: unsupported JWK kty %q", ErrForbiddenKeyType, item.Kty)
	}
}

// parseRSAJWK decodes an RSA JWK and enforces minimum modulus size and valid public exponent invariants.
func parseRSAJWK(item rawJWK) (*rsa.PublicKey, error) {
	nBytes, err := decodeStrictBase64URL(item.N)
	// RSA modulus must be present and valid canonical base64url.
	if err != nil || len(nBytes) == 0 {
		return nil, fmt.Errorf("%w: invalid RSA modulus", ErrInvalidJWK)
	}
	eBytes, err := decodeStrictBase64URL(item.E)
	// RSA public exponent must be present and valid canonical base64url.
	if err != nil || len(eBytes) == 0 {
		return nil, fmt.Errorf("%w: invalid RSA exponent", ErrInvalidJWK)
	}
	n := new(big.Int).SetBytes(nBytes)
	// Enforce RSA >= 2048-bit modulus and cap maximum bit length to prevent weak keys and CPU DoS.
	if n.BitLen() < minRSAModulusBits || n.BitLen() > maxRSAModulusBits {
		return nil, fmt.Errorf("%w: RSA modulus bit length %d out of range [%d, %d]", ErrInvalidJWK, n.BitLen(), minRSAModulusBits, maxRSAModulusBits)
	}
	eBig := new(big.Int).SetBytes(eBytes)
	// Require a positive odd integer exponent >= 3 fitting safely in 32 bits and strictly smaller than N.
	if !eBig.IsInt64() || eBig.Int64() < 3 || eBig.Int64() > math.MaxInt32 || eBig.Int64()%2 == 0 || eBig.Cmp(n) >= 0 {
		return nil, fmt.Errorf("%w: invalid RSA public exponent", ErrInvalidJWK)
	}
	return &rsa.PublicKey{N: n, E: int(eBig.Int64())}, nil
}

// parseECJWK decodes an EC JWK and validates exact coordinate sizes and on-curve membership via crypto/ecdh.
func parseECJWK(item rawJWK) (*ecdsa.PublicKey, error) {
	curve, ecdhCurve, coordSize, err := ecCurveParams(item.Crv)
	// Reject any curve outside P-256, P-384, and P-521.
	if err != nil {
		return nil, err
	}
	xBytes, err := decodeStrictBase64URL(item.X)
	// RFC 7518 requires fixed-width big-endian X coordinates matching the curve field byte size.
	if err != nil || len(xBytes) != coordSize {
		return nil, fmt.Errorf("%w: invalid EC x coordinate", ErrInvalidJWK)
	}
	yBytes, err := decodeStrictBase64URL(item.Y)
	// RFC 7518 requires fixed-width big-endian Y coordinates matching the curve field byte size.
	if err != nil || len(yBytes) != coordSize {
		return nil, fmt.Errorf("%w: invalid EC y coordinate", ErrInvalidJWK)
	}
	// Validate point-on-curve and non-infinity via uncompressed SEC1 encoding (0x04 || X || Y).
	uncompressed := make([]byte, 1+2*coordSize)
	uncompressed[0] = 0x04
	copy(uncompressed[1:1+coordSize], xBytes)
	copy(uncompressed[1+coordSize:], yBytes)
	if _, err := ecdhCurve.NewPublicKey(uncompressed); err != nil {
		return nil, fmt.Errorf("%w: EC point is not on curve %s", ErrInvalidJWK, item.Crv)
	}
	return &ecdsa.PublicKey{
		Curve: curve,
		X:     new(big.Int).SetBytes(xBytes),
		Y:     new(big.Int).SetBytes(yBytes),
	}, nil
}

// ecCurveParams resolves the elliptic curve, ECDH validator, and coordinate byte width for a JWK curve name.
func ecCurveParams(crv string) (elliptic.Curve, ecdh.Curve, int, error) {
	// Only NIST prime curves corresponding to ES256, ES384, and ES512 are permitted.
	switch crv {
	case "P-256":
		return elliptic.P256(), ecdh.P256(), 32, nil
	case "P-384":
		return elliptic.P384(), ecdh.P384(), 48, nil
	case "P-521":
		return elliptic.P521(), ecdh.P521(), 66, nil
	default:
		return nil, nil, 0, fmt.Errorf("%w: unsupported EC curve %q", ErrInvalidJWK, crv)
	}
}

// parseOKPJWK decodes an OKP JWK and restricts curves strictly to Ed25519.
func parseOKPJWK(item rawJWK) (ed25519.PublicKey, error) {
	// Only Ed25519 is supported under OKP for EdDSA verification.
	if item.Crv != "Ed25519" {
		return nil, fmt.Errorf("%w: unsupported OKP curve %q", ErrInvalidJWK, item.Crv)
	}
	xBytes, err := decodeStrictBase64URL(item.X)
	// Ed25519 public keys must be exactly 32 bytes.
	if err != nil || len(xBytes) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("%w: invalid Ed25519 public key length", ErrInvalidJWK)
	}
	return ed25519.PublicKey(xBytes), nil
}

// matchesAlgorithm verifies that a parsed JWK's metadata, key type, and curve strictly match headerAlg.
func (k VerificationKey) matchesAlgorithm(headerAlg string) bool {
	// Enforce JWK use == "sig" whenever use is explicitly specified.
	if k.Use != "" && k.Use != "sig" {
		return false
	}
	// Enforce exact JWK alg == header alg whenever the JWK declares an algorithm.
	if k.Alg != "" && k.Alg != headerAlg {
		return false
	}
	// Cross-check the JWS header algorithm against the concrete key type and curve.
	switch headerAlg {
	case "RS256", "RS384", "RS512", "PS256", "PS384", "PS512":
		return k.Kty == "RSA"
	case "ES256":
		return k.Kty == "EC" && k.Curve == "P-256"
	case "ES384":
		return k.Kty == "EC" && k.Curve == "P-384"
	case "ES512":
		return k.Kty == "EC" && k.Curve == "P-521"
	case "EdDSA":
		return k.Kty == "OKP" && k.Curve == "Ed25519"
	default:
		return false
	}
}

// HasKID reports whether the KeySet contains at least one key carrying the exact given kid.
func (ks *KeySet) HasKID(kid string) bool {
	// Nil key sets contain no keys.
	if ks == nil || kid == "" {
		return false
	}
	for _, k := range ks.Keys {
		// Exact byte-for-byte kid match prevents prefix or case collisions.
		if k.KID == kid {
			return true
		}
	}
	return false
}

// candidateKeys selects all keys from the KeySet eligible to verify a JWS with the given header kid and alg.
func (ks *KeySet) candidateKeys(kid, alg string) []VerificationKey {
	// Nil or empty key sets cannot produce any candidates.
	if ks == nil || len(ks.Keys) == 0 {
		return nil
	}
	var out []VerificationKey
	for _, k := range ks.Keys {
		// When the JWS header specifies a kid, strictly restrict candidates to keys with that exact kid.
		if kid != "" && k.KID != kid {
			continue
		}
		// Never attempt signature verification with a key whose type, curve, use, or alg disagrees with the header.
		if !k.matchesAlgorithm(alg) {
			continue
		}
		out = append(out, k)
	}
	return out
}

// verifySignature verifies a JWS signature over signingInput using a single compatible VerificationKey.
func (k VerificationKey) verifySignature(alg string, signingInput, sig []byte) error {
	// Re-check key/algorithm compatibility as defense in depth before executing crypto verification.
	if !k.matchesAlgorithm(alg) {
		return ErrSignatureInvalid
	}
	// Dispatch to the exact asymmetric verification primitive for alg.
	switch alg {
	case "RS256", "RS384", "RS512":
		return verifyRSAPKCS1(k.PublicKey, alg, signingInput, sig)
	case "PS256", "PS384", "PS512":
		return verifyRSAPSS(k.PublicKey, alg, signingInput, sig)
	case "ES256", "ES384", "ES512":
		return verifyECDSAP1363(k.PublicKey, alg, signingInput, sig)
	case "EdDSA":
		return verifyEd25519(k.PublicKey, signingInput, sig)
	default:
		return ErrForbiddenAlgorithm
	}
}

// verifyRSAPKCS1 checks an RSASSA-PKCS1-v1_5 signature against an RSA public key.
func verifyRSAPKCS1(pub crypto.PublicKey, alg string, signingInput, sig []byte) error {
	rsaPub, ok := pub.(*rsa.PublicKey)
	// Guard against mismatched runtime public key types.
	if !ok {
		return ErrSignatureInvalid
	}
	hashAlg, digest, err := hashForAlg(alg, signingInput)
	// Reject unsupported hash mappings.
	if err != nil {
		return err
	}
	// PKCS1v15 verification validates padding and digest equality in constant-time checks inside stdlib.
	if err := rsa.VerifyPKCS1v15(rsaPub, hashAlg, digest, sig); err != nil {
		return ErrSignatureInvalid
	}
	return nil
}

// verifyRSAPSS checks an RSASSA-PSS signature using RFC 7518 salt length equal to the hash output length.
func verifyRSAPSS(pub crypto.PublicKey, alg string, signingInput, sig []byte) error {
	rsaPub, ok := pub.(*rsa.PublicKey)
	// Guard against mismatched runtime public key types.
	if !ok {
		return ErrSignatureInvalid
	}
	hashAlg, digest, err := hashForAlg(alg, signingInput)
	// Reject unsupported hash mappings.
	if err != nil {
		return err
	}
	opts := &rsa.PSSOptions{
		SaltLength: rsa.PSSSaltLengthEqualsHash,
		Hash:       hashAlg,
	}
	// Enforce RFC 7518 RSASSA-PSS verification parameters strictly.
	if err := rsa.VerifyPSS(rsaPub, hashAlg, digest, sig, opts); err != nil {
		return ErrSignatureInvalid
	}
	return nil
}

// verifyECDSAP1363 verifies a fixed-width IEEE P1363 (r || s) ECDSA signature matching the curve byte width.
func verifyECDSAP1363(pub crypto.PublicKey, alg string, signingInput, sig []byte) error {
	ecPub, ok := pub.(*ecdsa.PublicKey)
	// Guard against mismatched runtime public key types.
	if !ok {
		return ErrSignatureInvalid
	}
	coordSize, err := ecAlgCoordSize(alg, ecPub.Curve)
	// Reject mismatched curves or unknown ECDSA algorithms.
	if err != nil {
		return ErrSignatureInvalid
	}
	// JWS ECDSA signatures must be exact-width r || s (never DER or variable-length).
	if len(sig) != 2*coordSize {
		return ErrSignatureInvalid
	}
	_, digest, err := hashForAlg(alg, signingInput)
	// Reject unsupported hash mappings.
	if err != nil {
		return err
	}
	r := new(big.Int).SetBytes(sig[:coordSize])
	s := new(big.Int).SetBytes(sig[coordSize:])
	// Reject zero or negative components explicitly before ECDSA verification.
	if r.Sign() <= 0 || s.Sign() <= 0 || !ecdsa.Verify(ecPub, digest, r, s) {
		return ErrSignatureInvalid
	}
	return nil
}

// ecAlgCoordSize verifies that the ECDSA public key's curve matches alg and returns its coordinate byte size.
func ecAlgCoordSize(alg string, curve elliptic.Curve) (int, error) {
	// Strictly pair each ES* algorithm with its unique NIST curve and fixed coordinate size.
	switch alg {
	case "ES256":
		if curve == elliptic.P256() {
			return 32, nil
		}
	case "ES384":
		if curve == elliptic.P384() {
			return 48, nil
		}
	case "ES512":
		if curve == elliptic.P521() {
			return 66, nil
		}
	}
	return 0, ErrSignatureInvalid
}

// verifyEd25519 verifies a pure Ed25519 signature over the unhashed JWS signing input.
func verifyEd25519(pub crypto.PublicKey, signingInput, sig []byte) error {
	edPub, ok := pub.(ed25519.PublicKey)
	// Require exact Ed25519 public key and 64-byte signature sizes.
	if !ok || len(edPub) != ed25519.PublicKeySize || len(sig) != ed25519.SignatureSize {
		return ErrSignatureInvalid
	}
	// Ed25519 signs the raw ASCII signing input directly per RFC 8037.
	if !ed25519.Verify(edPub, signingInput, sig) {
		return ErrSignatureInvalid
	}
	return nil
}

// hashForAlg computes the SHA-2 digest required by an RSA or ECDSA JWS algorithm.
func hashForAlg(alg string, data []byte) (crypto.Hash, []byte, error) {
	var h crypto.Hash
	var newHash func() hash.Hash
	// Map each asymmetric JWS algorithm to its exact SHA-2 digest.
	switch alg {
	case "RS256", "PS256", "ES256":
		h, newHash = crypto.SHA256, sha256.New
	case "RS384", "PS384", "ES384":
		h, newHash = crypto.SHA384, sha512.New384
	case "RS512", "PS512", "ES512":
		h, newHash = crypto.SHA512, sha512.New
	default:
		return 0, nil, ErrForbiddenAlgorithm
	}
	hasher := newHash()
	_, _ = hasher.Write(data)
	return h, hasher.Sum(nil), nil
}

// isStrictBase64URL reports whether s contains only unpadded RFC 4648 base64url alphabet bytes.
func isStrictBase64URL(s string) bool {
	// Empty segments are never valid base64url JWS or JWK values.
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlphaNum := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		// Reject whitespace (\r, \n, space), padding (=), and standard base64 (+, /) before stdlib decoding.
		if !isAlphaNum && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// decodeStrictBase64URL strictly decodes unpadded canonical base64url with zero whitespace or non-zero pad bits.
func decodeStrictBase64URL(s string) ([]byte, error) {
	// Pre-validate characters because Go's base64 decoder ignores \r and \n by default.
	if !isStrictBase64URL(s) {
		return nil, errors.New("invalid base64url characters")
	}
	return base64.RawURLEncoding.Strict().DecodeString(s)
}

// decodeSingleJSON decodes exactly one JSON value into dst and rejects any trailing data.
func decodeSingleJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	// Decode the primary value first.
	if err := dec.Decode(dst); err != nil {
		return err
	}
	// Reject any trailing tokens after the primary JSON value to prevent smuggling.
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

// decodeStrictJSONObject parses a JSON object while rejecting duplicate keys, trailing data, and deep nesting while preserving json.Number.
func decodeStrictJSONObject(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	val, err := decodeStrictJSONValue(dec, 0)
	// Propagate syntax, depth, and duplicate-key errors immediately.
	if err != nil {
		return nil, err
	}
	obj, ok := val.(map[string]any)
	// Require the root JSON value to be an object.
	if !ok {
		return nil, errors.New("expected JSON object")
	}
	// Ensure no trailing tokens exist past the closing brace.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected trailing JSON token")
	}
	return obj, nil
}

// validateJSONObjectNoDuplicates verifies that raw encodes a single JSON object with no duplicate keys at any level.
func validateJSONObjectNoDuplicates(raw []byte) error {
	_, err := decodeStrictJSONObject(raw)
	return err
}

// decodeStrictJSONValue recursively reads one JSON token tree with UseNumber and duplicate-key rejection.
func decodeStrictJSONValue(dec *json.Decoder, depth int) (any, error) {
	// Cap recursion depth to guard against deeply nested JSON DoS payloads.
	if depth > maxJSONDepth {
		return nil, errors.New("JSON nesting depth exceeded")
	}
	tok, err := dec.Token()
	// Propagate lexer and unexpected EOF errors.
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	// Primitive JSON tokens (string, bool, json.Number, nil) return directly.
	if !ok {
		return tok, nil
	}
	// Dispatch structured JSON delimiters into bounded object or array readers.
	switch delim {
	case '{':
		return decodeStrictJSONMap(dec, depth+1)
	case '[':
		return decodeStrictJSONSlice(dec, depth+1)
	default:
		return nil, errors.New("unexpected JSON delimiter")
	}
}

// decodeStrictJSONMap reads a JSON object body after its opening brace and rejects duplicate keys.
func decodeStrictJSONMap(dec *json.Decoder, depth int) (map[string]any, error) {
	out := make(map[string]any)
	for dec.More() {
		keyTok, err := dec.Token()
		// Every object entry must start with a string key.
		if err != nil {
			return nil, err
		}
		key, ok := keyTok.(string)
		// Guard against malformed non-string keys.
		if !ok {
			return nil, errors.New("expected JSON object key string")
		}
		// Reject duplicate keys so different parsers cannot disagree on security-critical headers or claims.
		if _, exists := out[key]; exists {
			return nil, fmt.Errorf("duplicate JSON key %q", key)
		}
		val, err := decodeStrictJSONValue(dec, depth)
		// Propagate nested parse errors.
		if err != nil {
			return nil, err
		}
		out[key] = val
	}
	endTok, err := dec.Token()
	// Confirm the object closed cleanly with '}'.
	if err != nil || endTok != json.Delim('}') {
		return nil, errors.New("unterminated JSON object")
	}
	return out, nil
}

// decodeStrictJSONSlice reads a JSON array body after its opening bracket.
func decodeStrictJSONSlice(dec *json.Decoder, depth int) ([]any, error) {
	out := make([]any, 0)
	for dec.More() {
		elem, err := decodeStrictJSONValue(dec, depth)
		// Propagate nested element errors.
		if err != nil {
			return nil, err
		}
		out = append(out, elem)
	}
	endTok, err := dec.Token()
	// Confirm the array closed cleanly with ']'.
	if err != nil || endTok != json.Delim(']') {
		return nil, errors.New("unterminated JSON array")
	}
	return out, nil
}
