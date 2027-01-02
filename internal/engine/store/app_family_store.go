package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

// These arrays are currently exposed by non-paginated GraphQL fields. A hard
// database limit keeps one request from loading an unbounded family history or
// token set while preserving ample room for normal version and token usage.
const appFamilyCollectionLimit = 500

// --- AppFamily CRUD ---

// CreateOrGetAppFamily reserves one live family identity without reviving archived history.
func (s *postgresStore) CreateOrGetAppFamily(ctx context.Context, family AppFamily) (*AppFamily, bool, error) {
	if !family.Kind.Valid() {
		return nil, false, ErrAppKindInvalid
	}
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.app_family.create")
	defer span.End()
	span.SetAttributes(
		attribute.String("app.family_id", family.AppFamilyID.String()),
		attribute.String("app.kind", family.Kind.String()),
	)

	return createOrGetAppFamily(ctx, s.db, family)
}

type appFamilyQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// createOrGetAppFamily is shared by lifecycle reservation and atomic config
// apply. Both operations need identical conflict identity and scan semantics,
// while their callers retain responsibility for transaction ownership.
func createOrGetAppFamily(ctx context.Context, queryer appFamilyQueryer, family AppFamily) (*AppFamily, bool, error) {
	row := queryer.QueryRow(ctx, `
		INSERT INTO fused_app_families AS family
			(app_family_id, account_id, kind, canonical_name, display_name,
			 target_language, owner_subject_id, owner_team_id)
		VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''),
		        NULLIF($7, '00000000-0000-0000-0000-000000000000'::uuid),
		        NULLIF($8, '00000000-0000-0000-0000-000000000000'::uuid))
		ON CONFLICT (account_id, kind, canonical_name) WHERE archived_at IS NULL DO UPDATE
		SET updated_at = family.updated_at
		RETURNING app_family_id, account_id, kind, canonical_name, display_name,
		          COALESCE(target_language, ''),
		          COALESCE(owner_subject_id, '00000000-0000-0000-0000-000000000000'::uuid),
		          COALESCE(owner_team_id, '00000000-0000-0000-0000-000000000000'::uuid),
		          archived_at,
		          COALESCE(archived_by_subject_id, '00000000-0000-0000-0000-000000000000'::uuid),
		          created_at, updated_at, (xmax = 0)
	`, family.AppFamilyID, family.AccountID, family.Kind, family.CanonicalName,
		family.DisplayName, family.TargetLanguage, family.OwnerSubjectID, family.OwnerTeamID)
	var result AppFamily
	var created bool
	err := row.Scan(&result.AppFamilyID, &result.AccountID, &result.Kind,
		&result.CanonicalName, &result.DisplayName, &result.TargetLanguage,
		&result.OwnerSubjectID, &result.OwnerTeamID, &result.ArchivedAt, &result.ArchivedBy, &result.CreatedAt,
		&result.UpdatedAt, &created)
	// Propagate persistence errors instead of synthesizing an unverified family identity.
	if err != nil {
		return nil, false, fmt.Errorf("create or get app family: %w", err)
	}
	return &result, created, nil
}

const appFamilySelect = `
SELECT app_family_id, account_id, kind, canonical_name, display_name,
       COALESCE(target_language, ''),
       COALESCE(owner_subject_id, '00000000-0000-0000-0000-000000000000'::uuid),
       COALESCE(owner_team_id, '00000000-0000-0000-0000-000000000000'::uuid),
	   archived_at,
	   COALESCE(archived_by_subject_id, '00000000-0000-0000-0000-000000000000'::uuid),
       created_at, updated_at
FROM fused_app_families`

// GetAppFamily resolves only a live family so archived identities cannot regain runtime state.
func (s *postgresStore) GetAppFamily(ctx context.Context, appFamilyID uuid.UUID) (*AppFamily, error) {
	row := s.db.QueryRow(ctx, appFamilySelect+` WHERE app_family_id = $1 AND archived_at IS NULL`, appFamilyID)
	f, err := scanAppFamily(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrAppFamilyNotFound
	}
	return f, err
}

// GetAppFamilyByIdentity resolves the one reusable live name and ignores retained archived identities.
func (s *postgresStore) GetAppFamilyByIdentity(ctx context.Context, accountID uuid.UUID, kind, canonicalName string) (*AppFamily, error) {
	row := s.db.QueryRow(ctx, appFamilySelect+`
		WHERE account_id = $1 AND kind = $2 AND canonical_name = $3 AND archived_at IS NULL`,
		accountID, kind, canonicalName)
	f, err := scanAppFamily(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrAppFamilyNotFound
	}
	return f, err
}

