package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/Usefused/engine/internal/shared/db"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestUnifiedAppBundleDigestIsVersionIdentity prevents a source label from replacing compiled code on reapply.
func TestUnifiedAppBundleDigestIsVersionIdentity(t *testing.T) {
	first := App{SourceHash: "sha256:source", BundleDigest: UnifiedAppBundleDigest([]byte("first")), Selections: []byte("[]")}
	// The control case must be immutable-equal so a malformed fixture cannot make the mismatch assertion vacuous.
	if !sameImmutableAppVersion(first, first) {
		t.Fatal("identical compiled code was not recognized as one immutable version")
	}
	second := first
	second.BundleDigest = UnifiedAppBundleDigest([]byte("second"))
	// The same caller-supplied source hash does not make distinct compiled bytes an idempotent apply.
	if sameImmutableAppVersion(first, second) {
		t.Fatal("changed compiler output accepted as the same immutable version")
	}
}

// TestUnifiedAppBundleAdmissionBounds protects the database artifact limit and object-shaped manifest contract.
func TestUnifiedAppBundleAdmissionBounds(t *testing.T) {
	valid := UnifiedAppBundle{AppID: uuid.New(), SourceHash: "sha256:source", BundleJS: "exports.run = () => 1;", Manifest: json.RawMessage(`{"schemaVersion":1,"inputSchema":{},"outputSchema":{},"searchable":[],"selectedOperations":[]}`)}
	validApprovalRecord := json.RawMessage(`{"schemaVersion":2,"ownerType":"team","ownerId":"t1"}`)
	validApprovalHex, err := canonicaljson.HexSHA256(validApprovalRecord)
	if err != nil {
		t.Fatalf("compute approval digest: %v", err)
	}
	validApprovalDigest := "sha256:" + validApprovalHex
	cases := []struct {
		name    string
		bundle  UnifiedAppBundle
		wantErr bool
	}{
		{name: "valid", bundle: valid},
		{name: "valid with approval", bundle: UnifiedAppBundle{AppID: valid.AppID, SourceHash: valid.SourceHash, BundleJS: valid.BundleJS, Manifest: valid.Manifest, ApprovalRecord: validApprovalRecord, ApprovalDigest: validApprovalDigest}},
		{name: "no identity", bundle: UnifiedAppBundle{SourceHash: valid.SourceHash, BundleJS: valid.BundleJS, Manifest: valid.Manifest}, wantErr: true},
		{name: "empty source", bundle: UnifiedAppBundle{AppID: valid.AppID, BundleJS: valid.BundleJS, Manifest: valid.Manifest}, wantErr: true},
		{name: "oversized bundle", bundle: UnifiedAppBundle{AppID: valid.AppID, SourceHash: valid.SourceHash, BundleJS: strings.Repeat("x", maxUnifiedAppBundleBytes+1), Manifest: valid.Manifest}, wantErr: true},
		{name: "array manifest", bundle: UnifiedAppBundle{AppID: valid.AppID, SourceHash: valid.SourceHash, BundleJS: valid.BundleJS, Manifest: json.RawMessage(`[]`)}, wantErr: true},
		{name: "approval record without digest", bundle: UnifiedAppBundle{AppID: valid.AppID, SourceHash: valid.SourceHash, BundleJS: valid.BundleJS, Manifest: valid.Manifest, ApprovalRecord: validApprovalRecord}, wantErr: true},
		{name: "approval digest without record", bundle: UnifiedAppBundle{AppID: valid.AppID, SourceHash: valid.SourceHash, BundleJS: valid.BundleJS, Manifest: valid.Manifest, ApprovalDigest: validApprovalDigest}, wantErr: true},
		{name: "mismatched approval digest", bundle: UnifiedAppBundle{AppID: valid.AppID, SourceHash: valid.SourceHash, BundleJS: valid.BundleJS, Manifest: valid.Manifest, ApprovalRecord: validApprovalRecord, ApprovalDigest: "sha256:" + strings.Repeat("0", 64)}, wantErr: true},
	}
	for _, testCase := range cases {
		// Each boundary is checked independently so an earlier malformed field cannot hide a later regression.
		t.Run(testCase.name, func(t *testing.T) {
			err := validateUnifiedAppBundle(testCase.bundle)
			// Admission should reject only the explicitly malformed artifact cases.
			if (err != nil) != testCase.wantErr {
				t.Fatalf("validateUnifiedAppBundle() error = %v, want error %t", err, testCase.wantErr)
			}
		})
	}
}

