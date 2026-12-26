package store

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// seedRecoveryConsumer creates an immutable applied caller binding rather than granting target-wide access.
func seedRecoveryConsumer(t *testing.T, ctx context.Context, pool *pgxpool.Pool, target ExecutionResult, kind string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	family, id, plan := uuid.New(), uuid.New(), uuid.New()
	name := "recovery-consumer:" + id.String()
	// Fixture cleanup removes only this caller and its plan after dependent assertions finish.
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_app_tokens WHERE app_family_id=$1`, family)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_apps WHERE app_id=$1`, id)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_app_families WHERE app_family_id=$1`, family)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_config_plans WHERE id=$1`, plan)
	})
	_, err := pool.Exec(ctx, `INSERT INTO fused_app_families(app_family_id,account_id,kind,canonical_name,display_name,target_language,owner_team_id)
      SELECT $1,$2,$3,$4,'Recovery consumer',CASE WHEN $3='mcp' THEN NULL ELSE 'typescript' END,owner_team_id FROM fused_app_families WHERE app_family_id=$5`, family, target.AccountID, kind, name, target.AppFamilyID)
	recoveryMust(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO fused_apps(app_id,app_family_id,account_id,version,config_key,source_hash,bundle_digest,status,selections)
      VALUES($1,$2,$3,'1.0.0',$4,'consumer-source','sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa','active','[]')`, id, family, target.AccountID, name)
	recoveryMust(t, err)
	_, err = pool.Exec(ctx, `UPDATE fused_app_families SET unified_active_app_id=$2 WHERE app_family_id=$1 AND kind='unified_app'`, family, id)
	recoveryMust(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO fused_config_plans(id,config_key,config_type,source_hash,status,resolved_payload,required_permissions,owner_team_id)
      SELECT $1,$2,$3,'consumer-source','applied',jsonb_build_object('unified_apps',jsonb_build_array(jsonb_build_object('alias','child','app_id',a.app_id,'source_hash',a.source_hash,'bundle_digest',a.bundle_digest))),'[]',f.owner_team_id
      FROM fused_apps a JOIN fused_app_families f ON f.app_family_id=a.app_family_id WHERE a.app_id=$4`, plan, name, kind, target.AppID)
	recoveryMust(t, err)
	return family, id
}

