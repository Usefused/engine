package store

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/oidcverify"
	"github.com/Usefused/engine/internal/shared/config"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

const (
	// signingKeyAdvisoryLockID serializes multi-replica Ed25519 key bootstrap, rotation, and revocation in Postgres.
	signingKeyAdvisoryLockID int64 = 72819465011

	// defaultSigningKeyRetireDuration keeps the previous key verifiable past the max Grant TTL (1h) plus safety margin.
	defaultSigningKeyRetireDuration = 2 * time.Hour
)

var (
	// ErrSigningKeyNotFound indicates no Engine signing key matches the requested kid.
	ErrSigningKeyNotFound = errors.New("signing key not found")
	// ErrSigningKeyInvalid indicates a malformed signing key record or decryption/verification mismatch.
	ErrSigningKeyInvalid = errors.New("signing key is invalid")
	// ErrOIDCProviderNotFound indicates no trusted OIDC provider matches the requested UUID or name.
	ErrOIDCProviderNotFound = errors.New("OIDC provider not found")
	// ErrOIDCProviderConflict indicates another OIDC provider already owns that unique name or issuer.
	ErrOIDCProviderConflict = errors.New("OIDC provider name or issuer already exists")
	// ErrOIDCProviderInUse indicates an OIDC provider is still referenced by one or more Grant trust bindings.
	ErrOIDCProviderInUse = errors.New("OIDC provider is referenced by an execution grant binding")
	// ErrOIDCProviderLockedByGrant indicates trust-root mutation is forbidden while referenced by a Grant touching a team-locked service.
	ErrOIDCProviderLockedByGrant = errors.New("OIDC provider trust-root fields cannot be mutated while referenced by a grant touching a locked service")
	// ErrOIDCProviderInvalid indicates an OIDC provider payload violates schema or asymmetric security constraints.
	ErrOIDCProviderInvalid = errors.New("OIDC provider is invalid")
)

// SigningKeyStatus tracks the lifecycle state of an Engine Ed25519 JWT signing key.
type SigningKeyStatus string

const (
	SigningKeyActive   SigningKeyStatus = "active"
	SigningKeyRetiring SigningKeyStatus = "retiring"
	SigningKeyRetired  SigningKeyStatus = "retired"
	SigningKeyRevoked  SigningKeyStatus = "revoked"
)

// SigningKey holds secret-free public metadata for one Engine Ed25519 signing key.
type SigningKey struct {
	KID          string           `json:"kid"`
	Algorithm    string           `json:"algorithm"`
	PublicKeyJWK json.RawMessage  `json:"public_key_jwk"`
	Status       SigningKeyStatus `json:"status"`
	ActivatedAt  time.Time        `json:"activated_at"`
	RetireAt     *time.Time       `json:"retire_at,omitempty"`
	ExpiresAt    *time.Time       `json:"expires_at,omitempty"`
	CreatedAt    time.Time        `json:"created_at"`
}

// LoadedSigningKeyRing bundles the decrypted active signer with all active/retiring public verification keys.
type LoadedSigningKeyRing struct {
	ActiveKID        string
	ActivePrivateKey ed25519.PrivateKey
	ActivePublicJWK  json.RawMessage
	VerifyKeys       map[string]ed25519.PublicKey
	PublicJWKs       []json.RawMessage
}

// SigningKeyStore manages Engine-owned Ed25519 signing keys with envelope-encrypted private seeds.
type SigningKeyStore interface {
	EnsureActiveSigningKey(ctx context.Context) (*SigningKey, error)
	ListSigningKeys(ctx context.Context) ([]SigningKey, error)
	LoadVerificationSigningKeys(ctx context.Context) (*LoadedSigningKeyRing, error)
	RotateSigningKey(ctx context.Context, retireDuration time.Duration) (*SigningKey, error)
	RevokeSigningKey(ctx context.Context, kid string) (*SigningKey, error)
}

// OIDCProviderUsage restricts whether an OIDC provider can verify workload assertions, end-user actors, or both.
type OIDCProviderUsage string

const (
	OIDCProviderUsageWorkload OIDCProviderUsage = "workload"
	OIDCProviderUsageActor    OIDCProviderUsage = "actor"
	OIDCProviderUsageBoth     OIDCProviderUsage = "both"
)

// Valid reports whether u is one of the schema-admitted OIDC provider usage classes.
func (u OIDCProviderUsage) Valid() bool {
	// Restrict usage strictly to workload, actor, or both to prevent user/workload token confusion.
	switch u {
	case OIDCProviderUsageWorkload, OIDCProviderUsageActor, OIDCProviderUsageBoth:
		return true
	default:
		return false
	}
}

// AllowsWorkload reports whether this provider may verify workload subject_token assertions.
func (u OIDCProviderUsage) AllowsWorkload() bool {
	return u == OIDCProviderUsageWorkload || u == OIDCProviderUsageBoth
}

// AllowsActor reports whether this provider may verify end-user actor_token assertions.
func (u OIDCProviderUsage) AllowsActor() bool {
	return u == OIDCProviderUsageActor || u == OIDCProviderUsageBoth
}

