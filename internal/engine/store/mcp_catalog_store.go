package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Usefused/engine/internal/engine/mcpcatalog"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var ErrMCPCatalogConflict = errors.New("MCP preview expired or the saved catalog changed; discover again")
var ErrMCPCatalogUnavailable = errors.New("MCP catalog storage unavailable")

// MCPCatalogScope isolates discovered MCP capability snapshots to one exact credential bucket and workspace service version.
type MCPCatalogScope struct {
	BucketID  uuid.UUID
	ServiceID uuid.UUID
	VersionID uuid.UUID
}

// MCPCatalogSnapshot represents one approved bucket-scoped MCP catalog snapshot (credential-free).
type MCPCatalogSnapshot struct {
	ID           uuid.UUID          `json:"id"`
	BucketID     uuid.UUID          `json:"bucket_id,omitempty"`
	BucketName   string             `json:"bucket_name,omitempty"`
	SecretName   string             `json:"secret_name,omitempty"`
	ConnectionID string             `json:"connection_id,omitempty"`
	EndUserRef   string             `json:"end_user_ref,omitempty"`
	URL          string             `json:"url"`
	CreatedAt    time.Time          `json:"created_at"`
	Catalog      mcpcatalog.Catalog `json:"catalog"`
}

// MCPCatalogDraft holds a bounded server-owned preview awaiting atomic approval for a bucket.
type MCPCatalogDraft struct {
	MCPCatalogSnapshot
	ExpiresAt time.Time          `json:"expires_at"`
	Changes   mcpcatalog.Changes `json:"changes"`
	BaseID    *uuid.UUID         `json:"-"`
}

// MCPCatalogStore owns bucket-scoped immutable MCP previews and atomic promotion without mutating Registry contracts.
type MCPCatalogStore interface {
	GetMCPCatalog(context.Context, MCPCatalogScope) (*MCPCatalogSnapshot, error)
	ListBucketMCPCatalogs(ctx context.Context, serviceID, versionID uuid.UUID) ([]MCPCatalogSnapshot, error)
	SaveMCPCatalogDraft(context.Context, MCPCatalogScope, MCPCatalogDraft) error
	GetMCPCatalogDraft(context.Context, MCPCatalogScope, uuid.UUID) (*MCPCatalogDraft, error)
	ApplyMCPCatalogDraft(context.Context, MCPCatalogScope, uuid.UUID) (*MCPCatalogSnapshot, error)
}

// GetMCPCatalog loads the latest approved MCP catalog snapshot for one exact bucket and service version.
func (s *postgresStore) GetMCPCatalog(ctx context.Context, scope MCPCatalogScope) (*MCPCatalogSnapshot, error) {
	var raw []byte
	err := s.db.QueryRow(
		ctx,
		`SELECT r.payload
		 FROM fused_bucket_mcp_catalogs c
		 JOIN fused_bucket_mcp_catalog_revisions r
		   ON r.id = c.current_id
		  AND r.bucket_id = c.bucket_id
		  AND r.service_id = c.service_id
		  AND r.service_version_id = c.service_version_id
		 WHERE c.bucket_id = $1 AND c.service_id = $2 AND c.service_version_id = $3`,
		scope.BucketID, scope.ServiceID, scope.VersionID,
	).Scan(&raw)
	// No approved revision for this bucket is a normal unsynced state.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	// Propagate database failures rather than masking them as an unsynced bucket.
	if err != nil {
		return nil, err
	}
	var result MCPCatalogSnapshot
	// Reject corrupted stored JSON payloads fail-closed.
	if err = json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	result.BucketID = scope.BucketID
	return &result, nil
}