// TestExecutionRecoveryDelegatedOrigins proves every caller adapter can recover without relaxing live authorization.
func TestExecutionRecoveryDelegatedOrigins(t *testing.T) {
	// SDK, MCP and app consumers share the same durable authorization path.
	for _, kind := range []string{"sdk", "mcp", "unified_app"} {
		// Each case retains its own token and applied caller version.
		t.Run(kind, func(t *testing.T) {
			repository, pool, ctx, record, _ := newUnifiedWebhookDatabase(t)
			family, caller := seedRecoveryConsumer(t, ctx, pool, record, kind)
			record.SourceWebhookEventID = ""
			record.AppTokenID = uuid.New()
			record.Recovery = &ExecutionRecoveryPolicy{Mode: "automatic", MaxAttempts: 3, BackoffSeconds: 1}
			record.RecoveryOrigin = &ExecutionRecoveryOrigin{AppID: caller, Calls: []ExecutionRecoveryCall{{CallerID: caller, TargetID: record.AppID, Alias: "child"}}}
			_, err := repository.CreateAppToken(ctx, AppTokenIssue{ID: record.AppTokenID, AppFamilyID: family, TokenHash: strings.ReplaceAll(record.AppTokenID.String(), "-", "") + strings.Repeat("a", 32), Name: "recovery", BindingMode: AppTokenBindingDynamic, Policy: AppTokenPolicy{AllowedOperations: []string{"unified_app:child"}}})
			recoveryMust(t, err)
			recoveryMust(t, repository.CreateExecutionResult(ctx, record))
			_, err = repository.SaveExecutionSnapshot(ctx, record.AccountID, record.AppID, record.ID, 0, json.RawMessage(`{"next":2}`), bytes.Repeat([]byte{7}, 32))
			recoveryMust(t, err)
			// A replacement store has no cached caller identity or original bearer credential.
			replacement := NewPostgresStore(pool).(*postgresStore)
			projection, err := replacement.AuthorizeExecutionRecovery(ctx, record.AccountID, record.AppID, record.ID)
			recoveryMust(t, err)
			// Alias grants authorize the target's provider scope, not the root's physical operations.
			if !projection.TokenPolicy.AllowAll || projection.TokenID != record.AppTokenID {
				t.Fatal("delegated execution identity changed")
			}
			_, err = pool.Exec(ctx, `UPDATE fused_unified_app_recovery SET lease_until=NOW()-INTERVAL '1 second' WHERE execution_id=$1`, record.ID)
			recoveryMust(t, err)
			due, err := replacement.DueExecutionRecoveries(ctx)
			recoveryMust(t, err)
			// The scheduler must discover delegated work after losing its first process.
			if len(due) != 1 || due[0].ID != record.ID {
				t.Fatalf("due=%+v", due)
			}
			next, created, err := replacement.ReserveExecutionAttempt(ctx, ExecutionRerunRequest{AccountID: record.AccountID, AppID: record.AppID, SourceID: record.ID, TokenID: record.AppTokenID, KeyHash: strings.Repeat("b", 64), Automatic: true})
			recoveryMust(t, err)
			// Reservation must retain ancestry and the latest durable continuation.
			if !created || next.RecoveryOrigin == nil || next.RecoveryOrigin.AppID != caller {
				t.Fatal("caller ancestry lost")
			}
			snapshot, err := replacement.ReadExecutionSnapshot(ctx, next.AccountID, next.AppID, next.ID, bytes.Repeat([]byte{7}, 32))
			recoveryMust(t, err)
			if snapshot.Revision != 1 {
				t.Fatal("delegated snapshot lost")
			} // Saved work survives process replacement.
			_, err = pool.Exec(ctx, `UPDATE fused_app_tokens SET allowed_operations=ARRAY['unified_app:other'] WHERE id=$1`, record.AppTokenID)
			recoveryMust(t, err)
			// Revoking only the alias grant must fence effects even while the token remains valid.
			if err := replacement.CheckExecutionAttempt(ctx, next.AccountID, next.AppID, next.ID); err == nil {
				t.Fatal("removed alias still authorized")
			}
			_, err = replacement.AuthorizeExecutionRecovery(ctx, next.AccountID, next.AppID, next.ID)
			if err == nil {
				t.Fatal("removed alias authorized recovery")
			} // Background admission uses the same live predicate.
			_, err = pool.Exec(ctx, `UPDATE fused_app_tokens SET allowed_operations=ARRAY['unified_app:child'] WHERE id=$1`, record.AppTokenID)
			recoveryMust(t, err)
			_, err = pool.Exec(ctx, `UPDATE fused_apps SET status='building' WHERE app_id=$1`, caller)
			recoveryMust(t, err)
			// A retained target cannot execute on behalf of a caller that is no longer runnable.
			if err := replacement.CheckExecutionAttempt(ctx, next.AccountID, next.AppID, next.ID); err == nil {
				t.Fatal("retired caller authorized")
			}
		})
	}
}

// TestExecutionRecoveryNestedAutomation preserves tokenless root provenance without assigning child webhook deliveries.
func TestExecutionRecoveryNestedAutomation(t *testing.T) {
	repository, pool, ctx, record, _ := newUnifiedWebhookDatabase(t)
	middleFamily, middle := seedRecoveryConsumer(t, ctx, pool, record, "unified_app")
	parent := record
	parent.AppID, parent.AppFamilyID = middle, middleFamily
	_, root := seedRecoveryConsumer(t, ctx, pool, parent, "unified_app")
	record.SourceWebhookEventID = ""
	record.Recovery = &ExecutionRecoveryPolicy{Mode: "automatic", MaxAttempts: 3, BackoffSeconds: 1}
	record.RecoveryOrigin = &ExecutionRecoveryOrigin{AppID: root, WebhookEventID: uuid.NewString(), Calls: []ExecutionRecoveryCall{{CallerID: root, TargetID: middle, Alias: "child"}, {CallerID: middle, TargetID: record.AppID, Alias: "child"}}}
	recoveryMust(t, repository.CreateExecutionResult(ctx, record))
	_, err := repository.AuthorizeExecutionRecovery(ctx, record.AccountID, record.AppID, record.ID)
	recoveryMust(t, err)
	// Retirement anywhere in the retained chain must fence the descendant, not just its immediate parent.
	_, err = pool.Exec(ctx, `UPDATE fused_app_families SET unified_active_app_id=NULL WHERE unified_active_app_id=$1`, root)
	recoveryMust(t, err)
	if err := repository.CheckExecutionAttempt(ctx, record.AccountID, record.AppID, record.ID); err == nil {
		t.Fatal("retired root retained descendant authority")
	}
	// A malformed chain cannot be admitted merely because every referenced app exists.
	record.ID = uuid.New()
	record.RecoveryOrigin.Calls[1].CallerID = root
	if err := repository.CreateExecutionResult(ctx, record); err == nil {
		t.Fatal("disconnected ancestry admitted")
	}
}