// AppFamilyHasHistory reports whether an otherwise-unbound family has any live or retired immutable version identity.
func (s *postgresStore) AppFamilyHasHistory(ctx context.Context, appFamilyID uuid.UUID) (bool, error) {
	var exists bool
	err := s.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM fused_apps WHERE app_family_id = $1
			UNION ALL
			SELECT 1 FROM fused_app_tombstones WHERE app_family_id = $1
		)
	`, appFamilyID).Scan(&exists)
	// Storage failures cannot prove a reservation shell is safe to bind.
	if err != nil {
		return false, fmt.Errorf("check app family history: %w", err)
	}
	return exists, nil
}

// ListAppFamilies returns only live families; historical identities use the archive catalogue instead.
func (s *postgresStore) ListAppFamilies(ctx context.Context, accountID uuid.UUID, kind string, limit, offset int) ([]AppFamily, int, error) {
	rows, err := s.db.Query(ctx, `
		SELECT app_family_id, account_id, kind, canonical_name, display_name,
		       COALESCE(target_language, ''),
		       COALESCE(owner_subject_id, '00000000-0000-0000-0000-000000000000'::uuid),
		       COALESCE(owner_team_id, '00000000-0000-0000-0000-000000000000'::uuid),
		       archived_at,
		       COALESCE(archived_by_subject_id, '00000000-0000-0000-0000-000000000000'::uuid),
		       created_at, updated_at, COUNT(*) OVER()
		FROM fused_app_families
		WHERE account_id = $1 AND archived_at IS NULL AND ($2 = '' OR kind = $2)
		ORDER BY kind, canonical_name
		LIMIT $3 OFFSET $4
	`, accountID, kind, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("list app families: %w", err)
	}
	defer rows.Close()

	var families []AppFamily
	var total int
	for rows.Next() {
		var f AppFamily
		if err := rows.Scan(&f.AppFamilyID, &f.AccountID, &f.Kind, &f.CanonicalName,
			&f.DisplayName, &f.TargetLanguage, &f.OwnerSubjectID, &f.OwnerTeamID,
			&f.ArchivedAt, &f.ArchivedBy, &f.CreatedAt, &f.UpdatedAt, &total); err != nil {
			return nil, 0, fmt.Errorf("scan app family: %w", err)
		}
		families = append(families, f)
	}
	return families, total, rows.Err()
}

// scanAppFamily decodes the complete live-or-historical family projection in one stable column order.
func scanAppFamily(row pgx.Row) (*AppFamily, error) {
	var f AppFamily
	err := row.Scan(&f.AppFamilyID, &f.AccountID, &f.Kind, &f.CanonicalName,
		&f.DisplayName, &f.TargetLanguage, &f.OwnerSubjectID, &f.OwnerTeamID,
		&f.ArchivedAt, &f.ArchivedBy, &f.CreatedAt, &f.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &f, nil
}

// GetAppFamilyQuotaUsage counts runnable Capability App families and reports whether the
// target already occupies capacity in the same bounded SQL statement.
func (s *postgresStore) GetAppFamilyQuotaUsage(ctx context.Context, accountID uuid.UUID, kind, canonicalName string) (AppFamilyQuotaUsage, error) {
	var usage AppFamilyQuotaUsage
	err := s.db.QueryRow(ctx, `
		WITH scoped_families AS (
			SELECT family.canonical_name,
			       EXISTS (
			         SELECT 1
			         FROM fused_apps app
			         WHERE app.app_family_id = family.app_family_id
			           AND app.account_id = family.account_id
			           AND app.status IN ('active', 'deprecated')
			       ) AS invokable
			FROM fused_app_families family
			WHERE family.account_id = $1
			  AND family.archived_at IS NULL
			  AND ($2 = '' OR family.kind = $2)
		)
		SELECT COUNT(*) FILTER (WHERE invokable),
		       COALESCE(BOOL_OR(canonical_name = $3 AND invokable), FALSE)
		FROM scoped_families
	`, accountID, kind, canonicalName).Scan(&usage.CurrentInvokable, &usage.TargetInvokable)
	return usage, err
}

// --- App (version) CRUD ---

func (s *postgresStore) PublishAppVersion(ctx context.Context, app App) (*App, bool, error) {
	if !app.Status.Valid() {
		return nil, false, ErrAppStatusInvalid
	}
	if !app.ExpectedFamilyKind.Valid() {
		return nil, false, ErrAppKindInvalid
	}
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.app.create")
	defer span.End()
	span.SetAttributes(
		attribute.String("app.id", app.AppID.String()),
		attribute.String("app.family_id", app.AppFamilyID.String()),
		attribute.String("app.version", app.Version),
	)

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("publish app: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	persisted, created, err := publishAppVersionTx(ctx, tx, app)
	if err != nil {
		return nil, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, fmt.Errorf("publish app: commit: %w", err)
	}
	return persisted, created, nil
}

// publishAppVersionTx is the single persistence implementation for immutable
// app publication. Standalone lifecycle operations and atomic config apply both
// use it so tombstone, immutability, and capability semantics cannot drift.
func publishAppVersionTx(ctx context.Context, tx pgx.Tx, app App) (*App, bool, error) {
	if err := lockAppFamily(ctx, tx, app); err != nil {
		return nil, false, err
	}
	existing, err := loadVersionForPublish(ctx, tx, app.AppFamilyID, app.Version)
	if err != nil {
		return nil, false, err
	}
	if existing != nil {
		return publishExistingAppVersionTx(ctx, tx, *existing, app)
	}
	return publishNewAppVersionTx(ctx, tx, app)
}

// publishExistingAppVersionTx verifies immutable identity on idempotent re-applies.
func publishExistingAppVersionTx(ctx context.Context, tx pgx.Tx, existing, requested App) (*App, bool, error) {
	// An immutable Capability App version cannot replace its compiled bundle digest or source hash in place.
	if !sameImmutableAppVersion(existing, requested) {
		return nil, false, ErrAppVersionImmutable
	}
	return &existing, false, nil
}

// publishNewAppVersionTx keeps tombstone, version row, and capabilities inside one transaction.
func publishNewAppVersionTx(ctx context.Context, tx pgx.Tx, app App) (*App, bool, error) {
	if err := rejectTombstonedVersion(ctx, tx, app.AppFamilyID, app.Version); err != nil {
		return nil, false, err
	}
	if err := insertApp(ctx, tx, app); err != nil {
		return nil, false, err
	}
	if err := insertAppCapabilities(ctx, tx, app.AppID, app.CapabilityKeys); err != nil {
		return nil, false, err
	}
	return &app, true, nil
}

// sameImmutableAppVersion compares compiled code identity and immutable version metadata.
func sameImmutableAppVersion(existing, requested App) bool {
	// Scalar identity and semantic JSON are checked separately to keep immutable comparison reviewable.
	return sameImmutableAppScalars(existing, requested) &&
		sameJSONDocument(existing.Selections, requested.Selections)
}

// sameImmutableAppScalars pins code bytes, source authority, and scope metadata for one version.
func sameImmutableAppScalars(existing, requested App) bool {
	// The compiler output is version identity even when the caller reuses a source label.
	return sameImmutableCodeScalars(existing, requested) && sameImmutableScopeScalars(existing, requested)
}

// sameImmutableCodeScalars binds exact compiler output to source and generation provenance.
func sameImmutableCodeScalars(existing, requested App) bool {
	return existing.SourceHash == requested.SourceHash && existing.BundleDigest == requested.BundleDigest &&
		existing.ConfigKey == requested.ConfigKey && existing.GeneratorVersion == requested.GeneratorVersion
}

// sameImmutableScopeScalars keeps capability hash and schema version immutable per version.
func sameImmutableScopeScalars(existing, requested App) bool {
	return existing.CapabilityHash == requested.CapabilityHash &&
		existing.ScopeSchemaVersion == requested.ScopeSchemaVersion
}

// sameJSONDocument compares semantic JSON so formatting changes cannot mutate immutable app identity.
func sameJSONDocument(existing, requested []byte) bool {
	var existingValue, requestedValue any
	if json.Unmarshal(existing, &existingValue) != nil || json.Unmarshal(requested, &requestedValue) != nil {
		return false
	}
	return reflect.DeepEqual(existingValue, requestedValue)
}

func insertAppCapabilities(ctx context.Context, tx pgx.Tx, appID uuid.UUID, capabilityKeys []string) error {
	if len(capabilityKeys) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO fused_app_capabilities (app_id, capability_key)
		SELECT $1, capability_key
		FROM unnest($2::text[]) AS capability_key
		ON CONFLICT (app_id, capability_key) DO NOTHING
	`, appID, capabilityKeys)
	if err != nil {
		return fmt.Errorf("publish app: insert capabilities: %w", err)
	}
	return nil
}

