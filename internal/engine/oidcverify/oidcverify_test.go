package oidcverify

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"hash"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testKeyMaterial bundles a generated asymmetric key pair and its RFC 7517 JWK representation for tests.
type testKeyMaterial struct {
	kid     string
	alg     string
	priv    crypto.PrivateKey
	pub     crypto.PublicKey
	jwkJSON json.RawMessage
}

// mustGenerateRSAKey generates an RSA test key pair of the requested bit size and encodes its public JWK.
func mustGenerateRSAKey(t *testing.T, bits int, kid, alg, use string) testKeyMaterial {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, bits)
	// Fail immediately if test RSA key generation fails.
	if err != nil {
		t.Fatalf("generate RSA-%d key: %v", bits, err)
	}
	eBytes := big.NewInt(int64(priv.PublicKey.E)).Bytes()
	jwkMap := map[string]any{
		"kty": "RSA",
		"kid": kid,
		"n":   base64.RawURLEncoding.EncodeToString(priv.PublicKey.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(eBytes),
	}
	// Populate optional JWK alg metadata only when requested by the test case.
	if alg != "" {
		jwkMap["alg"] = alg
	}
	// Populate optional JWK use metadata only when requested by the test case.
	if use != "" {
		jwkMap["use"] = use
	}
	raw, err := json.Marshal(jwkMap)
	// Fail immediately if JWK encoding fails.
	if err != nil {
		t.Fatalf("marshal RSA JWK: %v", err)
	}
	return testKeyMaterial{kid: kid, alg: alg, priv: priv, pub: &priv.PublicKey, jwkJSON: raw}
}

// mustGenerateECKey generates an ECDSA test key pair for the named curve and encodes its fixed-width public JWK.
func mustGenerateECKey(t *testing.T, curve elliptic.Curve, crvName, kid, alg string) testKeyMaterial {
	t.Helper()
	priv, err := ecdsa.GenerateKey(curve, rand.Reader)
	// Fail immediately if test ECDSA key generation fails.
	if err != nil {
		t.Fatalf("generate EC %s key: %v", crvName, err)
	}
	coordSize := (curve.Params().BitSize + 7) / 8
	xBuf := make([]byte, coordSize)
	yBuf := make([]byte, coordSize)
	priv.PublicKey.X.FillBytes(xBuf)
	priv.PublicKey.Y.FillBytes(yBuf)
	jwkMap := map[string]any{
		"kty": "EC",
		"crv": crvName,
		"kid": kid,
		"use": "sig",
		"x":   base64.RawURLEncoding.EncodeToString(xBuf),
		"y":   base64.RawURLEncoding.EncodeToString(yBuf),
	}
	// Populate optional JWK alg metadata only when requested by the test case.
	if alg != "" {
		jwkMap["alg"] = alg
	}
	raw, err := json.Marshal(jwkMap)
	// Fail immediately if JWK encoding fails.
	if err != nil {
		t.Fatalf("marshal EC JWK: %v", err)
	}
	return testKeyMaterial{kid: kid, alg: alg, priv: priv, pub: &priv.PublicKey, jwkJSON: raw}
}

// mustGenerateEd25519Key generates an Ed25519 test key pair and encodes its OKP public JWK.
func mustGenerateEd25519Key(t *testing.T, kid string) testKeyMaterial {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	// Fail immediately if test Ed25519 key generation fails.
	if err != nil {
		t.Fatalf("generate Ed25519 key: %v", err)
	}
	raw, err := json.Marshal(map[string]any{
		"kty": "OKP",
		"crv": "Ed25519",
		"kid": kid,
		"use": "sig",
		"alg": "EdDSA",
		"x":   base64.RawURLEncoding.EncodeToString(pub),
	})
	// Fail immediately if JWK encoding fails.
	if err != nil {
		t.Fatalf("marshal Ed25519 JWK: %v", err)
	}
	return testKeyMaterial{kid: kid, alg: "EdDSA", priv: priv, pub: pub, jwkJSON: raw}
}

// mustMarshalJWKS builds a JWKS JSON document containing the supplied raw JWK objects.
func mustMarshalJWKS(t *testing.T, jwks ...json.RawMessage) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"keys": jwks})
	// Fail immediately if test JWKS encoding fails.
	if err != nil {
		t.Fatalf("marshal JWKS: %v", err)
	}
	return raw
}

// mustSignTestJWS signs an arbitrary header and payload map using the given asymmetric test key and JWS algorithm.
func mustSignTestJWS(t *testing.T, header, payload map[string]any, alg string, priv crypto.PrivateKey) string {
	t.Helper()
	headerBytes, err := json.Marshal(header)
	// Fail immediately if test header encoding fails.
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	payloadBytes, err := json.Marshal(payload)
	// Fail immediately if test payload encoding fails.
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return mustSignRawParts(t, headerBytes, payloadBytes, alg, priv)
}