// ListBucketMCPCatalogs lists all approved bucket-scoped MCP snapshots for one workspace service version.
func (s *postgresStore) ListBucketMCPCatalogs(ctx context.Context, serviceID, versionID uuid.UUID) ([]MCPCatalogSnapshot, error) {
	rows, err := s.db.Query(
		ctx,
		`SELECT c.bucket_id, b.name, r.payload
		 FROM fused_bucket_mcp_catalogs c
		 JOIN fused_buckets b ON b.id = c.bucket_id
		 JOIN fused_bucket_mcp_catalog_revisions r
		   ON r.id = c.current_id
		  AND r.bucket_id = c.bucket_id
		  AND r.service_id = c.service_id
		  AND r.service_version_id = c.service_version_id
		 WHERE c.service_id = $1 AND c.service_version_id = $2
		 ORDER BY b.is_default DESC, b.name ASC`,
		serviceID, versionID,
	)
	// Propagate query errors so callers do not confuse database failures with zero synced buckets.
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []MCPCatalogSnapshot
	for rows.Next() {
		var bucketID uuid.UUID
		var bucketName string
		var raw []byte
		// Abort iteration immediately if row scanning fails.
		if scanErr := rows.Scan(&bucketID, &bucketName, &raw); scanErr != nil {
			return nil, scanErr
		}
		var snap MCPCatalogSnapshot
		// Fail closed if any stored revision payload is corrupt.
		if unmarshalErr := json.Unmarshal(raw, &snap); unmarshalErr != nil {
			return nil, unmarshalErr
		}
		snap.BucketID = bucketID
		snap.BucketName = bucketName
		out = append(out, snap)
	}
	return out, rows.Err()
}

// lockMCPCatalog serializes promotions for one (bucket, service, version) tuple while holding the bucket and workspace version.
func lockMCPCatalog(ctx context.Context, tx pgx.Tx, scope MCPCatalogScope) (*uuid.UUID, error) {
	var serviceID uuid.UUID
	err := tx.QueryRow(
		ctx,
		`SELECT service_id FROM fused_workspace_service_versions WHERE service_id = $1 AND service_version_id = $2 AND status <> 'deprecated' FOR SHARE`,
		scope.ServiceID, scope.VersionID,
	).Scan(&serviceID)
	// An inactive or removed workspace version cannot acquire new bucket catalog state.
	if err != nil {
		return nil, err
	}
	var bucketID uuid.UUID
	err = tx.QueryRow(ctx, `SELECT id FROM fused_buckets WHERE id = $1 FOR SHARE`, scope.BucketID).Scan(&bucketID)
	// A deleted or nonexistent bucket cannot acquire catalog state.
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(
		ctx,
		`INSERT INTO fused_bucket_mcp_catalogs(bucket_id, service_id, service_version_id) VALUES($1, $2, $3) ON CONFLICT DO NOTHING`,
		scope.BucketID, scope.ServiceID, scope.VersionID,
	)
	// Ensure parent head row exists before locking it for update.
	if err != nil {
		return nil, err
	}
	var current *uuid.UUID
	err = tx.QueryRow(
		ctx,
		`SELECT current_id FROM fused_bucket_mcp_catalogs WHERE bucket_id = $1 AND service_id = $2 AND service_version_id = $3 FOR UPDATE`,
		scope.BucketID, scope.ServiceID, scope.VersionID,
	).Scan(&current)
	return current, err
}