// OIDCProvider persists one workspace-trusted external OIDC issuer configuration.
type OIDCProvider struct {
	ID                 uuid.UUID         `json:"id"`
	Name               string            `json:"name"`
	Issuer             string            `json:"issuer"`
	JWKSURI            string            `json:"jwks_uri"`
	DiscoveryURI       string            `json:"discovery_uri,omitempty"`
	Usage              OIDCProviderUsage `json:"usage"`
	ExpectedAudience   string            `json:"expected_audience"`
	AllowedAlgs        []string          `json:"allowed_algs"`
	NetworkPolicy      string            `json:"network_policy"`
	CABundlePEM        string            `json:"ca_bundle_pem,omitempty"`
	StaticJWKS         json.RawMessage   `json:"static_jwks,omitempty"`
	MaxClockSkewSec    int               `json:"max_clock_skew_sec"`
	JWKSCacheTTLSec    int               `json:"jwks_cache_ttl_sec"`
	MaxAssertionTTLSec int               `json:"max_assertion_ttl_sec"`
	Enabled            bool              `json:"enabled"`
	CreatedBySubject   *uuid.UUID        `json:"created_by_subject,omitempty"`
	CreatedAt          time.Time         `json:"created_at"`
	UpdatedAt          time.Time         `json:"updated_at"`
}

// OIDCProviderStore manages workspace-trusted external OIDC providers directly against PostgreSQL.
type OIDCProviderStore interface {
	CreateOIDCProvider(ctx context.Context, provider OIDCProvider) (*OIDCProvider, error)
	GetOIDCProvider(ctx context.Context, ref string) (*OIDCProvider, error)
	ListOIDCProviders(ctx context.Context) ([]OIDCProvider, error)
	UpdateOIDCProvider(ctx context.Context, provider OIDCProvider) (*OIDCProvider, error)
	DeleteOIDCProvider(ctx context.Context, providerID uuid.UUID) error
}

var _ SigningKeyStore = (*postgresStore)(nil)
var _ OIDCProviderStore = (*postgresStore)(nil)

// signingMasterKey resolves the 32-byte AES-256 master key used for envelope-encrypting signing key seeds.
func signingMasterKey() ([]byte, error) {
	// Prefer the loaded Engine configuration key when already initialized.
	if len(config.GlobalEncryptionKey) == 32 {
		return config.GlobalEncryptionKey, nil
	}
	// Fall back to FUSED_ENCRYPTION_KEY environment decoding for isolated store tests.
	return MasterKeyFromEnv()
}

// EnsureActiveSigningKey atomically ensures at least one active Ed25519 signing key exists across concurrent Engine boots.
func (s *postgresStore) EnsureActiveSigningKey(ctx context.Context) (*SigningKey, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.signing_key.ensure_active")
	defer span.End()

	tx, err := s.db.Begin(ctx)
	// Serialize bootstrap across concurrent replicas inside a single PostgreSQL transaction.
	if err != nil {
		return nil, fmt.Errorf("begin ensure signing key transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	// Acquire a transaction-scoped advisory lock so two replicas starting simultaneously never conflict on uq_fused_signing_keys_single_active.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, signingKeyAdvisoryLockID); err != nil {
		return nil, fmt.Errorf("lock signing key bootstrap: %w", err)
	}

	existing, err := queryActiveSigningKeyTx(ctx, tx)
	// Return the existing active key immediately when already provisioned.
	if err == nil && existing != nil {
		if err := tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("commit ensure signing key: %w", err)
		}
		span.SetAttributes(attribute.String("outcome", "existing"))
		return existing, nil
	}
	// Surface unexpected read errors rather than masking them as absent keys.
	if err != nil && !errors.Is(err, ErrSigningKeyNotFound) {
		return nil, err
	}

	created, err := generateAndInsertActiveSigningKeyTx(ctx, tx)
	// Abort if CSPRNG generation, master-key wrapping, or insertion failed.
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit created signing key: %w", err)
	}
	span.SetAttributes(attribute.String("outcome", "created"))
	return created, nil
}

// ListSigningKeys returns secret-free metadata for all Engine signing keys ordered newest first.
func (s *postgresStore) ListSigningKeys(ctx context.Context) ([]SigningKey, error) {
	rows, err := s.db.Query(ctx, `
		SELECT kid, algorithm, public_key_jwk, status, activated_at, retire_at, expires_at, created_at
		FROM fused_signing_keys
		ORDER BY CASE WHEN status = 'active' THEN 0 WHEN status = 'retiring' THEN 1 ELSE 2 END,
		         activated_at DESC, created_at DESC
	`)
	// Propagate query failures directly rather than returning an empty key list.
	if err != nil {
		return nil, fmt.Errorf("list signing keys: %w", err)
	}
	defer rows.Close()

	keys := make([]SigningKey, 0)
	for rows.Next() {
		key, err := scanSigningKey(rows)
		// Abort on corrupt row scans instead of returning partial key metadata.
		if err != nil {
			return nil, fmt.Errorf("scan signing key: %w", err)
		}
		keys = append(keys, *key)
	}
	return keys, rows.Err()
}