// recoveryPromotionFixture holds one isolated Postgres caller+target family pair for testing
// Manifest v2 recoveryOriginAuthority promotion following, SemVer constraints, and export guards.
type recoveryPromotionFixture struct {
	repo           *postgresStore
	pool           *pgxpool.Pool
	ctx            context.Context
	accountID      uuid.UUID
	targetFamilyID uuid.UUID
	baseTargetID   uuid.UUID
	callerFamilyID uuid.UUID
	callerAppID    uuid.UUID
	tokenID        uuid.UUID
}

// seedV2PromotionConsumer inserts a caller app (sdk, mcp, or unified_app with optional Manifest v2
// or v1 bundle) bound to target's baseline app version (including app_family_id) and issues an
// active runtime token authorizing unified_app:child.
func seedV2PromotionConsumer(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	repo *postgresStore,
	baseRecord ExecutionResult,
	callerKind string,
	callerManifestJSON json.RawMessage,
) recoveryPromotionFixture {
	t.Helper()
	callerFamilyID, callerAppID, planID, tokenID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	name := "recovery-v2-caller:" + callerAppID.String()
	// Clean up all fixture rows created for this consumer and any promoted target versions.
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_app_tokens WHERE app_family_id=$1`, callerFamilyID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_unified_app_bundles WHERE app_id=$1`, callerAppID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_apps WHERE app_id=$1`, callerAppID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_app_families WHERE app_family_id=$1`, callerFamilyID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_config_plans WHERE id=$1`, planID)
	})
	_, err := pool.Exec(ctx, `INSERT INTO fused_app_families(app_family_id,account_id,kind,canonical_name,display_name,target_language,owner_team_id)
      SELECT $1,$2,$3,$4,'V2 Recovery Caller',CASE WHEN $3='mcp' THEN NULL ELSE 'typescript' END,owner_team_id
      FROM fused_app_families WHERE app_family_id=$5`, callerFamilyID, baseRecord.AccountID, callerKind, name, baseRecord.AppFamilyID)
	recoveryMust(t, err)
	callerSourceHash := "sha256:" + strings.Repeat("c", 64)
	callerBundleDigest := "sha256:" + strings.Repeat("d", 64)
	_, err = pool.Exec(ctx, `INSERT INTO fused_apps(app_id,app_family_id,account_id,version,config_key,source_hash,bundle_digest,status,selections)
      VALUES($1,$2,$3,'1.0.0',$4,$5,$6,'active','[]')`, callerAppID, callerFamilyID, baseRecord.AccountID, name, callerSourceHash, callerBundleDigest)
	recoveryMust(t, err)
	// Activate the unified_active_app_id pointer only when caller is a unified_app family.
	if callerKind == "unified_app" {
		_, err = pool.Exec(ctx, `UPDATE fused_app_families SET unified_active_app_id=$2 WHERE app_family_id=$1`, callerFamilyID, callerAppID)
		recoveryMust(t, err)
	}
	// Seed a bundle row whenever callerManifestJSON is provided so v2 vs v1 vs corrupt manifests can be tested.
	if len(callerManifestJSON) > 0 {
		_, err = pool.Exec(ctx, `INSERT INTO fused_unified_app_bundles(app_id,source_hash,bundle_js,manifest)
          VALUES($1,$2,'/* caller */',$3::jsonb)`, callerAppID, callerSourceHash, string(callerManifestJSON))
		recoveryMust(t, err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO fused_config_plans(id,config_key,config_type,source_hash,status,resolved_payload,required_permissions,owner_team_id)
      SELECT $1,$2,$3,$4,'applied',
        jsonb_build_object('unified_apps',jsonb_build_array(jsonb_build_object(
          'alias','child',
          'app_family_id',a.app_family_id,
          'app_id',a.app_id,
          'source_hash',a.source_hash,
          'bundle_digest',a.bundle_digest
        ))),'[]',f.owner_team_id
      FROM fused_apps a JOIN fused_app_families f ON f.app_family_id=a.app_family_id WHERE a.app_id=$5`,
		planID, name, callerKind, callerSourceHash, baseRecord.AppID)
	recoveryMust(t, err)
	_, err = repo.CreateAppToken(ctx, AppTokenIssue{
		ID:          tokenID,
		AppFamilyID: callerFamilyID,
		TokenHash:   strings.ReplaceAll(tokenID.String(), "-", "") + strings.Repeat("b", 32),
		Name:        "v2-recovery-token",
		BindingMode: AppTokenBindingDynamic,
		Policy:      AppTokenPolicy{AllowedOperations: []string{"unified_app:child"}},
	})
	recoveryMust(t, err)
	return recoveryPromotionFixture{
		repo:           repo,
		pool:           pool,
		ctx:            ctx,
		accountID:      baseRecord.AccountID,
		targetFamilyID: baseRecord.AppFamilyID,
		baseTargetID:   baseRecord.AppID,
		callerFamilyID: callerFamilyID,
		callerAppID:    callerAppID,
		tokenID:        tokenID,
	}
}

