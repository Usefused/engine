package store

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestGetAppFamilyQuotaUsage verifies quota usage follows executable
// Capability App versions rather than retained versionless family identities.
func TestGetAppFamilyQuotaUsage(t *testing.T) {
	databaseURL := os.Getenv("DATABASE_URL")
	// Integration writes require an explicitly selected PostgreSQL database.
	if databaseURL == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	pool := isolatedBootstrapPool(t, ctx, databaseURL)
	t.Cleanup(pool.Close)
	repository := NewPostgresStore(pool)
	accountID, otherAccountID := uuid.New(), uuid.New()
	teamID := seedAppOwnerTeam(t, ctx, pool)
	activeFamilyID, deprecatedFamilyID := uuid.New(), uuid.New()
	retainedFamilyID, otherFamilyID := uuid.New(), uuid.New()
	activeAppID, activeSiblingAppID, deprecatedAppID, otherAppID := uuid.New(), uuid.New(), uuid.New(), uuid.New()

	_, err := pool.Exec(ctx, `
		INSERT INTO fused_app_families
			(app_family_id, account_id, kind, canonical_name, display_name, target_language, owner_team_id)
		VALUES
			($1, $5, 'unified_app', 'active-cap', 'Active Cap', 'typescript', $7),
			($2, $5, 'unified_app', 'deprecated-cap', 'Deprecated Cap', 'typescript', $7),
			($3, $5, 'unified_app', 'retained-cap', 'Retained Cap', 'typescript', $7),
			($4, $6, 'unified_app', 'other-cap', 'Other Cap', 'typescript', $7)
	`, activeFamilyID, deprecatedFamilyID, retainedFamilyID, otherFamilyID, accountID, otherAccountID, teamID)
	// Family fixtures must exist before their exact version rows can satisfy the composite foreign key.
	if err != nil {
		t.Fatalf("seed app families: %v", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO fused_apps
			(app_id, app_family_id, account_id, version, config_key, status)
		VALUES
			($1, $5, $8, '1.0.0', $10, 'active'),
			($2, $5, $8, '2.0.0', $11, 'deprecated'),
			($3, $6, $8, '1.0.0', $12, 'deprecated'),
			($4, $7, $9, '1.0.0', $13, 'active')
	`, activeAppID, activeSiblingAppID, deprecatedAppID, otherAppID,
		activeFamilyID, deprecatedFamilyID, otherFamilyID,
		accountID, otherAccountID,
		"unified_app:active:"+activeAppID.String(), "unified_app:active-sibling:"+activeSiblingAppID.String(),
		"unified_app:deprecated:"+deprecatedAppID.String(), "unified_app:other:"+otherAppID.String())
	// Active and deprecated states both count as invokable quota units.
	if err != nil {
		t.Fatalf("seed app versions: %v", err)
	}

	assertAppFamilyQuotaUsage(t, ctx, repository, accountID, AppKindUnifiedApp.String(), "active-cap", 2, true)
	assertAppFamilyQuotaUsage(t, ctx, repository, accountID, AppKindUnifiedApp.String(), "retained-cap", 2, false)
	assertAppFamilyQuotaUsage(t, ctx, repository, accountID, "", "active-cap", 2, true)
	assertAppFamilyQuotaUsage(t, ctx, repository, otherAccountID, AppKindUnifiedApp.String(), "other-cap", 1, true)

	// Removing one exact version cannot free a family while a runnable sibling remains.
	if err := repository.DeactivateAppVersion(ctx, activeAppID, uuid.Nil); err != nil {
		t.Fatalf("deactivate active version: %v", err)
	}
	assertAppFamilyQuotaUsage(t, ctx, repository, accountID, AppKindUnifiedApp.String(), "active-cap", 2, true)
	// Removing the last runnable sibling frees only that family's single quota unit.
	if err := repository.DeactivateAppVersion(ctx, activeSiblingAppID, uuid.Nil); err != nil {
		t.Fatalf("deactivate active sibling: %v", err)
	}
	assertAppFamilyQuotaUsage(t, ctx, repository, accountID, AppKindUnifiedApp.String(), "active-cap", 1, false)
	// The remaining deprecated family stays invokable until its final version is hard-deactivated.
	if err := repository.DeactivateAppVersion(ctx, deprecatedAppID, uuid.Nil); err != nil {
		t.Fatalf("deactivate deprecated version: %v", err)
	}
	assertAppFamilyQuotaUsage(t, ctx, repository, accountID, AppKindUnifiedApp.String(), "active-cap", 0, false)
}

// seedExecutionQuotaFamily adds one ready Capability App family and active version for shared store tests.
func seedExecutionQuotaFamily(t *testing.T, ctx context.Context, pool *pgxpool.Pool, accountID, teamID, familyID, appID uuid.UUID) {
	t.Helper()
	if _, err := pool.Exec(ctx, `INSERT INTO fused_app_families(app_family_id,account_id,kind,canonical_name,display_name,target_language,owner_team_id) VALUES ($1,$2,'unified_app','authored-execute','Authored Execute','typescript',$3)`, familyID, accountID, teamID); err != nil {
		t.Fatalf("seed execution family: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO fused_apps(app_id,app_family_id,account_id,version,config_key,status) VALUES ($1,$2,$3,'1.0.0','unified_app:authored-execute:1.0.0','active')`, appID, familyID, accountID); err != nil {
		t.Fatalf("seed execution version: %v", err)
	}
}

// assertAppFamilyQuotaUsage keeps count and target assertions uniform across account projections.
func assertAppFamilyQuotaUsage(t *testing.T, ctx context.Context, repository Store, accountID uuid.UUID, kind, canonicalName string, wantCurrent int, wantTarget bool) {
	t.Helper()
	got, err := repository.GetAppFamilyQuotaUsage(ctx, accountID, kind, canonicalName)
	// A count failure invalidates the entitlement result and must fail the fixture immediately.
	if err != nil {
		t.Fatalf("GetAppFamilyQuotaUsage(%q, %q): %v", kind, canonicalName, err)
	}
	// Exact counts prove retained and non-runnable rows never leak into the quota projection.
	if got.CurrentInvokable != wantCurrent || got.TargetInvokable != wantTarget {
		t.Fatalf("GetAppFamilyQuotaUsage(%q, %q) = %#v, want current=%d target=%t", kind, canonicalName, got, wantCurrent, wantTarget)
	}
}