// lockAppFamily serializes publication against family deletion and rejects archived identities.
func lockAppFamily(ctx context.Context, tx pgx.Tx, app App) error {
	var found uuid.UUID
	var kind AppKind
	err := tx.QueryRow(ctx, `
		SELECT app_family_id, kind FROM fused_app_families
		WHERE app_family_id = $1 AND account_id = $2 AND archived_at IS NULL
		FOR UPDATE
	`, app.AppFamilyID, app.AccountID).Scan(&found, &kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAppFamilyNotFound
	}
	if err != nil {
		return fmt.Errorf("publish app: lock family: %w", err)
	}
	if kind != app.ExpectedFamilyKind {
		return ErrAppFamilyKindMismatch
	}
	return nil
}

func loadVersionForPublish(ctx context.Context, tx pgx.Tx, familyID uuid.UUID, version string) (*App, error) {
	app, err := scanApp(tx.QueryRow(ctx, appSelect+`
		WHERE a.app_family_id = $1 AND a.version = $2
		FOR UPDATE`, familyID, version))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("publish app: load version: %w", err)
	}
	return app, nil
}

func rejectTombstonedVersion(ctx context.Context, tx pgx.Tx, familyID uuid.UUID, version string) error {
	var exists bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM fused_app_tombstones
			WHERE app_family_id = $1 AND version = $2
		)
	`, familyID, version).Scan(&exists)
	if err != nil {
		return fmt.Errorf("publish app: check tombstone: %w", err)
	}
	if exists {
		return ErrAppTombstoneExists
	}
	return nil
}

// insertApp writes the immutable compiled Capability App version row in one publication transaction.
func insertApp(ctx context.Context, tx pgx.Tx, app App) error {
	selections := app.Selections
	// Default absent legacy selections to an empty JSON array to satisfy the NOT NULL column constraint.
	if len(selections) == 0 {
		selections = json.RawMessage(`[]`)
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO fused_apps
			(app_id, app_family_id, account_id, version, config_key,
			 source_hash, bundle_digest, capability_hash, scope_schema_version, selections,
			 generator_version, status, created_by, activated_at)
		VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''), $8, $9, $10,
		        NULLIF($11, ''), $12,
		        NULLIF($13, '00000000-0000-0000-0000-000000000000'::uuid),
		        CASE WHEN $12 = 'active' THEN NOW() ELSE NULL END)
	`, app.AppID, app.AppFamilyID, app.AccountID, app.Version, app.ConfigKey,
		app.SourceHash, app.BundleDigest, app.CapabilityHash, app.ScopeSchemaVersion, selections,
		app.GeneratorVersion, app.Status, app.CreatedBy)
	if err != nil {
		return fmt.Errorf("publish app: insert: %w", err)
	}
	return nil
}

