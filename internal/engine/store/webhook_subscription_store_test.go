package store

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/shared/db"
	"github.com/Usefused/engine/internal/shared/webhooklifecycle"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// sampleWorkspaceLifecycleConfig returns a valid workspace-scoped lifecycle contract for store tests.
func sampleWorkspaceLifecycleConfig() *webhooklifecycle.Config {
	return &webhooklifecycle.Config{
		Version: webhooklifecycle.Version,
		Scope:   webhooklifecycle.ScopeWorkspace,
		Verify:  &webhooklifecycle.VerifyConfig{Mode: webhooklifecycle.VerifyInherited},
		Register: webhooklifecycle.OperationStep{
			OperationID: "webhooks.create",
			Extract: &webhooklifecycle.ResponseExtract{
				RemoteIDPath:      "id",
				SigningSecretPath: "secret",
			},
		},
	}
}

// sampleConnectionLifecycleConfig returns a valid connection-scoped lifecycle contract for store tests.
func sampleConnectionLifecycleConfig() *webhooklifecycle.Config {
	return &webhooklifecycle.Config{
		Version: webhooklifecycle.Version,
		Scope:   webhooklifecycle.ScopeConnection,
		Register: webhooklifecycle.OperationStep{
			OperationID: "changes.watch",
			Extract: &webhooklifecycle.ResponseExtract{
				RemoteIDPath:    "id",
				ResourceIDPath:  "resourceId",
				ExpiresAtPath:   "expiration",
				ExpiresAtFormat: webhooklifecycle.ExpiryUnixMillis,
			},
		},
		Renewal: &webhooklifecycle.RenewalConfig{
			Strategy:            webhooklifecycle.RenewalRecreate,
			RequestedTTLSeconds: 86400,
			RenewBeforeSeconds:  14400,
			GraceWindowSeconds:  300,
		},
	}
}

// TestValidateWebhookRegistrationEnforcesManagedBindingConsistency proves managed config,
// lifecycle policy, and immutable managed bucket ID cannot be partially persisted.
func TestValidateWebhookRegistrationEnforcesManagedBindingConsistency(t *testing.T) {
	bucketID := uuid.New()
	base := WorkspaceWebhook{
		ServiceID: uuid.New(), ServiceVersionID: uuid.New(),
		Label: "managed", Slug: uuid.NewString(), OwningConfigKey: "webhook:managed",
	}
	valid := base
	valid.LifecyclePolicy = sampleWorkspaceLifecycleConfig()
	valid.ManagedConfig = &WebhookManagedConfig{AuthType: "api_key", Events: []string{"charge.succeeded"}}
	valid.ManagedBucketID = &bucketID
	// A complete managed registration passes repository validation.
	require.NoError(t, validateWebhookRegistration(valid, valid.OwningConfigKey))

	cases := []struct {
		name string
		row  WorkspaceWebhook
	}{
		{
			name: "managed config without bucket id",
			row: func() WorkspaceWebhook {
				v := valid
				v.ManagedBucketID = nil
				return v
			}(),
		},
		{
			name: "managed bucket id without managed config",
			row: func() WorkspaceWebhook {
				v := valid
				v.ManagedConfig = nil
				return v
			}(),
		},
		{
			name: "managed config without lifecycle policy",
			row: func() WorkspaceWebhook {
				v := valid
				v.LifecyclePolicy = nil
				return v
			}(),
		},
		{
			name: "invalid lifecycle policy",
			row: func() WorkspaceWebhook {
				v := valid
				v.LifecyclePolicy = &webhooklifecycle.Config{Version: 99, Scope: webhooklifecycle.ScopeWorkspace}
				return v
			}(),
		},
	}
	for _, tc := range cases {
		// Every incomplete or invalid managed combination must fail closed before SQL execution.
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorIs(t, validateWebhookRegistration(tc.row, tc.row.OwningConfigKey), ErrWorkspaceWebhookNotFound)
		})
	}
}