// LoadVerificationSigningKeys loads all active and unexpired retiring public verification keys
// alongside the decrypted Ed25519 private key for the currently active signing key.
func (s *postgresStore) LoadVerificationSigningKeys(ctx context.Context) (*LoadedSigningKeyRing, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.signing_key.load_ring")
	defer span.End()

	masterKey, err := signingMasterKey()
	// Fail closed if the workspace master encryption key is unavailable or invalid.
	if err != nil {
		return nil, err
	}

	rows, err := s.db.Query(ctx, `
		SELECT kid, public_key_jwk, encrypted_dek, encrypted_private_key, status
		FROM fused_signing_keys
		WHERE status = 'active'
		   OR (status = 'retiring' AND (expires_at IS NULL OR expires_at > NOW()))
		ORDER BY CASE WHEN status = 'active' THEN 0 ELSE 1 END, activated_at DESC
	`)
	// Propagate storage failures fail-closed.
	if err != nil {
		return nil, fmt.Errorf("load verification signing keys: %w", err)
	}
	defer rows.Close()

	ring := &LoadedSigningKeyRing{
		VerifyKeys: make(map[string]ed25519.PublicKey),
		PublicJWKs: make([]json.RawMessage, 0),
	}

	for rows.Next() {
		var kid, encryptedDEK, encryptedPriv, statusStr string
		var jwkRaw []byte
		// Abort on corrupt row scans rather than loading a partial ring.
		if err := rows.Scan(&kid, &jwkRaw, &encryptedDEK, &encryptedPriv, &statusStr); err != nil {
			return nil, fmt.Errorf("scan verification signing key: %w", err)
		}
		parsedKID, pub, err := oidcverify.ParseEd25519PublicKeyJWK(jwkRaw)
		// Reject corrupted or mismatched JWK material fail-closed.
		if err != nil || parsedKID != kid {
			return nil, fmt.Errorf("%w: stored JWK mismatch for signing key", ErrSigningKeyInvalid)
		}
		ring.VerifyKeys[kid] = pub
		ring.PublicJWKs = append(ring.PublicJWKs, json.RawMessage(append([]byte(nil), jwkRaw...)))

		// Only the active signing key needs private seed decryption for minting new runtime JWTs.
		if SigningKeyStatus(statusStr) == SigningKeyActive {
			priv, decErr := decryptEd25519PrivateKey(masterKey, encryptedDEK, encryptedPriv, pub)
			// Fail closed if envelope decryption fails or seed does not match the stored public JWK.
			if decErr != nil {
				return nil, decErr
			}
			ring.ActiveKID = kid
			ring.ActivePrivateKey = priv
			ring.ActivePublicJWK = json.RawMessage(append([]byte(nil), jwkRaw...))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate verification signing keys: %w", err)
	}
	// Require an active decrypted signing key whenever loading the live ring.
	if ring.ActiveKID == "" || len(ring.ActivePrivateKey) != ed25519.PrivateKeySize {
		return nil, ErrSigningKeyNotFound
	}
	span.SetAttributes(attribute.Int("signing_keys.verify_count", len(ring.VerifyKeys)))
	return ring, nil
}

// RotateSigningKey transitions the current active signing key into retiring status and activates a fresh Ed25519 key.
func (s *postgresStore) RotateSigningKey(ctx context.Context, retireDuration time.Duration) (*SigningKey, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.signing_key.rotate")
	defer span.End()

	// Default non-positive retire windows to 2 hours so in-flight minted JWTs remain verifiable during rotation.
	if retireDuration <= 0 {
		retireDuration = defaultSigningKeyRetireDuration
	}

	tx, err := s.db.Begin(ctx)
	// Retiring the prior active key and activating the replacement share one atomic transaction.
	if err != nil {
		return nil, fmt.Errorf("begin rotate signing key transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	// Serialize key rotation across replicas with the signing-key advisory lock.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, signingKeyAdvisoryLockID); err != nil {
		return nil, fmt.Errorf("lock signing key rotation: %w", err)
	}

	// Mark any already-expired retiring keys as retired for clean operational visibility.
	if _, err := tx.Exec(ctx, `
		UPDATE fused_signing_keys
		SET status = 'retired'
		WHERE status = 'retiring' AND expires_at IS NOT NULL AND expires_at <= NOW()
	`); err != nil {
		return nil, fmt.Errorf("retire expired signing keys: %w", err)
	}

	retireExpiresAt := time.Now().UTC().Add(retireDuration)
	// Transition the currently active key into retiring status before inserting the replacement active key.
	if _, err := tx.Exec(ctx, `
		UPDATE fused_signing_keys
		SET status = 'retiring', retire_at = NOW(), expires_at = $1
		WHERE status = 'active'
	`, retireExpiresAt); err != nil {
		return nil, fmt.Errorf("transition active signing key to retiring: %w", err)
	}

	created, err := generateAndInsertActiveSigningKeyTx(ctx, tx)
	// Roll back retirement if generating or encrypting the new active key fails.
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit signing key rotation: %w", err)
	}
	span.SetAttributes(attribute.String("outcome", "rotated"))
	return created, nil
}

// RevokeSigningKey marks kid as revoked immediately and activates a replacement key if kid was the active signer.
func (s *postgresStore) RevokeSigningKey(ctx context.Context, kid string) (*SigningKey, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.signing_key.revoke")
	defer span.End()

	trimmed := strings.TrimSpace(kid)
	// Validate kid format before touching PostgreSQL.
	if err := oidcverify.ValidateSigningKeyID(trimmed); err != nil {
		return nil, ErrSigningKeyNotFound
	}

	tx, err := s.db.Begin(ctx)
	// Revocation and optional replacement active key creation share one atomic transaction.
	if err != nil {
		return nil, fmt.Errorf("begin revoke signing key transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	// Serialize emergency key revocation with rotation and bootstrap operations.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, signingKeyAdvisoryLockID); err != nil {
		return nil, fmt.Errorf("lock signing key revocation: %w", err)
	}

	var prevStatus string
	err = tx.QueryRow(ctx, `
		SELECT status
		FROM fused_signing_keys
		WHERE kid = $1
		FOR UPDATE
	`, trimmed).Scan(&prevStatus)
	// Return ErrSigningKeyNotFound when no row matches kid.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrSigningKeyNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lock signing key for revocation: %w", err)
	}

	row := tx.QueryRow(ctx, `
		UPDATE fused_signing_keys
		SET status = 'revoked',
		    retire_at = COALESCE(retire_at, NOW()),
		    expires_at = NOW()
		WHERE kid = $1
		RETURNING kid, algorithm, public_key_jwk, status, activated_at, retire_at, expires_at, created_at
	`, trimmed)
	revoked, err := scanSigningKey(row)
	if err != nil {
		return nil, fmt.Errorf("revoke signing key: %w", err)
	}

	// If the revoked key was active, immediately provision a fresh active replacement so minting stays uninterrupted.
	if SigningKeyStatus(prevStatus) == SigningKeyActive {
		if _, err := generateAndInsertActiveSigningKeyTx(ctx, tx); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit signing key revocation: %w", err)
	}
	span.SetAttributes(attribute.String("outcome", "revoked"))
	return revoked, nil
}

// queryActiveSigningKeyTx fetches the currently active Engine signing key metadata within tx.
func queryActiveSigningKeyTx(ctx context.Context, tx pgx.Tx) (*SigningKey, error) {
	row := tx.QueryRow(ctx, `
		SELECT kid, algorithm, public_key_jwk, status, activated_at, retire_at, expires_at, created_at
		FROM fused_signing_keys
		WHERE status = 'active'
		LIMIT 1
	`)
	key, err := scanSigningKey(row)
	// Map missing active key cleanly to ErrSigningKeyNotFound.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrSigningKeyNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query active signing key: %w", err)
	}
	return key, nil
}

