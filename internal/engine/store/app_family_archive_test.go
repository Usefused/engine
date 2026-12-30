package store

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// capabilityAppFamilyFixture holds an isolated PostgreSQL schema seeded with one Capability App family and active version.
type capabilityAppFamilyFixture struct {
	ctx        context.Context
	pool       *pgxpool.Pool
	repository *postgresStore
	accountID  uuid.UUID
	ownerTeam  uuid.UUID
	familyID   uuid.UUID
	appID      uuid.UUID
}

// newCapabilityAppFamilyFixture creates an isolated database schema with a seeded Capability App family for lifecycle tests.
func newCapabilityAppFamilyFixture(t *testing.T) capabilityAppFamilyFixture {
	t.Helper()
	databaseURL := os.Getenv("DATABASE_URL")
	// Skip PostgreSQL lifecycle tests when no local test database is configured.
	if databaseURL == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	pool := isolatedBootstrapPool(t, ctx, databaseURL)
	t.Cleanup(pool.Close)
	repository := NewPostgresStore(pool).(*postgresStore)
	accountID := uuid.New()
	ownerTeam := seedAppOwnerTeam(t, ctx, pool)
	familyID, appID := uuid.New(), uuid.New()
	_, err := pool.Exec(ctx, `
		INSERT INTO fused_app_families
			(app_family_id, account_id, kind, canonical_name, display_name, target_language, owner_team_id)
		VALUES ($1, $2, 'unified_app', 'fixture-app', 'Fixture App', 'typescript', $3)
	`, familyID, accountID, ownerTeam)
	// Abort fixture setup immediately if family seeding fails.
	if err != nil {
		t.Fatalf("seed capability app family: %v", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO fused_apps
			(app_id, app_family_id, account_id, version, config_key, source_hash, status)
		VALUES ($1, $2, $3, '1.0.0', $4, 'fixture-source', 'active')
	`, appID, familyID, accountID, "unified_app:fixture-app:"+appID.String())
	// Abort fixture setup immediately if initial version seeding fails.
	if err != nil {
		t.Fatalf("seed capability app version: %v", err)
	}
	return capabilityAppFamilyFixture{
		ctx:        ctx,
		pool:       pool,
		repository: repository,
		accountID:  accountID,
		ownerTeam:  ownerTeam,
		familyID:   familyID,
		appID:      appID,
	}
}

// TestArchiveAppFamilyReleasesNameAndRetainsCatalogueHistory verifies the delete/archive identity split on PostgreSQL.
func TestArchiveAppFamilyReleasesNameAndRetainsCatalogueHistory(t *testing.T) {
	fixture := newCapabilityAppFamilyFixture(t)
	accountID, ownerTeamID := fixture.accountID, fixture.ownerTeam
	name := "reusable-" + uuid.NewString()
	original, created, err := fixture.repository.CreateOrGetAppFamily(fixture.ctx, AppFamily{
		AppFamilyID: uuid.New(), AccountID: accountID, Kind: AppKindUnifiedApp,
		CanonicalName: name, DisplayName: name, TargetLanguage: "typescript", OwnerTeamID: ownerTeamID,
	})
	// The test requires a fresh family so name reuse cannot pass through idempotency.
	if err != nil || !created {
		t.Fatalf("create original family: created=%t family=%#v err=%v", created, original, err)
	}
	appID := uuid.New()
	// A real deactivation supplies the tombstone that family deletion must preserve.
	if _, err := fixture.pool.Exec(fixture.ctx, `
		INSERT INTO fused_apps (app_id, app_family_id, account_id, version, config_key, source_hash, status)
		VALUES ($1, $2, $3, '1.0.0', $4, 'archive-test', 'active')
		`, appID, original.AppFamilyID, accountID, "unified_app:archive:"+uuid.NewString()); err != nil {
		t.Fatalf("create original app version: %v", err)
	}
	// Exact-version cleanup must complete before the family archive can proceed.
	if err := fixture.repository.DeactivateAppVersion(fixture.ctx, appID, uuid.Nil); err != nil {
		t.Fatalf("deactivate original app version: %v", err)
	}
	// A resource-scoped manager grant must be removed rather than inherited by the replacement family.
	if _, err := fixture.pool.Exec(fixture.ctx, `
		INSERT INTO fused_role_bindings (subject_type, subject_id, role_id, resource_type, resource_id)
		SELECT 'team', $1, role.id, 'app', $2 FROM fused_roles role WHERE role.slug = $3
		`, ownerTeamID, original.AppFamilyID, accesscontrol.RoleAppManager); err != nil {
		t.Fatalf("create family grant: %v", err)
	}
	// The mutation should atomically clean role bindings and retain historical tombstones.
	if err := fixture.repository.ArchiveAppFamily(fixture.ctx, accountID, original.AppFamilyID); err != nil {
		t.Fatalf("archive family: %v", err)
	}
	var roleBindings, tombstones int
	// One query checks the complete post-archive persistence boundary.
	if err := fixture.pool.QueryRow(fixture.ctx, `
		SELECT
			(SELECT COUNT(*) FROM fused_role_bindings WHERE resource_type = 'app' AND resource_id = $1),
			(SELECT COUNT(*) FROM fused_app_tombstones WHERE app_family_id = $1)
	`, original.AppFamilyID).Scan(&roleBindings, &tombstones); err != nil {
		t.Fatalf("inspect archived family state: %v", err)
	}
	// Archiving removes every authorization binding while retaining deactivation tombstones.
	if roleBindings != 0 || tombstones != 1 {
		t.Fatalf("archive cleanup role_bindings=%d tombstones=%d", roleBindings, tombstones)
	}
	// Operational lookups must not revive a retained historical family.
	if _, err := fixture.repository.GetAppFamily(fixture.ctx, original.AppFamilyID); !errors.Is(err, ErrAppFamilyNotFound) {
		t.Fatalf("archived family lookup error = %v", err)
	}
	replacement, created, err := fixture.repository.CreateOrGetAppFamily(fixture.ctx, AppFamily{
		AppFamilyID: uuid.New(), AccountID: accountID, Kind: AppKindUnifiedApp,
		CanonicalName: name, DisplayName: name, TargetLanguage: "typescript", OwnerTeamID: ownerTeamID,
	})
	// Reuse must allocate a new authorization boundary rather than reviving the archived UUID.
	if err != nil || !created || replacement.AppFamilyID == original.AppFamilyID {
		t.Fatalf("reuse family name: created=%t family=%#v err=%v", created, replacement, err)
	}
	all := accesscontrol.AuthorizedScope{All: true}
	archived, total, err := fixture.repository.ListAuthorizedAppFamilies(fixture.ctx, accountID, all, "unified_app", name, true, 20, 0)
	// Archive discovery must return only the retained old identity with its deletion timestamp.
	if err != nil || total != 1 || len(archived) != 1 || archived[0].AppFamilyID != original.AppFamilyID || archived[0].ArchivedAt == nil {
		t.Fatalf("archive catalogue: items=%#v total=%d err=%v", archived, total, err)
	}
	live, total, err := fixture.repository.ListAuthorizedAppFamilies(fixture.ctx, accountID, all, "unified_app", name, false, 20, 0)
	// Live discovery must resolve the replacement name without exposing the archived collision.
	if err != nil || total != 1 || len(live) != 1 || live[0].AppFamilyID != replacement.AppFamilyID {
		t.Fatalf("live catalogue: items=%#v total=%d err=%v", live, total, err)
	}
}

// TestArchiveAppFamilyRejectsLiveVersions ensures the final logical delete cannot bypass exact-version cleanup.
func TestArchiveAppFamilyRejectsLiveVersions(t *testing.T) {
	fixture := newCapabilityAppFamilyFixture(t)
	// Family deletion must direct callers back through exact-version deactivation.
	if err := fixture.repository.ArchiveAppFamily(fixture.ctx, fixture.accountID, fixture.familyID); !errors.Is(err, ErrAppFamilyNotEmpty) {
		t.Fatalf("archive populated family error = %v", err)
	}
}