// TestUnifiedAppBundleImmutableVersions verifies exact-version writes, reads, and cascade cleanup in PostgreSQL.
func TestUnifiedAppBundleImmutableVersions(t *testing.T) {
	databaseURL := os.Getenv("DATABASE_URL")
	// Durable bundle behavior needs an explicitly configured local PostgreSQL integration database.
	if databaseURL == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	pool, err := db.InitEnginePostgres(ctx, databaseURL)
	// Schema initialization must include the bundle table before exact app versions are seeded.
	if err != nil {
		t.Fatalf("initialize Engine database: %v", err)
	}
	t.Cleanup(pool.Close)
	accountID, familyID, firstID, secondID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	teamID := seedAppOwnerTeam(t, ctx, pool)
	// Cleanup removes only this test's identities, preserving unrelated developer data.
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_apps WHERE app_id IN ($1, $2)`, firstID, secondID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_app_families WHERE app_family_id = $1`, familyID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_teams WHERE id = $1`, teamID)
	})
	_, err = pool.Exec(ctx, `
		INSERT INTO fused_app_families (app_family_id, account_id, kind, canonical_name, display_name, target_language, owner_team_id)
		VALUES ($1, $2, 'unified_app', $3, 'Bundle test', 'typescript', $4)
	`, familyID, accountID, "bundle-"+familyID.String(), teamID)
	// Both app rows must share one family so lookups prove exact version identity.
	if err != nil {
		t.Fatalf("seed app family: %v", err)
	}
	manifest := json.RawMessage(`{"schemaVersion":1,"inputSchema":{},"outputSchema":{},"searchable":[],"selectedOperations":[]}`)
	approvalRecord := json.RawMessage(`{"schemaVersion":2,"ownerType":"team","ownerId":"team-1","grants":[]}`)
	approvalHex, err := canonicaljson.HexSHA256(approvalRecord)
	if err != nil {
		t.Fatalf("hash approval record fixture: %v", err)
	}
	approvalDigest := "sha256:" + approvalHex
	first := UnifiedAppBundle{AppID: firstID, SourceHash: "sha256:first", BundleJS: "exports.run = () => 1;", Manifest: manifest, ApprovalRecord: approvalRecord, ApprovalDigest: approvalDigest}
	second := UnifiedAppBundle{AppID: secondID, SourceHash: "sha256:second", BundleJS: "exports.run = () => 2;", Manifest: manifest}
	_, err = pool.Exec(ctx, `
		INSERT INTO fused_apps (app_id, app_family_id, account_id, version, config_key, source_hash, bundle_digest, hosted_mcp, status, scope_schema_version, selections)
		VALUES ($1, $3, $4, '1.0.0', $5, 'sha256:first', $7, true, 'active', $9, '[]'),
		       ($2, $3, $4, '2.0.0', $6, 'sha256:second', $8, true, 'active', $9, '[]')
	`, firstID, secondID, familyID, accountID, "bundle:first:"+firstID.String(), "bundle:second:"+secondID.String(), UnifiedAppBundleDigest([]byte(first.BundleJS)), UnifiedAppBundleDigest([]byte(second.BundleJS)), models.AppScopeSchemaVersion)
	// Persistence must see both exact version foreign-key targets before saving artifacts.
	if err != nil {
		t.Fatalf("seed app versions: %v", err)
	}
	repository := NewPostgresStore(pool).(UnifiedAppBundleStore)
	targets := NewPostgresStore(pool).(UnifiedAppTargetStore)
	warm := NewPostgresStore(pool).(UnifiedAppWarmStore)
	routes := NewPostgresStore(pool).(interface {
		ResolveMCPRoute(context.Context, uuid.UUID) (*MCPRouteTarget, error)
	})
	assertUnifiedAppBundleRequiresPlannedDigest(t, ctx, pool, repository, first)
	assertUnifiedAppBundleCreation(t, ctx, repository, targets, warm, routes, familyID, first, second)
	assertUnifiedAppTrafficPromotion(t, ctx, pool, familyID, firstID, secondID)
	assertUnifiedAppAttachmentResolution(t, ctx, pool, accountID, familyID)
	assertUnifiedAppBundleReads(t, ctx, repository, first, second)
	assertUnifiedAppBundleRejectsTampering(t, ctx, pool, repository, firstID)
	assertUnifiedAppBundleCascade(t, ctx, pool, repository, targets, databaseURL, firstID, secondID)
}

// assertUnifiedAppBundleRequiresPlannedDigest proves an app.manage caller cannot supply code absent from the plan.
func assertUnifiedAppBundleRequiresPlannedDigest(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository UnifiedAppBundleStore, first UnifiedAppBundle) {
	t.Helper()
	// An app.manage caller cannot attach compiled code before the exact version has a planned digest.
	if _, err := pool.Exec(ctx, `UPDATE fused_apps SET bundle_digest = NULL WHERE app_id = $1`, first.AppID); err != nil {
		t.Fatalf("remove planned digest: %v", err)
	}
	if err := repository.CreateUnifiedAppBundle(ctx, first); !errors.Is(err, ErrUnifiedAppBundleNotFound) {
		t.Fatalf("unpinned bundle error = %v, want unavailable version", err)
	}
	// A pinned digest for different compiled bytes is equally unable to authorize this artifact.
	if _, err := pool.Exec(ctx, `UPDATE fused_apps SET bundle_digest = $2 WHERE app_id = $1`, first.AppID, UnifiedAppBundleDigest([]byte("different"))); err != nil {
		t.Fatalf("set wrong planned digest: %v", err)
	}
	if err := repository.CreateUnifiedAppBundle(ctx, first); !errors.Is(err, ErrUnifiedAppBundleNotFound) {
		t.Fatalf("changed-byte bundle error = %v, want unavailable version", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE fused_apps SET bundle_digest = $2 WHERE app_id = $1`, first.AppID, UnifiedAppBundleDigest([]byte(first.BundleJS))); err != nil {
		t.Fatalf("restore planned digest: %v", err)
	}
}

