package store

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/google/uuid"
)

// TestNormalizeAppFamilyCatalogueView keeps Capability App catalogue views fail-closed against retired kinds.
func TestNormalizeAppFamilyCatalogueView(t *testing.T) {
	for _, view := range []string{"", "unified_app"} {
		// Supported v1 catalogue views must round-trip cleanly.
		if normalized, ok := normalizeAppFamilyCatalogueView(view); !ok || normalized != view {
			t.Fatalf("normalizeAppFamilyCatalogueView(%q) = %q, %t", view, normalized, ok)
		}
	}
	// Retired legacy kinds must fail closed instead of broadening to the full catalogue.
	for _, retired := range []string{"sdk", "mcp", "api", "webhook"} {
		if _, ok := normalizeAppFamilyCatalogueView(retired); ok {
			t.Fatalf("%q unexpectedly accepted as an app catalogue view", retired)
		}
	}
}

// TestAppFamilyCataloguePostgres verifies grouping, authorization, and version-view continuity on PostgreSQL.
func TestAppFamilyCataloguePostgres(t *testing.T) {
	fixture := newCapabilityAppFamilyFixture(t)
	accountID, ownerID := fixture.accountID, fixture.ownerTeam
	// Family display metadata stays stable across all immutable versions.
	if _, err := fixture.pool.Exec(fixture.ctx, `UPDATE fused_app_families SET display_name='Alpha:Tools', canonical_name='alpha:tools', target_language='typescript' WHERE app_family_id=$1`, fixture.familyID); err != nil {
		t.Fatal(err)
	}
	var latestAppID uuid.UUID
	for i := 2; i <= 102; i++ {
		appID := uuid.New()
		// Retain the final inserted identity so the deterministic latest projection can be asserted directly.
		if i == 102 {
			latestAppID = appID
		}
		if _, err := fixture.pool.Exec(fixture.ctx, `INSERT INTO fused_apps(app_id,app_family_id,account_id,version,config_key,source_hash,status,created_at) VALUES ($1,$2,$3,$4,$5,'catalogue-test','active',NOW() + ($6 * INTERVAL '1 second'))`, appID, fixture.familyID, accountID, strconv.Itoa(i), "catalogue:"+uuid.NewString(), i); err != nil {
			t.Fatal(err)
		}
	}
	for _, extra := range []struct {
		account uuid.UUID
		name    string
	}{{accountID, "beta"}, {uuid.New(), "foreign"}} {
		id := uuid.New()
		// Extra families exercise account filtering and retention of versionless families.
		if _, err := fixture.pool.Exec(fixture.ctx, `INSERT INTO fused_app_families(app_family_id,account_id,kind,canonical_name,display_name,owner_team_id,target_language) VALUES ($1,$2,'unified_app',$3,$3,$4,'typescript')`, id, extra.account, extra.name, ownerID); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = fixture.pool.Exec(context.Background(), `DELETE FROM fused_app_families WHERE app_family_id=$1`, id)
		})
	}
	all := accesscontrol.AuthorizedScope{All: true}
	items, total, err := fixture.repository.ListAuthorizedAppFamilies(fixture.ctx, accountID, all, "unified_app", "", false, 1, 0)
	// Version counts must be aggregated before LIMIT, with foreign accounts excluded from totals.
	if err != nil || total != 2 || len(items) != 1 || items[0].Name != "Alpha:Tools" || items[0].VersionCount != 102 {
		t.Fatalf("first page: %#v, total %d, error %v", items, total, err)
	}
	// Latest metadata is the newest immutable publication and supplies catalogue navigation identity.
	if items[0].LatestAppID != latestAppID || items[0].LatestVersion != "102" || items[0].LatestStatus != AppStatusActive || items[0].LatestCreatedAt == nil {
		t.Fatalf("latest version: %#v", items[0])
	}
	// Publishing a newer version must advance catalogue freshness even without a family metadata write.
	if !items[0].UpdatedAt.Equal(*items[0].LatestCreatedAt) {
		t.Fatalf("publication update: %#v", items[0])
	}
	familyUpdatedAt := items[0].LatestCreatedAt.Add(time.Hour)
	if _, err := fixture.pool.Exec(fixture.ctx, `UPDATE fused_app_families SET updated_at=$2 WHERE app_family_id=$1`, fixture.familyID, familyUpdatedAt); err != nil {
		t.Fatal(err)
	}
	updated, _, err := fixture.repository.ListAuthorizedAppFamilies(fixture.ctx, accountID, all, "unified_app", "Alpha:", false, 1, 0)
	// The projection must expose the persisted update without changing latest-version identity.
	if err != nil || len(updated) != 1 || !updated[0].UpdatedAt.Equal(familyUpdatedAt) || updated[0].LatestAppID != latestAppID {
		t.Fatalf("family update: %#v, error %v", updated, err)
	}
	items, total, err = fixture.repository.ListAuthorizedAppFamilies(fixture.ctx, accountID, all, "unified_app", "", false, 1, 1)
	// Family pagination must include retained identities with zero live versions.
	if err != nil || total != 2 || len(items) != 1 || items[0].Name != "beta" || items[0].VersionCount != 0 {
		t.Fatalf("second page: %#v, total %d, error %v", items, total, err)
	}
	if items[0].UpdatedAt.IsZero() {
		t.Fatal("versionless family has no update timestamp")
	}
	scoped := accesscontrol.AuthorizedScope{IDs: []uuid.UUID{fixture.familyID}}
	items, total, err = fixture.repository.ListAuthorizedAppFamilies(fixture.ctx, accountID, scoped, "unified_app", "", false, 20, 0)
	// ACL filtering must occur before counts and pagination.
	if err != nil || total != 1 || len(items) != 1 || items[0].AppFamilyID != fixture.familyID {
		t.Fatalf("authorized page: %#v, total %d, error %v", items, total, err)
	}
	items, total, err = fixture.repository.ListAuthorizedAppFamilies(fixture.ctx, accountID, accesscontrol.AuthorizedScope{}, "unified_app", "", false, 20, 0)
	// An actor without app.read grants receives neither rows nor hidden application counts.
	if err != nil || total != 0 || len(items) != 0 {
		t.Fatalf("denied scope: %#v, total %d, error %v", items, total, err)
	}
	versions, total, err := fixture.repository.ListAuthorizedAppsByAccount(fixture.ctx, accountID, all, "unified_app", "", "", 100, 0)
	if err != nil || total != 102 || len(versions) != 100 {
		t.Fatalf("version list: count %d, total %d, error %v", len(versions), total, err)
	}
	siblings, err := fixture.repository.ListAuthorizedAppsByFamily(fixture.ctx, accountID, fixture.familyID, all)
	if err != nil || len(siblings) != 102 {
		t.Fatalf("version selector: count %d, error %v", len(siblings), err)
	}
}