// generateAndInsertActiveSigningKeyTx generates an Ed25519 key pair, envelope-encrypts its 32-byte seed, and inserts it as active.
func generateAndInsertActiveSigningKeyTx(ctx context.Context, tx pgx.Tx) (*SigningKey, error) {
	masterKey, err := signingMasterKey()
	// Refuse generating or persisting keys without a valid 32-byte master encryption key.
	if err != nil {
		return nil, err
	}
	gen, err := oidcverify.GenerateEd25519SigningKey()
	// Fail closed if OS CSPRNG key generation fails.
	if err != nil {
		return nil, err
	}
	wrappedDEK, dek, err := WrapDEK(masterKey)
	// Fail closed if random DEK generation or master-key wrapping fails.
	if err != nil {
		return nil, fmt.Errorf("wrap signing key DEK: %w", err)
	}
	// Envelope-encrypt only the canonical 32-byte Ed25519 seed (base64 encoded) under the fresh DEK.
	seedB64 := base64.StdEncoding.EncodeToString(gen.PrivateKey.Seed())
	encryptedPriv, err := EncryptWithDEK(dek, seedB64)
	if err != nil {
		return nil, fmt.Errorf("encrypt signing key seed: %w", err)
	}
	row := tx.QueryRow(ctx, `
		INSERT INTO fused_signing_keys (
			kid, algorithm, public_key_jwk, encrypted_dek, encrypted_private_key, status
		) VALUES ($1, $2, $3, $4, $5, 'active')
		RETURNING kid, algorithm, public_key_jwk, status, activated_at, retire_at, expires_at, created_at
	`, gen.KID, oidcverify.MintedJWTAlg, []byte(gen.PublicKeyJWK), wrappedDEK, encryptedPriv)
	stored, err := scanSigningKey(row)
	if err != nil {
		return nil, fmt.Errorf("insert signing key: %w", err)
	}
	return stored, nil
}

// decryptEd25519PrivateKey unwraps the DEK, decrypts the 32-byte seed, reconstructs the private key, and verifies its public key matches expectedPub.
func decryptEd25519PrivateKey(masterKey []byte, wrappedDEK, encryptedPriv string, expectedPub ed25519.PublicKey) (ed25519.PrivateKey, error) {
	dek, err := UnwrapDEK(masterKey, wrappedDEK)
	// Reject corrupted DEKs or wrong master keys fail-closed.
	if err != nil {
		return nil, fmt.Errorf("%w: unwrap signing key DEK failed", ErrSigningKeyInvalid)
	}
	seedB64, err := DecryptWithDEK(dek, encryptedPriv)
	// Reject tampered or undecryptable private seed ciphertext.
	if err != nil {
		return nil, fmt.Errorf("%w: decrypt signing key failed", ErrSigningKeyInvalid)
	}
	seed, err := base64.StdEncoding.DecodeString(seedB64)
	// Require exact 32-byte Ed25519 seed length before constructing the private key.
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("%w: invalid decrypted Ed25519 seed length", ErrSigningKeyInvalid)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	derivedPub, ok := priv.Public().(ed25519.PublicKey)
	// Ensure the decrypted seed reproduces the exact persisted public JWK key.
	if !ok || !derivedPub.Equal(expectedPub) {
		return nil, fmt.Errorf("%w: decrypted signing key does not match public JWK", ErrSigningKeyInvalid)
	}
	return priv, nil
}