// assertUnifiedAppBundleRejectsTampering keeps stored-byte and approval corruption from executing under a valid source label.
func assertUnifiedAppBundleRejectsTampering(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository UnifiedAppBundleStore, appID uuid.UUID) {
	t.Helper()
	// Save original approval columns so each tamper vector can be tested independently.
	var originalRecord []byte
	var originalDigest *string
	if err := pool.QueryRow(ctx, `SELECT approval_record, approval_digest FROM fused_unified_app_bundles WHERE app_id = $1`, appID).Scan(&originalRecord, &originalDigest); err != nil {
		t.Fatalf("read original approval columns: %v", err)
	}
	// Mutated approval_record under the original digest must be rejected on read.
	if _, err := pool.Exec(ctx, `UPDATE fused_unified_app_bundles SET approval_record = '{"schemaVersion":2,"ownerType":"team","ownerId":"tampered","grants":[]}'::jsonb WHERE app_id = $1`, appID); err != nil {
		t.Fatalf("mutate approval_record for integrity test: %v", err)
	}
	if _, err := repository.GetUnifiedAppBundle(ctx, appID); !errors.Is(err, ErrUnifiedAppBundleDigestMismatch) {
		t.Fatalf("tampered approval_record read error = %v, want digest mismatch", err)
	}
	// Database paired-NULL CHECK constraint must reject clearing approval_digest while keeping approval_record.
	if _, err := pool.Exec(ctx, `UPDATE fused_unified_app_bundles SET approval_record = $2::jsonb, approval_digest = NULL WHERE app_id = $1`, appID, originalRecord); err == nil {
		t.Fatal("expected half-sealed approval columns to violate paired-NULL CHECK constraint")
	}
	// Database paired-NULL CHECK constraint must also reject setting approval_digest without approval_record.
	if _, err := pool.Exec(ctx, `UPDATE fused_unified_app_bundles SET approval_record = NULL, approval_digest = $2 WHERE app_id = $1`, appID, originalDigest); err == nil {
		t.Fatal("expected approval_digest without approval_record to violate paired-NULL CHECK constraint")
	}
	// Database CHECK constraint must reject malformed approval_digest syntax.
	if _, err := pool.Exec(ctx, `UPDATE fused_unified_app_bundles SET approval_digest = 'not-a-sha256-digest' WHERE app_id = $1`, appID); err == nil {
		t.Fatal("expected invalid approval_digest format to violate CHECK constraint")
	}
	if _, err := pool.Exec(ctx, `UPDATE fused_unified_app_bundles SET approval_digest = $2 WHERE app_id = $1`, appID, originalDigest); err != nil {
		t.Fatalf("restore approval_digest: %v", err)
	}
	// Even database corruption cannot turn an attached artifact into executable code with a valid source label.
	if _, err := pool.Exec(ctx, `UPDATE fused_unified_app_bundles SET bundle_js = $2 WHERE app_id = $1`, appID, "exports.run = () => 99;"); err != nil {
		t.Fatalf("mutate stored bundle for integrity test: %v", err)
	}
	if _, err := repository.GetUnifiedAppBundle(ctx, appID); !errors.Is(err, ErrUnifiedAppBundleDigestMismatch) {
		t.Fatalf("tampered bundle read error = %v, want digest mismatch", err)
	}
}

// assertUnifiedAppBundleCreation proves exact siblings, semantic retry, and write-once conflict behavior.
func assertUnifiedAppBundleCreation(t *testing.T, ctx context.Context, repository UnifiedAppBundleStore, targets UnifiedAppTargetStore, warm UnifiedAppWarmStore, routes interface {
	ResolveMCPRoute(context.Context, uuid.UUID) (*MCPRouteTarget, error)
}, familyID uuid.UUID, first, second UnifiedAppBundle) {
	t.Helper()
	assertUnifiedAppBundlePromotion(t, ctx, repository, targets, first, second)
	assertUnifiedAppPromotedRoutes(t, ctx, routes, familyID, first.AppID, second.AppID)
	assertUnifiedAppWarmTarget(t, ctx, warm, familyID, second)
	assertUnifiedAppBundleRetryAndRollback(t, ctx, repository, targets, first, second)
}

// assertUnifiedAppBundlePromotion proves only an attached bundle can become a traffic target.
func assertUnifiedAppBundlePromotion(t *testing.T, ctx context.Context, repository UnifiedAppBundleStore, targets UnifiedAppTargetStore, first, second UnifiedAppBundle) {
	t.Helper()
	// Applying a version alone cannot interrupt the previous ready version.
	assertUnifiedAppTarget(t, ctx, targets, first.AppID, false)
	assertUnifiedAppTarget(t, ctx, targets, second.AppID, false)
	// Distinct app IDs in one family must retain their own compiled source and manifest.
	if err := repository.CreateUnifiedAppBundle(ctx, first); err != nil {
		t.Fatalf("create first bundle: %v", err)
	}
	assertUnifiedAppTarget(t, ctx, targets, first.AppID, true)
	if err := repository.CreateUnifiedAppBundle(ctx, second); err != nil {
		t.Fatalf("create second bundle: %v", err)
	}
	// The new ready version is the only admitted target.
	assertUnifiedAppTarget(t, ctx, targets, first.AppID, false)
	assertUnifiedAppTarget(t, ctx, targets, second.AppID, true)
}