const appSelect = `
SELECT a.app_id, a.app_family_id, a.account_id, a.version, a.config_key,
       a.source_hash, COALESCE(a.bundle_digest, ''), a.capability_hash, a.scope_schema_version, a.selections,
       COALESCE(a.generator_version, ''), a.status,
       COALESCE(a.deprecation_message, ''), a.planned_deactivation_at,
       COALESCE(a.created_by, '00000000-0000-0000-0000-000000000000'::uuid),
       a.created_at, a.activated_at
FROM fused_apps a`

func (s *postgresStore) GetApp(ctx context.Context, appID uuid.UUID) (*App, error) {
	row := s.db.QueryRow(ctx, appSelect+` WHERE a.app_id = $1`, appID)
	app, err := scanApp(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrAppNotFound
	}
	return app, err
}

func (s *postgresStore) GetAppByFamilyAndVersion(ctx context.Context, appFamilyID uuid.UUID, version string) (*App, error) {
	row := s.db.QueryRow(ctx, appSelect+`
		WHERE a.app_family_id = $1 AND a.version = $2`, appFamilyID, version)
	app, err := scanApp(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrAppNotFound
	}
	return app, err
}

func (s *postgresStore) ListApps(ctx context.Context, appFamilyID uuid.UUID) ([]App, error) {
	rows, err := s.db.Query(ctx, appSelect+`
		WHERE a.app_family_id = $1
		ORDER BY a.created_at DESC
		LIMIT $2`, appFamilyID, appFamilyCollectionLimit)
	if err != nil {
		return nil, fmt.Errorf("list apps: %w", err)
	}
	defer rows.Close()

	var apps []App
	for rows.Next() {
		a, err := scanApp(rows)
		if err != nil {
			return nil, fmt.Errorf("scan app: %w", err)
		}
		apps = append(apps, *a)
	}
	return apps, rows.Err()
}