// scanSigningKey scans one fused_signing_keys metadata row without exposing private key ciphertext.
func scanSigningKey(scanner interface{ Scan(...any) error }) (*SigningKey, error) {
	var key SigningKey
	var jwkRaw []byte
	var statusStr string
	if err := scanner.Scan(
		&key.KID, &key.Algorithm, &jwkRaw, &statusStr,
		&key.ActivatedAt, &key.RetireAt, &key.ExpiresAt, &key.CreatedAt,
	); err != nil {
		return nil, err
	}
	key.PublicKeyJWK = json.RawMessage(append([]byte(nil), jwkRaw...))
	key.Status = SigningKeyStatus(statusStr)
	return &key, nil
}

// CreateOIDCProvider validates and persists a new workspace OIDC provider configuration.
func (s *postgresStore) CreateOIDCProvider(ctx context.Context, provider OIDCProvider) (*OIDCProvider, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.oidc_provider.create")
	defer span.End()

	normalized, err := normalizeAndValidateOIDCProvider(provider)
	// Reject malformed names, issuers, algorithms, or network policies before touching PostgreSQL.
	if err != nil {
		return nil, err
	}
	// Allocate a durable UUID when the caller did not supply one.
	if normalized.ID == uuid.Nil {
		normalized.ID = uuid.New()
	}

	row := s.db.QueryRow(ctx, `
		INSERT INTO fused_oidc_providers (
			id, name, issuer, jwks_uri, discovery_uri, usage,
			expected_audience, allowed_algs, network_policy, ca_bundle_pem,
			static_jwks, max_clock_skew_sec, jwks_cache_ttl_sec, max_assertion_ttl_sec,
			enabled, created_by_subject
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9, $10,
			$11, $12, $13, $14,
			$15, $16
		)
		RETURNING id, name, issuer, jwks_uri, discovery_uri, usage,
		          expected_audience, allowed_algs, network_policy, ca_bundle_pem,
		          static_jwks, max_clock_skew_sec, jwks_cache_ttl_sec, max_assertion_ttl_sec,
		          enabled, created_by_subject, created_at, updated_at
	`, normalized.ID, normalized.Name, normalized.Issuer, normalized.JWKSURI, normalized.DiscoveryURI, string(normalized.Usage),
		normalized.ExpectedAudience, normalized.AllowedAlgs, normalized.NetworkPolicy, normalized.CABundlePEM,
		nullableJSONBytes(normalized.StaticJWKS), normalized.MaxClockSkewSec, normalized.JWKSCacheTTLSec, normalized.MaxAssertionTTLSec,
		normalized.Enabled, nullableUUIDPtr(normalized.CreatedBySubject))
	stored, err := scanOIDCProvider(row)
	// Translate unique name/issuer and check-constraint errors into stable domain errors.
	if err != nil {
		return nil, mapOIDCProviderPGError(err)
	}
	span.SetAttributes(attribute.String("outcome", "created"))
	return stored, nil
}

// GetOIDCProvider resolves one OIDC provider by exact UUID or unique name.
func (s *postgresStore) GetOIDCProvider(ctx context.Context, ref string) (*OIDCProvider, error) {
	trimmed := strings.TrimSpace(ref)
	// Reject empty provider references without querying PostgreSQL.
	if trimmed == "" {
		return nil, ErrOIDCProviderNotFound
	}
	var row pgx.Row
	// Dispatch UUID references strictly to the primary key index and non-UUID references to the unique name index.
	if parsed, err := uuid.Parse(trimmed); err == nil {
		// Reject all-zero nil UUIDs cleanly as not found.
		if parsed == uuid.Nil {
			return nil, ErrOIDCProviderNotFound
		}
		row = s.db.QueryRow(ctx, oidcProviderSelectSQL+` WHERE id = $1`, parsed)
	} else {
		row = s.db.QueryRow(ctx, oidcProviderSelectSQL+` WHERE name = $1`, trimmed)
	}
	provider, err := scanOIDCProvider(row)
	// Map absent rows cleanly to ErrOIDCProviderNotFound.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrOIDCProviderNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get OIDC provider: %w", err)
	}
	return provider, nil
}

// ListOIDCProviders returns all configured workspace OIDC providers ordered alphabetically by name.
func (s *postgresStore) ListOIDCProviders(ctx context.Context) ([]OIDCProvider, error) {
	rows, err := s.db.Query(ctx, oidcProviderSelectSQL+` ORDER BY name ASC, created_at ASC`)
	// Propagate query failures directly.
	if err != nil {
		return nil, fmt.Errorf("list OIDC providers: %w", err)
	}
	defer rows.Close()

	providers := make([]OIDCProvider, 0)
	for rows.Next() {
		p, err := scanOIDCProvider(rows)
		// Abort on corrupt row scans rather than returning a truncated list.
		if err != nil {
			return nil, fmt.Errorf("scan OIDC provider: %w", err)
		}
		providers = append(providers, *p)
	}
	return providers, rows.Err()
}

// OIDCProviderTrustRootChanged reports whether any security-critical trust-root field differs between a and b.
func OIDCProviderTrustRootChanged(a, b OIDCProvider) bool {
	// Any change to issuer, key discovery/source, audience, network policy, CA bundle, or usage alters trust semantics.
	if strings.TrimSpace(a.Issuer) != strings.TrimSpace(b.Issuer) ||
		strings.TrimSpace(a.JWKSURI) != strings.TrimSpace(b.JWKSURI) ||
		strings.TrimSpace(a.DiscoveryURI) != strings.TrimSpace(b.DiscoveryURI) ||
		strings.TrimSpace(a.NetworkPolicy) != strings.TrimSpace(b.NetworkPolicy) ||
		strings.TrimSpace(a.CABundlePEM) != strings.TrimSpace(b.CABundlePEM) ||
		strings.TrimSpace(a.ExpectedAudience) != strings.TrimSpace(b.ExpectedAudience) ||
		a.Usage != b.Usage {
		return true
	}
	// Compare static_jwks canonically so whitespace formatting differences do not trigger false positives.
	if !equalCanonicalJSON(a.StaticJWKS, b.StaticJWKS) {
		return true
	}
	// Compare allowed_algs as sets so reordering alone does not masquerade as a trust-root change while adding/removing algs does.
	return !equalSortedStringSets(a.AllowedAlgs, b.AllowedAlgs)
}