// TestMarshalWorkspaceWebhookBatchIncludesManagedLifecycleColumns verifies batch JSON serialization
// carries lifecycle_policy, managed_config, and managed_bucket_id atomically.
func TestMarshalWorkspaceWebhookBatchIncludesManagedLifecycleColumns(t *testing.T) {
	bucketID := uuid.New()
	raw, err := marshalWorkspaceWebhookBatch([]WorkspaceWebhook{{
		ServiceID:        uuid.New(),
		ServiceVersionID: uuid.New(),
		Label:            "drive",
		Slug:             "drive-slug",
		OwningConfigKey:  "webhook:drive",
		LifecyclePolicy:  sampleConnectionLifecycleConfig(),
		ManagedConfig:    &WebhookManagedConfig{AuthType: "oauth", AuthName: "oauth2", Events: []string{"change"}, Params: map[string]any{"supportsAllDrives": true}},
		ManagedBucketID:  &bucketID,
	}})
	require.NoError(t, err)
	var rows []workspaceWebhookBatchRow
	require.NoError(t, json.Unmarshal(raw, &rows))
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].LifecyclePolicy)
	require.Equal(t, webhooklifecycle.ScopeConnection, rows[0].LifecyclePolicy.Scope)
	require.NotNil(t, rows[0].ManagedConfig)
	require.Equal(t, "oauth2", rows[0].ManagedConfig.AuthName)
	require.NotNil(t, rows[0].ManagedBucketID)
	require.Equal(t, bucketID, *rows[0].ManagedBucketID)
}

// TestWebhookSubscriptionStoreRejectsInvalidClaimArgs verifies lease validation guards fail
// before touching PostgreSQL.
func TestWebhookSubscriptionStoreRejectsInvalidClaimArgs(t *testing.T) {
	s := &postgresStore{}
	now := time.Now().UTC()
	_, err := s.ClaimDueWebhookSubscriptions(context.Background(), "", now, now.Add(time.Minute), 10)
	require.ErrorIs(t, err, ErrInvalidWebhookSubscriptionClaim)
	_, err = s.ClaimDueWebhookSubscriptions(context.Background(), "worker-1", now, now, 10)
	require.ErrorIs(t, err, ErrInvalidWebhookSubscriptionClaim)
	_, err = s.ClaimPendingWebhookHydrations(context.Background(), "worker-1", now, now.Add(time.Minute), 0)
	require.ErrorIs(t, err, ErrInvalidWebhookSubscriptionClaim)
	_, err = s.CompleteWebhookSubscriptionRegistration(context.Background(), uuid.Nil, "worker-1", "r", "", nil, nil, nil, now, now)
	require.ErrorIs(t, err, ErrInvalidWebhookSubscriptionClaim)
	_, err = s.CompleteWebhookSubscriptionRenewal(context.Background(), uuid.New(), "", nil, now, now)
	require.ErrorIs(t, err, ErrInvalidWebhookSubscriptionClaim)
	_, _, err = s.RotateWebhookSubscription(context.Background(), uuid.Nil, "worker-1", WebhookSubscription{}, now, now)
	require.ErrorIs(t, err, ErrInvalidWebhookSubscriptionClaim)
	_, err = s.MarkWebhookSubscriptionStopped(context.Background(), uuid.New(), "", now)
	require.ErrorIs(t, err, ErrInvalidWebhookSubscriptionClaim)
	_, err = s.RecordWebhookSubscriptionFailure(context.Background(), uuid.Nil, "worker-1", WebhookSubscriptionStatusRenewFailed, "timeout", now, now)
	require.ErrorIs(t, err, ErrInvalidWebhookSubscriptionClaim)
	_, err = s.CompleteWebhookHydrationCursor(context.Background(), uuid.New(), "", nil, false, now)
	require.ErrorIs(t, err, ErrInvalidWebhookSubscriptionClaim)
}