// assertUnifiedAppPromotedRoutes checks both pinned and stable MCP routes after promotion.
func assertUnifiedAppPromotedRoutes(t *testing.T, ctx context.Context, routes interface {
	ResolveMCPRoute(context.Context, uuid.UUID) (*MCPRouteTarget, error)
}, familyID, firstID, secondID uuid.UUID) {
	t.Helper()
	// A pinned MCP route cannot bypass the new family target after promotion.
	if _, err := routes.ResolveMCPRoute(ctx, firstID); !errors.Is(err, ErrAppNotFound) {
		t.Fatalf("old pinned MCP route error = %v, want not found", err)
	}
	if route, err := routes.ResolveMCPRoute(ctx, secondID); err != nil || route == nil || route.AppID != secondID {
		t.Fatalf("current pinned MCP route = %#v, %v", route, err)
	}
	// The stable family route must move only with the ready bundle, not with an earlier apply.
	if route, err := routes.ResolveMCPRoute(ctx, familyID); err != nil || route == nil || route.AppID != secondID || !route.Stable {
		t.Fatalf("current stable MCP route = %#v, %v", route, err)
	}
}

// assertUnifiedAppWarmTarget requires exactly the promoted version in the prewarm query.
func assertUnifiedAppWarmTarget(t *testing.T, ctx context.Context, warm UnifiedAppWarmStore, familyID uuid.UUID, second UnifiedAppBundle) {
	t.Helper()
	listed, err := warm.ListWarmUnifiedAppBundles(ctx)
	// An invalid target list cannot be treated as an empty warm plan.
	if err != nil {
		t.Fatalf("list warm unified apps: %v", err)
	}
	var fixtureTargets int
	for _, candidate := range listed {
		// Other fixture families may share an integration database, but this family gets exactly one warm worker.
		if candidate.FamilyID == familyID {
			fixtureTargets++
			if candidate.AppID != second.AppID || candidate.BundleJS != second.BundleJS {
				t.Fatalf("warm target for fixture family = %#v", candidate)
			}
		}
	}
	if fixtureTargets != 1 {
		t.Fatalf("warm target count for fixture family = %d, want 1", fixtureTargets)
	}
}

// assertUnifiedAppBundleRetryAndRollback preserves immutable bytes while changing only the family pointer.
func assertUnifiedAppBundleRetryAndRollback(t *testing.T, ctx context.Context, repository UnifiedAppBundleStore, targets UnifiedAppTargetStore, first, second UnifiedAppBundle) {
	t.Helper()
	// JSONB equality makes a semantically identical retry idempotent despite whitespace.
	identical := first
	identical.Manifest = json.RawMessage(`{ "schemaVersion": 1, "inputSchema": {}, "outputSchema": {}, "searchable": [], "selectedOperations": [] }`)
	identical.ApprovalRecord = json.RawMessage(`{ "grants": [], "ownerId": "team-1", "ownerType": "team", "schemaVersion": 2 }`)
	if err := repository.CreateUnifiedAppBundle(ctx, identical); err != nil {
		t.Fatalf("retry identical bundle: %v", err)
	}
	// An explicit exact-version reapply can roll the family back without replacing immutable code.
	assertUnifiedAppTarget(t, ctx, targets, first.AppID, true)
	assertUnifiedAppTarget(t, ctx, targets, second.AppID, false)
	changedApproval := first
	changedApproval.ApprovalRecord = json.RawMessage(`{"schemaVersion":2,"ownerType":"team","ownerId":"team-2","grants":[]}`)
	changedApprovalHex, err := canonicaljson.HexSHA256(changedApproval.ApprovalRecord)
	if err != nil {
		t.Fatalf("hash changed approval record: %v", err)
	}
	changedApproval.ApprovalDigest = "sha256:" + changedApprovalHex
	// Replacing approval metadata for the same app version must be rejected as immutable conflict.
	if err := repository.CreateUnifiedAppBundle(ctx, changedApproval); !errors.Is(err, ErrUnifiedAppBundleImmutable) {
		t.Fatalf("changed approval error = %v, want immutable", err)
	}
	changed := first
	changed.BundleJS = "exports.run = () => 99;"
	// Replacing any compiled script for the same app version must be rejected.
	if err := repository.CreateUnifiedAppBundle(ctx, changed); !errors.Is(err, ErrUnifiedAppBundleImmutable) {
		t.Fatalf("changed bundle error = %v, want immutable", err)
	}
}

// assertUnifiedAppTarget verifies that promotion changes one family pointer, never both siblings.
func assertUnifiedAppTarget(t *testing.T, ctx context.Context, targets UnifiedAppTargetStore, appID uuid.UUID, want bool) {
	t.Helper()
	active, err := targets.IsUnifiedAppTrafficTarget(ctx, appID)
	// A failed target query cannot masquerade as a correctly denied version.
	if err != nil || active != want {
		t.Fatalf("unified app target %s = %t, %v; want %t", appID, active, err, want)
	}
}