// SaveMCPCatalogDraft retains one pending preview per bucket/version and rejects discovery based on a superseded snapshot.
func (s *postgresStore) SaveMCPCatalogDraft(ctx context.Context, scope MCPCatalogScope, draft MCPCatalogDraft) error {
	draft.BucketID = scope.BucketID
	raw, err := json.Marshal(draft)
	// Store only complete, bounded, credential-free server-owned previews.
	if err != nil || len(raw) > mcpcatalog.MaxCatalogBytes+32768 {
		return mcpcatalog.ErrInvalidCatalog
	}
	tx, err := s.db.Begin(ctx)
	// Catalog writes require a transaction to keep preview and head changes atomic.
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	current, err := lockMCPCatalog(ctx, tx, scope)
	// Stop immediately if the workspace service version or bucket is absent.
	if err != nil {
		return err
	}
	// A concurrent promotion invalidates the diff the user would otherwise review.
	if !equalOptionalUUID(current, draft.BaseID) {
		return ErrMCPCatalogConflict
	}
	_, err = tx.Exec(
		ctx,
		`DELETE FROM fused_bucket_mcp_catalog_revisions WHERE bucket_id = $1 AND service_id = $2 AND service_version_id = $3 AND applied_at IS NULL`,
		scope.BucketID, scope.ServiceID, scope.VersionID,
	)
	// Replacing a pending preview must be atomic with removal of its predecessor.
	if err != nil {
		return err
	}
	_, err = tx.Exec(
		ctx,
		`INSERT INTO fused_bucket_mcp_catalog_revisions(id, bucket_id, service_id, service_version_id, base_id, payload, expires_at) VALUES($1, $2, $3, $4, $5, $6, $7)`,
		draft.ID, scope.BucketID, scope.ServiceID, scope.VersionID, draft.BaseID, raw, draft.ExpiresAt,
	)
	// Preview insertion and old-preview cleanup must commit together.
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// readMCPCatalogDraft scopes draft lookup strictly to (id, bucket_id, service_id, service_version_id).
func readMCPCatalogDraft(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, scope MCPCatalogScope, id uuid.UUID) (*MCPCatalogDraft, *time.Time, error) {
	var raw []byte
	var base *uuid.UUID
	var applied *time.Time
	var expires time.Time
	err := db.QueryRow(
		ctx,
		`SELECT payload, base_id, expires_at, applied_at
		 FROM fused_bucket_mcp_catalog_revisions
		 WHERE id = $1 AND bucket_id = $2 AND service_id = $3 AND service_version_id = $4`,
		id, scope.BucketID, scope.ServiceID, scope.VersionID,
	).Scan(&raw, &base, &expires, &applied)
	// Unknown, deleted, or cross-bucket drafts fail closed as conflicts.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, ErrMCPCatalogConflict
	}
	// Surface database errors without masking them.
	if err != nil {
		return nil, nil, err
	}
	var result MCPCatalogDraft
	// Reject corrupt draft payloads fail-closed.
	if err = json.Unmarshal(raw, &result); err != nil {
		return nil, nil, err
	}
	result.BucketID = scope.BucketID
	result.BaseID = base
	result.ExpiresAt = expires
	return &result, applied, nil
}

// GetMCPCatalogDraft loads an unpromoted bucket-scoped preview for authorization and inspection.
func (s *postgresStore) GetMCPCatalogDraft(ctx context.Context, scope MCPCatalogScope, id uuid.UUID) (*MCPCatalogDraft, error) {
	draft, _, err := readMCPCatalogDraft(ctx, s.db, scope, id)
	return draft, err
}

// ApplyMCPCatalogDraft atomically promotes a reviewed preview to the active head for one bucket and service version.
func (s *postgresStore) ApplyMCPCatalogDraft(ctx context.Context, scope MCPCatalogScope, id uuid.UUID) (*MCPCatalogSnapshot, error) {
	tx, err := s.db.Begin(ctx)
	// Catalog writes require a transaction to keep preview and head changes atomic.
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	current, err := lockMCPCatalog(ctx, tx, scope)
	// Abort promotion when the target bucket or workspace version is no longer active.
	if err != nil {
		return nil, err
	}
	draft, applied, err := readMCPCatalogDraft(ctx, tx, scope, id)
	// Promotion requires the locked current revision to prevent concurrent lost updates.
	if err != nil {
		return nil, err
	}
	unchanged, err := validateMCPCatalogPromotion(current, draft, applied)
	// Retries return the already-approved revision; stale or expired drafts never advance the head.
	if err != nil {
		return nil, err
	}
	// An idempotent retry returns the immutable current snapshot without another write.
	if unchanged {
		return &draft.MCPCatalogSnapshot, nil
	}
	_, err = tx.Exec(ctx, `UPDATE fused_bucket_mcp_catalog_revisions SET applied_at = clock_timestamp() WHERE id = $1`, id)
	// Record approval timestamp before advancing the head pointer in the same transaction.
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(
		ctx,
		`UPDATE fused_bucket_mcp_catalogs SET current_id = $4 WHERE bucket_id = $1 AND service_id = $2 AND service_version_id = $3`,
		scope.BucketID, scope.ServiceID, scope.VersionID, id,
	)
	// Head pointer update must succeed alongside the revision receipt.
	if err != nil {
		return nil, err
	}
	// Fail closed if transaction commit fails.
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &draft.MCPCatalogSnapshot, nil
}

