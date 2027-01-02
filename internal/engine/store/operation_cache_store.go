package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel"
)

var (
	// ErrOperationCacheMiss indicates no cached entry exists for the requested key digest.
	ErrOperationCacheMiss = errors.New("operation cache miss")
	// ErrOperationCacheKeyRequired indicates encrypted cache access was attempted without a master key.
	ErrOperationCacheKeyRequired = errors.New("master key is required for operation cache")
	// ErrOperationCacheInvalid indicates a cache key, scope, generation, window, or batch limit violated invariants.
	ErrOperationCacheInvalid = errors.New("operation cache entry is invalid")
)

const (
	// operationCacheDefaultGeneration is the implicit starting generation when no row exists yet.
	operationCacheDefaultGeneration int64 = 1
	// operationCacheMaxCleanupLimit caps one cleanup batch to protect live execution latency.
	operationCacheMaxCleanupLimit = 1000
)

// OperationCacheEntry mirrors one encrypted service-level row in fused_operation_cache.
type OperationCacheEntry struct {
	CacheKeyDigest     string
	AccountID          uuid.UUID
	ServiceID          uuid.UUID
	EndpointID         uuid.UUID
	ConnectionScopeKey string
	PolicyDigest       string
	Generation         int64
	ResponseStatus     int
	ResponseMediaType  string
	Response           json.RawMessage
	ByteCount          int
	FreshUntil         time.Time
	StaleUntil         time.Time
	RefreshLeaseOwner  *string
	RefreshLeaseUntil  *time.Time
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// OperationCacheStore persists encrypted cross-replica operation cache entries,
// monotonic invalidation generations, and stale-while-revalidate refresh leases.
type OperationCacheStore interface {
	GetOperationCacheEntry(ctx context.Context, keyDigest string, masterKey []byte) (*OperationCacheEntry, error)
	PutOperationCacheEntryIfGenerationMatches(ctx context.Context, entry OperationCacheEntry, startingGeneration int64, operationKey string, masterKey []byte) (bool, error)
	TryAcquireOperationCacheRefreshLease(ctx context.Context, keyDigest, owner string, now, leaseUntil time.Time) (bool, error)
	ReleaseOperationCacheRefreshLease(ctx context.Context, keyDigest, owner string) error
	GetOperationCacheGeneration(ctx context.Context, connectionScopeKey, operationKey string) (int64, error)
	AdvanceOperationCacheGeneration(ctx context.Context, connectionScopeKey string, operationKeys []string) (map[string]int64, error)
	DeleteExpiredOperationCacheEntries(ctx context.Context, before time.Time, limit int) (int64, error)
}

const operationCacheColumns = `cache_key_digest, account_id,
	service_id, endpoint_id, connection_scope_key, policy_digest, generation,
	response_status, response_media_type, encrypted_dek, encrypted_response, byte_count,
	fresh_until, stale_until, refresh_lease_owner, refresh_lease_until, created_at, updated_at`

// isValidOperationCacheDigest verifies a canonical 64-character lowercase SHA-256 hex digest.
func isValidOperationCacheDigest(digest string) bool {
	// SHA-256 hex digests always have length 64.
	if len(digest) != 64 {
		return false
	}
	for i := 0; i < len(digest); i++ {
		c := digest[i]
		// Reject uppercase or non-hex bytes so primary keys never fork on case variants.
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// validateOperationCacheWrite verifies required identity, digests, generation, and freshness bounds before DB writes.
func validateOperationCacheWrite(entry OperationCacheEntry, startingGeneration int64, operationKey string, masterKey []byte) error {
	// Fail closed when encryption key material is absent so plaintext payloads are never stored.
	if len(masterKey) == 0 {
		return ErrOperationCacheKeyRequired
	}
	// Reject malformed key/policy digests or missing scope/operation identity before locking generation rows.
	if !isValidOperationCacheDigest(entry.CacheKeyDigest) || !isValidOperationCacheDigest(entry.PolicyDigest) ||
		strings.TrimSpace(entry.ConnectionScopeKey) == "" || strings.TrimSpace(operationKey) == "" {
		return ErrOperationCacheInvalid
	}
	for _, id := range []uuid.UUID{entry.AccountID, entry.ServiceID, entry.EndpointID} {
		// Every cached entry must be attributed to concrete tenant, service, and endpoint UUIDs.
		if id == uuid.Nil {
			return ErrOperationCacheInvalid
		}
	}
	// Generations are 1-based and stale_until must never precede fresh_until (matching the DB CHECK constraint).
	if startingGeneration < operationCacheDefaultGeneration || entry.StaleUntil.Before(entry.FreshUntil) || len(entry.Response) == 0 {
		return ErrOperationCacheInvalid
	}
	return nil
}

// GetOperationCacheEntry loads and decrypts one cache entry by its SHA-256 key digest.
// Missing entries return ErrOperationCacheMiss; missing master keys fail closed.
func (s *postgresStore) GetOperationCacheEntry(ctx context.Context, keyDigest string, masterKey []byte) (*OperationCacheEntry, error) {
	// Refuse cache reads without the master key so ciphertext is never dropped silently.
	if len(masterKey) == 0 {
		return nil, ErrOperationCacheKeyRequired
	}
	// Reject non-SHA-256 digests before touching the primary-key index.
	if !isValidOperationCacheDigest(keyDigest) {
		return nil, ErrOperationCacheInvalid
	}
	var entry OperationCacheEntry
	var wrappedDEK, encryptedResp string
	err := s.db.QueryRow(ctx, `
		SELECT `+operationCacheColumns+`
		FROM fused_operation_cache
		WHERE cache_key_digest = $1`,
		keyDigest,
	).Scan(
		&entry.CacheKeyDigest, &entry.AccountID,
		&entry.ServiceID, &entry.EndpointID, &entry.ConnectionScopeKey, &entry.PolicyDigest, &entry.Generation,
		&entry.ResponseStatus, &entry.ResponseMediaType, &wrappedDEK, &encryptedResp, &entry.ByteCount,
		&entry.FreshUntil, &entry.StaleUntil, &entry.RefreshLeaseOwner, &entry.RefreshLeaseUntil, &entry.CreatedAt, &entry.UpdatedAt,
	)
	// Normalize row absence to ErrOperationCacheMiss for callers to distinguish miss from outage.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrOperationCacheMiss
	}
	// Propagate database query failures without masking them as cache misses.
	if err != nil {
		return nil, err
	}
	// Reuse the Engine's DEK envelope helper so cache entries share replay-evidence encryption guarantees.
	plain, err := openReplayEvidence(wrappedDEK, encryptedResp, masterKey)
	// Decryption or canonicalization failures fail closed.
	if err != nil {
		return nil, err
	}
	entry.Response = plain
	return &entry, nil
}

// PutOperationCacheEntryIfGenerationMatches conditionally writes an encrypted cache entry
// only if the authoritative generation for (ConnectionScopeKey, operationKey) still equals
// startingGeneration inside a single row-locked transaction.
func (s *postgresStore) PutOperationCacheEntryIfGenerationMatches(
	ctx context.Context,
	entry OperationCacheEntry,
	startingGeneration int64,
	operationKey string,
	masterKey []byte,
) (bool, error) {
	// Normalize composite key parts before validation and SQL so padded duplicates never fork rows.
	entry.ConnectionScopeKey = strings.TrimSpace(entry.ConnectionScopeKey)
	operationKey = strings.TrimSpace(operationKey)
	// Validate invariants before spending CPU on encryption or opening a DB transaction.
	if err := validateOperationCacheWrite(entry, startingGeneration, operationKey, masterKey); err != nil {
		return false, err
	}
	// Encrypt outside the transaction lock so CPU-bound sealing never extends row lock hold time.
	wrappedDEK, encryptedResp, err := sealReplayEvidence(entry.Response, masterKey)
	// Abort if encryption fails rather than writing unencrypted payloads.
	if err != nil {
		return false, err
	}
	mediaType := strings.TrimSpace(entry.ResponseMediaType)
	// Preserve the schema default when callers omit an explicit media label.
	if mediaType == "" {
		mediaType = "json"
	}
	byteCount := entry.ByteCount
	// Default byte accounting to the plaintext response length when unset.
	if byteCount <= 0 {
		byteCount = len(entry.Response)
	}

	tx, err := s.db.Begin(ctx)
	// Surface transaction begin errors without claiming the write succeeded.
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Materialize the default generation=1 row if absent so FOR UPDATE locks a concrete tuple
	// and serializes cleanly against concurrent AdvanceOperationCacheGeneration writers.
	if _, err := tx.Exec(ctx, `
		INSERT INTO fused_operation_cache_generations (connection_scope_key, operation_key, generation, updated_at)
		VALUES ($1, $2, 1, NOW())
		ON CONFLICT (connection_scope_key, operation_key) DO NOTHING`,
		entry.ConnectionScopeKey, operationKey,
	); err != nil {
		return false, err
	}
	var currentGeneration int64
	// Lock the authoritative generation counter to prevent stale read repopulation races.
	if err := tx.QueryRow(ctx, `
		SELECT generation
		FROM fused_operation_cache_generations
		WHERE connection_scope_key = $1 AND operation_key = $2
		FOR UPDATE`,
		entry.ConnectionScopeKey, operationKey,
	).Scan(&currentGeneration); err != nil {
		return false, err
	}
	// Refuse to repopulate cache if a concurrent write advanced the generation after this read began.
	if currentGeneration != startingGeneration {
		return false, nil
	}

	// Upsert the encrypted response and clear any stale-refresh lease atomically.
	if _, err := tx.Exec(ctx, `
		INSERT INTO fused_operation_cache (
			cache_key_digest, account_id, service_id, endpoint_id,
			connection_scope_key, policy_digest, generation, response_status, response_media_type,
			encrypted_dek, encrypted_response, byte_count, fresh_until, stale_until,
			refresh_lease_owner, refresh_lease_until, created_at, updated_at
		) VALUES (
			$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,NULL,NULL,NOW(),NOW()
		)
		ON CONFLICT (cache_key_digest) DO UPDATE SET
			account_id = EXCLUDED.account_id,
			service_id = EXCLUDED.service_id,
			endpoint_id = EXCLUDED.endpoint_id,
			connection_scope_key = EXCLUDED.connection_scope_key,
			policy_digest = EXCLUDED.policy_digest,
			generation = EXCLUDED.generation,
			response_status = EXCLUDED.response_status,
			response_media_type = EXCLUDED.response_media_type,
			encrypted_dek = EXCLUDED.encrypted_dek,
			encrypted_response = EXCLUDED.encrypted_response,
			byte_count = EXCLUDED.byte_count,
			fresh_until = EXCLUDED.fresh_until,
			stale_until = EXCLUDED.stale_until,
			refresh_lease_owner = NULL,
			refresh_lease_until = NULL,
			updated_at = NOW()`,
		entry.CacheKeyDigest, entry.AccountID, entry.ServiceID, entry.EndpointID,
		entry.ConnectionScopeKey, entry.PolicyDigest, currentGeneration, entry.ResponseStatus, mediaType,
		wrappedDEK, encryptedResp, byteCount, entry.FreshUntil, entry.StaleUntil,
	); err != nil {
		return false, err
	}
	// Commit before returning true so callers never populate local memory for rolled-back rows.
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// TryAcquireOperationCacheRefreshLease atomically claims the single-flight stale-refresh
// lease for keyDigest when no active lease exists, it has expired, or owner already holds it.
func (s *postgresStore) TryAcquireOperationCacheRefreshLease(ctx context.Context, keyDigest, owner string, now, leaseUntil time.Time) (bool, error) {
	// Normalize owner before validation and SQL so padded owner IDs compare consistently on release.
	owner = strings.TrimSpace(owner)
	// Reject invalid digests, anonymous owners, or non-positive lease intervals before updating the row.
	if !isValidOperationCacheDigest(keyDigest) || owner == "" || !leaseUntil.After(now) {
		return false, ErrOperationCacheInvalid
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE fused_operation_cache
		SET refresh_lease_owner = $2,
		    refresh_lease_until = $4,
		    updated_at = NOW()
		WHERE cache_key_digest = $1
		  AND (refresh_lease_until IS NULL OR refresh_lease_until <= $3 OR refresh_lease_owner = $2)`,
		keyDigest, owner, now, leaseUntil,
	)
	// Propagate database failures so callers never assume they hold an unacquired lease.
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// ReleaseOperationCacheRefreshLease clears the refresh lease only if still owned by owner.
func (s *postgresStore) ReleaseOperationCacheRefreshLease(ctx context.Context, keyDigest, owner string) error {
	// Normalize owner before validation and SQL to match the trimmed owner persisted on acquire.
	owner = strings.TrimSpace(owner)
	// Reject invalid digests or blank owners so one caller cannot clear another's lease.
	if !isValidOperationCacheDigest(keyDigest) || owner == "" {
		return ErrOperationCacheInvalid
	}
	_, err := s.db.Exec(ctx, `
		UPDATE fused_operation_cache
		SET refresh_lease_owner = NULL,
		    refresh_lease_until = NULL,
		    updated_at = NOW()
		WHERE cache_key_digest = $1
		  AND refresh_lease_owner = $2`,
		keyDigest, owner,
	)
	return err
}

// GetOperationCacheGeneration returns the authoritative generation for (connectionScopeKey, operationKey),
// defaulting to 1 when no row has been persisted yet.
func (s *postgresStore) GetOperationCacheGeneration(ctx context.Context, connectionScopeKey, operationKey string) (int64, error) {
	// Normalize composite key parts before validation and SQL so lookups match trimmed writes.
	connectionScopeKey = strings.TrimSpace(connectionScopeKey)
	operationKey = strings.TrimSpace(operationKey)
	// Reject empty identity parts before querying the composite primary key.
	if connectionScopeKey == "" || operationKey == "" {
		return 0, ErrOperationCacheInvalid
	}
	var generation int64
	err := s.db.QueryRow(ctx, `
		SELECT generation
		FROM fused_operation_cache_generations
		WHERE connection_scope_key = $1 AND operation_key = $2`,
		connectionScopeKey, operationKey,
	).Scan(&generation)
	// Absent rows represent generation 1 so cold scopes require zero pre-seeding writes.
	if errors.Is(err, pgx.ErrNoRows) {
		return operationCacheDefaultGeneration, nil
	}
	// Surface unexpected database failures without falling back to generation 1.
	if err != nil {
		return 0, err
	}
	return generation, nil
}

// AdvanceOperationCacheGeneration atomically increments the authoritative generation for all
// affected operationKeys inside one transaction (starting at 2 on first bump from implicit 1).
func (s *postgresStore) AdvanceOperationCacheGeneration(ctx context.Context, connectionScopeKey string, operationKeys []string) (map[string]int64, error) {
	// Normalize scope key before validation and SQL so generation bumps share one primary key row.
	connectionScopeKey = strings.TrimSpace(connectionScopeKey)
	// Require a non-empty scope key so generations never collapse across connections.
	if connectionScopeKey == "" {
		return nil, ErrOperationCacheInvalid
	}
	// Trim, deduplicate, and sort keys so concurrent multi-key transactions lock rows deterministically.
	keys := canonicaljson.NormalizeSortedUniqueStrings(operationKeys)
	result := make(map[string]int64, len(keys))
	// Nothing to bump when a mutating op targets no cached reads.
	if len(keys) == 0 {
		return result, nil
	}
	tx, err := s.db.Begin(ctx)
	// Fail closed if the invalidation transaction cannot start.
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, opKey := range keys {
		var nextGen int64
		// First bump moves directly from implicit 1 to 2 so pre-write reads pinned at 1 are invalidated.
		if err := tx.QueryRow(ctx, `
			INSERT INTO fused_operation_cache_generations (connection_scope_key, operation_key, generation, updated_at)
			VALUES ($1, $2, 2, NOW())
			ON CONFLICT (connection_scope_key, operation_key)
			DO UPDATE SET
				generation = fused_operation_cache_generations.generation + 1,
				updated_at = NOW()
			RETURNING generation`,
			connectionScopeKey, opKey,
		).Scan(&nextGen); err != nil {
			return nil, err
		}
		result[opKey] = nextGen
	}
	// Commit all generation bumps atomically before reporting updated generations to callers.
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return result, nil
}

// DeleteExpiredOperationCacheEntries deletes up to limit (1..1000) expired cache rows whose
// stale_until has elapsed, using FOR UPDATE SKIP LOCKED so concurrent cleanup workers never block.
func (s *postgresStore) DeleteExpiredOperationCacheEntries(ctx context.Context, before time.Time, limit int) (int64, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.operation_cache.expire")
	defer span.End()
	// Enforce bounded batch size matching cleanup safety limits.
	if limit < 1 || limit > operationCacheMaxCleanupLimit {
		return 0, ErrOperationCacheInvalid
	}
	tag, err := s.db.Exec(ctx, `
		DELETE FROM fused_operation_cache
		WHERE cache_key_digest IN (
			SELECT cache_key_digest
			FROM fused_operation_cache
			WHERE stale_until < LEAST($1, NOW())
			ORDER BY stale_until, cache_key_digest
			LIMIT $2
			FOR UPDATE SKIP LOCKED
		)`,
		before, limit,
	)
	// Surface storage failures so cleanup workers can log and retry on the next tick.
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// operationCacheDelegate resolves the underlying durable OperationCacheStore through cachedStore.
func (s *cachedStore) operationCacheDelegate() (OperationCacheStore, error) {
	repo, ok := s.Store.(OperationCacheStore)
	// Fail closed when the wrapped store lacks durable operation cache persistence.
	if !ok {
		return nil, errors.New("operation cache store unavailable")
	}
	return repo, nil
}

// GetOperationCacheEntry delegates encrypted cache reads directly to PostgreSQL.
func (s *cachedStore) GetOperationCacheEntry(ctx context.Context, keyDigest string, masterKey []byte) (*OperationCacheEntry, error) {
	repo, err := s.operationCacheDelegate()
	// Fail closed when the delegate store does not implement operation cache reads.
	if err != nil {
		return nil, err
	}
	return repo.GetOperationCacheEntry(ctx, keyDigest, masterKey)
}

// PutOperationCacheEntryIfGenerationMatches delegates generation-guarded writes directly to PostgreSQL.
func (s *cachedStore) PutOperationCacheEntryIfGenerationMatches(ctx context.Context, entry OperationCacheEntry, startingGeneration int64, operationKey string, masterKey []byte) (bool, error) {
	repo, err := s.operationCacheDelegate()
	// Fail closed when the delegate store does not implement generation-guarded cache writes.
	if err != nil {
		return false, err
	}
	return repo.PutOperationCacheEntryIfGenerationMatches(ctx, entry, startingGeneration, operationKey, masterKey)
}

// TryAcquireOperationCacheRefreshLease delegates atomic lease acquisition directly to PostgreSQL.
func (s *cachedStore) TryAcquireOperationCacheRefreshLease(ctx context.Context, keyDigest, owner string, now, leaseUntil time.Time) (bool, error) {
	repo, err := s.operationCacheDelegate()
	// Fail closed when the delegate store does not implement refresh leases.
	if err != nil {
		return false, err
	}
	return repo.TryAcquireOperationCacheRefreshLease(ctx, keyDigest, owner, now, leaseUntil)
}

// ReleaseOperationCacheRefreshLease delegates lease release directly to PostgreSQL.
func (s *cachedStore) ReleaseOperationCacheRefreshLease(ctx context.Context, keyDigest, owner string) error {
	repo, err := s.operationCacheDelegate()
	// Fail closed when the delegate store does not implement refresh lease release.
	if err != nil {
		return err
	}
	return repo.ReleaseOperationCacheRefreshLease(ctx, keyDigest, owner)
}

// GetOperationCacheGeneration delegates authoritative generation lookup directly to PostgreSQL.
func (s *cachedStore) GetOperationCacheGeneration(ctx context.Context, connectionScopeKey, operationKey string) (int64, error) {
	repo, err := s.operationCacheDelegate()
	// Fail closed when the delegate store does not implement generation lookup.
	if err != nil {
		return 0, err
	}
	return repo.GetOperationCacheGeneration(ctx, connectionScopeKey, operationKey)
}

// AdvanceOperationCacheGeneration delegates atomic generation increments directly to PostgreSQL.
func (s *cachedStore) AdvanceOperationCacheGeneration(ctx context.Context, connectionScopeKey string, operationKeys []string) (map[string]int64, error) {
	repo, err := s.operationCacheDelegate()
	// Fail closed when the delegate store does not implement atomic generation advances.
	if err != nil {
		return nil, err
	}
	return repo.AdvanceOperationCacheGeneration(ctx, connectionScopeKey, operationKeys)
}

// DeleteExpiredOperationCacheEntries delegates bounded expired-entry sweeps directly to PostgreSQL.
func (s *cachedStore) DeleteExpiredOperationCacheEntries(ctx context.Context, before time.Time, limit int) (int64, error) {
	repo, err := s.operationCacheDelegate()
	// Fail closed when the delegate store does not implement expired entry sweeps.
	if err != nil {
		return 0, err
	}
	return repo.DeleteExpiredOperationCacheEntries(ctx, before, limit)
}

var _ OperationCacheStore = (*postgresStore)(nil)
var _ OperationCacheStore = (*cachedStore)(nil)