// assertUnifiedAppBundleReads proves an immutable conflict cannot alter either exact version.
func assertUnifiedAppBundleReads(t *testing.T, ctx context.Context, repository UnifiedAppBundleStore, first, second UnifiedAppBundle) {
	t.Helper()
	loadedFirst, err := repository.GetUnifiedAppBundle(ctx, first.AppID)
	// The rejected replacement cannot alter the retained exact-version bundle or its sealed approval digest.
	if err != nil || loadedFirst.BundleJS != first.BundleJS || loadedFirst.SourceHash != first.SourceHash || loadedFirst.ApprovalDigest != first.ApprovalDigest || len(loadedFirst.ApprovalRecord) == 0 {
		t.Fatalf("first bundle = (%#v, %v)", loadedFirst, err)
	}
	loadedSecond, err := repository.GetUnifiedAppBundle(ctx, second.AppID)
	// Fetch by app ID must not resolve to another version in the same family, and legacy rows remain NULL.
	if err != nil || loadedSecond.BundleJS != second.BundleJS || loadedSecond.AppID != second.AppID || loadedSecond.ApprovalDigest != "" || len(loadedSecond.ApprovalRecord) != 0 {
		t.Fatalf("second bundle = (%#v, %v)", loadedSecond, err)
	}
}

// assertUnifiedAppBundleCascade proves version deletion removes only its own compiled artifact.
func assertUnifiedAppBundleCascade(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository UnifiedAppBundleStore, targets UnifiedAppTargetStore, databaseURL string, firstID, secondID uuid.UUID) {
	t.Helper()
	_, err := pool.Exec(ctx, `DELETE FROM fused_apps WHERE app_id = $1`, firstID)
	// Version deletion must cascade only its own compiled artifact.
	if err != nil {
		t.Fatalf("delete first app version: %v", err)
	}
	if _, err := repository.GetUnifiedAppBundle(ctx, firstID); !errors.Is(err, ErrUnifiedAppBundleNotFound) {
		t.Fatalf("deleted version lookup error = %v, want not found", err)
	}
	if _, err := repository.GetUnifiedAppBundle(ctx, secondID); err != nil {
		t.Fatalf("sibling version bundle was removed: %v", err)
	}
	// An intentionally removed target must not revive the remaining ready sibling during Engine restart convergence.
	restarted, err := db.InitEnginePostgres(ctx, databaseURL)
	if err != nil {
		t.Fatalf("restart Engine schema after target deletion: %v", err)
	}
	restarted.Close()
	assertUnifiedAppTarget(t, ctx, targets, secondID, false)
}

