package applifecycle

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Usefused/engine/internal/engine/store"
)

// testService creates a Service backed by a real Postgres pool for integration tests.
func testService(t *testing.T) *Service {
	t.Helper()
	db := testDB(t)
	cleanAppTables(t, db)
	return New(store.NewPostgresStore(db))
}

// testDB connects to an explicitly configured TEST_DATABASE_URL or skips integration tests.
func testDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	connStr := os.Getenv("TEST_DATABASE_URL")
	if connStr == "" {
		t.Skip("TEST_DATABASE_URL is required for destructive lifecycle integration tests")
	}
	parsed, err := url.Parse(connStr)
	if err != nil || !strings.Contains(strings.ToLower(parsed.Path), "test") {
		t.Fatal("TEST_DATABASE_URL must name a dedicated test database")
	}
	pool, err := pgxpool.New(context.Background(), connStr)
	if err != nil {
		t.Fatalf("connect to TEST_DATABASE_URL: %v", err)
	}
	if err := pool.Ping(context.Background()); err != nil {
		pool.Close()
		t.Fatalf("ping TEST_DATABASE_URL: %v", err)
	}
	t.Cleanup(func() { pool.Close() })
	return pool
}

// cleanAppTables empties Capability App lifecycle tables in FK-safe order.
func cleanAppTables(t *testing.T, db *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	for _, q := range []string{
		`DELETE FROM fused_app_tombstones`,
		`DELETE FROM fused_app_capabilities`,
		`DELETE FROM fused_apps`,
		`DELETE FROM fused_app_families`,
	} {
		_, err := db.Exec(ctx, q)
		require.NoError(t, err, "clean table: %s", q)
	}
}

// TestCreateOrGetFamily_Idempotent verifies repeated family creation returns the same family ID.
func TestCreateOrGetFamily_Idempotent(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	svc := testService(t)
	ctx := context.Background()

	accountID := uuid.New()
	params := CreateFamilyParams{
		AccountID:      accountID,
		Kind:           store.AppKindUnifiedApp,
		CanonicalName:  "my-capability-app",
		DisplayName:    "My Capability App",
		TargetLanguage: "typescript",
		OwnerSubjectID: uuid.New(),
	}

	f1, created1, err := svc.CreateOrGetFamily(ctx, params)
	require.NoError(t, err)
	assert.True(t, created1)
	assert.Equal(t, "my-capability-app", f1.CanonicalName)

	f2, created2, err := svc.CreateOrGetFamily(ctx, params)
	require.NoError(t, err)
	assert.False(t, created2)
	assert.Equal(t, f1.AppFamilyID, f2.AppFamilyID)
}

// TestPublishVersion_IdempotentSameSource verifies identical version publishes are no-ops.
func TestPublishVersion_IdempotentSameSource(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	svc := testService(t)
	ctx := context.Background()

	family := createTestFamily(t, svc, ctx, "test-cap", "typescript")
	params := PublishVersionParams{
		AppFamilyID:        family.AppFamilyID,
		AccountID:          family.AccountID,
		AppID:              uuid.New(),
		Kind:               store.AppKindUnifiedApp,
		Version:            "1.0.0",
		ConfigKey:          "unified_app:test-cap:1.0.0",
		SourceHash:         "abc123",
		Selections:         []byte(`[]`),
		ScopeSchemaVersion: 1,
		CreatedBy:          family.OwnerSubjectID,
	}

	r1, err := svc.PublishVersion(ctx, params)
	require.NoError(t, err)
	assert.True(t, r1.Created)
	assert.Equal(t, store.AppStatusActive, r1.App.Status)

	r2, err := svc.PublishVersion(ctx, params)
	require.NoError(t, err)
	assert.False(t, r2.Created)
	assert.True(t, r2.NoOp)
}

// TestPublishVersion_ImmutableVersionFails verifies mutating scope or source for an existing version fails.
func TestPublishVersion_ImmutableVersionFails(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	svc := testService(t)
	ctx := context.Background()

	family := createTestFamily(t, svc, ctx, "immutable-test", "typescript")
	params := PublishVersionParams{
		AppFamilyID:        family.AppFamilyID,
		AccountID:          family.AccountID,
		AppID:              uuid.New(),
		Kind:               store.AppKindUnifiedApp,
		Version:            "1.0.0",
		ConfigKey:          "unified_app:immutable-test:1.0.0",
		SourceHash:         "hash-v1",
		Selections:         []byte(`[{"service":"a"}]`),
		ScopeSchemaVersion: 1,
		CreatedBy:          family.OwnerSubjectID,
	}

	_, err := svc.PublishVersion(ctx, params)
	require.NoError(t, err)

	params.Selections = []byte(`[{"select_all":true}]`)
	_, err = svc.PublishVersion(ctx, params)
	assert.ErrorIs(t, err, ErrAppVersionImmutable)
	params.Selections = []byte(`[{"service":"a"}]`)

	params.SourceHash = "hash-v2-different"
	_, err = svc.PublishVersion(ctx, params)
	assert.ErrorIs(t, err, ErrAppVersionImmutable)
}

