package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/shared/db"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
)

// TestAppSDKArtifactsStoreAndPromotionGate exercises CRUD, lease pagination, and promotion readiness checks in PostgreSQL.
func TestAppSDKArtifactsStoreAndPromotionGate(t *testing.T) {
	databaseURL := os.Getenv("DATABASE_URL")
	// Real Postgres is required to validate CHECK constraints, composite FKs, and atomic promotion guards.
	if databaseURL == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	pool, err := db.InitEnginePostgres(ctx, databaseURL)
	if err != nil {
		t.Fatalf("initialize Engine database: %v", err)
	}
	t.Cleanup(pool.Close)
	pgStore := NewPostgresStore(pool).(*postgresStore)

	accountID := uuid.New()
	familyID := uuid.New()
	v1ID := uuid.New()
	v2ID := uuid.New()
	teamID := seedAppOwnerTeam(t, ctx, pool)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_apps WHERE app_id IN ($1, $2)`, v1ID, v2ID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_app_families WHERE app_family_id = $1`, familyID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_teams WHERE id = $1`, teamID)
	})

	_, err = pool.Exec(ctx, `
		INSERT INTO fused_app_families (app_family_id, account_id, kind, canonical_name, display_name, target_language, owner_team_id)
		VALUES ($1, $2, 'unified_app', $3, 'Artifact Gate', 'typescript', $4)
	`, familyID, accountID, "artifact-gate-"+familyID.String(), teamID)
	if err != nil {
		t.Fatalf("seed app family: %v", err)
	}

	digest := "sha256:" + hex.EncodeToString(sha256Sum([]byte("public-contract-v1")))
	wrongDigest := "sha256:" + hex.EncodeToString(sha256Sum([]byte("other-contract")))
	manifestV1 := json.RawMessage(`{"schemaVersion":2,"delivery":{"rest":true,"sdk":{"languages":["typescript","python"]},"publicContractDigest":"` + digest + `"}}`)
	bundleJS := "exports.run = () => ({ ok: true });"
	bundleDigest := UnifiedAppBundleDigest([]byte(bundleJS))

	// Insert v1 and v2 keeping legacy SDK generation columns NULL as required for unified_app.
	_, err = pool.Exec(ctx, `
		INSERT INTO fused_apps (app_id, app_family_id, account_id, version, config_key, source_hash, bundle_digest, hosted_mcp, status, scope_schema_version, selections)
		VALUES ($1, $3, $4, '1.0.0', $5, 'sha256:s1', $7, false, 'active', $9, '[]'),
		       ($2, $3, $4, '2.0.0', $6, 'sha256:s2', $8, false, 'active', $9, '[]')
	`, v1ID, v2ID, familyID, accountID, "art:1:"+v1ID.String(), "art:2:"+v2ID.String(), bundleDigest, bundleDigest, models.AppScopeSchemaVersion)
	if err != nil {
		t.Fatalf("seed apps: %v", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO fused_unified_app_bundles (app_id, source_hash, bundle_js, manifest)
		VALUES ($1, 'sha256:s1', $2, $3),
		       ($4, 'sha256:s2', $2, '{"schemaVersion":2,"delivery":{"rest":true}}'::jsonb)
	`, v1ID, bundleJS, manifestV1, v2ID)
	if err != nil {
		t.Fatalf("seed bundles: %v", err)
	}

	// Verify fused_apps legacy SDK generation fields stay NULL/empty for unified_app versions.
	var jobID, genStatus, genVer *string
	if err := pool.QueryRow(ctx, `SELECT sdk_generation_job_id, sdk_generation_status, generator_version FROM fused_apps WHERE app_id = $1`, v1ID).Scan(&jobID, &genStatus, &genVer); err != nil {
		t.Fatalf("inspect legacy columns: %v", err)
	}
	if jobID != nil || genStatus != nil || genVer != nil {
		t.Fatalf("expected NULL legacy SDK columns for unified_app, got job=%v status=%v ver=%v", jobID, genStatus, genVer)
	}

	// Promotion must fail when no artifact rows exist yet.
	if err := pgStore.PromoteUnifiedAppVersion(ctx, familyID, v1ID, uuid.Nil); !errors.Is(err, ErrAppSDKArtifactsNotReady) {
		t.Fatalf("PromoteUnifiedAppVersion(no artifacts) = %v, want ErrAppSDKArtifactsNotReady", err)
	}

	// Seed ready typescript + digest-mismatched python; promotion must remain blocked.
	checksum := hex.EncodeToString(sha256Sum([]byte("zip-bytes")))
	size := int64(42)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	err = pgStore.UpsertAppSDKArtifactsTx(ctx, tx, []AppSDKArtifact{
		{
			AppID: v1ID, AppFamilyID: familyID, AccountID: accountID,
			TargetLanguage: models.AppSDKArtifactLanguageTypeScript, PublicContractDigest: digest,
			GeneratorVersion: models.AppSDKArtifactGeneratorVersion, JobID: "job-ts",
			Status: AppSDKArtifactRowStatusReady, ChecksumSHA256: &checksum, SizeBytes: &size,
		},
		{
			AppID: v1ID, AppFamilyID: familyID, AccountID: accountID,
			TargetLanguage: models.AppSDKArtifactLanguagePython, PublicContractDigest: wrongDigest,
			GeneratorVersion: models.AppSDKArtifactGeneratorVersion, JobID: "job-py-old",
			Status: AppSDKArtifactRowStatusReady, ChecksumSHA256: &checksum, SizeBytes: &size,
		},
	})
	if err != nil {
		t.Fatalf("upsert partial artifacts: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit partial artifacts: %v", err)
	}
	if err := pgStore.PromoteUnifiedAppVersion(ctx, familyID, v1ID, uuid.Nil); !errors.Is(err, ErrAppSDKArtifactsNotReady) {
		t.Fatalf("PromoteUnifiedAppVersion(mismatched python digest) = %v, want ErrAppSDKArtifactsNotReady", err)
	}

	// Upsert matching ready python artifact; promotion must now succeed.
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx 2: %v", err)
	}
	if err := pgStore.UpsertAppSDKArtifactsTx(ctx, tx, []AppSDKArtifact{{
		AppID: v1ID, AppFamilyID: familyID, AccountID: accountID,
		TargetLanguage: models.AppSDKArtifactLanguagePython, PublicContractDigest: digest,
		GeneratorVersion: models.AppSDKArtifactGeneratorVersion, JobID: "job-py",
		Status: AppSDKArtifactRowStatusReady, ChecksumSHA256: &checksum, SizeBytes: &size,
	}}); err != nil {
		t.Fatalf("upsert python artifact: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit python artifact: %v", err)
	}
	if err := pgStore.PromoteUnifiedAppVersion(ctx, familyID, v1ID, uuid.Nil); err != nil {
		t.Fatalf("PromoteUnifiedAppVersion(all ready) failed: %v", err)
	}

	// Verify ListAppSDKArtifacts and GetAppSDKArtifact return both sorted artifacts.
	listed, err := pgStore.ListAppSDKArtifacts(ctx, v1ID)
	if err != nil || len(listed) != 2 {
		t.Fatalf("ListAppSDKArtifacts() = (%d items, %v), want (2, nil)", len(listed), err)
	}
	if listed[0].TargetLanguage != "python" || listed[1].TargetLanguage != "typescript" {
		t.Fatalf("unexpected artifact order: %+v", listed)
	}
	gotPy, err := pgStore.GetAppSDKArtifact(ctx, v1ID, "python")
	if err != nil || gotPy.JobID != "job-py" || gotPy.PublicContractDigest != digest {
		t.Fatalf("GetAppSDKArtifact(python) = (%+v, %v)", gotPy, err)
	}

	// Verify lease renewal pagination returns both ready rows cleanly.
	renewals, err := pgStore.ListAppSDKArtifactLeaseRenewals(ctx, uuid.Nil, "", 500)
	if err != nil {
		t.Fatalf("ListAppSDKArtifactLeaseRenewals: %v", err)
	}
	found := 0
	for _, r := range renewals {
		if r.AppID == v1ID {
			found++
		}
	}
	if found != 2 {
		t.Fatalf("expected 2 lease renewals for app %s, got %d", v1ID, found)
	}

	// Verify v2 without delivery.sdk.languages promotes cleanly without artifact rows.
	if err := pgStore.PromoteUnifiedAppVersion(ctx, familyID, v2ID, v1ID); err != nil {
		t.Fatalf("PromoteUnifiedAppVersion(v2 no sdk) failed: %v", err)
	}
}

// sha256Sum computes raw SHA-256 bytes for deterministic test digests.
func sha256Sum(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}