// promoteV2TargetVersion inserts a new immutable version row and bundle into targetFamilyID and
// advances fused_app_families.unified_active_app_id to the new app ID.
func (f recoveryPromotionFixture) promoteV2TargetVersion(t *testing.T, version string, manifestJSON json.RawMessage) uuid.UUID {
	t.Helper()
	newAppID := uuid.New()
	srcHash := "sha256:" + strings.ReplaceAll(newAppID.String(), "-", "") + strings.Repeat("e", 32)
	bundleJS := "/* target " + version + " */"
	bundleDigest := UnifiedAppBundleDigest([]byte(bundleJS))
	// Clean up promoted target versions and their execution results after the test finishes.
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `UPDATE fused_app_families SET unified_active_app_id=$2 WHERE app_family_id=$1 AND unified_active_app_id=$3`, f.targetFamilyID, f.baseTargetID, newAppID)
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM fused_unified_app_recovery WHERE app_id=$1`, newAppID)
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM fused_unified_app_results WHERE app_id=$1`, newAppID)
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM fused_unified_app_bundles WHERE app_id=$1`, newAppID)
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM fused_apps WHERE app_id=$1`, newAppID)
	})
	// Remove any unused pre-seeded fixture version row (such as newUnifiedWebhookDatabase's 2.0.0 placeholder)
	// before inserting our controlled Manifest v2 version under (targetFamilyID, version).
	_, err := f.pool.Exec(f.ctx, `DELETE FROM fused_apps WHERE app_family_id=$1 AND version=$2 AND app_id<>$3`, f.targetFamilyID, version, f.baseTargetID)
	recoveryMust(t, err)
	_, err = f.pool.Exec(f.ctx, `INSERT INTO fused_apps(app_id,app_family_id,account_id,version,config_key,source_hash,bundle_digest,status,selections)
      VALUES($1,$2,$3,$4,$5,$6,$7,'active','[]')`,
		newAppID, f.targetFamilyID, f.accountID, version, "unified_app:target:"+newAppID.String(), srcHash, bundleDigest)
	recoveryMust(t, err)
	// Attach the provided manifest payload when non-empty to exercise v2, v1, and corrupt shapes.
	if len(manifestJSON) > 0 {
		_, err = f.pool.Exec(f.ctx, `INSERT INTO fused_unified_app_bundles(app_id,source_hash,bundle_js,manifest)
          VALUES($1,$2,$3,$4::jsonb)`, newAppID, srcHash, bundleJS, string(manifestJSON))
		recoveryMust(t, err)
	}
	_, err = f.pool.Exec(f.ctx, `UPDATE fused_app_families SET unified_active_app_id=$2 WHERE app_family_id=$1`, f.targetFamilyID, newAppID)
	recoveryMust(t, err)
	return newAppID
}