// TestExecutionAppBundleV2ApprovalEnforcement verifies that Manifest v2 (schemaVersion == 2)
// bundles strictly require a valid Engine-sealed ApprovalRecord bound to exact manifest and bundle
// digests on both store write and store read, rejecting missing or tampered seals fail-closed.
func TestExecutionAppBundleV2ApprovalEnforcement(t *testing.T) {
	databaseURL := os.Getenv("DATABASE_URL")
	// Fail loudly rather than silently skipping when DATABASE_URL is absent in DB-backed runs.
	if databaseURL == "" {
		t.Fatal("DATABASE_URL is required for TestExecutionAppBundleV2ApprovalEnforcement")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	pool, err := db.InitEnginePostgres(ctx, databaseURL)
	// Abort setup if PostgreSQL schema initialization fails.
	if err != nil {
		t.Fatalf("initialize Engine database: %v", err)
	}
	t.Cleanup(pool.Close)

	accountID, familyID, appID := uuid.New(), uuid.New(), uuid.New()
	teamID := seedAppOwnerTeam(t, ctx, pool)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_apps WHERE app_id = $1`, appID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_app_families WHERE app_family_id = $1`, familyID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_teams WHERE id = $1`, teamID)
	})

	_, err = pool.Exec(ctx, `
		INSERT INTO fused_app_families (app_family_id, account_id, kind, canonical_name, display_name, target_language, owner_team_id)
		VALUES ($1, $2, 'unified_app', $3, 'V2 Seal Enforcement', 'typescript', $4)
	`, familyID, accountID, "v2-seal-"+familyID.String(), teamID)
	// Family row must exist before seeding the exact app version.
	if err != nil {
		t.Fatalf("seed app family: %v", err)
	}

	manifestV2 := json.RawMessage(`{"schemaVersion":2,"app":{"name":"demo","version":"1.0.0"}}`)
	manifestHex, err := canonicaljson.HexSHA256(manifestV2)
	// Canonical manifest digest computation must succeed for test fixtures.
	if err != nil {
		t.Fatalf("hash manifestV2: %v", err)
	}
	manifestDigest := "sha256:" + manifestHex
	bundleJS := "globalThis.FusedUnifiedApp={version:2};"
	bundleDigest := UnifiedAppBundleDigest([]byte(bundleJS))

	_, err = pool.Exec(ctx, `
		INSERT INTO fused_apps (app_id, app_family_id, account_id, version, config_key, source_hash, bundle_digest, hosted_mcp, status, scope_schema_version, selections)
		VALUES ($1, $2, $3, '1.0.0', $4, 'sha256:v2source', $5, false, 'active', $6, '[]')
	`, appID, familyID, accountID, "v2:seal:"+appID.String(), bundleDigest, models.AppScopeSchemaVersion)
	// Exact app row must exist before calling CreateUnifiedAppBundle.
	if err != nil {
		t.Fatalf("seed app version: %v", err)
	}

	repository := NewCachedStore(NewPostgresStore(pool), nil).(UnifiedAppBundleStore)
	baseRecord := UnifiedAppApprovalRecord{
		SchemaVersion:    UnifiedAppApprovalSchemaVersion,
		ManifestDigest:   manifestDigest,
		BundleDigest:     bundleDigest,
		SourceSetDigest:  "sha256:" + strings.Repeat("1", 64),
		LockDigest:       "sha256:" + strings.Repeat("2", 64),
		CompilerRevision: "fused-compiler-v2",
		OwnerType:        "team",
		OwnerID:          teamID.String(),
		ApprovalRevision: 14,
		Grants:           []UnifiedAppApprovalGrant{},
	}

	// 1. Missing ApprovalRecord on a schemaVersion 2 bundle must fail write admission.
	unsealed := UnifiedAppBundle{
		AppID:      appID,
		SourceHash: "sha256:v2source",
		BundleJS:   bundleJS,
		Manifest:   manifestV2,
	}
	if err := repository.CreateUnifiedAppBundle(ctx, unsealed); !errors.Is(err, ErrUnifiedAppBundleDigestMismatch) {
		t.Fatalf("unsealed v2 CreateUnifiedAppBundle error = %v, want ErrUnifiedAppBundleDigestMismatch", err)
	}

	// 2. ApprovalRecord sealed against wrong ManifestDigest must fail write admission.
	wrongManifestRec := baseRecord
	wrongManifestRec.ManifestDigest = "sha256:" + strings.Repeat("f", 64)
	wrongManifestJSON, wrongManifestSig, err := SealUnifiedAppApprovalRecord(wrongManifestRec)
	// Fixture sealing must succeed for well-formed digests.
	if err != nil {
		t.Fatalf("seal wrongManifestRec: %v", err)
	}
	if err := repository.CreateUnifiedAppBundle(ctx, UnifiedAppBundle{
		AppID:          appID,
		SourceHash:     "sha256:v2source",
		BundleJS:       bundleJS,
		Manifest:       manifestV2,
		ApprovalRecord: wrongManifestJSON,
		ApprovalDigest: wrongManifestSig,
	}); !errors.Is(err, ErrUnifiedAppBundleDigestMismatch) {
		t.Fatalf("wrong manifestDigest write error = %v, want ErrUnifiedAppBundleDigestMismatch", err)
	}

	// 3. ApprovalRecord sealed against wrong BundleDigest must fail write admission.
	wrongBundleRec := baseRecord
	wrongBundleRec.BundleDigest = "sha256:" + strings.Repeat("e", 64)
	wrongBundleJSON, wrongBundleSig, err := SealUnifiedAppApprovalRecord(wrongBundleRec)
	// Fixture sealing must succeed for well-formed digests.
	if err != nil {
		t.Fatalf("seal wrongBundleRec: %v", err)
	}
	if err := repository.CreateUnifiedAppBundle(ctx, UnifiedAppBundle{
		AppID:          appID,
		SourceHash:     "sha256:v2source",
		BundleJS:       bundleJS,
		Manifest:       manifestV2,
		ApprovalRecord: wrongBundleJSON,
		ApprovalDigest: wrongBundleSig,
	}); !errors.Is(err, ErrUnifiedAppBundleDigestMismatch) {
		t.Fatalf("wrong bundleDigest write error = %v, want ErrUnifiedAppBundleDigestMismatch", err)
	}

	// 4. Properly sealed v2 bundle commits and reads back cleanly.
	validRecJSON, validRecSig, err := SealUnifiedAppApprovalRecord(baseRecord)
	// Valid v2 record must seal cleanly.
	if err != nil {
		t.Fatalf("seal baseRecord: %v", err)
	}
	if err := repository.CreateUnifiedAppBundle(ctx, UnifiedAppBundle{
		AppID:          appID,
		SourceHash:     "sha256:v2source",
		BundleJS:       bundleJS,
		Manifest:       manifestV2,
		ApprovalRecord: validRecJSON,
		ApprovalDigest: validRecSig,
	}); err != nil {
		t.Fatalf("CreateUnifiedAppBundle(valid v2): %v", err)
	}
	if _, err := repository.GetUnifiedAppBundle(ctx, appID); err != nil {
		t.Fatalf("GetUnifiedAppBundle(valid v2): %v", err)
	}

	// 5. Tampering manifest in DB invalidates record.ManifestDigest on GetUnifiedAppBundle.
	if _, err := pool.Exec(ctx, `UPDATE fused_unified_app_bundles SET manifest = '{"schemaVersion":2,"app":{"name":"tampered","version":"1.0.0"}}'::jsonb WHERE app_id = $1`, appID); err != nil {
		t.Fatalf("tamper manifest in DB: %v", err)
	}
	if _, err := repository.GetUnifiedAppBundle(ctx, appID); !errors.Is(err, ErrUnifiedAppBundleDigestMismatch) {
		t.Fatalf("tampered manifest read error = %v, want ErrUnifiedAppBundleDigestMismatch", err)
	}
	// Restore original manifest before testing subsequent tamper vectors.
	if _, err := pool.Exec(ctx, `UPDATE fused_unified_app_bundles SET manifest = $2::jsonb WHERE app_id = $1`, appID, manifestV2); err != nil {
		t.Fatalf("restore manifest in DB: %v", err)
	}

	// 6. Re-sealed ApprovalRecord with mismatched BundleDigest fails GetUnifiedAppBundle even when outer approval_digest matches.
	if _, err := pool.Exec(ctx, `UPDATE fused_unified_app_bundles SET approval_record = $2::jsonb, approval_digest = $3 WHERE app_id = $1`, appID, wrongBundleJSON, wrongBundleSig); err != nil {
		t.Fatalf("tamper approval_record bundleDigest in DB: %v", err)
	}
	if _, err := repository.GetUnifiedAppBundle(ctx, appID); !errors.Is(err, ErrUnifiedAppBundleDigestMismatch) {
		t.Fatalf("tampered approval_record bundleDigest read error = %v, want ErrUnifiedAppBundleDigestMismatch", err)
	}

	// 7. Clearing both approval_record and approval_digest to NULL on a v2 bundle fails GetUnifiedAppBundle.
	if _, err := pool.Exec(ctx, `UPDATE fused_unified_app_bundles SET approval_record = NULL, approval_digest = NULL WHERE app_id = $1`, appID); err != nil {
		t.Fatalf("clear approval columns to NULL in DB: %v", err)
	}
	if _, err := repository.GetUnifiedAppBundle(ctx, appID); !errors.Is(err, ErrUnifiedAppBundleDigestMismatch) {
		t.Fatalf("NULL approval columns on v2 read error = %v, want ErrUnifiedAppBundleDigestMismatch", err)
	}
}

// TestExecutionAppBundleDeactivateBlocksUnstoppedWebhookSubscriptions verifies DeactivateAppVersion
// returns ErrAppVersionActiveWork while an unstopped non-blocked useWebhook subscription references
// registering_app_id, preventing ON DELETE CASCADE from deleting the bundle needed by RemoveWebhookHook.
func TestExecutionAppBundleDeactivateBlocksUnstoppedWebhookSubscriptions(t *testing.T) {
	databaseURL := os.Getenv("DATABASE_URL")
	// PostgreSQL is required to verify transaction locking and CASCADE protection in DeactivateAppVersion.
	if databaseURL == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	pool, err := db.InitEnginePostgres(ctx, databaseURL)
	// Abort if database initialization fails when DATABASE_URL is present.
	if err != nil {
		t.Fatalf("initialize Engine database: %v", err)
	}
	t.Cleanup(pool.Close)

	pgStore := NewPostgresStore(pool)
	teamID := seedAppOwnerTeam(t, ctx, pool)
	accountID := uuid.New()
	familyID := uuid.New()
	v1AppID := uuid.New()
	v2AppID := uuid.New()
	serviceID := uuid.New()
	versionID := uuid.New()
	webhookID := uuid.New()
	subID := uuid.New()
	bucket, err := pgStore.CreateBucket(ctx, "deact-wh-"+familyID.String()[:8], false)
	// Abort if the isolated test bucket cannot be persisted.
	if err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}

	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_webhook_lifecycle_subscriptions WHERE id = $1`, subID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_workspace_webhooks WHERE id = $1`, webhookID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_app_tombstones WHERE app_family_id = $1`, familyID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_apps WHERE app_family_id = $1`, familyID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_app_families WHERE app_family_id = $1`, familyID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_buckets WHERE id = $1`, bucket.ID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_teams WHERE id = $1`, teamID)
	})

	// Seed the Unified App family owning both v1 and v2 versions.
	if _, err := pool.Exec(ctx, `
		INSERT INTO fused_app_families (app_family_id, account_id, kind, canonical_name, display_name, target_language, owner_team_id)
		VALUES ($1, $2, 'unified_app', $3, 'Deactivate Guard', 'typescript', $4)
	`, familyID, accountID, "deact-guard-"+familyID.String()[:8], teamID); err != nil {
		t.Fatalf("seed family: %v", err)
	}
	bundleJS := "globalThis.FusedExecutionManifest={schemaVersion:2};globalThis.FusedUnifiedApp={entries:{},exports:{}};"
	bundleDigest := UnifiedAppBundleDigest([]byte(bundleJS))
	manifestV2 := json.RawMessage(`{"schemaVersion":2,"app":{"name":"deact-guard","version":"1.0.0"}}`)
	manifestHex, err := canonicaljson.HexSHA256(manifestV2)
	// Abort if the test Manifest v2 JSON fails canonical digest computation.
	if err != nil {
		t.Fatalf("HexSHA256: %v", err)
	}
	recRaw, recDigest, err := SealUnifiedAppApprovalRecord(UnifiedAppApprovalRecord{
		SchemaVersion:    UnifiedAppApprovalSchemaVersion,
		ManifestDigest:   "sha256:" + manifestHex,
		BundleDigest:     bundleDigest,
		SourceSetDigest:  "sha256:" + strings.Repeat("1", 64),
		LockDigest:       "sha256:" + strings.Repeat("2", 64),
		CompilerRevision: "fused-compiler-v2",
		OwnerType:        "team",
		OwnerID:          teamID.String(),
		ApprovalRevision: 1,
		Grants:           []UnifiedAppApprovalGrant{},
	})
	// Abort if sealing the test v2 approval record fails unexpectedly.
	if err != nil {
		t.Fatalf("SealUnifiedAppApprovalRecord: %v", err)
	}
	// Seed both immutable app versions (v1 and v2) before attaching their sealed bundles.
	if _, err := pool.Exec(ctx, `
		INSERT INTO fused_apps (app_id, app_family_id, account_id, version, config_key, source_hash, bundle_digest, status, scope_schema_version, selections)
		VALUES
			($1, $3, $4, '1.0.0', $5, 'sha256:d1', $6, 'active', $7, '[]'),
			($2, $3, $4, '2.0.0', $5 || '-v2', 'sha256:d1', $6, 'active', $7, '[]')
	`, v1AppID, v2AppID, familyID, accountID, "unified_app:deact:"+familyID.String(), bundleDigest, models.AppScopeSchemaVersion); err != nil {
		t.Fatalf("seed apps: %v", err)
	}
	bundleRepo := pgStore.(UnifiedAppBundleStore)
	// Persist v1's sealed Manifest v2 bundle so RemoveWebhookHook teardown requires its retention.
	if err := bundleRepo.CreateUnifiedAppBundle(ctx, UnifiedAppBundle{
		AppID: v1AppID, SourceHash: "sha256:d1", BundleJS: bundleJS, Manifest: manifestV2, ApprovalRecord: recRaw, ApprovalDigest: recDigest,
	}); err != nil {
		t.Fatalf("CreateUnifiedAppBundle v1: %v", err)
	}
	// Persist v2's sealed Manifest v2 bundle so v2 can serve active family traffic.
	if err := bundleRepo.CreateUnifiedAppBundle(ctx, UnifiedAppBundle{
		AppID: v2AppID, SourceHash: "sha256:d1", BundleJS: bundleJS, Manifest: manifestV2, ApprovalRecord: recRaw, ApprovalDigest: recDigest,
	}); err != nil {
		t.Fatalf("CreateUnifiedAppBundle v2: %v", err)
	}
	// Point family active traffic at v2 so v1 is no longer the serving version.
	if _, err := pool.Exec(ctx, `UPDATE fused_app_families SET unified_active_app_id = $2, unified_target_initialized = true WHERE app_family_id = $1`, familyID, v2AppID); err != nil {
		t.Fatalf("promote v2: %v", err)
	}

	slug := "deactwh" + familyID.String()[:8]
	// Seed the parent workspace webhook registration referenced by v1's draining subscription.
	if _, err := pool.Exec(ctx, `
		INSERT INTO fused_workspace_webhooks (id, service_id, service_version_id, label, slug, auth_type, callback_url, owning_config_key, managed_bucket_id)
		VALUES ($1, $2, $3, $4, $5, 'none', $6, $7, $8)
	`, webhookID, serviceID, versionID, "app-"+familyID.String(), slug, "https://engine.test/webhook/"+slug, UnifiedAppWebhookOwningKeyPrefix+familyID.String(), bucket.ID); err != nil {
		t.Fatalf("seed webhook: %v", err)
	}
	// Seed an unstopped draining subscription pinned to registering_app_id = v1AppID.
	if _, err := pool.Exec(ctx, `
		INSERT INTO fused_webhook_lifecycle_subscriptions (
			id, webhook_id, service_id, service_version_id, bucket_id, scope, status,
			channel_id, remote_id, state, next_action_at,
			registering_app_family_id, registering_app_id, register_hook_entry_id, remove_hook_entry_id
		) VALUES (
			$1, $2, $3, $4, $5, 'workspace', 'draining',
			'chan-deact-1', 'rem-deact-1', '{}'::jsonb, NOW(),
			$6, $7, 'entry_reg', 'entry_rem'
		)
	`, subID, webhookID, serviceID, versionID, bucket.ID, familyID, v1AppID); err != nil {
		t.Fatalf("seed draining subscription: %v", err)
	}

	// Deactivation must fail with ErrAppVersionActiveWork while v1's draining subscription is unstopped.
	if err := pgStore.DeactivateAppVersion(ctx, v1AppID, uuid.Nil); !errors.Is(err, ErrAppVersionActiveWork) {
		t.Fatalf("DeactivateAppVersion(draining sub) = %v, want ErrAppVersionActiveWork", err)
	}
	// Confirm v1's bundle remains intact for RemoveWebhookHook teardown.
	if _, err := bundleRepo.GetUnifiedAppBundle(ctx, v1AppID); err != nil {
		t.Fatalf("expected v1 bundle to remain intact while draining: %v", err)
	}

	// Transition subscription to stopped and confirm DeactivateAppVersion now succeeds cleanly.
	if _, err := pool.Exec(ctx, `UPDATE fused_webhook_lifecycle_subscriptions SET status = 'stopped' WHERE id = $1`, subID); err != nil {
		t.Fatalf("mark subscription stopped: %v", err)
	}
	if err := pgStore.DeactivateAppVersion(ctx, v1AppID, uuid.Nil); err != nil {
		t.Fatalf("DeactivateAppVersion(after stopped) failed: %v", err)
	}
}