// scanApp maps the stable query column order into one immutable Capability App publication value.
func scanApp(row pgx.Row) (*App, error) {
	var a App
	var depMsg string
	err := row.Scan(&a.AppID, &a.AppFamilyID, &a.AccountID, &a.Version, &a.ConfigKey,
		&a.SourceHash, &a.BundleDigest, &a.CapabilityHash, &a.ScopeSchemaVersion, &a.Selections,
		&a.GeneratorVersion, &a.Status, &depMsg, &a.PlannedDeactivationAt,
		&a.CreatedBy, &a.CreatedAt, &a.ActivatedAt)
	if err != nil {
		return nil, err
	}
	if depMsg != "" {
		a.DeprecationMessage = depMsg
	}
	return &a, nil
}

// --- App lifecycle: deprecation, undeprecation, deactivation ---

func (s *postgresStore) DeprecateApp(ctx context.Context, appID uuid.UUID, message string, plannedDeactivationAt *time.Time) error {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.app.deprecate")
	defer span.End()
	span.SetAttributes(attribute.String("app.id", appID.String()))

	tag, err := s.db.Exec(ctx, `
		UPDATE fused_apps
		SET status = 'deprecated',
		    deprecation_message = $2,
		    deprecated_at = NOW(),
		    planned_deactivation_at = $3
		WHERE app_id = $1 AND status IN ('active', 'deprecated')
	`, appID, message, plannedDeactivationAt)
	if err != nil {
		return fmt.Errorf("deprecate app: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrAppNotFound
	}
	return nil
}

func (s *postgresStore) UndeprecateApp(ctx context.Context, appID uuid.UUID) error {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.app.undeprecate")
	defer span.End()
	span.SetAttributes(attribute.String("app.id", appID.String()))

	tag, err := s.db.Exec(ctx, `
		UPDATE fused_apps
		SET status = 'active',
		    deprecation_message = NULL,
		    deprecated_at = NULL,
		    planned_deactivation_at = NULL
		WHERE app_id = $1 AND status = 'deprecated'
	`, appID)
	if err != nil {
		return fmt.Errorf("undeprecate app: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrAppNotFound
	}
	return nil
}

func (s *postgresStore) DeactivateAppVersion(ctx context.Context, appID, deactivatedBy uuid.UUID) error {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.app.deactivate")
	defer span.End()
	span.SetAttributes(attribute.String("app.id", appID.String()))

	// Tombstone, config-state removal, and scope deletion share one statement so
	// a failed destructive action cannot leave an executable app half-deactivated.
	var deletedID uuid.UUID
	err := s.db.QueryRow(ctx, `
		WITH selected AS (
			SELECT app_id, app_family_id, account_id, version, source_hash, config_key
			FROM fused_apps
			WHERE app_id = $1 AND status IN ('active', 'deprecated')
			FOR UPDATE
		), tombstoned AS (
			INSERT INTO fused_app_tombstones
				(app_id, app_family_id, account_id, version, source_hash, deactivated_by)
			SELECT app_id, app_family_id, account_id, version, source_hash,
			       NULLIF($2, '00000000-0000-0000-0000-000000000000'::uuid)
			FROM selected
			ON CONFLICT (app_family_id, version) DO NOTHING
			RETURNING app_id
		), removed_config AS (
			DELETE FROM fused_config_states state
			USING selected, tombstoned
			WHERE state.config_key = selected.config_key
			  AND tombstoned.app_id = selected.app_id
		), removed_app AS (
			DELETE FROM fused_apps app
			USING tombstoned
			WHERE app.app_id = tombstoned.app_id
			RETURNING app.app_id
		)
		SELECT app_id FROM removed_app
	`, appID, deactivatedBy).Scan(&deletedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAppNotFound
	}
	if err != nil {
		return fmt.Errorf("deactivate app: %w", err)
	}
	return nil
}

func (s *postgresStore) AppTombstoneExists(ctx context.Context, appFamilyID uuid.UUID, version string) (bool, error) {
	var exists bool
	err := s.db.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM fused_app_tombstones
			WHERE app_family_id = $1 AND version = $2
		)
	`, appFamilyID, version).Scan(&exists)
	return exists, err
}
