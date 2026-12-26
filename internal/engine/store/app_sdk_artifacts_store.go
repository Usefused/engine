package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// AppSDKArtifact statuses persisted in fused_app_sdk_artifacts.
const (
	AppSDKArtifactRowStatusStaged  = "staged"
	AppSDKArtifactRowStatusPending = "pending"
	AppSDKArtifactRowStatusReady   = "ready"
	AppSDKArtifactRowStatusFailed  = "failed"
)

// ErrAppSDKArtifactNotFound indicates no artifact row exists for the requested app version and language.
var ErrAppSDKArtifactNotFound = errors.New("app SDK artifact not found")

// ErrAppSDKArtifactsNotReady blocks promotion when a version's declared SDK artifacts are missing or mismatched.
var ErrAppSDKArtifactsNotReady = errors.New("app SDK artifacts are not ready for promotion")

// AppSDKArtifact represents one per-language generated SDK artifact row in fused_app_sdk_artifacts.
type AppSDKArtifact struct {
	AppID                uuid.UUID  `json:"app_id"`
	AppFamilyID          uuid.UUID  `json:"app_family_id"`
	AccountID            uuid.UUID  `json:"account_id"`
	TargetLanguage       string     `json:"target_language"`
	PublicContractDigest string     `json:"public_contract_digest"`
	GeneratorVersion     string     `json:"generator_version"`
	JobID                string     `json:"job_id"`
	Status               string     `json:"status"`
	ChecksumSHA256       *string    `json:"checksum_sha256,omitempty"`
	SizeBytes            *int64     `json:"size_bytes,omitempty"`
	FailureCode          string     `json:"failure_code"`
	StagedAt             time.Time  `json:"staged_at"`
	ReadyAt              *time.Time `json:"ready_at,omitempty"`
	UpdatedAt            time.Time  `json:"updated_at"`
}

// AppSDKArtifactStore exposes Engine persistence for per-language v2 app SDK artifacts.
type AppSDKArtifactStore interface {
	UpsertAppSDKArtifactsTx(ctx context.Context, tx pgx.Tx, artifacts []AppSDKArtifact) error
	ListAppSDKArtifacts(ctx context.Context, appID uuid.UUID) ([]AppSDKArtifact, error)
	ListAppSDKArtifactsByAppIDs(ctx context.Context, appIDs []uuid.UUID) (map[uuid.UUID][]AppSDKArtifact, error)
	GetAppSDKArtifact(ctx context.Context, appID uuid.UUID, language string) (*AppSDKArtifact, error)
	ListAppSDKArtifactLeaseRenewals(ctx context.Context, afterAppID uuid.UUID, afterLanguage string, limit int) ([]models.AppSDKArtifactLeaseRenewal, error)
}

// validAppSDKArtifactRowStatus reports whether status matches the fused_app_sdk_artifacts CHECK constraint.
func validAppSDKArtifactRowStatus(status string) bool {
	return status == AppSDKArtifactRowStatusStaged ||
		status == AppSDKArtifactRowStatusPending ||
		status == AppSDKArtifactRowStatusReady ||
		status == AppSDKArtifactRowStatusFailed
}

