package store

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/shared/db"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/webhooklifecycle"
	"github.com/google/uuid"
)

// strPtr allocates a string pointer for nullable column fixtures.
func strPtr(s string) *string { return &s }

// TestWebhookLifecycleAppColumnsRoundTrip verifies persistence, conflict preservation,
// rotation propagation, cleanup-block recording, and ambiguous-register pausing for the
// five Stage 5.3 nullable columns on fused_webhook_lifecycle_subscriptions.
func TestWebhookLifecycleAppColumnsRoundTrip(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	// Fail loudly instead of silently skipping when live PostgreSQL is not configured.
	if dsn == "" {
		t.Fatal("DATABASE_URL is required for TestWebhookLifecycleAppColumnsRoundTrip")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := db.InitEnginePostgres(ctx, dsn)
	if err != nil {
		t.Fatalf("InitEnginePostgres: %v", err)
	}
	defer pool.Close()

	pgStore := &postgresStore{db: pool}
	cached := NewCachedStore(pgStore, nil)
	subStore := cached.(WebhookSubscriptionStore)
	appLifeStore := cached.(WebhookSubscriptionAppLifecycleStore)

	teamID := seedAppOwnerTeam(t, ctx, pool)
	bucket, err := pgStore.CreateBucket(ctx, "wh-stage53-"+uuid.NewString(), false)
	if err != nil {
		t.Fatalf("seed bucket: %v", err)
	}
	bucketID := bucket.ID
	webhookID := uuid.New()
	serviceID := uuid.New()
	serviceVersionID := uuid.New()
	familyID := uuid.New()
	appID := uuid.New()
	regEntry := "entry_wh_reg"
	remEntry := "entry_wh_rem"

	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_webhook_lifecycle_subscriptions WHERE webhook_id = $1`, webhookID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_workspace_webhooks WHERE id = $1`, webhookID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_buckets WHERE id = $1`, bucketID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_teams WHERE id = $1`, teamID)
	})

	if _, err := pool.Exec(ctx, `
		INSERT INTO fused_workspace_webhooks (id, service_id, service_version_id, label, slug, auth_type, callback_url, owning_config_key, managed_bucket_id)
		VALUES ($1, $2, $3, $4, $5, 'none', 'https://engine.test/wh', $6, $7)`,
		webhookID, serviceID, serviceVersionID, "lbl-"+webhookID.String()[:8], "slug-"+webhookID.String()[:8], "webhook:"+webhookID.String()[:8], bucketID); err != nil {
		t.Fatalf("seed webhook: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	saved, err := subStore.UpsertPendingWebhookSubscription(ctx, WebhookSubscription{
		WebhookID:              webhookID,
		ServiceID:              serviceID,
		ServiceVersionID:       serviceVersionID,
		BucketID:               bucketID,
		Scope:                  webhooklifecycle.ScopeWorkspace,
		NextActionAt:           now,
		RegisteringAppFamilyID: &familyID,
		RegisteringAppID:       &appID,
		RegisterHookEntryID:    strPtr(regEntry),
		RemoveHookEntryID:      strPtr(remEntry),
	})
	if err != nil {
		t.Fatalf("UpsertPendingWebhookSubscription: %v", err)
	}
	if saved.RegisteringAppFamilyID == nil || *saved.RegisteringAppFamilyID != familyID ||
		saved.RegisteringAppID == nil || *saved.RegisteringAppID != appID ||
		saved.RegisterHookEntryID == nil || *saved.RegisterHookEntryID != regEntry ||
		saved.RemoveHookEntryID == nil || *saved.RemoveHookEntryID != remEntry ||
		saved.CleanupBlockedReason != nil {
		t.Fatalf("unexpected round-tripped columns: %+v", saved)
	}

	// Re-upserting with a newer appID must preserve the original registering attribution.
	newerAppID := uuid.New()
	reupserted, err := subStore.UpsertPendingWebhookSubscription(ctx, WebhookSubscription{
		WebhookID:           webhookID,
		ServiceID:           serviceID,
		ServiceVersionID:    serviceVersionID,
		BucketID:            bucketID,
		Scope:               webhooklifecycle.ScopeWorkspace,
		NextActionAt:        now,
		RegisteringAppID:    &newerAppID,
		RegisterHookEntryID: strPtr("other_reg"),
	})
	if err != nil {
		t.Fatalf("re-upsert: %v", err)
	}
	if reupserted.RegisteringAppID == nil || *reupserted.RegisteringAppID != appID ||
		reupserted.RegisterHookEntryID == nil || *reupserted.RegisterHookEntryID != regEntry {
		t.Fatalf("re-upsert overwrote original registering attribution: %+v", reupserted)
	}

	// Claim and verify ambiguous registration pauses retries in the far future.
	claims, err := subStore.ClaimDueWebhookSubscriptions(ctx, "worker-53", now.Add(time.Second), now.Add(time.Minute), 10)
	if err != nil || len(claims) == 0 {
		t.Fatalf("ClaimDueWebhookSubscriptions: len=%d err=%v", len(claims), err)
	}
	var claimed *WebhookSubscription
	for i := range claims {
		if claims[i].Subscription.ID == saved.ID {
			claimed = &claims[i].Subscription
			break
		}
	}
	if claimed == nil {
		t.Fatalf("expected subscription %s in claims", saved.ID)
	}
	ok, err := appLifeStore.RecordWebhookSubscriptionAmbiguousRegistration(ctx, claimed.ID, "worker-53", "register_outcome_ambiguous", now.Add(2*time.Second))
	if err != nil || !ok {
		t.Fatalf("RecordWebhookSubscriptionAmbiguousRegistration: ok=%v err=%v", ok, err)
	}
	got, err := subStore.GetPrimaryWebhookSubscription(ctx, webhookID, nil)
	if err != nil {
		t.Fatalf("GetPrimaryWebhookSubscription: %v", err)
	}
	if got.LastErrorCode != "register_outcome_ambiguous" || got.NextActionAt.Year() < 9000 {
		t.Fatalf("expected ambiguous registration parked in far future, got code=%q next=%v", got.LastErrorCode, got.NextActionAt)
	}

	// Mark active directly after seeding so RotateWebhookSubscription can promote a replacement row.
	if _, err := pool.Exec(ctx, `UPDATE fused_webhook_lifecycle_subscriptions SET status = 'active', remote_id = 'rem_orig', next_action_at = NOW() - INTERVAL '1 minute' WHERE id = $1`, saved.ID); err != nil {
		t.Fatalf("mark active for rotation: %v", err)
	}
	rotClaims, err := subStore.ClaimDueWebhookSubscriptions(ctx, "worker-53-rot", now.Add(5*time.Second), now.Add(2*time.Minute), 10)
	if err != nil || len(rotClaims) == 0 {
		t.Fatalf("ClaimDueWebhookSubscriptions active: len=%d err=%v", len(rotClaims), err)
	}
	var rotClaimed *WebhookSubscription
	for i := range rotClaims {
		// Isolate the row created by this test when shared tables contain other fixtures.
		if rotClaims[i].Subscription.ID == saved.ID {
			rotClaimed = &rotClaims[i].Subscription
			break
		}
	}
	if rotClaimed == nil {
		t.Fatalf("expected active subscription %s in rotation claims", saved.ID)
	}
	replacement, rotated, err := subStore.RotateWebhookSubscription(ctx, rotClaimed.ID, "worker-53-rot", WebhookSubscription{
		WebhookID:              webhookID,
		ServiceID:              serviceID,
		ServiceVersionID:       serviceVersionID,
		BucketID:               bucketID,
		Scope:                  webhooklifecycle.ScopeWorkspace,
		ChannelID:              "chan-53-rot-" + uuid.NewString()[:8],
		RemoteID:               "rem_rot",
		State:                  json.RawMessage(`{"cursor":"c1"}`),
		NextActionAt:           now.Add(time.Hour),
		RegisteringAppFamilyID: rotClaimed.RegisteringAppFamilyID,
		RegisteringAppID:       rotClaimed.RegisteringAppID,
		RegisterHookEntryID:    rotClaimed.RegisterHookEntryID,
		RemoveHookEntryID:      rotClaimed.RemoveHookEntryID,
	}, now.Add(5*time.Minute), now.Add(6*time.Second))
	// Rotation must commit cleanly and copy all four immutable registering attribution columns.
	if err != nil || !rotated || replacement == nil {
		t.Fatalf("RotateWebhookSubscription: rotated=%v err=%v", rotated, err)
	}
	if replacement.RegisteringAppFamilyID == nil || *replacement.RegisteringAppFamilyID != familyID ||
		replacement.RegisteringAppID == nil || *replacement.RegisteringAppID != appID ||
		replacement.RegisterHookEntryID == nil || *replacement.RegisterHookEntryID != regEntry ||
		replacement.RemoveHookEntryID == nil || *replacement.RemoveHookEntryID != remEntry {
		t.Fatalf("rotation lost registering attribution columns: %+v", replacement)
	}

	// Mark blocked cleanup after re-leasing the draining predecessor and confirm cleanup_blocked_reason persists.
	if _, err := pool.Exec(ctx, `UPDATE fused_webhook_lifecycle_subscriptions SET status = 'draining', next_action_at = NOW() - INTERVAL '1 minute' WHERE id = $1`, saved.ID); err != nil {
		t.Fatalf("mark draining: %v", err)
	}
	claims, err = subStore.ClaimDueWebhookSubscriptions(ctx, "worker-53b", now.Add(7*time.Second), now.Add(2*time.Minute), 10)
	if err != nil || len(claims) == 0 {
		t.Fatalf("ClaimDueWebhookSubscriptions draining: len=%d err=%v", len(claims), err)
	}
	ok, err = appLifeStore.RecordWebhookSubscriptionCleanupBlocked(ctx, saved.ID, "worker-53b", "credential_revoked", "provider_unauthorized", now.Add(8*time.Second))
	if err != nil || !ok {
		t.Fatalf("RecordWebhookSubscriptionCleanupBlocked: ok=%v err=%v", ok, err)
	}
	var blockedReason *string
	var nextAction time.Time
	if err := pool.QueryRow(ctx, `SELECT cleanup_blocked_reason, next_action_at FROM fused_webhook_lifecycle_subscriptions WHERE id = $1`, saved.ID).Scan(&blockedReason, &nextAction); err != nil {
		t.Fatalf("read cleanup_blocked_reason: %v", err)
	}
	if blockedReason == nil || *blockedReason != "credential_revoked" || nextAction.Year() < 9000 {
		t.Fatalf("unexpected cleanup blocked state: reason=%v next=%v", blockedReason, nextAction)
	}
}