// equalCanonicalJSON compares two optional JSON payloads for structural equality.
func equalCanonicalJSON(a, b json.RawMessage) bool {
	ta := bytes.TrimSpace(a)
	tb := bytes.TrimSpace(b)
	// Two empty/absent payloads are identical.
	if len(ta) == 0 && len(tb) == 0 {
		return true
	}
	// One present and one absent payload always differ.
	if len(ta) == 0 || len(tb) == 0 {
		return false
	}
	var va, vb any
	// Fall back to byte comparison if either payload is non-JSON.
	if err := json.Unmarshal(ta, &va); err != nil {
		return bytes.Equal(ta, tb)
	}
	if err := json.Unmarshal(tb, &vb); err != nil {
		return bytes.Equal(ta, tb)
	}
	na, errA := json.Marshal(va)
	nb, errB := json.Marshal(vb)
	if errA != nil || errB != nil {
		return bytes.Equal(ta, tb)
	}
	return bytes.Equal(na, nb)
}

// equalSortedStringSets reports whether two string slices contain the same deduplicated set of values.
func equalSortedStringSets(a, b []string) bool {
	norm := func(in []string) []string {
		seen := make(map[string]struct{}, len(in))
		out := make([]string, 0, len(in))
		for _, v := range in {
			t := strings.TrimSpace(v)
			if t == "" {
				continue
			}
			if _, ok := seen[t]; ok {
				continue
			}
			seen[t] = struct{}{}
			out = append(out, t)
		}
		sort.Strings(out)
		return out
	}
	sa := norm(a)
	sb := norm(b)
	// Differing cardinalities cannot be equal sets.
	if len(sa) != len(sb) {
		return false
	}
	for i := range sa {
		if sa[i] != sb[i] {
			return false
		}
	}
	return true
}