// TestNormalizeNextActionAtParksNonExpiringSubscriptions verifies non-expiring registrations
// do not default to now and spin worker claim queries.
func TestNormalizeNextActionAtParksNonExpiringSubscriptions(t *testing.T) {
	now := time.Now().UTC()
	// Non-expiring subscriptions with zero nextActionAt park at the far-future sentinel.
	require.Equal(t, farFutureWebhookActionAt, normalizeNextActionAt(time.Time{}, nil, now))
	// Expiring subscriptions without an explicit nextActionAt fall back to the provided timestamp.
	exp := now.Add(time.Hour)
	require.Equal(t, now, normalizeNextActionAt(time.Time{}, &exp, now))
	// Explicit schedules are always preserved verbatim.
	explicit := now.Add(30 * time.Minute)
	require.Equal(t, explicit, normalizeNextActionAt(explicit, nil, now))
}

// TestWebhookSubscriptionStorePostgresLifecycle exercises the full PostgreSQL state machine,
// CAS leases, atomic rotation, hydration routing, reconnect handling, and summary queries.
func TestWebhookSubscriptionStorePostgresLifecycle(t *testing.T) {
	// Skip when running unit tests without a local PostgreSQL DATABASE_URL.
	if os.Getenv("DATABASE_URL") == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx, cancel, pool, s := accessControlTestRepository(t)
	defer cancel()
	defer pool.Close()

	cached := NewCachedStore(s, nil).(WebhookSubscriptionStore)
	accountID := uuid.New()
	_, err := s.BootstrapWorkspace(ctx, accountID, "Webhook Lifecycle Test")
	require.NoError(t, err)

	bucket, err := s.CreateBucket(ctx, "lifecycle-bucket-"+uuid.NewString(), false)
	require.NoError(t, err)

	serviceID := uuid.New()
	versionID := uuid.New()
	managedBucketID := bucket.ID

	// Seed one workspace-scoped and one connection-scoped managed webhook registration.
	saved, err := upsertWorkspaceWebhooks(ctx, pool, []WorkspaceWebhook{
		{
			ServiceID: serviceID, ServiceVersionID: versionID,
			Label: "workspace-managed", Slug: "ws-" + uuid.NewString()[:8],
			CallbackURL:     "https://engine.example.com/webhook/ws",
			OwningConfigKey: "webhook:workspace-managed",
			LifecyclePolicy: sampleWorkspaceLifecycleConfig(),
			ManagedConfig:   &WebhookManagedConfig{AuthType: "api_key", Events: []string{"invoice.paid"}},
			ManagedBucketID: &managedBucketID,
		},
		{
			ServiceID: serviceID, ServiceVersionID: versionID,
			Label: "conn-managed", Slug: "conn-" + uuid.NewString()[:8],
			CallbackURL:     "https://engine.example.com/webhook/conn",
			OwningConfigKey: "webhook:conn-managed",
			LifecyclePolicy: sampleConnectionLifecycleConfig(),
			ManagedConfig:   &WebhookManagedConfig{AuthType: "oauth", AuthName: "oauth2", Events: []string{"change"}},
			ManagedBucketID: &managedBucketID,
		},
	})
	require.NoError(t, err)
	require.Len(t, saved, 2)
	wsWebhook, connWebhook := saved[0], saved[1]

	// ListManagedConnectionWebhooks must return only the connection-scoped webhook for (bucket, service).
	connWebhooks, err := cached.ListManagedConnectionWebhooks(ctx, bucket.ID, serviceID)
	require.NoError(t, err)
	require.Len(t, connWebhooks, 1)
	require.Equal(t, connWebhook.ID, connWebhooks[0].ID)

	now := time.Now().UTC().Truncate(time.Microsecond)

	// 1. Workspace subscription upsert, claim, registration, and re-apply state preservation.
	wsSub, err := cached.UpsertPendingWebhookSubscription(ctx, WebhookSubscription{
		WebhookID: wsWebhook.ID, ServiceID: serviceID, ServiceVersionID: versionID,
		BucketID: bucket.ID, Scope: webhooklifecycle.ScopeWorkspace,
		ChannelID: "chan-ws-1", State: json.RawMessage(`{"cursor":"init"}`), NextActionAt: now,
	})
	require.NoError(t, err)
	require.Equal(t, WebhookSubscriptionStatusPending, wsSub.Status)

	claims, err := cached.ClaimDueWebhookSubscriptions(ctx, "worker-a", now, now.Add(5*time.Minute), 10)
	require.NoError(t, err)
	require.Len(t, claims, 1)
	require.Equal(t, wsSub.ID, claims[0].Subscription.ID)
	require.Equal(t, accountID, claims[0].Webhook.AccountID)
	require.NotNil(t, claims[0].Webhook.LifecyclePolicy)

	// A competing replica must observe zero claimable rows while worker-a holds the active lease.
	competing, err := cached.ClaimDueWebhookSubscriptions(ctx, "worker-b", now.Add(time.Minute), now.Add(6*time.Minute), 10)
	require.NoError(t, err)
	require.Empty(t, competing)

	// Wrong lease owner must be rejected by CAS.
	ok, err := cached.CompleteWebhookSubscriptionRegistration(ctx, wsSub.ID, "worker-b", "rem-1", "", []byte("enc-secret"), json.RawMessage(`{"cursor":"v2"}`), nil, time.Time{}, now)
	require.NoError(t, err)
	require.False(t, ok)

	// Correct lease owner commits registration and parks non-expiring subscription out of due scans.
	ok, err = cached.CompleteWebhookSubscriptionRegistration(ctx, wsSub.ID, "worker-a", "rem-1", "res-1", []byte("enc-secret"), json.RawMessage(`{"cursor":"v2"}`), nil, time.Time{}, now)
	require.NoError(t, err)
	require.True(t, ok)

	// Re-applying UpsertPendingWebhookSubscription must preserve active status, remote_id, and cursor state.
	reapplied, err := cached.UpsertPendingWebhookSubscription(ctx, WebhookSubscription{
		WebhookID: wsWebhook.ID, ServiceID: serviceID, ServiceVersionID: versionID,
		BucketID: bucket.ID, Scope: webhooklifecycle.ScopeWorkspace,
		ChannelID: "chan-ws-new-ignored", State: json.RawMessage(`{}`), NextActionAt: now,
	})
	require.NoError(t, err)
	require.Equal(t, wsSub.ID, reapplied.ID)
	require.Equal(t, WebhookSubscriptionStatusActive, reapplied.Status)
	require.Equal(t, "rem-1", reapplied.RemoteID)
	require.JSONEq(t, `{"cursor":"v2"}`, string(reapplied.State))

	// 2. Connection backfill skips reconnect_required connections and enrolls healthy ones once.
	activeConnID, deadConnID := uuid.New(), uuid.New()
	for _, entry := range []struct {
		id    uuid.UUID
		user  string
		state string
	}{
		{id: activeConnID, user: "user-active", state: "ok"},
		{id: deadConnID, user: "user-dead", state: "reconnect_required"},
	} {
		_, err = pool.Exec(ctx, `
			INSERT INTO fused_auth_connections (
				id, bucket_id, service_id, service_version_id, end_user_ref,
				auth_type, auth_name, credential_source_service_id,
				credential_source_auth_type, credential_source_auth_name,
				encrypted_dek, access_token, refresh_state
			) VALUES ($1,$2,$3,$4,$5,'oauth','oauth2',$3,'oauth','oauth2','dek','tok',$6)`,
			entry.id, bucket.ID, serviceID, versionID, entry.user, entry.state,
		)
		require.NoError(t, err)
	}
	inserted, err := cached.BackfillConnectionWebhookSubscriptions(ctx, connWebhook.ID, serviceID, versionID, bucket.ID)
	require.NoError(t, err)
	require.Equal(t, int64(1), inserted)
	// Running backfill a second time must be a no-op.
	insertedAgain, err := cached.BackfillConnectionWebhookSubscriptions(ctx, connWebhook.ID, serviceID, versionID, bucket.ID)
	require.NoError(t, err)
	require.Equal(t, int64(0), insertedAgain)

	primaryConn, err := cached.GetPrimaryWebhookSubscription(ctx, connWebhook.ID, &activeConnID)
	require.NoError(t, err)
	require.Equal(t, "user-active", primaryConn.UserRef)

	// 3. Register connection channel, renew in place, then rotate with grace window and hydration routing.
	dueConn, err := cached.ClaimDueWebhookSubscriptions(ctx, "worker-a", now.Add(time.Second), now.Add(10*time.Minute), 10)
	require.NoError(t, err)
	require.Len(t, dueConn, 1)
	exp1 := now.Add(24 * time.Hour)
	renewAt1 := now.Add(20 * time.Hour)
	ok, err = cached.CompleteWebhookSubscriptionRegistration(ctx, primaryConn.ID, "worker-a", "drive-rem-1", "drive-res-1", []byte("chan-tok-1"), json.RawMessage(`{"page_token":"pt-1"}`), &exp1, renewAt1, now.Add(time.Second))
	require.NoError(t, err)
	require.True(t, ok)

	// Patch renewal advances expires_at and next_action_at.
	renewClaims, err := cached.ClaimDueWebhookSubscriptions(ctx, "worker-a", renewAt1.Add(time.Second), renewAt1.Add(5*time.Minute), 10)
	require.NoError(t, err)
	require.Len(t, renewClaims, 1)
	exp2 := exp1.Add(24 * time.Hour)
	renewAt2 := exp2.Add(-4 * time.Hour)
	ok, err = cached.CompleteWebhookSubscriptionRenewal(ctx, primaryConn.ID, "worker-a", &exp2, renewAt2, renewAt1.Add(time.Second))
	require.NoError(t, err)
	require.True(t, ok)

	// Rotate atomically promotes replacement to active and moves old channel to draining.
	rotClaims, err := cached.ClaimDueWebhookSubscriptions(ctx, "worker-a", renewAt2.Add(time.Second), renewAt2.Add(5*time.Minute), 10)
	require.NoError(t, err)
	require.Len(t, rotClaims, 1)
	oldChannelID := rotClaims[0].Subscription.ChannelID
	drainUntil := renewAt2.Add(5 * time.Minute)
	exp3 := exp2.Add(24 * time.Hour)
	replacement, rotated, err := cached.RotateWebhookSubscription(ctx, primaryConn.ID, "worker-a", WebhookSubscription{
		WebhookID: connWebhook.ID, ServiceID: serviceID, ServiceVersionID: versionID,
		BucketID: bucket.ID, AuthConnectionID: &activeConnID, UserRef: "user-active",
		Scope: webhooklifecycle.ScopeConnection, ChannelID: "chan-conn-2",
		RemoteID: "drive-rem-2", ResourceID: "drive-res-2", SecretCiphertext: []byte("chan-tok-2"),
		State: json.RawMessage(`{"page_token":"pt-1"}`), ExpiresAt: &exp3, NextActionAt: exp3.Add(-4 * time.Hour),
	}, drainUntil, renewAt2.Add(time.Second))
	require.NoError(t, err)
	require.True(t, rotated)
	require.Equal(t, WebhookSubscriptionStatusActive, replacement.Status)

	// Both old draining channel (within grace window) and new active channel verify at ingress.
	gotOld, err := cached.GetWebhookSubscriptionByChannel(ctx, connWebhook.ID, oldChannelID, renewAt2.Add(2*time.Minute))
	require.NoError(t, err)
	require.Equal(t, WebhookSubscriptionStatusDraining, gotOld.Status)
	require.NotNil(t, gotOld.SupersededBy)
	require.Equal(t, replacement.ID, *gotOld.SupersededBy)

	// After drain_until elapses, the old channel is no longer accepted by ingress.
	_, err = cached.GetWebhookSubscriptionByChannel(ctx, connWebhook.ID, oldChannelID, drainUntil.Add(time.Second))
	require.ErrorIs(t, err, ErrWebhookSubscriptionNotFound)

	// A ping on the draining channel within the grace window must flag hydrate_pending on the active replacement.
	flagged, err := cached.FlagWebhookSubscriptionHydratePending(ctx, connWebhook.ID, oldChannelID, renewAt2.Add(2*time.Minute))
	require.NoError(t, err)
	require.True(t, flagged)

	hydClaims, err := cached.ClaimPendingWebhookHydrations(ctx, "hydrate-1", renewAt2.Add(3*time.Minute), renewAt2.Add(8*time.Minute), 10)
	require.NoError(t, err)
	require.Len(t, hydClaims, 1)
	require.Equal(t, replacement.ID, hydClaims[0].Subscription.ID)

	// Simulate another ping arriving while hydrate-1 is mid-flight; CompleteWebhookHydrationCursor must preserve it.
	flaggedMidFlight, err := cached.FlagWebhookSubscriptionHydratePending(ctx, connWebhook.ID, "chan-conn-2", renewAt2.Add(4*time.Minute))
	require.NoError(t, err)
	require.True(t, flaggedMidFlight)

	committed, err := cached.CompleteWebhookHydrationCursor(ctx, replacement.ID, "hydrate-1", json.RawMessage(`{"page_token":"pt-2"}`), false, renewAt2.Add(4*time.Minute+time.Second))
	require.NoError(t, err)
	require.True(t, committed)

	// Follow-up claim must immediately observe the coalesced mid-flight ping and the updated cursor.
	followUp, err := cached.ClaimPendingWebhookHydrations(ctx, "hydrate-2", renewAt2.Add(5*time.Minute), renewAt2.Add(10*time.Minute), 10)
	require.NoError(t, err)
	require.Len(t, followUp, 1)
	require.JSONEq(t, `{"page_token":"pt-2"}`, string(followUp[0].Subscription.State))
	_, err = cached.CompleteWebhookHydrationCursor(ctx, replacement.ID, "hydrate-2", json.RawMessage(`{"page_token":"pt-3"}`), false, renewAt2.Add(5*time.Minute+time.Second))
	require.NoError(t, err)

	// 4. Summaries aggregate both active and draining counts + next_renew_at without leaking secrets.
	summaries, err := cached.ListWebhookSubscriptionSummaries(ctx, []uuid.UUID{wsWebhook.ID, connWebhook.ID})
	require.NoError(t, err)
	require.Equal(t, 1, summaries[wsWebhook.ID].Active)
	require.Nil(t, summaries[wsWebhook.ID].NextRenewAt)
	require.Equal(t, 1, summaries[connWebhook.ID].Active)
	require.Equal(t, 1, summaries[connWebhook.ID].Draining)
	require.NotNil(t, summaries[connWebhook.ID].NextRenewAt)

	// 5. Reconnect_required pauses keep-alive and Reopen restores pending while preserving page_token.
	paused, err := cached.MarkConnectionWebhookSubscriptionsReconnectRequired(ctx, activeConnID, "oauth_revoked", renewAt2.Add(6*time.Minute))
	require.NoError(t, err)
	require.Equal(t, int64(1), paused)

	reopened, err := cached.ReopenConnectionWebhookSubscriptions(ctx, activeConnID, renewAt2.Add(7*time.Minute))
	require.NoError(t, err)
	require.Equal(t, int64(1), reopened)
	afterReopen, err := cached.GetPrimaryWebhookSubscription(ctx, connWebhook.ID, &activeConnID)
	require.NoError(t, err)
	require.Equal(t, WebhookSubscriptionStatusPending, afterReopen.Status)
	require.JSONEq(t, `{"page_token":"pt-3"}`, string(afterReopen.State))

	// 6. Failure recording increments attempt_count and Drain + Stop wipes secret_ciphertext.
	drainNow := renewAt2.Add(8 * time.Minute)
	drainedCount, err := cached.DrainWebhookSubscriptionsByWebhookID(ctx, wsWebhook.ID, drainNow)
	require.NoError(t, err)
	require.Equal(t, int64(1), drainedCount)

	stopClaims, err := cached.ClaimDueWebhookSubscriptions(ctx, "worker-stop", drainNow.Add(time.Second), drainNow.Add(5*time.Minute), 10)
	require.NoError(t, err)
	require.NotEmpty(t, stopClaims)
	for _, claim := range stopClaims {
		// Finalize teardown for wsSub, keep draining rows in draining on failure, and mark primary rows renew_failed.
		switch {
		case claim.Subscription.ID == wsSub.ID:
			stopped, stopErr := cached.MarkWebhookSubscriptionStopped(ctx, wsSub.ID, "worker-stop", drainNow.Add(2*time.Second))
			require.NoError(t, stopErr)
			require.True(t, stopped)
		case claim.Subscription.Status == WebhookSubscriptionStatusDraining:
			recorded, recErr := cached.RecordWebhookSubscriptionFailure(ctx, claim.Subscription.ID, "worker-stop", WebhookSubscriptionStatusDraining, "unregister_503", drainNow.Add(10*time.Minute), drainNow.Add(2*time.Second))
			require.NoError(t, recErr)
			require.True(t, recorded)
		default:
			recorded, recErr := cached.RecordWebhookSubscriptionFailure(ctx, claim.Subscription.ID, "worker-stop", WebhookSubscriptionStatusRenewFailed, "provider_503", drainNow.Add(10*time.Minute), drainNow.Add(2*time.Second))
			require.NoError(t, recErr)
			require.True(t, recorded)
		}
	}
	var secretBytes []byte
	var status string
	require.NoError(t, pool.QueryRow(ctx, `SELECT status, secret_ciphertext FROM fused_webhook_lifecycle_subscriptions WHERE id = $1`, wsSub.ID).Scan(&status, &secretBytes))
	require.Equal(t, string(WebhookSubscriptionStatusStopped), status)
	require.Nil(t, secretBytes)

	// DrainWebhookSubscriptionsByConnectionID drains remaining connection subscriptions.
	connDrained, err := cached.DrainWebhookSubscriptionsByConnectionID(ctx, activeConnID, drainNow.Add(3*time.Second))
	require.NoError(t, err)
	require.GreaterOrEqual(t, connDrained, int64(1))
}