// upsertAppSDKArtifactsTx validates and atomically persists per-language artifact rows inside an existing transaction.
func upsertAppSDKArtifactsTx(ctx context.Context, tx pgx.Tx, artifacts []AppSDKArtifact) error {
	for _, artifact := range artifacts {
		// Enforce canonical language spellings before writing so SQL CHECK violations fail with clear context.
		if !models.ValidAppSDKArtifactLanguage(artifact.TargetLanguage) {
			return fmt.Errorf("invalid app SDK artifact language %q", artifact.TargetLanguage)
		}
		// Require complete app ownership and immutable contract identity on every artifact row.
		if artifact.AppID == uuid.Nil || artifact.AppFamilyID == uuid.Nil || artifact.AccountID == uuid.Nil || !IsCanonicalUnifiedAppBundleDigest(artifact.PublicContractDigest) {
			return errors.New("app SDK artifact identity and digest are required")
		}
		// Enforce the allowed artifact state vocabulary before issuing SQL.
		if !validAppSDKArtifactRowStatus(artifact.Status) {
			return fmt.Errorf("invalid app SDK artifact status %q", artifact.Status)
		}
		// Ready artifacts must always carry verified checksum and byte length before entering durable storage.
		if artifact.Status == AppSDKArtifactRowStatusReady && (artifact.ChecksumSHA256 == nil || strings.TrimSpace(*artifact.ChecksumSHA256) == "" || artifact.SizeBytes == nil || *artifact.SizeBytes < 0) {
			return errors.New("ready app SDK artifact requires checksum_sha256 and size_bytes")
		}
		// Normalize missing failure codes to empty string to match NOT NULL DEFAULT ''.
		failureCode := strings.TrimSpace(artifact.FailureCode)
		// Default ready_at when callers persist a verified ready artifact without an explicit timestamp.
		readyAt := artifact.ReadyAt
		if artifact.Status == AppSDKArtifactRowStatusReady && readyAt == nil {
			now := time.Now().UTC()
			readyAt = &now
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO fused_app_sdk_artifacts (
				app_id, app_family_id, account_id, target_language,
				public_contract_digest, generator_version, job_id, status,
				checksum_sha256, size_bytes, failure_code, staged_at, ready_at, updated_at
			) VALUES (
				$1, $2, $3, $4,
				$5, $6, $7, $8,
				$9, $10, $11, COALESCE($12, NOW()), $13, NOW()
			)
			ON CONFLICT (app_id, target_language) DO UPDATE SET
				public_contract_digest = EXCLUDED.public_contract_digest,
				generator_version      = EXCLUDED.generator_version,
				job_id                 = EXCLUDED.job_id,
				status                 = EXCLUDED.status,
				checksum_sha256        = EXCLUDED.checksum_sha256,
				size_bytes             = EXCLUDED.size_bytes,
				failure_code           = EXCLUDED.failure_code,
				ready_at               = EXCLUDED.ready_at,
				updated_at             = NOW()
		`,
			artifact.AppID, artifact.AppFamilyID, artifact.AccountID, artifact.TargetLanguage,
			artifact.PublicContractDigest, artifact.GeneratorVersion, artifact.JobID, artifact.Status,
			artifact.ChecksumSHA256, artifact.SizeBytes, failureCode, nullableArtifactTime(artifact.StagedAt), readyAt,
		)
		if err != nil {
			return fmt.Errorf("upsert app SDK artifact (%s, %s): %w", artifact.AppID, artifact.TargetLanguage, err)
		}
	}
	return nil
}

// nullableArtifactTime preserves database NOW() defaults when callers omit StagedAt.
func nullableArtifactTime(t time.Time) *time.Time {
	// Return nil for zero timestamps so SQL COALESCE falls back to NOW().
	if t.IsZero() {
		return nil
	}
	utc := t.UTC()
	return &utc
}

// UpsertAppSDKArtifactsTx writes verified artifact rows inside a caller-owned transaction.
func (s *postgresStore) UpsertAppSDKArtifactsTx(ctx context.Context, tx pgx.Tx, artifacts []AppSDKArtifact) error {
	return upsertAppSDKArtifactsTx(ctx, tx, artifacts)
}

// ListAppSDKArtifacts returns all persisted artifacts for one immutable app version ordered by language.
func (s *postgresStore) ListAppSDKArtifacts(ctx context.Context, appID uuid.UUID) ([]AppSDKArtifact, error) {
	rows, err := s.db.Query(ctx, `
		SELECT app_id, app_family_id, account_id, target_language,
		       public_contract_digest, generator_version, job_id, status,
		       checksum_sha256, size_bytes, failure_code, staged_at, ready_at, updated_at
		FROM fused_app_sdk_artifacts
		WHERE app_id = $1
		ORDER BY target_language ASC
	`, appID)
	if err != nil {
		return nil, fmt.Errorf("list app SDK artifacts: %w", err)
	}
	defer rows.Close()

	artifacts := make([]AppSDKArtifact, 0)
	for rows.Next() {
		var item AppSDKArtifact
		if err := rows.Scan(
			&item.AppID, &item.AppFamilyID, &item.AccountID, &item.TargetLanguage,
			&item.PublicContractDigest, &item.GeneratorVersion, &item.JobID, &item.Status,
			&item.ChecksumSHA256, &item.SizeBytes, &item.FailureCode, &item.StagedAt, &item.ReadyAt, &item.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan app SDK artifact: %w", err)
		}
		artifacts = append(artifacts, item)
	}
	return artifacts, rows.Err()
}

// ListAppSDKArtifactsByAppIDs batches artifact lookups for multiple app versions to avoid GraphQL N+1 queries.
func (s *postgresStore) ListAppSDKArtifactsByAppIDs(ctx context.Context, appIDs []uuid.UUID) (map[uuid.UUID][]AppSDKArtifact, error) {
	grouped := make(map[uuid.UUID][]AppSDKArtifact, len(appIDs))
	// Skip issuing a database query when no unified app versions need enrichment.
	if len(appIDs) == 0 {
		return grouped, nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT app_id, app_family_id, account_id, target_language,
		       public_contract_digest, generator_version, job_id, status,
		       checksum_sha256, size_bytes, failure_code, staged_at, ready_at, updated_at
		FROM fused_app_sdk_artifacts
		WHERE app_id = ANY($1)
		ORDER BY app_id ASC, target_language ASC
	`, appIDs)
	if err != nil {
		return nil, fmt.Errorf("list app SDK artifacts by app IDs: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var item AppSDKArtifact
		if err := rows.Scan(
			&item.AppID, &item.AppFamilyID, &item.AccountID, &item.TargetLanguage,
			&item.PublicContractDigest, &item.GeneratorVersion, &item.JobID, &item.Status,
			&item.ChecksumSHA256, &item.SizeBytes, &item.FailureCode, &item.StagedAt, &item.ReadyAt, &item.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan app SDK artifact: %w", err)
		}
		grouped[item.AppID] = append(grouped[item.AppID], item)
	}
	return grouped, rows.Err()
}

// GetAppSDKArtifact fetches one exact per-language artifact row for an app version.
func (s *postgresStore) GetAppSDKArtifact(ctx context.Context, appID uuid.UUID, language string) (*AppSDKArtifact, error) {
	var item AppSDKArtifact
	err := s.db.QueryRow(ctx, `
		SELECT app_id, app_family_id, account_id, target_language,
		       public_contract_digest, generator_version, job_id, status,
		       checksum_sha256, size_bytes, failure_code, staged_at, ready_at, updated_at
		FROM fused_app_sdk_artifacts
		WHERE app_id = $1 AND target_language = $2
	`, appID, language).Scan(
		&item.AppID, &item.AppFamilyID, &item.AccountID, &item.TargetLanguage,
		&item.PublicContractDigest, &item.GeneratorVersion, &item.JobID, &item.Status,
		&item.ChecksumSHA256, &item.SizeBytes, &item.FailureCode, &item.StagedAt, &item.ReadyAt, &item.UpdatedAt,
	)
	// Map missing rows to the package sentinel so HTTP handlers can return 404 cleanly.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrAppSDKArtifactNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get app SDK artifact: %w", err)
	}
	return &item, nil
}

// ListAppSDKArtifactLeaseRenewals returns a bounded keyset page of ready v2 artifacts whose Registry leases need renewal.
func (s *postgresStore) ListAppSDKArtifactLeaseRenewals(ctx context.Context, afterAppID uuid.UUID, afterLanguage string, limit int) ([]models.AppSDKArtifactLeaseRenewal, error) {
	// Cap batches to the shared Registry lease renewal batch limit to bound per-request DB load.
	if limit <= 0 || limit > models.SDKPackageLeaseBatchLimit {
		limit = models.SDKPackageLeaseBatchLimit
	}
	rows, err := s.db.Query(ctx, `
		SELECT a.app_id, a.app_family_id, a.target_language
		FROM fused_app_sdk_artifacts a
		JOIN fused_apps app
		  ON app.app_id = a.app_id
		 AND app.app_family_id = a.app_family_id
		WHERE a.status = 'ready'
		  AND app.status IN ('active', 'deprecated')
		  AND (
		      $1 = '00000000-0000-0000-0000-000000000000'::uuid
		      OR (a.app_id, a.target_language) > ($1, $2)
		  )
		ORDER BY a.app_id ASC, a.target_language ASC
		LIMIT $3
	`, afterAppID, afterLanguage, limit)
	if err != nil {
		return nil, fmt.Errorf("list app SDK artifact lease renewals: %w", err)
	}
	defer rows.Close()

	renewals := make([]models.AppSDKArtifactLeaseRenewal, 0, limit)
	for rows.Next() {
		var renewal models.AppSDKArtifactLeaseRenewal
		if err := rows.Scan(&renewal.AppID, &renewal.AppFamilyID, &renewal.TargetLanguage); err != nil {
			return nil, fmt.Errorf("scan app SDK artifact lease renewal: %w", err)
		}
		renewals = append(renewals, renewal)
	}
	return renewals, rows.Err()
}

// verifyPromotionSDKArtifactsTx ensures every language declared in a version's manifest
// has a ready artifact matching the version's publicContractDigest before switching traffic.
func verifyPromotionSDKArtifactsTx(ctx context.Context, tx pgx.Tx, familyID, appID uuid.UUID, manifestRaw json.RawMessage) error {
	// Legacy or non-JSON manifests declare no multi-language SDK artifacts.
	if len(manifestRaw) == 0 {
		return nil
	}
	var parsed struct {
		Delivery struct {
			PublicContractDigest string `json:"publicContractDigest"`
			SDK                  *struct {
				Languages []string `json:"languages"`
			} `json:"sdk"`
		} `json:"delivery"`
	}
	// Reject invalid or non-object JSON manifests before checking artifact readiness.
	if err := json.Unmarshal(manifestRaw, &parsed); err != nil {
		return fmt.Errorf("decode manifest for SDK artifact promotion check: %w", err)
	}
	// Versions without delivery.sdk.languages promote purely on verified runtime bundle integrity.
	if parsed.Delivery.SDK == nil || len(parsed.Delivery.SDK.Languages) == 0 {
		return nil
	}
	required := make(map[string]struct{}, len(parsed.Delivery.SDK.Languages))
	for _, rawLang := range parsed.Delivery.SDK.Languages {
		lang, ok := models.NormalizeAppSDKArtifactLanguage(rawLang)
		// Fail closed if a manifest carries an unsupported language rather than skipping verification.
		if !ok {
			return ErrAppSDKArtifactsNotReady
		}
		required[lang] = struct{}{}
	}
	rows, err := tx.Query(ctx, `
		SELECT target_language, status, public_contract_digest
		FROM fused_app_sdk_artifacts
		WHERE app_id = $1 AND app_family_id = $2
	`, appID, familyID)
	if err != nil {
		return fmt.Errorf("query app SDK artifacts for promotion: %w", err)
	}
	defer rows.Close()

	ready := make(map[string]struct{}, len(required))
	for rows.Next() {
		var lang, status, digest string
		if err := rows.Scan(&lang, &status, &digest); err != nil {
			return fmt.Errorf("scan app SDK artifact for promotion: %w", err)
		}
		// Only ready artifacts bound to this exact public contract digest satisfy promotion.
		if status == AppSDKArtifactRowStatusReady && digest == parsed.Delivery.PublicContractDigest {
			ready[lang] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for lang := range required {
		// Block traffic switch if any declared language lacks a ready digest-matched row.
		if _, ok := ready[lang]; !ok {
			return fmt.Errorf("%w: missing ready %s artifact", ErrAppSDKArtifactsNotReady, lang)
		}
	}
	return nil
}

// UpsertAppSDKArtifactsTx delegates transactional artifact writes through the cache wrapper.
func (s *cachedStore) UpsertAppSDKArtifactsTx(ctx context.Context, tx pgx.Tx, artifacts []AppSDKArtifact) error {
	repo, ok := s.Store.(AppSDKArtifactStore)
	// Refuse writes when the underlying store lacks artifact persistence support.
	if !ok {
		return errors.New("store does not support app SDK artifacts")
	}
	return repo.UpsertAppSDKArtifactsTx(ctx, tx, artifacts)
}

// ListAppSDKArtifacts bypasses cache so callers always observe current per-language artifact states.
func (s *cachedStore) ListAppSDKArtifacts(ctx context.Context, appID uuid.UUID) ([]AppSDKArtifact, error) {
	repo, ok := s.Store.(AppSDKArtifactStore)
	// Refuse reads when the underlying store lacks artifact persistence support.
	if !ok {
		return nil, errors.New("store does not support app SDK artifacts")
	}
	return repo.ListAppSDKArtifacts(ctx, appID)
}

// ListAppSDKArtifactsByAppIDs bypasses cache so GraphQL listings observe authoritative artifact states in one query.
func (s *cachedStore) ListAppSDKArtifactsByAppIDs(ctx context.Context, appIDs []uuid.UUID) (map[uuid.UUID][]AppSDKArtifact, error) {
	repo, ok := s.Store.(AppSDKArtifactStore)
	// Refuse batched reads when the underlying store lacks artifact persistence support.
	if !ok {
		return nil, errors.New("store does not support app SDK artifacts")
	}
	return repo.ListAppSDKArtifactsByAppIDs(ctx, appIDs)
}

// GetAppSDKArtifact bypasses cache so downloads and regeneration observe authoritative rows.
func (s *cachedStore) GetAppSDKArtifact(ctx context.Context, appID uuid.UUID, language string) (*AppSDKArtifact, error) {
	repo, ok := s.Store.(AppSDKArtifactStore)
	// Refuse reads when the underlying store lacks artifact persistence support.
	if !ok {
		return nil, errors.New("store does not support app SDK artifacts")
	}
	return repo.GetAppSDKArtifact(ctx, appID, language)
}

// ListAppSDKArtifactLeaseRenewals delegates bounded lease renewal pagination through the cache wrapper.
func (s *cachedStore) ListAppSDKArtifactLeaseRenewals(ctx context.Context, afterAppID uuid.UUID, afterLanguage string, limit int) ([]models.AppSDKArtifactLeaseRenewal, error) {
	repo, ok := s.Store.(AppSDKArtifactStore)
	// Refuse renewal scans when the underlying store lacks artifact persistence support.
	if !ok {
		return nil, errors.New("store does not support app SDK artifacts")
	}
	return repo.ListAppSDKArtifactLeaseRenewals(ctx, afterAppID, afterLanguage, limit)
}