// UpdateOIDCProvider validates and updates one existing OIDC provider by its immutable UUID inside a transaction,
// blocking trust-root mutations when referenced by Grants touching locked services and revalidating attached bindings on issuer changes.
func (s *postgresStore) UpdateOIDCProvider(ctx context.Context, provider OIDCProvider) (*OIDCProvider, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.oidc_provider.update")
	defer span.End()

	// Reject nil provider IDs before validating or updating.
	if provider.ID == uuid.Nil {
		return nil, ErrOIDCProviderNotFound
	}
	normalized, err := normalizeAndValidateOIDCProvider(provider)
	// Reject invalid network policy, algorithm, or URL mutations before writing.
	if err != nil {
		return nil, err
	}

	tx, err := s.db.Begin(ctx)
	// Locking the provider row, checking locked-Grant references, and revalidating attached bindings share one atomic transaction.
	if err != nil {
		return nil, fmt.Errorf("begin update OIDC provider transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	existing, err := scanOIDCProvider(tx.QueryRow(ctx, oidcProviderSelectSQL+` WHERE id = $1 FOR UPDATE`, normalized.ID))
	// Map missing provider rows cleanly to ErrOIDCProviderNotFound.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrOIDCProviderNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lock OIDC provider for update: %w", err)
	}

	// Guard trust-root mutations against bypassing owning-team approval on Grants touching locked workspace services.
	if OIDCProviderTrustRootChanged(*existing, normalized) {
		var lockedByGrant bool
		// Check both live Grant bindings and pending staged change requests whose Grants have active service approvals or pending approval status.
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM fused_grant_oidc_bindings b
				JOIN fused_execution_grants g ON g.id = b.grant_id
				WHERE (b.oidc_provider_id = $1 OR b.actor_provider_id = $1)
				  AND g.revoked_at IS NULL
				  AND g.approval_status <> 'revoked'
				  AND (
				      g.approval_status = 'pending_approval'
				      OR EXISTS (
				          SELECT 1
				          FROM fused_grant_service_approvals a
				          WHERE a.grant_id = g.id AND a.status <> 'revoked'
				      )
				  )
			)
		`, normalized.ID).Scan(&lockedByGrant); err != nil {
			return nil, fmt.Errorf("check locked grants referencing OIDC provider: %w", err)
		}
		// Force operators to create a new provider and stage an OIDC binding change instead of mutating an approved trust root in place.
		if lockedByGrant {
			return nil, ErrOIDCProviderLockedByGrant
		}
	}

	// Whenever issuer changes on an unlocked provider, revalidate every attached Grant binding against anti-confused-deputy rules.
	if normalized.Issuer != existing.Issuer {
		rows, qErr := tx.Query(ctx, `
			SELECT claim_rules
			FROM fused_grant_oidc_bindings
			WHERE oidc_provider_id = $1
			FOR SHARE
		`, normalized.ID)
		if qErr != nil {
			return nil, fmt.Errorf("load attached grant bindings for issuer revalidation: %w", qErr)
		}
		var rawRules [][]byte
		for rows.Next() {
			var rulesBytes []byte
			if scanErr := rows.Scan(&rulesBytes); scanErr != nil {
				rows.Close()
				return nil, fmt.Errorf("scan attached grant binding claim rules: %w", scanErr)
			}
			rawRules = append(rawRules, append([]byte(nil), rulesBytes...))
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate attached grant bindings for issuer revalidation: %w", err)
		}
		for _, rulesBytes := range rawRules {
			var parsedRules []oidcverify.ClaimRule
			// Reject corrupt stored claim rules fail-closed before changing issuer semantics.
			if unmarshalErr := json.Unmarshal(rulesBytes, &parsedRules); unmarshalErr != nil {
				return nil, fmt.Errorf("%w: attached grant binding has invalid claim_rules", ErrOIDCProviderInvalid)
			}
			// Fail closed if any existing binding violates issuer-specific anti-confused-deputy guardrails under the new issuer.
			if ruleErr := oidcverify.ValidateTrustBindingRules(normalized.Issuer, parsedRules); ruleErr != nil {
				return nil, fmt.Errorf("%w: attached grant OIDC binding fails anti-confused-deputy validation for new issuer: %v", ErrOIDCProviderInvalid, ruleErr)
			}
		}
	}

	row := tx.QueryRow(ctx, `
		UPDATE fused_oidc_providers
		SET name = $2,
		    issuer = $3,
		    jwks_uri = $4,
		    discovery_uri = $5,
		    usage = $6,
		    expected_audience = $7,
		    allowed_algs = $8,
		    network_policy = $9,
		    ca_bundle_pem = $10,
		    static_jwks = $11,
		    max_clock_skew_sec = $12,
		    jwks_cache_ttl_sec = $13,
		    max_assertion_ttl_sec = $14,
		    enabled = $15,
		    updated_at = NOW()
		WHERE id = $1
		RETURNING id, name, issuer, jwks_uri, discovery_uri, usage,
		          expected_audience, allowed_algs, network_policy, ca_bundle_pem,
		          static_jwks, max_clock_skew_sec, jwks_cache_ttl_sec, max_assertion_ttl_sec,
		          enabled, created_by_subject, created_at, updated_at
	`, normalized.ID, normalized.Name, normalized.Issuer, normalized.JWKSURI, normalized.DiscoveryURI, string(normalized.Usage),
		normalized.ExpectedAudience, normalized.AllowedAlgs, normalized.NetworkPolicy, normalized.CABundlePEM,
		nullableJSONBytes(normalized.StaticJWKS), normalized.MaxClockSkewSec, normalized.JWKSCacheTTLSec, normalized.MaxAssertionTTLSec,
		normalized.Enabled)
	stored, err := scanOIDCProvider(row)
	// Absent rows map cleanly to ErrOIDCProviderNotFound.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrOIDCProviderNotFound
	}
	if err != nil {
		return nil, mapOIDCProviderPGError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit update OIDC provider: %w", err)
	}
	span.SetAttributes(attribute.String("outcome", "updated"))
	return stored, nil
}

// DeleteOIDCProvider deletes an OIDC provider by UUID, failing with ErrOIDCProviderInUse if referenced by any Grant binding.
func (s *postgresStore) DeleteOIDCProvider(ctx context.Context, providerID uuid.UUID) error {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.oidc_provider.delete")
	defer span.End()

	// Reject nil UUIDs immediately without querying PostgreSQL.
	if providerID == uuid.Nil {
		return ErrOIDCProviderNotFound
	}
	tag, err := s.db.Exec(ctx, `DELETE FROM fused_oidc_providers WHERE id = $1`, providerID)
	// Translate foreign-key RESTRICT violations from fused_grant_oidc_bindings into ErrOIDCProviderInUse.
	if err != nil {
		return mapOIDCProviderPGError(err)
	}
	// Report absent providers cleanly as ErrOIDCProviderNotFound.
	if tag.RowsAffected() == 0 {
		return ErrOIDCProviderNotFound
	}
	span.SetAttributes(attribute.String("outcome", "deleted"))
	return nil
}

const oidcProviderSelectSQL = `
	SELECT id, name, issuer, jwks_uri, discovery_uri, usage,
	       expected_audience, allowed_algs, network_policy, ca_bundle_pem,
	       static_jwks, max_clock_skew_sec, jwks_cache_ttl_sec, max_assertion_ttl_sec,
	       enabled, created_by_subject, created_at, updated_at
	FROM fused_oidc_providers
`

// scanOIDCProvider decodes one fused_oidc_providers row into OIDCProvider.
func scanOIDCProvider(scanner interface{ Scan(...any) error }) (*OIDCProvider, error) {
	var p OIDCProvider
	var usageStr string
	var staticJWKS []byte
	if err := scanner.Scan(
		&p.ID, &p.Name, &p.Issuer, &p.JWKSURI, &p.DiscoveryURI, &usageStr,
		&p.ExpectedAudience, &p.AllowedAlgs, &p.NetworkPolicy, &p.CABundlePEM,
		&staticJWKS, &p.MaxClockSkewSec, &p.JWKSCacheTTLSec, &p.MaxAssertionTTLSec,
		&p.Enabled, &p.CreatedBySubject, &p.CreatedAt, &p.UpdatedAt,
	); err != nil {
		return nil, err
	}
	p.Usage = OIDCProviderUsage(usageStr)
	// Preserve non-empty static_jwks JSON defensively.
	if len(staticJWKS) > 0 {
		p.StaticJWKS = json.RawMessage(append([]byte(nil), staticJWKS...))
	}
	// Normalize nil algorithm slices to empty slices for deterministic JSON encoding.
	if p.AllowedAlgs == nil {
		p.AllowedAlgs = []string{}
	}
	return &p, nil
}

// normalizeAndValidateOIDCProvider trims, defaults, and enforces all OIDC provider persistence invariants.
func normalizeAndValidateOIDCProvider(p OIDCProvider) (OIDCProvider, error) {
	p.Name = strings.TrimSpace(p.Name)
	p.Issuer = strings.TrimSpace(p.Issuer)
	p.JWKSURI = strings.TrimSpace(p.JWKSURI)
	p.DiscoveryURI = strings.TrimSpace(p.DiscoveryURI)
	p.ExpectedAudience = strings.TrimSpace(p.ExpectedAudience)
	p.CABundlePEM = strings.TrimSpace(p.CABundlePEM)
	p.NetworkPolicy = strings.TrimSpace(p.NetworkPolicy)

	// Require non-empty name, issuer, and expected_audience matching schema CHECK constraints.
	if p.Name == "" || p.Issuer == "" || p.ExpectedAudience == "" {
		return OIDCProvider{}, fmt.Errorf("%w: name, issuer, and expected_audience are required", ErrOIDCProviderInvalid)
	}
	// Default omitted usage strictly to workload.
	if p.Usage == "" {
		p.Usage = OIDCProviderUsageWorkload
	}
	if !p.Usage.Valid() {
		return OIDCProvider{}, fmt.Errorf("%w: unsupported usage %q", ErrOIDCProviderInvalid, p.Usage)
	}
	// Default omitted allowed_algs to the safe asymmetric baseline and validate every algorithm strictly.
	if len(p.AllowedAlgs) == 0 {
		p.AllowedAlgs = oidcverify.DefaultAllowedAlgs()
	}
	if err := oidcverify.ValidateAllowedAlgs(p.AllowedAlgs); err != nil {
		return OIDCProvider{}, fmt.Errorf("%w: %v", ErrOIDCProviderInvalid, err)
	}
	// Default omitted network_policy strictly to public_only.
	if p.NetworkPolicy == "" {
		p.NetworkPolicy = oidcverify.NetworkPolicyPublicOnly
	}
	// Apply schema defaults when temporal/cache settings are omitted (zero).
	if p.JWKSCacheTTLSec == 0 {
		p.JWKSCacheTTLSec = 900
	}
	if p.MaxAssertionTTLSec == 0 {
		p.MaxAssertionTTLSec = oidcverify.DefaultMaxAssertionTTLSec
	}
	// Validate schema numeric bounds explicitly so errors map to ErrOIDCProviderInvalid cleanly.
	if p.MaxClockSkewSec < 0 || p.MaxClockSkewSec > oidcverify.MaxAllowedClockSkewSec {
		return OIDCProvider{}, fmt.Errorf("%w: max_clock_skew_sec must be between 0 and 60", ErrOIDCProviderInvalid)
	}
	if p.JWKSCacheTTLSec < 60 || p.JWKSCacheTTLSec > 86400 {
		return OIDCProvider{}, fmt.Errorf("%w: jwks_cache_ttl_sec must be between 60 and 86400", ErrOIDCProviderInvalid)
	}
	if p.MaxAssertionTTLSec < 60 || p.MaxAssertionTTLSec > oidcverify.MaxAllowedAssertionTTLSec {
		return OIDCProvider{}, fmt.Errorf("%w: max_assertion_ttl_sec must be between 60 and 86400", ErrOIDCProviderInvalid)
	}
	// Enforce policy-specific network and credential requirements matching chk_oidc_providers_network_requirements.
	switch p.NetworkPolicy {
	case oidcverify.NetworkPolicyStaticJWKS:
		if len(p.StaticJWKS) == 0 {
			return OIDCProvider{}, fmt.Errorf("%w: static_jwks policy requires static_jwks", ErrOIDCProviderInvalid)
		}
		if _, err := oidcverify.ParseJWKS(p.StaticJWKS); err != nil {
			return OIDCProvider{}, fmt.Errorf("%w: invalid static_jwks: %v", ErrOIDCProviderInvalid, err)
		}
	case oidcverify.NetworkPolicyPinnedCAPrivate:
		if p.CABundlePEM == "" || p.JWKSURI == "" {
			return OIDCProvider{}, fmt.Errorf("%w: pinned_ca_private policy requires ca_bundle_pem and jwks_uri", ErrOIDCProviderInvalid)
		}
	case oidcverify.NetworkPolicyPublicOnly:
		if p.JWKSURI == "" {
			return OIDCProvider{}, fmt.Errorf("%w: public_only policy requires jwks_uri", ErrOIDCProviderInvalid)
		}
	default:
		return OIDCProvider{}, fmt.Errorf("%w: unsupported network_policy %q", ErrOIDCProviderInvalid, p.NetworkPolicy)
	}
	return p, nil
}

// mapOIDCProviderPGError translates PostgreSQL unique, FK, and CHECK violations into OIDCProvider domain sentinels.
func mapOIDCProviderPGError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505":
			return ErrOIDCProviderConflict
		case "23503":
			return ErrOIDCProviderInUse
		case "23514":
			return ErrOIDCProviderInvalid
		}
	}
	return err
}