// mustSignRawParts signs raw JSON header and payload bytes with the requested asymmetric algorithm.
func mustSignRawParts(t *testing.T, headerBytes, payloadBytes []byte, alg string, priv crypto.PrivateKey) string {
	t.Helper()
	signingInput := base64.RawURLEncoding.EncodeToString(headerBytes) + "." + base64.RawURLEncoding.EncodeToString(payloadBytes)
	sig := mustComputeAsymmetricSig(t, alg, []byte(signingInput), priv)
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// mustComputeAsymmetricSig computes an RFC 7518 / RFC 8037 signature for any of the 10 supported asymmetric algorithms.
func mustComputeAsymmetricSig(t *testing.T, alg string, signingInput []byte, priv crypto.PrivateKey) []byte {
	t.Helper()
	// Dispatch signing strictly by requested JWS algorithm.
	switch alg {
	case "RS256", "RS384", "RS512":
		h, digest := mustHashForTest(t, alg, signingInput)
		sig, err := rsa.SignPKCS1v15(rand.Reader, priv.(*rsa.PrivateKey), h, digest)
		if err != nil {
			t.Fatalf("sign %s: %v", alg, err)
		}
		return sig
	case "PS256", "PS384", "PS512":
		h, digest := mustHashForTest(t, alg, signingInput)
		sig, err := rsa.SignPSS(rand.Reader, priv.(*rsa.PrivateKey), h, digest, &rsa.PSSOptions{
			SaltLength: rsa.PSSSaltLengthEqualsHash,
			Hash:       h,
		})
		if err != nil {
			t.Fatalf("sign %s: %v", alg, err)
		}
		return sig
	case "ES256", "ES384", "ES512":
		_, digest := mustHashForTest(t, alg, signingInput)
		ecPriv := priv.(*ecdsa.PrivateKey)
		r, s, err := ecdsa.Sign(rand.Reader, ecPriv, digest)
		if err != nil {
			t.Fatalf("sign %s: %v", alg, err)
		}
		coordSize := (ecPriv.Curve.Params().BitSize + 7) / 8
		sig := make([]byte, 2*coordSize)
		r.FillBytes(sig[:coordSize])
		s.FillBytes(sig[coordSize:])
		return sig
	case "EdDSA":
		return ed25519.Sign(priv.(ed25519.PrivateKey), signingInput)
	default:
		t.Fatalf("unsupported test alg %q", alg)
		return nil
	}
}

// mustHashForTest computes the SHA-2 hash matching an RSA or ECDSA test algorithm.
func mustHashForTest(t *testing.T, alg string, data []byte) (crypto.Hash, []byte) {
	t.Helper()
	var h crypto.Hash
	var fn func() hash.Hash
	// Pair each test algorithm with its exact SHA-2 digest.
	switch alg {
	case "RS256", "PS256", "ES256":
		h, fn = crypto.SHA256, sha256.New
	case "RS384", "PS384", "ES384":
		h, fn = crypto.SHA384, sha512.New384
	case "RS512", "PS512", "ES512":
		h, fn = crypto.SHA512, sha512.New
	default:
		t.Fatalf("unsupported hash alg %q", alg)
	}
	hasher := fn()
	_, _ = hasher.Write(data)
	return h, hasher.Sum(nil)
}

// TestValidateAllowedAlgs verifies strict asymmetric-only algorithm allowlist validation.
func TestValidateAllowedAlgs(t *testing.T) {
	allSupported := []string{"RS256", "RS384", "RS512", "PS256", "PS384", "PS512", "ES256", "ES384", "ES512", "EdDSA"}
	// All 10 asymmetric algorithms and the default allowlist must pass validation.
	if err := ValidateAllowedAlgs(allSupported); err != nil {
		t.Fatalf("expected all supported asymmetric algs to pass, got %v", err)
	}
	if err := ValidateAllowedAlgs(DefaultAllowedAlgs()); err != nil {
		t.Fatalf("expected default algs to pass, got %v", err)
	}

	rejected := [][]string{
		nil,
		{},
		{"none"},
		{"HS256"},
		{"HS384"},
		{"HS512"},
		{"RS256", "HS256"},
		{"RS256", "none"},
		{"rs256"},
		{" RS256"},
		{"ES256K"},
	}
	for _, algs := range rejected {
		// Every empty, symmetric, none, or unknown algorithm list must be rejected fail-closed.
		if err := ValidateAllowedAlgs(algs); !errors.Is(err, ErrForbiddenAlgorithm) {
			t.Fatalf("ValidateAllowedAlgs(%v): expected ErrForbiddenAlgorithm, got %v", algs, err)
		}
	}
}

// TestVerifyAssertionAllAsymmetricAlgs verifies happy-path verification across all 10 supported asymmetric JWS algorithms.
func TestVerifyAssertionAllAsymmetricAlgs(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	rsaKey := mustGenerateRSAKey(t, 2048, "rsa-1", "", "sig")
	p256Key := mustGenerateECKey(t, elliptic.P256(), "P-256", "ec-256", "")
	p384Key := mustGenerateECKey(t, elliptic.P384(), "P-384", "ec-384", "")
	p521Key := mustGenerateECKey(t, elliptic.P521(), "P-521", "ec-521", "")
	edKey := mustGenerateEd25519Key(t, "ed-1")

	jwksBytes := mustMarshalJWKS(t, rsaKey.jwkJSON, p256Key.jwkJSON, p384Key.jwkJSON, p521Key.jwkJSON, edKey.jwkJSON)
	ks, err := ParseJWKS(jwksBytes)
	// Ensure the combined multi-algorithm JWKS parses cleanly.
	if err != nil {
		t.Fatalf("ParseJWKS failed: %v", err)
	}

	cases := []struct {
		alg string
		km  testKeyMaterial
	}{
		{"RS256", rsaKey},
		{"RS384", rsaKey},
		{"RS512", rsaKey},
		{"PS256", rsaKey},
		{"PS384", rsaKey},
		{"PS512", rsaKey},
		{"ES256", p256Key},
		{"ES384", p384Key},
		{"ES512", p521Key},
		{"EdDSA", edKey},
	}

	provider := ProviderConfig{
		Issuer:             "https://idp.example.com",
		ExpectedAudience:   "https://engine.fused.example",
		AllowedAlgs:        []string{"RS256", "RS384", "RS512", "PS256", "PS384", "PS512", "ES256", "ES384", "ES512", "EdDSA"},
		MaxClockSkewSec:    30,
		MaxAssertionTTLSec: 3600,
	}

	for _, tc := range cases {
		t.Run(tc.alg, func(t *testing.T) {
			payload := map[string]any{
				"iss": provider.Issuer,
				"aud": []string{"https://other.example", provider.ExpectedAudience},
				"sub": "workload-42",
				"jti": "jti-" + tc.alg,
				"iat": now.Add(-10 * time.Second).Unix(),
				"nbf": now.Add(-5 * time.Second).Unix(),
				"exp": now.Add(300 * time.Second).Unix(),
				"big": json.Number("9007199254740993"),
			}
			raw := mustSignTestJWS(t, map[string]any{"alg": tc.alg, "kid": tc.km.kid, "typ": "JWT"}, payload, tc.alg, tc.km.priv)
			verified, verifyErr := VerifyAssertionWithKeySet(raw, provider, ks, now)
			// Every valid asymmetric signature and standard claims set must verify cleanly.
			if verifyErr != nil {
				t.Fatalf("VerifyAssertionWithKeySet(%s) failed: %v", tc.alg, verifyErr)
			}
			if verified.Subject != "workload-42" || verified.KeyID != tc.km.kid || verified.Algorithm != tc.alg {
				t.Fatalf("unexpected verified metadata: %+v", verified)
			}
			// Confirm UseNumber preserved exact 64-bit integer precision above float64 safe max.
			bigNum, ok := verified.Claims["big"].(json.Number)
			if !ok || bigNum.String() != "9007199254740993" {
				t.Fatalf("expected exact json.Number 9007199254740993, got %T (%v)", verified.Claims["big"], verified.Claims["big"])
			}
		})
	}
}

// TestJWSNegativeSecurityCases verifies algorithm confusion, header injection, weak keys, curve mismatch, and framing attacks are rejected.
func TestJWSNegativeSecurityCases(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	rsaKey := mustGenerateRSAKey(t, 2048, "rsa-1", "RS256", "sig")
	ec256Key := mustGenerateECKey(t, elliptic.P256(), "P-256", "ec-256", "")
	edKey := mustGenerateEd25519Key(t, "ed-1")

	ks, err := ParseJWKS(mustMarshalJWKS(t, rsaKey.jwkJSON, ec256Key.jwkJSON, edKey.jwkJSON))
	// Confirm baseline JWKS builds cleanly before running negative security cases.
	if err != nil {
		t.Fatalf("ParseJWKS failed: %v", err)
	}

	provider := ProviderConfig{
		Issuer:             "https://idp.example.com",
		ExpectedAudience:   "https://engine.fused.example",
		AllowedAlgs:        []string{"RS256", "RS384", "ES256", "ES384", "EdDSA"},
		MaxClockSkewSec:    30,
		MaxAssertionTTLSec: 3600,
	}
	baseClaims := map[string]any{
		"iss": provider.Issuer,
		"aud": provider.ExpectedAudience,
		"sub": "svc-1",
		"iat": now.Unix(),
		"exp": now.Add(5 * time.Minute).Unix(),
	}

	t.Run("alg_none_rejected", func(t *testing.T) {
		hB64 := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","kid":"rsa-1"}`))
		pBytes, _ := json.Marshal(baseClaims)
		pB64 := base64.RawURLEncoding.EncodeToString(pBytes)
		// Reject both empty-signature and dummy-signature alg=none tokens.
		for _, tok := range []string{hB64 + "." + pB64 + ".", hB64 + "." + pB64 + ".AAAA"} {
			if _, err := VerifyAssertionWithKeySet(tok, provider, ks, now); err == nil {
				t.Fatalf("expected alg:none token to be rejected")
			}
		}
	})

	t.Run("hs256_with_rsa_pubkey_confusion_rejected", func(t *testing.T) {
		pubDER, err := x509.MarshalPKIXPublicKey(rsaKey.pub)
		if err != nil {
			t.Fatalf("marshal RSA pubkey: %v", err)
		}
		hB64 := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","kid":"rsa-1"}`))
		pBytes, _ := json.Marshal(baseClaims)
		pB64 := base64.RawURLEncoding.EncodeToString(pBytes)
		mac := hmac.New(sha256.New, pubDER)
		_, _ = mac.Write([]byte(hB64 + "." + pB64))
		tok := hB64 + "." + pB64 + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
		// HS256 signed with the RSA public key must be rejected before key lookup.
		if _, err := VerifyAssertionWithKeySet(tok, provider, ks, now); !errors.Is(err, ErrForbiddenAlgorithm) {
			t.Fatalf("expected ErrForbiddenAlgorithm for HS256 confusion, got %v", err)
		}
	})

	t.Run("forbidden_headers_rejected", func(t *testing.T) {
		forbiddenCases := []struct {
			name   string
			header map[string]any
		}{
			{"jwk", map[string]any{"alg": "EdDSA", "kid": "ed-1", "jwk": map[string]any{"kty": "OKP"}}},
			{"jwk_null", map[string]any{"alg": "EdDSA", "kid": "ed-1", "jwk": nil}},
			{"jku", map[string]any{"alg": "EdDSA", "kid": "ed-1", "jku": "https://evil.example/jwks.json"}},
			{"x5u", map[string]any{"alg": "EdDSA", "kid": "ed-1", "x5u": "https://evil.example/cert.pem"}},
			{"x5c", map[string]any{"alg": "EdDSA", "kid": "ed-1", "x5c": []string{"MIIB"}}},
			{"crit", map[string]any{"alg": "EdDSA", "kid": "ed-1", "crit": []string{"exp"}}},
			{"crit_empty", map[string]any{"alg": "EdDSA", "kid": "ed-1", "crit": []string{}}},
		}
		for _, tc := range forbiddenCases {
			tok := mustSignTestJWS(t, tc.header, baseClaims, "EdDSA", edKey.priv)
			// Every forbidden JWS header key must fail closed with ErrForbiddenHeader.
			if _, err := VerifyAssertionWithKeySet(tok, provider, ks, now); !errors.Is(err, ErrForbiddenHeader) {
				t.Fatalf("header %s: expected ErrForbiddenHeader, got %v", tc.name, err)
			}
		}
	})

	t.Run("duplicate_header_and_claim_keys_rejected", func(t *testing.T) {
		dupHeader := []byte(`{"alg":"EdDSA","kid":"ed-1","alg":"EdDSA"}`)
		pBytes, _ := json.Marshal(baseClaims)
		tok := mustSignRawParts(t, dupHeader, pBytes, "EdDSA", edKey.priv)
		// Duplicate JSON header keys must fail closed.
		if _, err := VerifyAssertionWithKeySet(tok, provider, ks, now); !errors.Is(err, ErrMalformedJWS) {
			t.Fatalf("expected ErrMalformedJWS for duplicate header keys, got %v", err)
		}

		validHeader := []byte(`{"alg":"EdDSA","kid":"ed-1"}`)
		dupPayload := []byte(fmt.Sprintf(`{"iss":"%s","aud":"%s","sub":"attacker","sub":"victim","exp":%d}`, provider.Issuer, provider.ExpectedAudience, now.Add(time.Minute).Unix()))
		tokDupPayload := mustSignRawParts(t, validHeader, dupPayload, "EdDSA", edKey.priv)
		// Duplicate JSON payload claim keys must fail closed.
		if _, err := VerifyAssertionWithKeySet(tokDupPayload, provider, ks, now); !errors.Is(err, ErrMalformedJWS) {
			t.Fatalf("expected ErrMalformedJWS for duplicate payload keys, got %v", err)
		}
	})

	t.Run("rsa_1024_and_oct_and_use_enc_rejected", func(t *testing.T) {
		rsa1024 := mustGenerateRSAKey(t, 1024, "weak-rsa", "RS256", "sig")
		// RSA keys below 2048 bits must be rejected by ParseJWKS even if zero-padded.
		if _, err := ParseJWKS(mustMarshalJWKS(t, rsa1024.jwkJSON)); !errors.Is(err, ErrInvalidJWK) {
			t.Fatalf("expected ErrInvalidJWK for RSA-1024, got %v", err)
		}
		// Zero-padded 1024-bit modulus must still be rejected by mathematical N.BitLen().
		paddedMod := append(make([]byte, 128), rsa1024.pub.(*rsa.PublicKey).N.Bytes()...)
		paddedJWK, _ := json.Marshal(map[string]any{
			"kty": "RSA",
			"kid": "padded-weak",
			"n":   base64.RawURLEncoding.EncodeToString(paddedMod),
			"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(rsa1024.pub.(*rsa.PublicKey).E)).Bytes()),
		})
		if _, err := ParseJWK(paddedJWK); !errors.Is(err, ErrInvalidJWK) {
			t.Fatalf("expected ErrInvalidJWK for zero-padded RSA-1024, got %v", err)
		}

		// Symmetric kty=oct must be rejected unconditionally even alongside a valid RSA key.
		octJWK := json.RawMessage(`{"kty":"oct","kid":"sym-1","k":"c2VjcmV0"}`)
		if _, err := ParseJWKS(mustMarshalJWKS(t, rsaKey.jwkJSON, octJWK)); !errors.Is(err, ErrForbiddenKeyType) {
			t.Fatalf("expected ErrForbiddenKeyType for kty=oct, got %v", err)
		}

		// Encryption-only JWK cannot verify signatures even when present alongside a valid signing key.
		encKey := mustGenerateRSAKey(t, 2048, "enc-1", "RSA-OAEP", "enc")
		mixedKS, err := ParseJWKS(mustMarshalJWKS(t, rsaKey.jwkJSON, encKey.jwkJSON))
		if err != nil {
			t.Fatalf("expected mixed sig+enc JWKS to parse signing keys, got %v", err)
		}
		encTok := mustSignTestJWS(t, map[string]any{"alg": "RS256", "kid": "enc-1"}, baseClaims, "RS256", encKey.priv)
		if _, err := VerifyAssertionWithKeySet(encTok, provider, mixedKS, now); !errors.Is(err, ErrUnknownKeyID) {
			t.Fatalf("expected ErrUnknownKeyID when attempting verification with use=enc key, got %v", err)
		}
		// Standalone enc-only JWKS has zero signing keys and must fail.
		if _, err := ParseJWKS(mustMarshalJWKS(t, encKey.jwkJSON)); !errors.Is(err, ErrInvalidJWKS) {
			t.Fatalf("expected ErrInvalidJWKS for enc-only JWKS, got %v", err)
		}
	})

	t.Run("ec_curve_mismatch_off_curve_and_jwk_alg_mismatch_rejected", func(t *testing.T) {
		// Signing with P-256 key under ES384 header must fail curve-to-alg check.
		ec384Priv := mustGenerateECKey(t, elliptic.P384(), "P-384", "ec-256", "")
		curveMismatchTok := mustSignTestJWS(t, map[string]any{"alg": "ES384", "kid": "ec-256"}, baseClaims, "ES384", ec384Priv.priv)
		if _, err := VerifyAssertionWithKeySet(curveMismatchTok, provider, ks, now); !errors.Is(err, ErrUnknownKeyID) {
			t.Fatalf("expected ErrUnknownKeyID for P-256 key vs ES384 alg, got %v", err)
		}

		// JWK declaring alg=RS256 must not verify an RS384 header.
		algMismatchTok := mustSignTestJWS(t, map[string]any{"alg": "RS384", "kid": "rsa-1"}, baseClaims, "RS384", rsaKey.priv)
		if _, err := VerifyAssertionWithKeySet(algMismatchTok, provider, ks, now); !errors.Is(err, ErrUnknownKeyID) {
			t.Fatalf("expected ErrUnknownKeyID for JWK alg mismatch, got %v", err)
		}

		// Off-curve EC point must be rejected at JWK parse time.
		badCoord := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x01}, 32))
		offCurveJWK := json.RawMessage(fmt.Sprintf(`{"kty":"EC","crv":"P-256","kid":"bad-ec","x":"%s","y":"%s"}`, badCoord, badCoord))
		if _, err := ParseJWK(offCurveJWK); !errors.Is(err, ErrInvalidJWK) {
			t.Fatalf("expected ErrInvalidJWK for off-curve EC point, got %v", err)
		}

		// ASN.1 DER signature (instead of fixed-width P1363 r||s) must be rejected.
		headerB64 := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"ES256","kid":"ec-256"}`))
		pBytes, _ := json.Marshal(baseClaims)
		payloadB64 := base64.RawURLEncoding.EncodeToString(pBytes)
		digest := sha256.Sum256([]byte(headerB64 + "." + payloadB64))
		derSig, err := ecdsa.SignASN1(rand.Reader, ec256Key.priv.(*ecdsa.PrivateKey), digest[:])
		if err != nil {
			t.Fatalf("SignASN1: %v", err)
		}
		derTok := headerB64 + "." + payloadB64 + "." + base64.RawURLEncoding.EncodeToString(derSig)
		if _, err := VerifyAssertionWithKeySet(derTok, provider, ks, now); !errors.Is(err, ErrSignatureInvalid) {
			t.Fatalf("expected ErrSignatureInvalid for DER-encoded ECDSA signature, got %v", err)
		}
	})

	t.Run("framing_whitespace_and_size_cap", func(t *testing.T) {
		validTok := mustSignTestJWS(t, map[string]any{"alg": "EdDSA", "kid": "ed-1"}, baseClaims, "EdDSA", edKey.priv)
		// Whitespace (\n, \r, space) inside or around JWS segments must be rejected.
		for _, bad := range []string{" " + validTok, validTok + "\n", validTok[:10] + "\n" + validTok[10:], validTok + "=", validTok + ".extra"} {
			if _, err := VerifyAssertionWithKeySet(bad, provider, ks, now); !errors.Is(err, ErrMalformedJWS) {
				t.Fatalf("expected ErrMalformedJWS for malformed framing, got %v", err)
			}
		}
		// Tokens larger than 16 KiB must be rejected before decoding.
		huge := strings.Repeat("a", MaxAssertionBytes+1)
		if _, err := VerifyAssertionWithKeySet(huge, provider, ks, now); !errors.Is(err, ErrMalformedJWS) {
			t.Fatalf("expected ErrMalformedJWS for oversized token, got %v", err)
		}
	})
}

// TestAssertionTemporalAndAudienceClaims validates clock skew clamping, exp/nbf/iat bounds, and iss/aud checks.
func TestAssertionTemporalAndAudienceClaims(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	edKey := mustGenerateEd25519Key(t, "ed-1")
	ks, err := ParseJWKS(mustMarshalJWKS(t, edKey.jwkJSON))
	// Confirm test JWKS parses cleanly.
	if err != nil {
		t.Fatalf("ParseJWKS: %v", err)
	}
	baseProvider := ProviderConfig{
		Issuer:             "https://idp.example.com",
		ExpectedAudience:   "https://engine.fused.example",
		AllowedAlgs:        []string{"EdDSA"},
		MaxClockSkewSec:    300, // Must clamp strictly to 60s.
		MaxAssertionTTLSec: 600,
	}

	signClaims := func(claims map[string]any) string {
		return mustSignTestJWS(t, map[string]any{"alg": "EdDSA", "kid": "ed-1"}, claims, "EdDSA", edKey.priv)
	}

	// Skew clamping: 59s past exp passes under clamped 60s skew, while 61s past exp fails!
	tok59 := signClaims(map[string]any{"iss": baseProvider.Issuer, "aud": baseProvider.ExpectedAudience, "exp": now.Add(-59 * time.Second).Unix()})
	if _, err := VerifyAssertionWithKeySet(tok59, baseProvider, ks, now); err != nil {
		t.Fatalf("expected 59s past exp to pass under clamped 60s skew, got %v", err)
	}
	tok61 := signClaims(map[string]any{"iss": baseProvider.Issuer, "aud": baseProvider.ExpectedAudience, "exp": now.Add(-61 * time.Second).Unix()})
	if _, err := VerifyAssertionWithKeySet(tok61, baseProvider, ks, now); !errors.Is(err, ErrAssertionExpired) {
		t.Fatalf("expected ErrAssertionExpired at 61s past exp (skew clamped to 60s), got %v", err)
	}

	// Missing exp must fail closed.
	tokNoExp := signClaims(map[string]any{"iss": baseProvider.Issuer, "aud": baseProvider.ExpectedAudience})
	if _, err := VerifyAssertionWithKeySet(tokNoExp, baseProvider, ks, now); !errors.Is(err, ErrInvalidClaims) {
		t.Fatalf("expected ErrInvalidClaims for missing exp, got %v", err)
	}

	// Future nbf beyond skew fails closed.
	tokFutureNBF := signClaims(map[string]any{"iss": baseProvider.Issuer, "aud": baseProvider.ExpectedAudience, "nbf": now.Add(65 * time.Second).Unix(), "exp": now.Add(300 * time.Second).Unix()})
	if _, err := VerifyAssertionWithKeySet(tokFutureNBF, baseProvider, ks, now); !errors.Is(err, ErrAssertionNotYetValid) {
		t.Fatalf("expected ErrAssertionNotYetValid for future nbf, got %v", err)
	}

	// Future iat beyond skew fails closed.
	tokFutureIAT := signClaims(map[string]any{"iss": baseProvider.Issuer, "aud": baseProvider.ExpectedAudience, "iat": now.Add(65 * time.Second).Unix(), "exp": now.Add(300 * time.Second).Unix()})
	if _, err := VerifyAssertionWithKeySet(tokFutureIAT, baseProvider, ks, now); !errors.Is(err, ErrAssertionIssuedInFuture) {
		t.Fatalf("expected ErrAssertionIssuedInFuture for future iat, got %v", err)
	}

	// Assertion lifetime (exp - iat) exceeding maxAssertionTTLSec fails closed.
	tokLongTTL := signClaims(map[string]any{"iss": baseProvider.Issuer, "aud": baseProvider.ExpectedAudience, "iat": now.Unix(), "exp": now.Add(601 * time.Second).Unix()})
	if _, err := VerifyAssertionWithKeySet(tokLongTTL, baseProvider, ks, now); !errors.Is(err, ErrAssertionTTLTooLong) {
		t.Fatalf("expected ErrAssertionTTLTooLong when exp-iat > maxAssertionTTLSec, got %v", err)
	}

	// Audience and issuer mismatches fail closed.
	tokWrongAud := signClaims(map[string]any{"iss": baseProvider.Issuer, "aud": "https://other.example", "exp": now.Add(300 * time.Second).Unix()})
	if _, err := VerifyAssertionWithKeySet(tokWrongAud, baseProvider, ks, now); !errors.Is(err, ErrInvalidClaims) {
		t.Fatalf("expected ErrInvalidClaims for wrong aud, got %v", err)
	}
	tokWrongIss := signClaims(map[string]any{"iss": "https://evil.example.com", "aud": baseProvider.ExpectedAudience, "exp": now.Add(300 * time.Second).Unix()})
	if _, err := VerifyAssertionWithKeySet(tokWrongIss, baseProvider, ks, now); !errors.Is(err, ErrInvalidClaims) {
		t.Fatalf("expected ErrInvalidClaims for wrong iss, got %v", err)
	}
}

// TestSSRFPoliciesRedirectZipBombAndDiscovery verifies egress IP blocking, redirects, size caps, pinned CA, static JWKS, and discovery.
func TestSSRFPoliciesRedirectZipBombAndDiscovery(t *testing.T) {
	ctx := context.Background()

	t.Run("url_validation_rules", func(t *testing.T) {
		invalidURLs := []string{
			"",
			"http://idp.example.com/jwks",
			"https://user:pass@idp.example.com/jwks",
			"https://idp.example.com/jwks?foo=bar",
			"https://idp.example.com/jwks?",
			"https://idp.example.com/jwks#frag",
			"http://127.0.0.1:8080/jwks", // AllowLoopbackHTTP=false
			"https://169.254.169.254/latest/meta-data",
			"https://[fd00:ec2::254]/jwks",
			"https://100.100.100.200/jwks",
			"https://10.0.0.1/jwks",
		}
		for _, rawURL := range invalidURLs {
			// Disallowed URL shapes and blocked literal IPs must fail validation up front.
			if err := ValidateProviderURL(rawURL, NetworkPolicyPublicOnly, false); err == nil {
				t.Fatalf("expected ValidateProviderURL(%q) to fail under public_only", rawURL)
			}
		}
		// Loopback HTTP is accepted ONLY when AllowLoopbackHTTP is explicitly enabled.
		if err := ValidateProviderURL("http://127.0.0.1:8080/jwks", NetworkPolicyPublicOnly, true); err != nil {
			t.Fatalf("expected loopback HTTP to pass when AllowLoopbackHTTP=true, got %v", err)
		}
		if err := ValidateProviderURL("http://[::1]:8080/jwks", NetworkPolicyPublicOnly, true); err != nil {
			t.Fatalf("expected IPv6 loopback HTTP to pass when AllowLoopbackHTTP=true, got %v", err)
		}
		// pinned_ca_private never allows plain HTTP even for loopback.
		if err := ValidateProviderURL("http://127.0.0.1:8080/jwks", NetworkPolicyPinnedCAPrivate, true); err == nil {
			t.Fatalf("expected plain HTTP to fail under pinned_ca_private")
		}
	})

	t.Run("dial_once_ip_policies", func(t *testing.T) {
		blockedInAll := []string{
			"169.254.169.254",
			"169.254.0.1",
			"fe80::1",
			"fd00:ec2::254",
			"100.100.100.200",
			"::ffff:169.254.169.254",
			"::ffff:100.100.100.200",
			"64:ff9b::169.254.169.254",
			"0.0.0.0",
			"224.0.0.1",
		}
		for _, ipStr := range blockedInAll {
			addr := netip.MustParseAddr(ipStr)
			// Cloud IMDS, link-local, NAT64, multicast, and unspecified must be blocked in EVERY mode.
			if isAddressAllowed(addr, NetworkPolicyPublicOnly, true) {
				t.Fatalf("public_only unexpectedly allowed %s", ipStr)
			}
			if isAddressAllowed(addr, NetworkPolicyPinnedCAPrivate, true) {
				t.Fatalf("pinned_ca_private unexpectedly allowed %s", ipStr)
			}
		}

		privateIPs := []string{"10.0.0.10", "172.16.1.2", "192.168.1.50"}
		for _, ipStr := range privateIPs {
			addr := netip.MustParseAddr(ipStr)
			// RFC1918 must be blocked in public_only and allowed in pinned_ca_private.
			if isAddressAllowed(addr, NetworkPolicyPublicOnly, false) {
				t.Fatalf("public_only unexpectedly allowed private IP %s", ipStr)
			}
			if !isAddressAllowed(addr, NetworkPolicyPinnedCAPrivate, false) {
				t.Fatalf("pinned_ca_private unexpectedly blocked private IP %s", ipStr)
			}
		}

		// Dial-once must block DNS answers containing IMDS or mixed public+private IPs.
		fetcher := &JWKSFetcher{
			timeout: DefaultJWKSHTTPTimeout,
			lookupIP: func(context.Context, string) ([]netip.Addr, error) {
				return []netip.Addr{
					netip.MustParseAddr("93.184.216.34"),
					netip.MustParseAddr("169.254.169.254"),
				}, nil
			},
		}
		_, err := fetcher.FetchJWKS(ctx, ProviderConfig{
			Issuer:        "https://idp.example.com",
			JWKSURI:       "https://idp.example.com/jwks.json",
			NetworkPolicy: NetworkPolicyPublicOnly,
		})
		if !errors.Is(err, ErrBlockedAddress) {
			t.Fatalf("expected ErrBlockedAddress for mixed DNS answer with IMDS, got %v", err)
		}
	})

	t.Run("redirect_blocked", func(t *testing.T) {
		edKey := mustGenerateEd25519Key(t, "ed-redir")
		jwks := mustMarshalJWKS(t, edKey.jwkJSON)
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/redirect" {
				http.Redirect(w, r, srv.URL+"/jwks", http.StatusFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(jwks)
		}))
		defer srv.Close()

		_, err := NewJWKSFetcher().FetchJWKS(ctx, ProviderConfig{
			Issuer:            srv.URL,
			JWKSURI:           srv.URL + "/redirect",
			NetworkPolicy:     NetworkPolicyPublicOnly,
			AllowLoopbackHTTP: true,
		})
		// Every HTTP redirect must fail closed with ErrRedirectBlocked.
		if !errors.Is(err, ErrRedirectBlocked) {
			t.Fatalf("expected ErrRedirectBlocked, got %v", err)
		}
	})

	t.Run("oversized_and_gzip_zip_bomb_blocked", func(t *testing.T) {
		// 1. Plain oversized (> 256 KiB) response fails with ErrResponseTooLarge.
		oversizedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat([]byte(" "), MaxJWKSResponseBytes+1024))
		}))
		defer oversizedSrv.Close()

		_, err := NewJWKSFetcher().FetchJWKS(ctx, ProviderConfig{
			Issuer:            oversizedSrv.URL,
			JWKSURI:           oversizedSrv.URL + "/jwks",
			NetworkPolicy:     NetworkPolicyPublicOnly,
			AllowLoopbackHTTP: true,
		})
		if !errors.Is(err, ErrResponseTooLarge) {
			t.Fatalf("expected ErrResponseTooLarge for >256 KiB body, got %v", err)
		}

		// 2. Gzip bomb is never auto-decompressed because DisableCompression=true.
		var gzBuf bytes.Buffer
		gz := gzip.NewWriter(&gzBuf)
		_, _ = gz.Write(bytes.Repeat([]byte("A"), 2<<20))
		_ = gz.Close()

		gzipSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Verify client does not solicit gzip compression.
			if strings.Contains(strings.ToLower(r.Header.Get("Accept-Encoding")), "gzip") {
				t.Errorf("unexpected gzip Accept-Encoding header: %q", r.Header.Get("Accept-Encoding"))
			}
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(gzBuf.Bytes())
		}))
		defer gzipSrv.Close()

		_, err = NewJWKSFetcher().FetchJWKS(ctx, ProviderConfig{
			Issuer:            gzipSrv.URL,
			JWKSURI:           gzipSrv.URL + "/jwks",
			NetworkPolicy:     NetworkPolicyPublicOnly,
			AllowLoopbackHTTP: true,
		})
		// Raw gzip bytes are not valid JSON, proving decompression stayed disabled.
		if !errors.Is(err, ErrInvalidJWKS) {
			t.Fatalf("expected ErrInvalidJWKS for undecompressed gzip bomb, got %v", err)
		}
	})

	t.Run("max_64_keys_enforced", func(t *testing.T) {
		keys64 := make([]json.RawMessage, 64)
		for i := range keys64 {
			keys64[i] = mustGenerateEd25519Key(t, fmt.Sprintf("k-%d", i)).jwkJSON
		}
		// Exactly 64 keys must parse cleanly.
		if _, err := ParseJWKS(mustMarshalJWKS(t, keys64...)); err != nil {
			t.Fatalf("expected 64 keys to succeed, got %v", err)
		}
		// 65 keys must fail closed.
		keys65 := append(keys64, mustGenerateEd25519Key(t, "k-64").jwkJSON)
		if _, err := ParseJWKS(mustMarshalJWKS(t, keys65...)); !errors.Is(err, ErrInvalidJWKS) {
			t.Fatalf("expected ErrInvalidJWKS for 65 keys, got %v", err)
		}
	})

	t.Run("pinned_ca_private_and_static_jwks", func(t *testing.T) {
		edKey := mustGenerateEd25519Key(t, "ed-tls")
		jwks := mustMarshalJWKS(t, edKey.jwkJSON)
		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(jwks)
		}))
		defer tlsSrv.Close()

		caPEM := string(pem.EncodeToMemory(&pem.Block{
			Type:  "CERTIFICATE",
			Bytes: tlsSrv.Certificate().Raw,
		}))

		// Missing CA bundle fails closed in pinned_ca_private mode.
		_, err := NewJWKSFetcher().FetchJWKS(ctx, ProviderConfig{
			Issuer:            tlsSrv.URL,
			JWKSURI:           tlsSrv.URL + "/jwks",
			NetworkPolicy:     NetworkPolicyPinnedCAPrivate,
			AllowLoopbackHTTP: true,
		})
		if !errors.Is(err, ErrInvalidCABundle) {
			t.Fatalf("expected ErrInvalidCABundle for empty CA bundle, got %v", err)
		}

		// Valid pinned CA succeeds over HTTPS.
		res, err := NewJWKSFetcher().FetchJWKS(ctx, ProviderConfig{
			Issuer:            tlsSrv.URL,
			JWKSURI:           tlsSrv.URL + "/jwks",
			NetworkPolicy:     NetworkPolicyPinnedCAPrivate,
			CABundlePEM:       caPEM,
			AllowLoopbackHTTP: true,
		})
		if err != nil || !res.KeySet.HasKID("ed-tls") {
			t.Fatalf("expected pinned_ca_private fetch to succeed, got err=%v", err)
		}

		// static_jwks makes zero outbound HTTP requests even if JWKSURI points to a live counter server.
		var hits atomic.Int32
		counterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer counterSrv.Close()

		staticRes, err := NewJWKSFetcher().FetchJWKS(ctx, ProviderConfig{
			Issuer:        "https://airgapped.cluster.local",
			JWKSURI:       counterSrv.URL + "/must-not-hit",
			NetworkPolicy: NetworkPolicyStaticJWKS,
			StaticJWKS:    jwks,
		})
		if err != nil || !staticRes.KeySet.HasKID("ed-tls") || hits.Load() != 0 {
			t.Fatalf("static_jwks failed or made HTTP calls: err=%v hits=%d", err, hits.Load())
		}
	})

	t.Run("discover_jwks_uri", func(t *testing.T) {
		var mode atomic.Int32
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch mode.Load() {
			case 0:
				_ = json.NewEncoder(w).Encode(map[string]string{
					"issuer":   srv.URL,
					"jwks_uri": srv.URL + "/keys",
				})
			case 1:
				_ = json.NewEncoder(w).Encode(map[string]string{
					"issuer":   "https://wrong-issuer.example",
					"jwks_uri": srv.URL + "/keys",
				})
			case 2:
				_ = json.NewEncoder(w).Encode(map[string]string{
					"issuer":   srv.URL,
					"jwks_uri": "https://169.254.169.254/latest/meta-data",
				})
			}
		}))
		defer srv.Close()

		provider := ProviderConfig{
			Issuer:            srv.URL,
			NetworkPolicy:     NetworkPolicyPublicOnly,
			AllowLoopbackHTTP: true,
		}
		// Matching issuer and valid jwks_uri succeeds.
		uri, err := DiscoverJWKSURI(ctx, provider)
		if err != nil || uri != srv.URL+"/keys" {
			t.Fatalf("DiscoverJWKSURI happy path failed: uri=%q err=%v", uri, err)
		}
		// Mismatched discovered issuer fails closed.
		mode.Store(1)
		if _, err := DiscoverJWKSURI(ctx, provider); !errors.Is(err, ErrDiscoveryMismatch) {
			t.Fatalf("expected ErrDiscoveryMismatch, got %v", err)
		}
		// Discovered IMDS jwks_uri fails closed.
		mode.Store(2)
		if _, err := DiscoverJWKSURI(ctx, provider); !errors.Is(err, ErrInvalidProviderURL) {
			t.Fatalf("expected ErrInvalidProviderURL for IMDS jwks_uri, got %v", err)
		}
	})
}

// TestJWKSCacheSingleflightClampingAndKIDFloodThrottle verifies coalescing, Cache-Control clamping, 30s throttle, and seamless rotation.
func TestJWKSCacheSingleflightClampingAndKIDFloodThrottle(t *testing.T) {
	ctx := context.Background()
	keyV1 := mustGenerateEd25519Key(t, "kid-v1")
	keyV2 := mustGenerateEd25519Key(t, "kid-v2")

	var (
		mu           sync.Mutex
		currentJWKS  = mustMarshalJWKS(t, keyV1.jwkJSON)
		cacheControl = "public, max-age=5"
		fetchCount   atomic.Int32
		nowTime      = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return nowTime
	}
	advanceClock := func(d time.Duration) {
		mu.Lock()
		nowTime = nowTime.Add(d)
		mu.Unlock()
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetchCount.Add(1)
		// Brief delay ensures concurrent singleflight callers overlap reliably under -race.
		time.Sleep(15 * time.Millisecond)
		mu.Lock()
		cc := cacheControl
		body := currentJWKS
		mu.Unlock()
		w.Header().Set("Cache-Control", cc)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	cache := NewJWKSCache(JWKSCacheOptions{
		MinForcedRefreshInterval: 30 * time.Second,
		Now:                      nowFn,
	})
	verifier := NewVerifier(cache)
	verifier.now = nowFn

	provider := ProviderConfig{
		ID:                 "prov-1",
		Issuer:             srv.URL,
		JWKSURI:            srv.URL + "/jwks",
		ExpectedAudience:   "https://engine.fused.example",
		AllowedAlgs:        []string{"EdDSA"},
		NetworkPolicy:      NetworkPolicyPublicOnly,
		JWKSCacheTTLSec:    120,
		MaxClockSkewSec:    30,
		MaxAssertionTTLSec: 3600,
		AllowLoopbackHTTP:  true,
	}

	// 1. Singleflight coalescing: 25 concurrent cold-start calls trigger exactly 1 HTTP fetch.
	var wg sync.WaitGroup
	for i := 0; i < 25; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := cache.GetKeySet(ctx, provider); err != nil {
				t.Errorf("concurrent GetKeySet failed: %v", err)
			}
		}()
	}
	wg.Wait()
	if got := fetchCount.Load(); got != 1 {
		t.Fatalf("expected 1 singleflight HTTP fetch for 25 concurrent callers, got %d", got)
	}

	// 2. Cache-Control max-age=5 clamped UP to 60s: still cached at +59s, refreshed at +61s.
	advanceClock(59 * time.Second)
	if _, err := cache.GetKeySet(ctx, provider); err != nil {
		t.Fatalf("GetKeySet at +59s: %v", err)
	}
	if got := fetchCount.Load(); got != 1 {
		t.Fatalf("expected cache hit at +59s (max-age=5 clamped to 60s), got %d fetches", got)
	}

	// Switch server Cache-Control to huge max-age=999999 (must clamp DOWN to provider 120s).
	mu.Lock()
	cacheControl = "max-age=999999"
	mu.Unlock()
	advanceClock(2 * time.Second) // +61s total
	if _, err := cache.GetKeySet(ctx, provider); err != nil {
		t.Fatalf("GetKeySet at +61s: %v", err)
	}
	if got := fetchCount.Load(); got != 2 {
		t.Fatalf("expected cache miss at +61s, got %d fetches", got)
	}
	advanceClock(119 * time.Second)
	if _, err := cache.GetKeySet(ctx, provider); err != nil {
		t.Fatalf("GetKeySet at +119s: %v", err)
	}
	if got := fetchCount.Load(); got != 2 {
		t.Fatalf("expected cache hit at +119s (clamped to provider 120s), got %d fetches", got)
	}
	advanceClock(2 * time.Second) // +121s since last fetch
	if _, err := cache.GetKeySet(ctx, provider); err != nil {
		t.Fatalf("GetKeySet at +121s: %v", err)
	}
	if got := fetchCount.Load(); got != 3 {
		t.Fatalf("expected cache miss at +121s, got %d fetches", got)
	}

	// 3. Unknown-kid flood throttle: 20 concurrent + 10 sequential random unknown kids trigger AT MOST 1 forced refresh in 30s!
	beforeFlood := fetchCount.Load()
	claims := func() map[string]any {
		tNow := nowFn()
		return map[string]any{
			"iss": provider.Issuer,
			"aud": provider.ExpectedAudience,
			"sub": "workload-1",
			"iat": tNow.Unix(),
			"exp": tNow.Add(5 * time.Minute).Unix(),
		}
	}
	var floodWG sync.WaitGroup
	for i := 0; i < 20; i++ {
		floodWG.Add(1)
		kid := fmt.Sprintf("unknown-flood-%d", i)
		go func(k string) {
			defer floodWG.Done()
			tok := mustSignTestJWS(t, map[string]any{"alg": "EdDSA", "kid": k}, claims(), "EdDSA", keyV2.priv)
			_, _ = verifier.VerifyAssertion(ctx, tok, provider)
		}(kid)
	}
	floodWG.Wait()
	for i := 0; i < 10; i++ {
		tok := mustSignTestJWS(t, map[string]any{"alg": "EdDSA", "kid": fmt.Sprintf("seq-flood-%d", i)}, claims(), "EdDSA", keyV2.priv)
		_, _ = verifier.VerifyAssertion(ctx, tok, provider)
	}
	if delta := fetchCount.Load() - beforeFlood; delta != 1 {
		t.Fatalf("expected kid-flood to trigger exactly 1 forced refresh within 30s, got %d", delta)
	}

	// 4. Key rotation after 30s throttle elapses seamlessly verifies new kid-v2!
	mu.Lock()
	currentJWKS = mustMarshalJWKS(t, keyV1.jwkJSON, keyV2.jwkJSON)
	mu.Unlock()
	advanceClock(31 * time.Second)
	rotTok := mustSignTestJWS(t, map[string]any{"alg": "EdDSA", "kid": "kid-v2"}, claims(), "EdDSA", keyV2.priv)
	verified, err := verifier.VerifyAssertion(ctx, rotTok, provider)
	if err != nil || verified.KeyID != "kid-v2" {
		t.Fatalf("expected seamless key rotation verification for kid-v2, got verified=%+v err=%v", verified, err)
	}
	if delta := fetchCount.Load() - beforeFlood; delta != 2 {
		t.Fatalf("expected exactly 1 additional forced refresh after 30s throttle window, got total delta %d", delta)
	}
}

// TestClaimRulesEvaluationAndStrictTyping verifies non-regex operators, strict JSON typing, and JSON unmarshaling.
func TestClaimRulesEvaluationAndStrictTyping(t *testing.T) {
	// Verify JSON unmarshaling preserves exact 64-bit integer precision via UseNumber.
	rawRules := `[
		{"claim":"repository_owner_id","op":"eq","value":9007199254740993},
		{"claim":"repository","op":"prefix","value":"acme/"},
		{"claim":"environment","op":"in","values":["prod","canary"]},
		{"claim":"groups","op":"contains","value":"eng-payments"},
		{"path":["kubernetes.io","serviceaccount","name"],"op":"eq","value":"checkout-worker"},
		{"claim":"actor_tag","op":"exists"}
	]`
	var rules []ClaimRule
	if err := json.Unmarshal([]byte(rawRules), &rules); err != nil {
		t.Fatalf("unmarshal ClaimRules: %v", err)
	}

	goodClaims := map[string]any{
		"repository_owner_id": json.Number("9007199254740993"),
		"repository":          "acme/checkout-api",
		"environment":         "prod",
		"groups":              []any{"eng-core", "eng-payments"},
		"kubernetes.io": map[string]any{
			"serviceaccount": map[string]any{
				"name": "checkout-worker",
			},
		},
		"actor_tag": "v1",
	}
	// All rules must pass against matching, strictly typed claims.
	if err := EvaluateClaimRules(goodClaims, rules); err != nil {
		t.Fatalf("expected matching claims to pass, got %v", err)
	}

	// Verify 64-bit integer precision is not rounded by float64 (9007199254740992 != 9007199254740993).
	offByOne := map[string]any{"repository_owner_id": json.Number("9007199254740992")}
	if err := EvaluateClaimRules(offByOne, rules[:1]); !errors.Is(err, ErrClaimRuleNotMatched) {
		t.Fatalf("expected exact 64-bit int mismatch to fail, got %v", err)
	}

	// Verify strict JSON type equality (never coercive stringification!).
	stringIntClaims := map[string]any{"repository_owner_id": "9007199254740993"}
	if err := EvaluateClaimRules(stringIntClaims, rules[:1]); !errors.Is(err, ErrClaimRuleNotMatched) {
		t.Fatalf("expected string vs int comparison to fail without coercion, got %v", err)
	}
	boolClaims := map[string]any{"email_verified": "true"}
	if err := EvaluateClaimRules(boolClaims, []ClaimRule{{Claim: "email_verified", Op: OpEq, Value: true}}); !errors.Is(err, ErrClaimRuleNotMatched) {
		t.Fatalf("expected string \"true\" vs bool true to fail, got %v", err)
	}

	// Verify contains does not match substrings of strings.
	if err := EvaluateClaimRules(map[string]any{"groups": "eng-payments"}, []ClaimRule{{Claim: "groups", Op: OpContains, Value: "eng-payments"}}); !errors.Is(err, ErrClaimRuleNotMatched) {
		t.Fatalf("expected contains on non-array string to fail, got %v", err)
	}

	// Verify invalid rule definitions are rejected.
	invalidRules := []ClaimRule{
		{Op: OpEq, Value: "x"}, // Neither claim nor path
		{Claim: "a", Path: []string{"a"}, Op: OpEq, Value: "x"},                     // Both claim and path
		{Path: []string{"1", "2", "3", "4", "5", "6", "7", "8", "9"}, Op: OpExists}, // Path > 8
		{Claim: "repo", Op: OpPrefix, Value: "org/app"},                             // Missing trailing delimiter
		{Claim: "repo", Op: OpPrefix, Value: "/"},                                   // Delimiter-only prefix
		{Claim: "sub", Op: "regex", Value: ".*"},                                    // Regex forbidden
		{Claim: "env", Op: OpIn, Values: nil},                                       // Empty in
		{Claim: "id", Op: OpEq, Value: 1.5},                                         // Fractional float
		{Claim: "flag", Op: OpExists, Value: true},                                  // exists with value
	}
	for i, bad := range invalidRules {
		// Every malformed or unsafe rule must fail ValidateClaimRule.
		if err := ValidateClaimRule(bad); !errors.Is(err, ErrInvalidClaimRule) {
			t.Fatalf("invalidRules[%d]: expected ErrInvalidClaimRule, got %v", i, err)
		}
	}
}

// TestConfusedDeputyTrustBindingGuardrails verifies universal and provider-specific trust-binding enforcement.
func TestConfusedDeputyTrustBindingGuardrails(t *testing.T) {
	// Universal baseline: mere exists or non-identity claim fails closed.
	if err := ValidateTrustBindingRules("https://idp.example.com", []ClaimRule{{Claim: "environment", Op: OpEq, Value: "prod"}}); !errors.Is(err, ErrUnsafeTrustBinding) {
		t.Fatalf("expected non-identity rule only to fail, got %v", err)
	}
	if err := ValidateTrustBindingRules("https://idp.example.com", []ClaimRule{{Claim: "sub", Op: OpExists}}); !errors.Is(err, ErrUnsafeTrustBinding) {
		t.Fatalf("expected sub exists without value pin to fail, got %v", err)
	}

	// GitHub Actions: reject mutable repository name alone (org/repo rename takeover) and owner_id alone.
	gh := "https://token.actions.githubusercontent.com"
	if err := ValidateTrustBindingRules(gh, []ClaimRule{
		{Claim: "repository", Op: OpEq, Value: "acme/api"},
	}); !errors.Is(err, ErrUnsafeTrustBinding) {
		t.Fatalf("expected GitHub binding without immutable owner/repo ID to fail, got %v", err)
	}
	if err := ValidateTrustBindingRules(gh, []ClaimRule{
		{Claim: "repository_owner_id", Op: OpEq, Value: "12345678"},
	}); !errors.Is(err, ErrUnsafeTrustBinding) {
		t.Fatalf("expected GitHub binding with owner_id alone to fail, got %v", err)
	}
	if err := ValidateTrustBindingRules(gh, []ClaimRule{
		{Claim: "repository_owner_id", Op: OpEq, Value: "12345678"},
		{Claim: "repository", Op: OpEq, Value: "acme/api"},
	}); err != nil {
		t.Fatalf("expected valid GitHub owner_id + repository binding to pass, got %v", err)
	}
	if err := ValidateTrustBindingRules(gh, []ClaimRule{
		{Claim: "repository_id", Op: OpEq, Value: "99887766"},
	}); err != nil {
		t.Fatalf("expected valid GitHub repository_id binding to pass, got %v", err)
	}

	// Microsoft Entra ID: reject /common, /organizations, /consumers multi-tenant issuers.
	for _, badEntra := range []string{
		"https://login.microsoftonline.com/common/v2.0",
		"https://login.microsoftonline.com/organizations/v2.0",
		"https://login.microsoftonline.com/consumers/v2.0",
	} {
		if err := ValidateTrustBindingRules(badEntra, []ClaimRule{{Claim: "oid", Op: OpEq, Value: "user-1"}}); !errors.Is(err, ErrUnsafeTrustBinding) {
			t.Fatalf("expected multi-tenant Entra issuer %q to fail, got %v", badEntra, err)
		}
	}
	if err := ValidateTrustBindingRules("https://login.microsoftonline.com/11111111-2222-3333-4444-555555555555/v2.0", []ClaimRule{
		{Claim: "oid", Op: OpEq, Value: "user-1"},
	}); err != nil {
		t.Fatalf("expected tenant-pinned Entra binding to pass, got %v", err)
	}

	// GCP: reject unverified email, accept email + email_verified==true or sub.
	gcp := "https://accounts.google.com"
	if err := ValidateTrustBindingRules(gcp, []ClaimRule{{Claim: "email", Op: OpEq, Value: "svc@proj.iam.gserviceaccount.com"}}); !errors.Is(err, ErrUnsafeTrustBinding) {
		t.Fatalf("expected GCP email without email_verified==true to fail, got %v", err)
	}
	if err := ValidateTrustBindingRules(gcp, []ClaimRule{
		{Claim: "email", Op: OpEq, Value: "svc@proj.iam.gserviceaccount.com"},
		{Claim: "email_verified", Op: OpEq, Value: "true"}, // wrong type (string!)
	}); !errors.Is(err, ErrUnsafeTrustBinding) {
		t.Fatalf("expected GCP email with string email_verified to fail, got %v", err)
	}
	if err := ValidateTrustBindingRules(gcp, []ClaimRule{
		{Claim: "email", Op: OpEq, Value: "svc@proj.iam.gserviceaccount.com"},
		{Claim: "email_verified", Op: OpEq, Value: true},
	}); err != nil {
		t.Fatalf("expected GCP email + email_verified==true to pass, got %v", err)
	}
	if err := ValidateTrustBindingRules(gcp, []ClaimRule{{Claim: "sub", Op: OpEq, Value: "110248495921238986420"}}); err != nil {
		t.Fatalf("expected GCP sub binding to pass, got %v", err)
	}

	// Kubernetes: require BOTH namespace and serviceaccount with zero wildcards.
	k8sIss := "https://kubernetes.default.svc.cluster.local"
	if err := ValidateTrustBindingRules(k8sIss, []ClaimRule{
		{Path: []string{"kubernetes.io", "serviceaccount", "name"}, Op: OpEq, Value: "worker"},
	}); !errors.Is(err, ErrUnsafeTrustBinding) {
		t.Fatalf("expected K8s binding missing namespace to fail, got %v", err)
	}
	if err := ValidateTrustBindingRules(k8sIss, []ClaimRule{
		{Claim: "sub", Op: OpPrefix, Value: "system:serviceaccount:payments:"},
	}); !errors.Is(err, ErrUnsafeTrustBinding) {
		t.Fatalf("expected K8s sub namespace-only prefix to fail, got %v", err)
	}
	if err := ValidateTrustBindingRules(k8sIss, []ClaimRule{
		{Claim: "sub", Op: OpEq, Value: "system:serviceaccount:payments:*"},
	}); !errors.Is(err, ErrUnsafeTrustBinding) {
		t.Fatalf("expected K8s wildcard sub to fail, got %v", err)
	}
	if err := ValidateTrustBindingRules(k8sIss, []ClaimRule{
		{Claim: "sub", Op: OpEq, Value: "system:serviceaccount:payments:checkout-worker"},
	}); err != nil {
		t.Fatalf("expected exact K8s sub binding to pass, got %v", err)
	}
	if err := ValidateTrustBindingRules(k8sIss, []ClaimRule{
		{Path: []string{"kubernetes.io", "namespace"}, Op: OpEq, Value: "payments"},
		{Path: []string{"kubernetes.io", "serviceaccount", "name"}, Op: OpEq, Value: "checkout-worker"},
	}); err != nil {
		t.Fatalf("expected K8s nested namespace+serviceaccount binding to pass, got %v", err)
	}
}

// TestMintedJWTRoundTripTamperingAndKeyRotation verifies Ed25519 signing, verification, strict expiry, tampering, and rotation.
func TestMintedJWTRoundTripTamperingAndKeyRotation(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	issuer := "https://engine.acme.internal"
	audience := "https://engine.acme.internal"

	key1, err := GenerateEd25519SigningKey()
	// Confirm generated Ed25519 key produces a valid fk_ kid and canonical OKP JWK.
	if err != nil {
		t.Fatalf("GenerateEd25519SigningKey: %v", err)
	}
	if err := ValidateSigningKeyID(key1.KID); err != nil {
		t.Fatalf("generated KID failed validation: %v", err)
	}
	parsedKID, parsedPub, err := ParseEd25519PublicKeyJWK(key1.PublicKeyJWK)
	if err != nil || parsedKID != key1.KID || !bytes.Equal(parsedPub, key1.PublicKey) {
		t.Fatalf("ParseEd25519PublicKeyJWK round-trip failed: kid=%q err=%v", parsedKID, err)
	}

	key2, err := GenerateEd25519SigningKey()
	if err != nil {
		t.Fatalf("GenerateEd25519SigningKey (key2): %v", err)
	}

	ring := map[string]ed25519.PublicKey{
		key1.KID: key1.PublicKey,
		key2.KID: key2.PublicKey,
	}
	lookup := func(kid string) (ed25519.PublicKey, bool) {
		pub, ok := ring[kid]
		return pub, ok
	}

	// 1. Compact un-narrowed workload token round-trip (verify ~310-byte footprint).
	baseClaims := MintedJWTClaims{
		Issuer:      issuer,
		Audience:    audience,
		JTI:         "01944c2e-7b5e-7a10-9f43-8b1f2e3a4c5d",
		Subject:     "oidc:prov1:sha256:abcdef",
		GrantID:     "550e8400-e29b-41d4-a716-446655440000",
		GrantRev:    4,
		PrincipalID: "990e8400-e29b-41d4-a716-446655440001",
		IssuedAt:    now.Unix(),
		NotBefore:   now.Unix(),
		ExpiresAt:   now.Add(10 * time.Minute).Unix(),
		CanDelegate: false,
	}
	tok, err := SignMintedJWT(key1.PrivateKey, key1.KID, baseClaims)
	if err != nil {
		t.Fatalf("SignMintedJWT: %v", err)
	}
	if len(tok) > 600 {
		t.Fatalf("expected compact un-narrowed JWT well under 600 bytes, got %d", len(tok))
	}
	verified, err := VerifyMintedJWT(tok, issuer, audience, lookup, now)
	if err != nil {
		t.Fatalf("VerifyMintedJWT: %v", err)
	}
	if verified.GrantID != baseClaims.GrantID || verified.GrantRev != 4 || verified.PrincipalID != baseClaims.PrincipalID {
		t.Fatalf("unexpected verified minted claims: %+v", verified)
	}

	// 2. Full narrowed + actor + fixed bindings + depth-1 child token round-trip.
	rpm := 20
	con := 4
	prpm := 60
	pcon := 10
	richClaims := baseClaims
	richClaims.Actor = &MintedActorClaim{ProviderID: "prov-actor", SubjectFingerprint: "e3b0c442"}
	richClaims.FixedBindings = []MintedFixedBinding{{ServiceID: "svc-1", AuthName: "oauth", AuthConnectionID: "conn-1", ResourceID: "res-1"}}
	richClaims.Narrowing = &MintedNarrowing{
		Operations:       []string{"billing:getInvoice"},
		Events:           []string{},
		Transports:       []string{"mcp"},
		VersionPins:      map[string]string{"billing": "1.0.0"},
		RateLimitRPM:     &rpm,
		ConcurrencyLimit: &con,
	}
	richClaims.ParentTokenID = "parent-jti"
	richClaims.ParentExpiresAt = now.Add(15 * time.Minute).Unix()
	richClaims.ParentRateLimitRPM = &prpm
	richClaims.ParentConcurrencyLimit = &pcon

	richTok, err := SignMintedJWT(key2.PrivateKey, key2.KID, richClaims)
	if err != nil {
		t.Fatalf("SignMintedJWT (rich): %v", err)
	}
	richVerified, err := VerifyMintedJWT(richTok, issuer, audience, lookup, now)
	if err != nil {
		t.Fatalf("VerifyMintedJWT (rich): %v", err)
	}
	// Explicit empty events slice must remain non-nil empty slice when narrowed.
	if richVerified.Narrowing == nil || richVerified.Narrowing.Events == nil || len(richVerified.Narrowing.Events) != 0 {
		t.Fatalf("expected explicit empty events slice on narrowed JWT, got %+v", richVerified.Narrowing)
	}

	// 3. Zero positive leeway past exp: exact now == exp MUST fail!
	if _, err := VerifyMintedJWT(tok, issuer, audience, lookup, time.Unix(baseClaims.ExpiresAt, 0)); !errors.Is(err, ErrMintedJWTExpired) {
		t.Fatalf("expected ErrMintedJWTExpired at exact exp (zero leeway), got %v", err)
	}
	// Before nbf must fail.
	if _, err := VerifyMintedJWT(tok, issuer, audience, lookup, now.Add(-1*time.Second)); !errors.Is(err, ErrMintedJWTNotYetValid) {
		t.Fatalf("expected ErrMintedJWTNotYetValid before nbf, got %v", err)
	}

	// 4. Tampering payload or signature fails verification.
	parts := strings.Split(tok, ".")
	tamperedClaims := baseClaims
	tamperedClaims.GrantRev = 99
	tamperedPayload, _ := json.Marshal(tamperedClaims)
	tamperedTok := parts[0] + "." + base64.RawURLEncoding.EncodeToString(tamperedPayload) + "." + parts[2]
	if _, err := VerifyMintedJWT(tamperedTok, issuer, audience, lookup, now); !errors.Is(err, ErrInvalidMintedJWT) {
		t.Fatalf("expected ErrInvalidMintedJWT for tampered payload, got %v", err)
	}

	// 5. Wrong typ header fails verification even with valid Ed25519 signature.
	wrongTypHeader := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"alg":"EdDSA","typ":"JWT","kid":"%s"}`, key1.KID)))
	wrongTypInput := wrongTypHeader + "." + parts[1]
	wrongTypSig := base64.RawURLEncoding.EncodeToString(ed25519.Sign(key1.PrivateKey, []byte(wrongTypInput)))
	if _, err := VerifyMintedJWT(wrongTypInput+"."+wrongTypSig, issuer, audience, lookup, now); !errors.Is(err, ErrInvalidMintedJWT) {
		t.Fatalf("expected ErrInvalidMintedJWT for wrong typ, got %v", err)
	}

	// 6. Depth-1 ceiling: child token with ptid and del=true fails signing.
	badChild := baseClaims
	badChild.ParentTokenID = "parent-1"
	badChild.CanDelegate = true
	if _, err := SignMintedJWT(key1.PrivateKey, key1.KID, badChild); !errors.Is(err, ErrInvalidMintedJWT) {
		t.Fatalf("expected ErrInvalidMintedJWT for depth-1 child with del=true, got %v", err)
	}

	// 7. Wire size ceiling (> 4096 bytes) fails signing.
	hugeClaims := baseClaims
	ops := make([]string, 200)
	for i := range ops {
		ops[i] = fmt.Sprintf("very-long-service-name-%03d:very-long-operation-name-%03d", i, i)
	}
	hugeClaims.Narrowing = &MintedNarrowing{Operations: ops, Events: []string{}}
	if _, err := SignMintedJWT(key1.PrivateKey, key1.KID, hugeClaims); !errors.Is(err, ErrMintedJWTTooLarge) {
		t.Fatalf("expected ErrMintedJWTTooLarge when encoded JWT > 4096 bytes, got %v", err)
	}

	// 8. Emergency key revocation: removing key1 immediately invalidates key1 tokens while key2 keeps working.
	delete(ring, key1.KID)
	if _, err := VerifyMintedJWT(tok, issuer, audience, lookup, now); !errors.Is(err, ErrInvalidMintedJWT) {
		t.Fatalf("expected ErrInvalidMintedJWT after revoking key1, got %v", err)
	}
	if _, err := VerifyMintedJWT(richTok, issuer, audience, lookup, now); err != nil {
		t.Fatalf("expected key2 token to remain valid after revoking key1, got %v", err)
	}

	// 9. Forbidden header injection in minted JWT (jwk, crit) fails verification even with valid signature.
	injHeader := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"alg":"EdDSA","typ":"fused-exec+jwt","kid":"%s","crit":["exp"]}`, key2.KID)))
	injInput := injHeader + "." + parts[1]
	injSig := base64.RawURLEncoding.EncodeToString(ed25519.Sign(key2.PrivateKey, []byte(injInput)))
	if _, err := VerifyMintedJWT(injInput+"."+injSig, issuer, audience, lookup, now); !errors.Is(err, ErrInvalidMintedJWT) {
		t.Fatalf("expected ErrInvalidMintedJWT for crit header in minted JWT, got %v", err)
	}

	// 10. Expired parent pexp fails verification with zero leeway even when child exp is later.
	parentExpClaims := richClaims
	parentExpClaims.ParentExpiresAt = now.Add(5 * time.Minute).Unix()
	parentExpClaims.ExpiresAt = now.Add(10 * time.Minute).Unix()
	parentExpTok, err := SignMintedJWT(key2.PrivateKey, key2.KID, parentExpClaims)
	if err != nil {
		t.Fatalf("SignMintedJWT (parentExp): %v", err)
	}
	if _, err := VerifyMintedJWT(parentExpTok, issuer, audience, lookup, time.Unix(parentExpClaims.ParentExpiresAt, 0)); !errors.Is(err, ErrMintedJWTExpired) {
		t.Fatalf("expected ErrMintedJWTExpired at exact parent pexp, got %v", err)
	}

	// 11. Wrong audience or wrong issuer fails verification.
	if _, err := VerifyMintedJWT(richTok, issuer, "https://other-engine.internal", lookup, now); !errors.Is(err, ErrInvalidMintedJWT) {
		t.Fatalf("expected ErrInvalidMintedJWT for audience mismatch, got %v", err)
	}
	if _, err := VerifyMintedJWT(richTok, "https://evil-engine.internal", audience, lookup, now); !errors.Is(err, ErrInvalidMintedJWT) {
		t.Fatalf("expected ErrInvalidMintedJWT for issuer mismatch, got %v", err)
	}
}

// TestValidateProviderConfigAndCacheInvalidate verifies ProviderConfig policy invariants, static_jwks Verifier flow, and cache invalidation.
func TestValidateProviderConfigAndCacheInvalidate(t *testing.T) {
	edKey := mustGenerateEd25519Key(t, "ed-cfg")
	validJWKS := mustMarshalJWKS(t, edKey.jwkJSON)

	// Valid public_only config passes validation.
	if err := ValidateProviderConfig(ProviderConfig{
		Issuer:             "https://token.actions.githubusercontent.com",
		JWKSURI:            "https://token.actions.githubusercontent.com/.well-known/jwks",
		ExpectedAudience:   "https://engine.fused.example",
		AllowedAlgs:        DefaultAllowedAlgs(),
		NetworkPolicy:      NetworkPolicyPublicOnly,
		MaxClockSkewSec:    30,
		JWKSCacheTTLSec:    900,
		MaxAssertionTTLSec: 3600,
	}); err != nil {
		t.Fatalf("expected valid public_only config to pass, got %v", err)
	}

	// Valid static_jwks config with private literal IP issuer passes validation (zero outbound HTTP calls).
	if err := ValidateProviderConfig(ProviderConfig{
		Issuer:           "https://10.96.0.1",
		ExpectedAudience: "https://engine.fused.example",
		NetworkPolicy:    NetworkPolicyStaticJWKS,
		StaticJWKS:       validJWKS,
	}); err != nil {
		t.Fatalf("expected valid static_jwks config to pass, got %v", err)
	}

	// Invalid provider configs must fail closed.
	invalidConfigs := []ProviderConfig{
		{Issuer: "https://idp.example.com", JWKSURI: "https://idp.example.com/jwks", ExpectedAudience: ""},                                                            // missing audience
		{Issuer: "https://idp.example.com", JWKSURI: "https://idp.example.com/jwks", ExpectedAudience: "aud", AllowedAlgs: []string{"HS256"}},                         // symmetric alg
		{Issuer: "https://idp.example.com", JWKSURI: "https://idp.example.com/jwks", ExpectedAudience: "aud", NetworkPolicy: "unknown"},                               // unknown policy
		{Issuer: "https://idp.example.com", JWKSURI: "https://idp.example.com/jwks", ExpectedAudience: "aud", NetworkPolicy: NetworkPolicyPinnedCAPrivate},            // missing CA
		{Issuer: "https://idp.example.com", ExpectedAudience: "aud", NetworkPolicy: NetworkPolicyStaticJWKS},                                                          // missing static JWKS
		{Issuer: "https://idp.example.com", JWKSURI: "https://idp.example.com/jwks", ExpectedAudience: "aud", MaxClockSkewSec: 61},                                    // skew > 60
		{Issuer: "https://idp.example.com", JWKSURI: "https://idp.example.com/jwks", ExpectedAudience: "aud", JWKSCacheTTLSec: 10},                                    // cache TTL < 60
		{Issuer: "https://idp.example.com", JWKSURI: "https://idp.example.com/jwks", ExpectedAudience: "aud", DiscoveryURI: "https://idp.example.com/disc?query=bad"}, // query on discovery_uri
	}
	for i, cfg := range invalidConfigs {
		// Every insecure or malformed provider configuration must fail ValidateProviderConfig.
		if err := ValidateProviderConfig(cfg); !errors.Is(err, ErrInvalidProviderConfig) {
			t.Fatalf("invalidConfigs[%d]: expected ErrInvalidProviderConfig, got %v", i, err)
		}
	}

	// Verify static_jwks end-to-end through Verifier makes zero HTTP calls and enforces default AllowedAlgs.
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	verifier := NewVerifier(nil)
	verifier.now = func() time.Time { return now }
	staticProv := ProviderConfig{
		ID:               "static-prov",
		Issuer:           "https://airgapped.local",
		ExpectedAudience: "https://engine.fused.example",
		NetworkPolicy:    NetworkPolicyStaticJWKS,
		StaticJWKS:       validJWKS,
	}
	tok := mustSignTestJWS(t, map[string]any{"alg": "EdDSA", "kid": "ed-cfg"}, map[string]any{
		"iss": staticProv.Issuer,
		"aud": staticProv.ExpectedAudience,
		"sub": "airgapped-worker",
		"exp": now.Add(5 * time.Minute).Unix(),
	}, "EdDSA", edKey.priv)
	verified, err := verifier.VerifyAssertion(ctx, tok, staticProv)
	if err != nil || verified.Subject != "airgapped-worker" {
		t.Fatalf("static_jwks VerifyAssertion failed: verified=%+v err=%v", verified, err)
	}

	// Verify JWKSCache.Invalidate forces an immediate refetch on the next GetKeySet call.
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Cache-Control", "max-age=600")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(validJWKS)
	}))
	defer srv.Close()

	cache := NewJWKSCache(JWKSCacheOptions{})
	netProv := ProviderConfig{
		ID:                "inv-prov",
		Issuer:            srv.URL,
		JWKSURI:           srv.URL + "/jwks",
		NetworkPolicy:     NetworkPolicyPublicOnly,
		AllowLoopbackHTTP: true,
	}
	if _, err := cache.GetKeySet(ctx, netProv); err != nil {
		t.Fatalf("initial GetKeySet failed: %v", err)
	}
	cache.Invalidate("inv-prov")
	if _, err := cache.GetKeySet(ctx, netProv); err != nil {
		t.Fatalf("post-Invalidate GetKeySet failed: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 fetches after Invalidate, got %d", hits.Load())
	}

	// Verify ClaimRule JSON rejects unknown fields and exists rejects empty values.
	var unknownRule ClaimRule
	if err := json.Unmarshal([]byte(`{"claim":"sub","op":"eq","value":"a","regex":".*"}`), &unknownRule); !errors.Is(err, ErrInvalidClaimRule) {
		t.Fatalf("expected ErrInvalidClaimRule for unknown field in ClaimRule JSON, got %v", err)
	}
	for _, emptyVal := range []any{nil, "", []any{}, map[string]any{}} {
		if err := EvaluateClaimRules(map[string]any{"x": emptyVal}, []ClaimRule{{Claim: "x", Op: OpExists}}); !errors.Is(err, ErrClaimRuleNotMatched) {
			t.Fatalf("expected exists to reject empty value %#v, got %v", emptyVal, err)
		}
	}
}

// TestSecurityAuditM2KubernetesSystemPrefixAndOmittedIATMaxTTL verifies both M2 security invariants:
// broad "system:" subject prefixes cannot bypass Kubernetes namespace+serviceaccount pinning,
// and omitting iat cannot evade max_assertion_ttl_sec enforcement.
func TestSecurityAuditM2KubernetesSystemPrefixAndOmittedIATMaxTTL(t *testing.T) {
	// 1. Broad "system:" prefix on sub MUST be caught as a Kubernetes binding and rejected for missing namespace + serviceaccount.
	broadK8sRules := []ClaimRule{{Claim: "sub", Op: OpPrefix, Value: "system:"}}
	if err := ValidateTrustBindingRules("https://kubernetes.default.svc.cluster.local", broadK8sRules); !errors.Is(err, ErrUnsafeTrustBinding) {
		t.Fatalf("ValidateTrustBindingRules(sub prefix system:) = %v, want ErrUnsafeTrustBinding", err)
	}

	// 2. Omitting iat MUST still enforce exp - now <= max_assertion_ttl_sec + skew.
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	edKey := mustGenerateEd25519Key(t, "ed-no-iat")
	jwks := mustMarshalJWKS(t, edKey.jwkJSON)
	verifier := NewVerifier(nil)
	verifier.now = func() time.Time { return now }
	prov := ProviderConfig{
		ID:                 "no-iat-prov",
		Issuer:             "https://idp.example.com",
		ExpectedAudience:   "https://engine.fused.example",
		NetworkPolicy:      NetworkPolicyStaticJWKS,
		StaticJWKS:         jwks,
		MaxClockSkewSec:    30,
		MaxAssertionTTLSec: 300,
	}

	// Token omitting iat with exp = now + 2h exceeds 300s + 30s ceiling and must fail with ErrAssertionTTLTooLong.
	tooLongNoIAT := mustSignTestJWS(t, map[string]any{"alg": "EdDSA", "kid": "ed-no-iat"}, map[string]any{
		"iss": prov.Issuer,
		"aud": prov.ExpectedAudience,
		"sub": "workload-1",
		"exp": now.Add(2 * time.Hour).Unix(),
	}, "EdDSA", edKey.priv)
	if _, err := verifier.VerifyAssertion(context.Background(), tooLongNoIAT, prov); !errors.Is(err, ErrAssertionTTLTooLong) {
		t.Fatalf("omitted-iat excessive exp err = %v, want ErrAssertionTTLTooLong", err)
	}

	// Token omitting iat within max_assertion_ttl_sec (now + 4m <= 5m + 30s) succeeds.
	boundedNoIAT := mustSignTestJWS(t, map[string]any{"alg": "EdDSA", "kid": "ed-no-iat"}, map[string]any{
		"iss": prov.Issuer,
		"aud": prov.ExpectedAudience,
		"sub": "workload-1",
		"exp": now.Add(4 * time.Minute).Unix(),
	}, "EdDSA", edKey.priv)
	if _, err := verifier.VerifyAssertion(context.Background(), boundedNoIAT, prov); err != nil {
		t.Fatalf("omitted-iat bounded exp unexpected err = %v", err)
	}
}