// TestWebhookSubscriptionStorePrunedParentRetainsTeardownClaim proves that pruning a parent
// fused_workspace_webhooks row inside ApplyWebhookConfigPlan preserves its draining subscription
// with teardown_lifecycle_policy and teardown_managed_config so workers can unregister remotely.
func TestWebhookSubscriptionStorePrunedParentRetainsTeardownClaim(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	// Skip Postgres integration test when DATABASE_URL is not configured.
	if dbURL == "" {
		t.Skip("Skipping pruned teardown test: DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := db.InitEnginePostgres(ctx, dbURL)
	require.NoError(t, err)
	defer pool.Close()

	s := NewPostgresStore(pool)
	subStore := s.(WebhookSubscriptionStore)
	bucket, err := s.CreateBucket(ctx, "prune-teardown-"+uuid.NewString(), false)
	require.NoError(t, err)
	serviceID := uuid.New()
	versionID := uuid.New()
	configKey := "webhook:prune-teardown-" + uuid.NewString()
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_, _ = pool.Exec(cleanupCtx, "DELETE FROM fused_webhook_lifecycle_subscriptions WHERE service_id = $1", serviceID)
		_, _ = pool.Exec(cleanupCtx, "DELETE FROM fused_workspace_webhooks WHERE service_id = $1", serviceID)
		_, _ = pool.Exec(cleanupCtx, "DELETE FROM fused_buckets WHERE id = $1", bucket.ID)
	}()

	lc := &webhooklifecycle.Config{
		Version: webhooklifecycle.Version,
		Scope:   webhooklifecycle.ScopeWorkspace,
		Verify:  &webhooklifecycle.VerifyConfig{Mode: webhooklifecycle.VerifyInherited},
		Register: webhooklifecycle.OperationStep{
			OperationID: "PostWebhookEndpoints",
			Extract:     &webhooklifecycle.ResponseExtract{RemoteIDPath: "id", SigningSecretPath: "secret"},
		},
		Unregister: &webhooklifecycle.OperationStep{OperationID: "DeleteWebhookEndpointsWebhookEndpoint"},
	}
	mc := &WebhookManagedConfig{AuthType: "bearer", AuthName: "bearerAuth", Events: []string{"invoice.paid"}}
	saved, err := seedOwnedWorkspaceWebhooks(ctx, s, []WorkspaceWebhook{{
		ServiceID: serviceID, ServiceVersionID: versionID, Label: "prune-teardown", Slug: "prune-" + uuid.NewString()[:12],
		OwningConfigKey: configKey, LifecyclePolicy: lc, ManagedConfig: mc, ManagedBucketID: &bucket.ID,
	}})
	require.NoError(t, err)
	require.Len(t, saved, 1)

	now := time.Now().UTC()
	sub, err := subStore.UpsertPendingWebhookSubscription(ctx, WebhookSubscription{
		WebhookID: saved[0].ID, ServiceID: serviceID, ServiceVersionID: versionID,
		BucketID: bucket.ID, Scope: webhooklifecycle.ScopeWorkspace,
		Status: WebhookSubscriptionStatusPending, ChannelID: uuid.NewString(), NextActionAt: now,
	})
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE fused_webhook_lifecycle_subscriptions SET status='active', remote_id='we_prune_1', secret_ciphertext=$2 WHERE id=$1`, sub.ID, []byte("v1:cipher"))
	require.NoError(t, err)

	// Run the real reconcileWebhookRegistrations prune path inside a transaction.
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, prunedIDs, err := reconcileWebhookRegistrations(ctx, tx, ApplyWebhookConfigPlanParams{
		Plan:           ApplyConfigPlanParams{State: UpsertConfigStateParams{ConfigKey: configKey}},
		Registrations:  nil,
		KeepServiceIDs: []uuid.UUID{},
	})
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{saved[0].ID}, prunedIDs)
	require.NoError(t, tx.Commit(ctx))

	// Orphaned row must remain claimable with lifecycle policy and managed config from teardown snapshots.
	claims, err := subStore.ClaimDueWebhookSubscriptions(ctx, "worker-prune", now.Add(time.Second), now.Add(time.Minute), 10)
	require.NoError(t, err)
	var matched *WebhookSubscriptionClaim
	for i := range claims {
		if claims[i].Subscription.ID == sub.ID {
			matched = &claims[i]
			break
		}
	}
	require.NotNil(t, matched, "expected orphaned draining subscription to be claimed")
	require.Equal(t, uuid.Nil, matched.Subscription.WebhookID)
	require.Equal(t, WebhookSubscriptionStatusDraining, matched.Subscription.Status)
	require.Equal(t, "we_prune_1", matched.Subscription.RemoteID)
	require.NotNil(t, matched.Webhook.LifecyclePolicy)
	require.Equal(t, "DeleteWebhookEndpointsWebhookEndpoint", matched.Webhook.LifecyclePolicy.Unregister.OperationID)
	require.NotNil(t, matched.Webhook.ManagedConfig)
	require.Equal(t, "bearerAuth", matched.Webhook.ManagedConfig.AuthName)

	// Completing unregister must transition the orphaned row to stopped and clear secret_ciphertext.
	stopped, err := subStore.MarkWebhookSubscriptionStopped(ctx, sub.ID, "worker-prune", now.Add(2*time.Second))
	require.NoError(t, err)
	require.True(t, stopped)
	var secret []byte
	var status string
	require.NoError(t, pool.QueryRow(ctx, `SELECT status, secret_ciphertext FROM fused_webhook_lifecycle_subscriptions WHERE id=$1`, sub.ID).Scan(&status, &secret))
	require.Equal(t, string(WebhookSubscriptionStatusStopped), status)
	require.Nil(t, secret)
}