// validateMCPCatalogPromotion distinguishes idempotent retries from stale, expired, or rollback attempts.
func validateMCPCatalogPromotion(current *uuid.UUID, draft *MCPCatalogDraft, applied *time.Time) (bool, error) {
	// Only the current approved revision can be replayed without a new write.
	if current != nil && *current == draft.ID && applied != nil {
		return true, nil
	}
	// Every new promotion must still match the reviewed base and its review lifetime.
	if applied != nil || !draft.ExpiresAt.After(time.Now()) || !equalOptionalUUID(current, draft.BaseID) {
		return false, ErrMCPCatalogConflict
	}
	return false, nil
}

// mcpCatalogDelegate forwards bucket-scoped catalog calls directly to durable storage so bucket RBAC is never bypassed by stale cache.
func (s *cachedStore) mcpCatalogDelegate() (MCPCatalogStore, error) {
	delegate, ok := s.Store.(MCPCatalogStore)
	// Test doubles and older store implementations fail closed instead of dropping persistence.
	if !ok {
		return nil, ErrMCPCatalogUnavailable
	}
	return delegate, nil
}

// GetMCPCatalog forwards the exact bucket/version scope to durable storage.
func (s *cachedStore) GetMCPCatalog(ctx context.Context, scope MCPCatalogScope) (*MCPCatalogSnapshot, error) {
	d, err := s.mcpCatalogDelegate()
	// Fail closed when durable MCP catalog storage is unavailable.
	if err != nil {
		return nil, err
	}
	return d.GetMCPCatalog(ctx, scope)
}

// ListBucketMCPCatalogs forwards bucket snapshot listing for a service version to durable storage.
func (s *cachedStore) ListBucketMCPCatalogs(ctx context.Context, serviceID, versionID uuid.UUID) ([]MCPCatalogSnapshot, error) {
	d, err := s.mcpCatalogDelegate()
	// Fail closed when durable MCP catalog storage is unavailable.
	if err != nil {
		return nil, err
	}
	return d.ListBucketMCPCatalogs(ctx, serviceID, versionID)
}

// SaveMCPCatalogDraft forwards previews without caching mutable draft state.
func (s *cachedStore) SaveMCPCatalogDraft(ctx context.Context, scope MCPCatalogScope, draft MCPCatalogDraft) error {
	d, err := s.mcpCatalogDelegate()
	// Fail closed when durable MCP catalog storage is unavailable.
	if err != nil {
		return err
	}
	return d.SaveMCPCatalogDraft(ctx, scope, draft)
}

// GetMCPCatalogDraft loads the authoritative preview reference used for apply authorization.
func (s *cachedStore) GetMCPCatalogDraft(ctx context.Context, scope MCPCatalogScope, id uuid.UUID) (*MCPCatalogDraft, error) {
	d, err := s.mcpCatalogDelegate()
	// Fail closed when durable MCP catalog storage is unavailable.
	if err != nil {
		return nil, err
	}
	return d.GetMCPCatalogDraft(ctx, scope, id)
}

// ApplyMCPCatalogDraft leaves compare-and-swap and idempotency inside the database transaction.
func (s *cachedStore) ApplyMCPCatalogDraft(ctx context.Context, scope MCPCatalogScope, id uuid.UUID) (*MCPCatalogSnapshot, error) {
	d, err := s.mcpCatalogDelegate()
	// Fail closed when durable MCP catalog storage is unavailable.
	if err != nil {
		return nil, err
	}
	return d.ApplyMCPCatalogDraft(ctx, scope, id)
}