// TestAppFamilyCatalogueRecency verifies newest-first ordering independently of display names and page boundaries.
func TestAppFamilyCatalogueRecency(t *testing.T) {
	fixture := newCapabilityAppFamilyFixture(t)
	accountID, ownerID := fixture.accountID, fixture.ownerTeam
	_, err := fixture.pool.Exec(fixture.ctx, `UPDATE fused_app_families SET display_name='Alpha:Tools', canonical_name='alpha:tools' WHERE app_family_id=$1`, fixture.familyID)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	_, err = fixture.pool.Exec(fixture.ctx, `INSERT INTO fused_app_families(app_family_id,account_id,kind,canonical_name,display_name,owner_team_id,target_language) VALUES ($1,$2,'unified_app','beta','beta',$3,'typescript')`, id, accountID, ownerID)
	if err != nil {
		t.Fatal(err)
	}
	assertCatalogueRecency(t, fixture, accountID, "unified_app", time.Now().Add(time.Hour))
}

// assertCatalogueRecency makes alphabetical and recency order disagree, then verifies pagination and tied timestamps.
func assertCatalogueRecency(t *testing.T, fixture capabilityAppFamilyFixture, accountID uuid.UUID, view string, newest time.Time) {
	t.Helper()
	_, err := fixture.pool.Exec(fixture.ctx, `UPDATE fused_app_families SET updated_at=$2 WHERE account_id=$1 AND canonical_name='beta'`, accountID, newest)
	// A family without versions must still move first when its metadata is newer.
	if err != nil {
		t.Fatal(err)
	}
	scope := accesscontrol.AuthorizedScope{All: true}
	for offset, name := range []string{"beta", "Alpha:Tools"} {
		items, total, err := fixture.repository.ListAuthorizedAppFamilies(fixture.ctx, accountID, scope, view, "", false, 1, offset)
		// Sorting must happen before LIMIT/OFFSET, not independently within each UI page.
		if err != nil || total != 2 || len(items) != 1 || items[0].Name != name {
			t.Fatalf("offset %d: items=%+v total=%d err=%v", offset, items, total, err)
		}
	}
	_, err = fixture.pool.Exec(fixture.ctx, `UPDATE fused_app_families SET updated_at=$2 WHERE app_family_id=$1`, fixture.familyID, newest)
	// Equal timestamps must not cause families to repeat or disappear between pages.
	if err != nil {
		t.Fatal(err)
	}
	assertCatalogueTiedOrder(t, fixture, accountID, view)
}

// assertCatalogueTiedOrder requires deterministic pagination even when all timestamp keys match.
func assertCatalogueTiedOrder(t *testing.T, fixture capabilityAppFamilyFixture, accountID uuid.UUID, view string) {
	t.Helper()
	items, _, err := fixture.repository.ListAuthorizedAppFamilies(fixture.ctx, accountID, accesscontrol.AuthorizedScope{All: true}, view, "", false, 2, 0)
	// UUID descending is the deterministic secondary order used by PostgreSQL.
	if err != nil || len(items) != 2 || items[0].AppFamilyID.String() <= items[1].AppFamilyID.String() {
		t.Fatalf("unstable tied order: items=%+v err=%v", items, err)
	}
}