// TestTriggerMaterializationAndDeduplicationAcrossPromotion verifies Manifest v2 trigger
// materialization without webhook_attachment, multi-trigger execution isolation, and
// per-trigger deduplication across v1 -> v2 promotion.
func TestTriggerMaterializationAndDeduplicationAcrossPromotion(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	// Fail loudly instead of silently skipping when live PostgreSQL is not configured.
	if dsn == "" {
		t.Fatal("DATABASE_URL is required for TestTriggerMaterializationAndDeduplicationAcrossPromotion")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := db.InitEnginePostgres(ctx, dsn)
	if err != nil {
		t.Fatalf("InitEnginePostgres: %v", err)
	}
	defer pool.Close()

	pgStore := &postgresStore{db: pool}
	teamID := seedAppOwnerTeam(t, ctx, pool)
	accountID := uuid.New()
	familyID := uuid.New()
	v1AppID := uuid.New()
	v2AppID := uuid.New()
	serviceID := uuid.New()
	serviceVersionID := uuid.New()
	configKey := "unified_app:trigger53:" + familyID.String()

	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_unified_app_trigger_deliveries WHERE app_family_id = $1`, familyID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_unified_app_triggers WHERE app_family_id = $1`, familyID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_unified_app_results WHERE app_family_id = $1`, familyID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_apps WHERE app_family_id = $1`, familyID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_app_families WHERE app_family_id = $1`, familyID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_teams WHERE id = $1`, teamID)
	})

	if _, err := pool.Exec(ctx, `
		INSERT INTO fused_app_families (app_family_id, account_id, kind, canonical_name, display_name, target_language, owner_team_id)
		VALUES ($1, $2, 'unified_app', $3, 'Trigger 53', 'typescript', $4)`,
		familyID, accountID, configKey, teamID); err != nil {
		t.Fatalf("seed family: %v", err)
	}
	selections, _ := json.Marshal([]models.SDKSelection{})
	digest := UnifiedAppBundleDigest([]byte("bundle"))
	if _, err := pool.Exec(ctx, `
		INSERT INTO fused_apps (app_id, app_family_id, account_id, version, config_key, source_hash, bundle_digest, status, scope_schema_version, selections)
		VALUES
			($1, $3, $4, '1.0.0', $5, 'sha256:t53', $6, 'active', $7, $8),
			($2, $3, $4, '2.0.0', $5 || '-v2', 'sha256:t53', $6, 'active', $7, $8)`,
		v1AppID, v2AppID, familyID, accountID, configKey, digest, models.AppScopeSchemaVersion, selections); err != nil {
		t.Fatalf("seed apps: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE fused_app_families SET unified_active_app_id = $2 WHERE app_family_id = $1`, familyID, v1AppID); err != nil {
		t.Fatalf("set active v1: %v", err)
	}
	manifest := json.RawMessage(`{
		"services": [{"localId":"svc_gh","serviceId":"` + serviceID.String() + `","serviceVersionId":"` + serviceVersionID.String() + `"}],
		"triggers": [
			{"id":"trg_a","kind":"event","sourceRef":"svc_gh","eventName":"issue.opened","scope":"tenant","handlerEntryId":"entry_a","operationIds":["op_1"]},
			{"id":"trg_b","kind":"event","sourceRef":"svc_gh","eventName":"issue.opened","scope":"tenant","handlerEntryId":"entry_b","operationIds":["op_2"]}
		]
	}`)
	if _, err := pool.Exec(ctx, `
		INSERT INTO fused_unified_app_bundles (app_id, source_hash, bundle_js, manifest)
		VALUES ($1, 'sha256:t53', 'bundle', $3::jsonb), ($2, 'sha256:t53', 'bundle', $3::jsonb)`,
		v1AppID, v2AppID, manifest); err != nil {
		t.Fatalf("seed bundles: %v", err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	if err := MaterializeUnifiedAppTriggersTx(ctx, tx, v1AppID, accountID, familyID, manifest); err != nil {
		t.Fatalf("MaterializeUnifiedAppTriggersTx v1: %v", err)
	}
	if err := MaterializeUnifiedAppTriggersTx(ctx, tx, v2AppID, accountID, familyID, manifest); err != nil {
		t.Fatalf("MaterializeUnifiedAppTriggersTx v2: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit tx: %v", err)
	}

	// Discover promoted v2 target with NO fused_config_states webhook_attachment row at all.
	target, err := pgStore.GetUnifiedAppTriggerTarget(ctx, familyID)
	if err != nil {
		t.Fatalf("GetUnifiedAppTriggerTarget: %v", err)
	}
	if len(target.Triggers) != 2 || target.Attachment != "" {
		t.Fatalf("expected 2 triggers and empty attachment, got len=%d attachment=%q", len(target.Triggers), target.Attachment)
	}
	if target.Triggers[0].ServiceID == nil || *target.Triggers[0].ServiceID != serviceID {
		t.Fatalf("expected resolved service_id %s, got %v", serviceID, target.Triggers[0].ServiceID)
	}

	// Reserve BOTH triggers for the exact same event on v1: both must be created once.
	regID := uuid.New()
	eventID := "evt-" + uuid.NewString()
	newRec := func(appID uuid.UUID, version string) ExecutionResult {
		return ExecutionResult{
			ID: uuid.New(), AccountID: accountID, AppFamilyID: familyID, AppID: appID,
			AppVersion: version, Status: "queued", Mode: "live", ReadHandleHash: strings.Repeat("a", 64),
			Input: json.RawMessage(`{"action":"opened"}`), SourceWebhookEventID: eventID,
		}
	}
	execA1 := newRec(v1AppID, "1.0.0")
	idA1, createdA1, err := pgStore.ReserveUnifiedAppTriggerExecution(ctx, "trg_a", regID, execA1)
	if err != nil || !createdA1 || idA1 != execA1.ID {
		t.Fatalf("trg_a v1 reserve: id=%v created=%v err=%v", idA1, createdA1, err)
	}
	execB1 := newRec(v1AppID, "1.0.0")
	idB1, createdB1, err := pgStore.ReserveUnifiedAppTriggerExecution(ctx, "trg_b", regID, execB1)
	if err != nil || !createdB1 || idB1 != execB1.ID {
		t.Fatalf("trg_b v1 reserve: id=%v created=%v err=%v", idB1, createdB1, err)
	}

	// Promote family from v1 to v2 and redeliver the exact same event: both triggers MUST deduplicate!
	if err := pgStore.PromoteUnifiedAppVersion(ctx, familyID, v2AppID, v1AppID); err != nil {
		t.Fatalf("PromoteUnifiedAppVersion: %v", err)
	}
	idA2, createdA2, err := pgStore.ReserveUnifiedAppTriggerExecution(ctx, "trg_a", regID, newRec(v2AppID, "2.0.0"))
	if err != nil || createdA2 || idA2 != execA1.ID {
		t.Fatalf("trg_a redelivery across promotion should dedupe: id=%v created=%v err=%v", idA2, createdA2, err)
	}
	idB2, createdB2, err := pgStore.ReserveUnifiedAppTriggerExecution(ctx, "trg_b", regID, newRec(v2AppID, "2.0.0"))
	if err != nil || createdB2 || idB2 != execB1.ID {
		t.Fatalf("trg_b redelivery across promotion should dedupe: id=%v created=%v err=%v", idB2, createdB2, err)
	}

	// Event triggers with an unknown sourceRef must fail closed instead of inserting unroutable rows.
	badManifest := json.RawMessage(`{
		"services": [{"localId":"svc_known","serviceId":"` + serviceID.String() + `","serviceVersionId":"` + serviceVersionID.String() + `"}],
		"triggers": [{"id":"trg_bad","kind":"event","sourceRef":"svc_missing","eventName":"issue.opened","scope":"tenant","handlerEntryId":"entry_bad","operationIds":[]}]
	}`)
	badTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin bad tx: %v", err)
	}
	defer badTx.Rollback(ctx)
	if err := MaterializeUnifiedAppTriggersTx(ctx, badTx, v2AppID, accountID, familyID, badManifest); err == nil {
		t.Fatal("expected MaterializeUnifiedAppTriggersTx to fail closed on unknown event trigger sourceRef")
	}

	// Expire one delivery fence and confirm bounded cleanup prunes it cleanly.
	if _, err := pool.Exec(ctx, `UPDATE fused_unified_app_trigger_deliveries SET expires_at = NOW() - INTERVAL '1 hour' WHERE app_family_id = $1 AND trigger_id = 'trg_a'`, familyID); err != nil {
		t.Fatalf("expire delivery: %v", err)
	}
	deleted, err := pgStore.DeleteExpiredUnifiedAppTriggerDeliveries(ctx, time.Now(), 100)
	if err != nil || deleted != 1 {
		t.Fatalf("DeleteExpiredUnifiedAppTriggerDeliveries: deleted=%d err=%v", deleted, err)
	}
}