// TestDeprecateAndUndeprecate verifies status transitions on an immutable Capability App version.
func TestDeprecateAndUndeprecate(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	svc := testService(t)
	ctx := context.Background()

	family := createTestFamily(t, svc, ctx, "deprecate-test", "typescript")
	app := createTestApp(t, svc, ctx, family, "1.0.0")

	require.NoError(t, svc.Deprecate(ctx, app.AppID, "Use v2.0.0 instead", nil))
	got, err := svc.store.GetApp(ctx, app.AppID)
	require.NoError(t, err)
	assert.Equal(t, store.AppStatusDeprecated, got.Status)
	assert.Equal(t, "Use v2.0.0 instead", got.DeprecationMessage)

	require.NoError(t, svc.Undeprecate(ctx, app.AppID))
	got, err = svc.store.GetApp(ctx, app.AppID)
	require.NoError(t, err)
	assert.Equal(t, store.AppStatusActive, got.Status)
	assert.Empty(t, got.DeprecationMessage)
}

// TestDeactivate_Irreversible verifies deactivation tombstones prevent republishing a retired version.
func TestDeactivate_Irreversible(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	svc := testService(t)
	ctx := context.Background()

	family := createTestFamily(t, svc, ctx, "deactivate-test", "typescript")
	app := createTestApp(t, svc, ctx, family, "1.0.0")

	require.NoError(t, svc.Deactivate(ctx, app.AppID, uuid.New()))
	_, err := svc.store.GetApp(ctx, app.AppID)
	assert.ErrorIs(t, err, store.ErrAppNotFound)

	exists, err := svc.store.(store.Store).AppTombstoneExists(ctx, family.AppFamilyID, "1.0.0")
	require.NoError(t, err)
	assert.True(t, exists)

	_, err = svc.PublishVersion(ctx, PublishVersionParams{
		AppFamilyID:        family.AppFamilyID,
		AccountID:          family.AccountID,
		AppID:              uuid.New(),
		Kind:               store.AppKindUnifiedApp,
		Version:            "1.0.0",
		ConfigKey:          "unified_app:deactivate-test:1.0.0",
		SourceHash:         "new-hash",
		Selections:         []byte(`[]`),
		ScopeSchemaVersion: 1,
		CreatedBy:          family.OwnerSubjectID,
	})
	assert.ErrorIs(t, err, ErrAppTombstoneExists)
}

// createTestFamily seeds a Capability App family for integration tests.
func createTestFamily(t *testing.T, svc *Service, ctx context.Context, name, targetLanguage string) *store.AppFamily {
	t.Helper()
	family, created, err := svc.CreateOrGetFamily(ctx, CreateFamilyParams{
		AccountID:      uuid.New(),
		Kind:           store.AppKindUnifiedApp,
		CanonicalName:  name,
		DisplayName:    name,
		TargetLanguage: targetLanguage,
		OwnerSubjectID: uuid.New(),
	})
	require.NoError(t, err)
	require.True(t, created)
	return family
}

// createTestApp publishes a Capability App version with empty selections for integration tests.
func createTestApp(t *testing.T, svc *Service, ctx context.Context, family *store.AppFamily, version string) store.App {
	t.Helper()
	return createTestAppWithSelections(t, svc, ctx, family, version, []byte("[]"))
}

// createTestAppWithSelections publishes a Capability App version with explicit selection JSON.
func createTestAppWithSelections(t *testing.T, svc *Service, ctx context.Context, family *store.AppFamily, version string, selections []byte) store.App {
	t.Helper()
	result, err := svc.PublishVersion(ctx, PublishVersionParams{
		AppFamilyID:        family.AppFamilyID,
		AccountID:          family.AccountID,
		AppID:              uuid.New(),
		Kind:               family.Kind,
		Version:            version,
		ConfigKey:          "unified_app:" + family.CanonicalName + ":" + version,
		SourceHash:         "src-" + version,
		Selections:         selections,
		ScopeSchemaVersion: 1,
		CreatedBy:          family.OwnerSubjectID,
	})
	require.NoError(t, err)
	require.True(t, result.Created)
	return result.App
}
