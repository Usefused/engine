package auth

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/Usefused/engine/internal/engine/oidcverify"
	"github.com/Usefused/engine/internal/engine/store"
)

var (
	// ErrSigningKeyRingUnavailable indicates the Engine signing key ring has not loaded an active Ed25519 signer.
	ErrSigningKeyRingUnavailable = errors.New("engine signing key ring is unavailable")
)

// SigningKeyRing holds Engine's active Ed25519 signing key and active/retiring public verification keys in memory.
type SigningKeyRing struct {
	store store.SigningKeyStore

	mu               sync.RWMutex
	activeKID        string
	activePrivateKey ed25519.PrivateKey
	verifyKeys       map[string]ed25519.PublicKey
	publicJWKs       []json.RawMessage
}

// NewSigningKeyRing constructs a database-backed Engine Ed25519 signing key ring.
func NewSigningKeyRing(s store.SigningKeyStore) *SigningKeyRing {
	return &SigningKeyRing{
		store:      s,
		verifyKeys: make(map[string]ed25519.PublicKey),
		publicJWKs: make([]json.RawMessage, 0),
	}
}

// NewStaticSigningKeyRing constructs an in-memory signing key ring for deterministic unit and integration tests.
func NewStaticSigningKeyRing(
	activeKID string,
	priv ed25519.PrivateKey,
	verifyKeys map[string]ed25519.PublicKey,
	publicJWKs []json.RawMessage,
) *SigningKeyRing {
	copiedKeys := make(map[string]ed25519.PublicKey, len(verifyKeys))
	for k, v := range verifyKeys {
		copiedKeys[k] = append(ed25519.PublicKey(nil), v...)
	}
	copiedJWKs := make([]json.RawMessage, 0, len(publicJWKs))
	for _, jwk := range publicJWKs {
		copiedJWKs = append(copiedJWKs, json.RawMessage(append([]byte(nil), jwk...)))
	}
	return &SigningKeyRing{
		activeKID:        activeKID,
		activePrivateKey: append(ed25519.PrivateKey(nil), priv...),
		verifyKeys:       copiedKeys,
		publicJWKs:       copiedJWKs,
	}
}

// BootstrapAndLoad ensures an active Ed25519 signing key exists in Postgres and loads all verification keys into memory.
func (r *SigningKeyRing) BootstrapAndLoad(ctx context.Context) error {
	// Fail closed if the ring was created without persistence backing.
	if r == nil || r.store == nil {
		return ErrSigningKeyRingUnavailable
	}
	if _, err := r.store.EnsureActiveSigningKey(ctx); err != nil {
		return fmt.Errorf("ensure active signing key: %w", err)
	}
	return r.Reload(ctx)
}

// Reload refreshes the active Ed25519 private key and all active/retiring public verification keys atomically.
func (r *SigningKeyRing) Reload(ctx context.Context) error {
	// Fail closed when no store is attached.
	if r == nil || r.store == nil {
		return ErrSigningKeyRingUnavailable
	}
	loaded, err := r.store.LoadVerificationSigningKeys(ctx)
	// Preserve previous key ring state if a transient DB error occurs during reload.
	if err != nil {
		return fmt.Errorf("reload signing key ring: %w", err)
	}
	verifyCopy := make(map[string]ed25519.PublicKey, len(loaded.VerifyKeys))
	for kid, pub := range loaded.VerifyKeys {
		verifyCopy[kid] = append(ed25519.PublicKey(nil), pub...)
	}
	jwksCopy := make([]json.RawMessage, 0, len(loaded.PublicJWKs))
	for _, raw := range loaded.PublicJWKs {
		jwksCopy = append(jwksCopy, json.RawMessage(append([]byte(nil), raw...)))
	}

	r.mu.Lock()
	r.activeKID = loaded.ActiveKID
	r.activePrivateKey = append(ed25519.PrivateKey(nil), loaded.ActivePrivateKey...)
	r.verifyKeys = verifyCopy
	r.publicJWKs = jwksCopy
	r.mu.Unlock()
	return nil
}

// SignMintedJWT signs a compact Fused Ed25519 runtime JWT using the currently active Engine signing key.
func (r *SigningKeyRing) SignMintedJWT(claims oidcverify.MintedJWTClaims) (string, error) {
	// Fail closed if the ring is nil or uninitialized.
	if r == nil {
		return "", ErrSigningKeyRingUnavailable
	}
	r.mu.RLock()
	kid := r.activeKID
	priv := r.activePrivateKey
	r.mu.RUnlock()
	// Refuse minting when no active Ed25519 private key is loaded.
	if kid == "" || len(priv) != ed25519.PrivateKeySize {
		return "", ErrSigningKeyRingUnavailable
	}
	return oidcverify.SignMintedJWT(priv, kid, claims)
}

// LookupPublicKey looks up a currently active or retiring Ed25519 verification key by exact kid.
func (r *SigningKeyRing) LookupPublicKey(kid string) (ed25519.PublicKey, bool) {
	// Fail closed on nil receivers or empty key IDs.
	if r == nil || kid == "" {
		return nil, false
	}
	r.mu.RLock()
	pub, ok := r.verifyKeys[kid]
	r.mu.RUnlock()
	// Reject absent or malformed keys cleanly.
	if !ok || len(pub) != ed25519.PublicKeySize {
		return nil, false
	}
	return pub, true
}

// ActiveKID returns the currently active Engine signing key ID.
func (r *SigningKeyRing) ActiveKID() string {
	// Guard against nil receivers defensively.
	if r == nil {
		return ""
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.activeKID
}

// RevokeLocalKey immediately drops kid from the local verification map and active signer before/alongside DB reload.
func (r *SigningKeyRing) RevokeLocalKey(kid string) {
	// Ignore nil receivers or empty key IDs safely.
	if r == nil || kid == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.verifyKeys, kid)
	// Clear the active signer immediately if the compromised key was currently active.
	if r.activeKID == kid {
		r.activeKID = ""
		r.activePrivateKey = nil
	}
	filtered := make([]json.RawMessage, 0, len(r.publicJWKs))
	for _, raw := range r.publicJWKs {
		parsedKID, _, err := oidcverify.ParseEd25519PublicKeyJWK(raw)
		// Drop the revoked key from the public JWKS document immediately.
		if err == nil && parsedKID == kid {
			continue
		}
		filtered = append(filtered, raw)
	}
	r.publicJWKs = filtered
}

// PublicJWKSJSON returns the canonical RFC 7517 JWKS JSON payload containing active and retiring Ed25519 public keys.
func (r *SigningKeyRing) PublicJWKSJSON() ([]byte, error) {
	var keys []json.RawMessage
	// Return an empty JWKS array rather than null if the ring is nil or uninitialized.
	if r != nil {
		r.mu.RLock()
		keys = make([]json.RawMessage, len(r.publicJWKs))
		copy(keys, r.publicJWKs)
		r.mu.RUnlock()
	}
	if keys == nil {
		keys = []json.RawMessage{}
	}
	return json.Marshal(struct {
		Keys []json.RawMessage `json:"keys"`
	}{Keys: keys})
}