// buildDelegatedRecord builds an automatic-recovery ExecutionResult targeting targetAppID from f.callerAppID.
func (f recoveryPromotionFixture) buildDelegatedRecord(targetAppID uuid.UUID, version string) ExecutionResult {
	return ExecutionResult{
		ID:             uuid.New(),
		AccountID:      f.accountID,
		AppFamilyID:    f.targetFamilyID,
		AppID:          targetAppID,
		AppVersion:     version,
		AppTokenID:     f.tokenID,
		ReadHandleHash: strings.Repeat("1", 64),
		Status:         "queued",
		Input:          json.RawMessage(`{"team":"support"}`),
		Mode:           "live",
		Recovery:       &ExecutionRecoveryPolicy{Mode: "automatic", MaxAttempts: 3, BackoffSeconds: 1},
		RecoveryOrigin: &ExecutionRecoveryOrigin{
			AppID: f.callerAppID,
			Calls: []ExecutionRecoveryCall{{CallerID: f.callerAppID, TargetID: targetAppID, Alias: "child"}},
		},
	}
}

// marshalTestCallerV2Manifest builds a minimal Manifest v2 caller document declaring one useApp dependency.
func marshalTestCallerV2Manifest(t *testing.T, targetFamilyID uuid.UUID, versionConstraint string, calledExports []string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"apps": []map[string]any{{
			"localId":           "child",
			"name":              "target",
			"targetFamilyId":    targetFamilyID.String(),
			"versionConstraint": versionConstraint,
			"calledExports":     calledExports,
		}},
	})
	recoveryMust(t, err)
	return raw
}

// marshalTestTargetV2Manifest builds a minimal Manifest v2 target document declaring exports.
func marshalTestTargetV2Manifest(t *testing.T, exports map[string]string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"exports":       exports,
	})
	recoveryMust(t, err)
	return raw
}

// TestExecutionRecoveryManifestV2PromotionAuthority verifies recoveryOriginAuthority enforces:
// (1) compatible minor promotion under @1 and ^1.0.0 across Create/Authorize/Check/Due queries,
// (2) major mismatch rejection, (3) caret lower-bound rejection (^2.1.0 vs 2.0.0/2.1.0-alpha.1)
// and admission (2.1.0/2.2.0) matching MatchesSemverConstraint, (4) removed calledExports &
// wildcard "*" ambiguity rejection plus corrupt JSONB crash resistance, and (5) strict exact-pin
// enforcement for sdk, mcp, and v1 unified_app callers.
func TestExecutionRecoveryManifestV2PromotionAuthority(t *testing.T) {
	t.Run("compatible_minor_and_major_mismatch_under_at_major", func(t *testing.T) {
		repo, pool, ctx, baseRec, _ := newUnifiedWebhookDatabase(t)
		callerManifest := marshalTestCallerV2Manifest(t, baseRec.AppFamilyID, "@1", []string{"lookupOnCall"})
		f := seedV2PromotionConsumer(t, ctx, pool, repo, baseRec, "unified_app", callerManifest)

		// 1. Compatible 1.1.0 promotion under @1 must be admitted across all recovery queries.
		v110ID := f.promoteV2TargetVersion(t, "1.1.0", marshalTestTargetV2Manifest(t, map[string]string{"lookupOnCall": "entry_lookup"}))
		rec110 := f.buildDelegatedRecord(v110ID, "1.1.0")
		recoveryMust(t, repo.CreateExecutionResult(ctx, rec110))
		if _, err := repo.AuthorizeExecutionRecovery(ctx, rec110.AccountID, rec110.AppID, rec110.ID); err != nil {
			t.Fatalf("AuthorizeExecutionRecovery(1.1.0 under @1) failed: %v", err)
		}
		if err := repo.CheckExecutionAttempt(ctx, rec110.AccountID, rec110.AppID, rec110.ID); err != nil {
			t.Fatalf("CheckExecutionAttempt(1.1.0 under @1) failed: %v", err)
		}
		_, err := pool.Exec(ctx, `UPDATE fused_unified_app_recovery SET lease_until=NOW()-INTERVAL '1 second' WHERE execution_id=$1`, rec110.ID)
		recoveryMust(t, err)
		due, err := repo.DueExecutionRecoveries(ctx)
		recoveryMust(t, err)
		// DueExecutionRecoveries must discover the promoted 1.1.0 delegated execution.
		if len(due) != 1 || due[0].ID != rec110.ID {
			t.Fatalf("expected DueExecutionRecoveries to return 1.1.0 execution %s, got %+v", rec110.ID, due)
		}

		// 2. Major bump 2.0.0 under @1 must fail closed in validateRecoveryOrigin and fence 1.1.0.
		v200ID := f.promoteV2TargetVersion(t, "2.0.0", marshalTestTargetV2Manifest(t, map[string]string{"lookupOnCall": "entry_lookup"}))
		rec200 := f.buildDelegatedRecord(v200ID, "2.0.0")
		if err := repo.CreateExecutionResult(ctx, rec200); err == nil {
			t.Fatal("expected major mismatch 2.0.0 under @1 to be rejected")
		}
		// Promoting away to 2.0.0 must also fence the previously admitted 1.1.0 attempt.
		if err := repo.CheckExecutionAttempt(ctx, rec110.AccountID, rec110.AppID, rec110.ID); err == nil {
			t.Fatal("expected promoted-away 1.1.0 attempt to be fenced after 2.0.0 promotion")
		}
	})

	t.Run("caret_lower_bound_matches_MatchesSemverConstraint", func(t *testing.T) {
		repo, pool, ctx, baseRec, _ := newUnifiedWebhookDatabase(t)
		const constraint = "^2.1.0"
		callerManifest := marshalTestCallerV2Manifest(t, baseRec.AppFamilyID, constraint, []string{"lookupOnCall"})
		f := seedV2PromotionConsumer(t, ctx, pool, repo, baseRec, "unified_app", callerManifest)
		exports := marshalTestTargetV2Manifest(t, map[string]string{"lookupOnCall": "entry_lookup"})

		for _, tc := range []struct {
			version string
			wantOK  bool
		}{
			{version: "2.0.0", wantOK: false},
			{version: "2.1.0-alpha.1", wantOK: false},
			{version: "2.1.0", wantOK: true},
			{version: "2.1.0+build.9", wantOK: true},
			{version: "2.2.0", wantOK: true},
			{version: "3.0.0", wantOK: false},
			{version: "not-a-semver", wantOK: false},
		} {
			// Verify Go MatchesSemverConstraint agrees with our expected SQL decision on every version.
			goMatched, goErr := MatchesSemverConstraint(tc.version, constraint)
			if goErr != nil || goMatched != tc.wantOK {
				t.Fatalf("MatchesSemverConstraint(%q, %q) = (%v, %v), want (%v, nil)", tc.version, constraint, goMatched, goErr, tc.wantOK)
			}
			targetID := f.promoteV2TargetVersion(t, tc.version, exports)
			rec := f.buildDelegatedRecord(targetID, tc.version)
			err := repo.CreateExecutionResult(ctx, rec)
			// Enforce exact admission/rejection parity between SQL recoveryOriginAuthority and Go MatchesSemverConstraint.
			if tc.wantOK && err != nil {
				t.Fatalf("version %q under %q unexpectedly rejected: %v", tc.version, constraint, err)
			}
			if !tc.wantOK && err == nil {
				t.Fatalf("version %q under %q unexpectedly admitted", tc.version, constraint)
			}
			// Also confirm AuthorizeExecutionRecovery admits compatible versions cleanly.
			if tc.wantOK {
				if _, authErr := repo.AuthorizeExecutionRecovery(ctx, rec.AccountID, rec.AppID, rec.ID); authErr != nil {
					t.Fatalf("AuthorizeExecutionRecovery(%q under %q) failed: %v", tc.version, constraint, authErr)
				}
			}
		}
	})

	t.Run("calledExports_removal_wildcard_ambiguity_and_corrupt_jsonb", func(t *testing.T) {
		repo, pool, ctx, baseRec, _ := newUnifiedWebhookDatabase(t)
		callerManifest := marshalTestCallerV2Manifest(t, baseRec.AppFamilyID, "^1.0.0", []string{"lookupOnCall"})
		f := seedV2PromotionConsumer(t, ctx, pool, repo, baseRec, "unified_app", callerManifest)

		// 1. Removing the called export on promoted 1.1.0 must fail closed.
		vMissingExp := f.promoteV2TargetVersion(t, "1.1.0", marshalTestTargetV2Manifest(t, map[string]string{"otherExport": "entry_other"}))
		if err := repo.CreateExecutionResult(ctx, f.buildDelegatedRecord(vMissingExp, "1.1.0")); err == nil {
			t.Fatal("expected promoted target missing calledExport lookupOnCall to be rejected")
		}

		// 2. Wildcard "*" must admit a single-export target and reject a 2-export target.
		wildcardManifest := marshalTestCallerV2Manifest(t, baseRec.AppFamilyID, "@1", []string{"*"})
		fw := seedV2PromotionConsumer(t, ctx, pool, repo, baseRec, "unified_app", wildcardManifest)
		vSingleExp := fw.promoteV2TargetVersion(t, "1.1.1", marshalTestTargetV2Manifest(t, map[string]string{"lookupOnCall": "entry_lookup"}))
		recoveryMust(t, repo.CreateExecutionResult(ctx, fw.buildDelegatedRecord(vSingleExp, "1.1.1")))
		vTwoExp := fw.promoteV2TargetVersion(t, "1.1.2", marshalTestTargetV2Manifest(t, map[string]string{"lookupOnCall": "entry_lookup", "extra": "entry_extra"}))
		if err := repo.CreateExecutionResult(ctx, fw.buildDelegatedRecord(vTwoExp, "1.1.2")); err == nil {
			t.Fatal("expected wildcard * caller to reject promoted target exposing 2 exports")
		}

		// 3. Corrupt non-array manifest.apps and non-object target exports must fail closed without SQL runtime errors.
		corruptCaller := seedV2PromotionConsumer(t, ctx, pool, repo, baseRec, "unified_app", json.RawMessage(`{"schemaVersion":2,"apps":"corrupt-not-array"}`))
		vCorruptTarget := corruptCaller.promoteV2TargetVersion(t, "1.1.3", json.RawMessage(`{"schemaVersion":2,"exports":["not-an-object"]}`))
		if err := repo.CreateExecutionResult(ctx, corruptCaller.buildDelegatedRecord(vCorruptTarget, "1.1.3")); err != ErrExecutionRecoveryOrigin {
			t.Fatalf("expected ErrExecutionRecoveryOrigin (not SQL crash) on corrupt JSONB, got %v", err)
		}
		// DueExecutionRecoveries must also execute cleanly without raising a Postgres JSONB error.
		if _, err := repo.DueExecutionRecoveries(ctx); err != nil {
			t.Fatalf("DueExecutionRecoveries errored with corrupt JSONB rows present: %v", err)
		}
	})

	t.Run("sdk_mcp_and_v1_unified_app_stay_strictly_exact_pinned", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			kind     string
			manifest json.RawMessage
		}{
			{name: "sdk", kind: "sdk", manifest: nil},
			{name: "mcp", kind: "mcp", manifest: nil},
			{name: "v1_unified_app", kind: "unified_app", manifest: json.RawMessage(`{"schemaVersion":1,"apps":[{"localId":"child","targetFamilyId":"00000000-0000-0000-0000-000000000000","versionConstraint":"@1","calledExports":["lookupOnCall"]}]}`)},
			{name: "string_schemaVersion_rejected", kind: "unified_app", manifest: json.RawMessage(`{"schemaVersion":"2","apps":[{"localId":"child","targetFamilyId":"00000000-0000-0000-0000-000000000000","versionConstraint":"@1","calledExports":["lookupOnCall"]}]}`)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				repo, pool, ctx, baseRec, _ := newUnifiedWebhookDatabase(t)
				manifest := tc.manifest
				// Substitute the live targetFamilyID when testing non-v2/string schemaVersion manifests.
				if len(manifest) > 0 {
					manifest = json.RawMessage(strings.ReplaceAll(string(manifest), "00000000-0000-0000-0000-000000000000", baseRec.AppFamilyID.String()))
				}
				f := seedV2PromotionConsumer(t, ctx, pool, repo, baseRec, tc.kind, manifest)
				// Exact baseline target remains admitted for all caller kinds.
				recoveryMust(t, repo.CreateExecutionResult(ctx, f.buildDelegatedRecord(baseRec.AppID, "1.0.0")))
				// Promoting target 1.0.0 -> 1.1.0 must NOT be followed by sdk, mcp, v1, or string-schemaVersion callers.
				v110ID := f.promoteV2TargetVersion(t, "1.1.0", marshalTestTargetV2Manifest(t, map[string]string{"lookupOnCall": "entry_lookup"}))
				if err := repo.CreateExecutionResult(ctx, f.buildDelegatedRecord(v110ID, "1.1.0")); err == nil {
					t.Fatalf("expected %s caller to remain strictly exact-pinned after 1.1.0 promotion", tc.name)
				}
			})
		}
	})
}
