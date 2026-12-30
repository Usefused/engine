package store

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/shared/db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// TestPrepareBucketWebhookForUpsertEnforcesSecurityInvariants verifies default naming,
// opaque slug generation, secret_ref enforcement, and wildcard/injection rejection.
func TestPrepareBucketWebhookForUpsertEnforcesSecurityInvariants(t *testing.T) {
	bucketID, serviceID, versionID := uuid.New(), uuid.New(), uuid.New()

	// Omitted name defaults to "default" and omitted slug generates a non-empty CSPRNG slug.
	prepared, sigJSON, _, _, _, err := prepareBucketWebhookForUpsert(BucketWebhook{
		BucketID:         bucketID,
		ServiceID:        serviceID,
		ServiceVersionID: versionID,
		SecretRef:        "${bucket.prod.secret.github_webhook}",
		CallbackURL:      "https://engine.example.com/webhooks/hook",
		OwningConfigKey:  "team-a/github",
	})
	require.NoError(t, err)
	require.Equal(t, "default", prepared.Name)
	require.NotEmpty(t, prepared.Slug)
	require.Nil(t, sigJSON)

	// Invalid inputs: nil IDs, wildcard/dotted webhook names, literal secrets in secret_ref, env ref in secret_ref, and bad URLs.
	invalidCases := []BucketWebhook{
		{ServiceID: serviceID, ServiceVersionID: versionID},
		{BucketID: bucketID, ServiceVersionID: versionID},
		{BucketID: bucketID, ServiceID: serviceID},
		{BucketID: bucketID, ServiceID: serviceID, ServiceVersionID: versionID, Name: "*"},
		{BucketID: bucketID, ServiceID: serviceID, ServiceVersionID: versionID, Name: "repo.a"},
		{BucketID: bucketID, ServiceID: serviceID, ServiceVersionID: versionID, Name: "repo>a"},
		{BucketID: bucketID, ServiceID: serviceID, ServiceVersionID: versionID, Slug: "bad/slug"},
		{BucketID: bucketID, ServiceID: serviceID, ServiceVersionID: versionID, SecretRef: "whsec_raw_literal_secret"},
		{BucketID: bucketID, ServiceID: serviceID, ServiceVersionID: versionID, SecretRef: "${bucket.prod.env.not_a_secret}"},
		{BucketID: bucketID, ServiceID: serviceID, ServiceVersionID: versionID, SecretRef: "${bucket.prod.secret.github_key}\r\n"},
		{BucketID: bucketID, ServiceID: serviceID, ServiceVersionID: versionID, SecretRef: "${bucket.prod.secret.git\r\nhub}"},
		{BucketID: bucketID, ServiceID: serviceID, ServiceVersionID: versionID, SecretRef: "${bucket.prod.secret.github\x00key}"},
		{BucketID: bucketID, ServiceID: serviceID, ServiceVersionID: versionID, CallbackURL: "javascript:alert(1)"},
		{BucketID: bucketID, ServiceID: serviceID, ServiceVersionID: versionID, CallbackURL: "https://user:pass@engine.example.com/hook"},
		{BucketID: bucketID, ServiceID: serviceID, ServiceVersionID: versionID, SignatureHeader: "X-Sig\r\nInjected: 1"},
	}
	for _, candidate := range invalidCases {
		// Every malformed or unsafe registration must fail closed with ErrBucketWebhookInvalid.
		_, _, _, _, _, err := prepareBucketWebhookForUpsert(candidate)
		require.ErrorIs(t, err, ErrBucketWebhookInvalid)
	}
}

// TestNormalizeAndValidateTriggerEnforcesKindAndCronInvariants verifies mutually exclusive
// webhook/schedule fields, 5-field cron validation, and concrete non-wildcard targets.
func TestNormalizeAndValidateTriggerEnforcesKindAndCronInvariants(t *testing.T) {
	hookID := uuid.New()
	tokenID := uuid.New()

	// Valid webhook trigger normalizes app_slug lowercase while preserving entry_name casing.
	wh, err := normalizeAndValidateTrigger(Trigger{
		Name:             "github-push-triage",
		Kind:             TriggerKindWebhook,
		BucketWebhookID:  &hookID,
		EventName:        "pull_request.opened",
		AppSlug:          "Billing-Ops",
		EntryName:        "handlePullRequest",
		ExecutionTokenID: tokenID,
		Enabled:          true,
	})
	require.NoError(t, err)
	require.Equal(t, "billing-ops", wh.AppSlug)
	require.Equal(t, "handlePullRequest", wh.EntryName)

	// Valid 5-field scheduled trigger passes validation.
	sched, err := normalizeAndValidateTrigger(Trigger{
		Name:             "nightly-reconcile",
		Kind:             TriggerKindSchedule,
		CronExpr:         "0 2 * * *",
		AppSlug:          "billing-ops",
		EntryName:        "reconcile",
		ExecutionTokenID: tokenID,
		Enabled:          true,
	})
	require.NoError(t, err)
	require.Equal(t, "0 2 * * *", sched.CronExpr)

	// Invalid trigger combinations must fail closed with ErrTriggerInvalid.
	nilID := uuid.Nil
	invalidCases := []Trigger{
		{Name: "", Kind: TriggerKindSchedule, CronExpr: "*/5 * * * *", AppSlug: "app", EntryName: "run", ExecutionTokenID: tokenID},
		{Name: "bad-kind", Kind: TriggerKind("manual"), AppSlug: "app", EntryName: "run", ExecutionTokenID: tokenID},
		{Name: "no-token", Kind: TriggerKindSchedule, CronExpr: "*/5 * * * *", AppSlug: "app", EntryName: "run"},
		{Name: "wild-entry", Kind: TriggerKindSchedule, CronExpr: "*/5 * * * *", AppSlug: "app", EntryName: "*", ExecutionTokenID: tokenID},
		{Name: "wh-no-hook", Kind: TriggerKindWebhook, EventName: "push", AppSlug: "app", EntryName: "run", ExecutionTokenID: tokenID},
		{Name: "wh-nil-hook", Kind: TriggerKindWebhook, BucketWebhookID: &nilID, EventName: "push", AppSlug: "app", EntryName: "run", ExecutionTokenID: tokenID},
		{Name: "wh-no-event", Kind: TriggerKindWebhook, BucketWebhookID: &hookID, AppSlug: "app", EntryName: "run", ExecutionTokenID: tokenID},
		{Name: "wh-wild-event", Kind: TriggerKindWebhook, BucketWebhookID: &hookID, EventName: "*", AppSlug: "app", EntryName: "run", ExecutionTokenID: tokenID},
		{Name: "wh-with-cron", Kind: TriggerKindWebhook, BucketWebhookID: &hookID, EventName: "push", CronExpr: "*/5 * * * *", AppSlug: "app", EntryName: "run", ExecutionTokenID: tokenID},
		{Name: "sched-bad-cron", Kind: TriggerKindSchedule, CronExpr: "not-a-cron", AppSlug: "app", EntryName: "run", ExecutionTokenID: tokenID},
		{Name: "sched-descriptor", Kind: TriggerKindSchedule, CronExpr: "@every 1ms", AppSlug: "app", EntryName: "run", ExecutionTokenID: tokenID},
		{Name: "sched-with-hook", Kind: TriggerKindSchedule, BucketWebhookID: &hookID, CronExpr: "*/5 * * * *", AppSlug: "app", EntryName: "run", ExecutionTokenID: tokenID},
		{Name: "sched-with-event", Kind: TriggerKindSchedule, EventName: "push", CronExpr: "*/5 * * * *", AppSlug: "app", EntryName: "run", ExecutionTokenID: tokenID},
	}
	for _, candidate := range invalidCases {
		// Each malformed trigger must fail closed before reaching SQL.
		_, err := normalizeAndValidateTrigger(candidate)
		require.ErrorIs(t, err, ErrTriggerInvalid)
	}
}

// TestTokenGrantsAppEntryEnforcesExactAndTargetWildcard verifies flat-catalog capability matching.
func TestTokenGrantsAppEntryEnforcesExactAndTargetWildcard(t *testing.T) {
	// Exact capability match authorizes the target entry while denying sibling entries.
	require.True(t, tokenGrantsAppEntry([]string{"billing-ops:refundInvoice"}, "billing-ops", "refundInvoice"))
	require.False(t, tokenGrantsAppEntry([]string{"billing-ops:refundInvoice"}, "billing-ops", "voidInvoice"))
	// Target-level wildcard authorizes concrete entries of that app only.
	require.True(t, tokenGrantsAppEntry([]string{"billing-ops:*"}, "billing-ops", "refundInvoice"))
	require.False(t, tokenGrantsAppEntry([]string{"billing-ops:*"}, "support-ops", "escalate"))
	// Global wildcards and wildcard entry names must never be admitted.
	require.False(t, tokenGrantsAppEntry([]string{"*:*"}, "billing-ops", "refundInvoice"))
	require.False(t, tokenGrantsAppEntry([]string{"billing-ops:*"}, "billing-ops", "*"))
}

// TestTokenAllowsRuntimeTransportRejectsNonRuntimeTokens verifies MCP-only and webhooks-only tokens fail closed.
func TestTokenAllowsRuntimeTransportRejectsNonRuntimeTokens(t *testing.T) {
	// Tokens granting the "runtime" transport are admitted for trigger dispatch.
	require.True(t, tokenAllowsRuntimeTransport([]string{"runtime"}))
	require.True(t, tokenAllowsRuntimeTransport([]string{"mcp", "runtime", "webhooks"}))
	// MCP-only, webhooks-only, and empty transport lists must be rejected fail-closed.
	require.False(t, tokenAllowsRuntimeTransport([]string{"mcp"}))
	require.False(t, tokenAllowsRuntimeTransport([]string{"webhooks"}))
	require.False(t, tokenAllowsRuntimeTransport([]string{"mcp", "webhooks"}))
	require.False(t, tokenAllowsRuntimeTransport(nil))
}

// TestBucketWebhookAndTriggerPGErrorMapping checks PostgreSQL SQLSTATE translations.
func TestBucketWebhookAndTriggerPGErrorMapping(t *testing.T) {
	require.ErrorIs(t, mapBucketWebhookPGError(&pgconn.PgError{Code: "23503"}), ErrBucketNotFound)
	require.ErrorIs(t, mapBucketWebhookPGError(&pgconn.PgError{Code: "23505"}), ErrBucketWebhookSlugConflict)
	require.ErrorIs(t, mapBucketWebhookPGError(&pgconn.PgError{Code: "23514"}), ErrBucketWebhookInvalid)
	require.ErrorIs(t, mapBucketWebhookDeletePGError(&pgconn.PgError{Code: "23503"}), ErrBucketWebhookInUse)

	require.ErrorIs(t, mapTriggerPGError(&pgconn.PgError{Code: "23505"}), ErrTriggerNameConflict)
	require.ErrorIs(t, mapTriggerPGError(&pgconn.PgError{Code: "23503", ConstraintName: "fused_triggers_execution_token_id_fkey"}), ErrTriggerTokenUnauthorized)
	require.ErrorIs(t, mapTriggerPGError(&pgconn.PgError{Code: "23503", ConstraintName: "fused_triggers_bucket_webhook_id_fkey"}), ErrBucketWebhookNotFound)
	require.ErrorIs(t, mapTriggerPGError(&pgconn.PgError{Code: "23514"}), ErrTriggerInvalid)

	sentinel := errors.New("network failure")
	require.ErrorIs(t, mapBucketWebhookPGError(sentinel), sentinel)
	require.ErrorIs(t, mapTriggerPGError(sentinel), sentinel)
}

// TestPostgresBucketWebhookAndTriggerStore exercises bucket webhook CRUD, cross-team ownership
// isolation in a shared bucket, trigger token capability checks, revocation filtering, and FK protection.
func TestPostgresBucketWebhookAndTriggerStore(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	// Skip live database assertions unless the test environment supplies DATABASE_URL.
	if dbURL == "" {
		t.Skip("Skipping Postgres bucket webhook and trigger store test: DATABASE_URL not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool, err := db.InitEnginePostgres(ctx, dbURL)
	require.NoError(t, err)
	defer pool.Close()

	// Ensure Milestone 4 bucket webhook and trigger tables exist even before final schema_engine.go wiring.
	require.NoError(t, db.InitBucketWebhookSchema(ctx, pool))

	pgStore := NewPostgresStore(pool)
	bwStore, ok := pgStore.(BucketWebhookStore)
	require.True(t, ok, "postgres store must satisfy BucketWebhookStore")
	trStore, ok := pgStore.(TriggerStore)
	require.True(t, ok, "postgres store must satisfy TriggerStore")
	execStore, ok := pgStore.(ExecutionTokenStore)
	require.True(t, ok, "postgres store must satisfy ExecutionTokenStore")
	webhookRepo := bwStore.BucketWebhooks()
	triggerRepo := trStore.Triggers()
	tokenRepo := execStore.ExecutionTokens()

	// Seed a workspace bucket and ensure singleton workspace exists for slug AccountID join.
	accountID := uuid.New()
	_, err = pool.Exec(ctx, `
		INSERT INTO fused_workspaces (account_id, name, slug, singleton_key)
		VALUES ($1, 'Test Workspace', 'test-ws-' || left(gen_random_uuid()::text, 8), 1)
		ON CONFLICT (singleton_key) DO NOTHING
	`, accountID)
	require.NoError(t, err)
	var liveAccountID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT account_id FROM fused_workspaces WHERE singleton_key = 1`).Scan(&liveAccountID))

	bucketName := "eng-prod-" + uuid.NewString()[:8]
	emptyBucketName := "eng-empty-" + uuid.NewString()[:8]
	var bucketID, emptyBucketID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO fused_buckets (name) VALUES ($1) RETURNING id`, bucketName).Scan(&bucketID))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO fused_buckets (name) VALUES ($1) RETURNING id`, emptyBucketName).Scan(&emptyBucketID))

	// ListBucketWebhooks distinguishes an absent bucket (ErrBucketNotFound) from an empty existing bucket.
	_, err = webhookRepo.ListBucketWebhooks(ctx, uuid.New())
	require.ErrorIs(t, err, ErrBucketNotFound)
	emptyList, err := webhookRepo.ListBucketWebhooks(ctx, emptyBucketID)
	require.NoError(t, err)
	require.Empty(t, emptyList)

	// Create active root, wrong-scope, revoked, MCP-only, webhooks-only, and parent+substitute token fixtures.
	authToken, err := tokenRepo.CreateRootToken(ctx, ExecutionTokenIssue{
		TokenHash: executionTokenTestHash("trig-auth-" + uuid.NewString()),
		Token: ExecutionToken{
			Name:              "trigger-runner",
			DefaultBucketID:   &bucketID,
			AllowedOperations: []string{"billing-ops:handlePush", "billing-ops:nightlySync"},
			AllowedTransports: []string{"runtime"},
			BindingMode:       ExecutionTokenBindingDynamic,
		},
	})
	require.NoError(t, err)

	wrongScopeToken, err := tokenRepo.CreateRootToken(ctx, ExecutionTokenIssue{
		TokenHash: executionTokenTestHash("trig-wrong-" + uuid.NewString()),
		Token: ExecutionToken{
			Name:              "other-scope",
			DefaultBucketID:   &bucketID,
			AllowedOperations: []string{"support-ops:escalate"},
			AllowedTransports: []string{"runtime"},
			BindingMode:       ExecutionTokenBindingDynamic,
		},
	})
	require.NoError(t, err)

	mcpOnlyToken, err := tokenRepo.CreateRootToken(ctx, ExecutionTokenIssue{
		TokenHash: executionTokenTestHash("trig-mcp-only-" + uuid.NewString()),
		Token: ExecutionToken{
			Name:              "mcp-only-runner",
			DefaultBucketID:   &bucketID,
			AllowedOperations: []string{"billing-ops:handlePush"},
			AllowedTransports: []string{"mcp"},
			BindingMode:       ExecutionTokenBindingDynamic,
		},
	})
	require.NoError(t, err)

	webhooksOnlyToken, err := tokenRepo.CreateRootToken(ctx, ExecutionTokenIssue{
		TokenHash: executionTokenTestHash("trig-wh-only-" + uuid.NewString()),
		Token: ExecutionToken{
			Name:              "webhooks-only-runner",
			DefaultBucketID:   &bucketID,
			AllowedOperations: []string{"billing-ops:handlePush"},
			AllowedTransports: []string{"webhooks"},
			BindingMode:       ExecutionTokenBindingDynamic,
		},
	})
	require.NoError(t, err)

	revokedToken, err := tokenRepo.CreateRootToken(ctx, ExecutionTokenIssue{
		TokenHash: executionTokenTestHash("trig-revoked-" + uuid.NewString()),
		Token: ExecutionToken{
			Name:              "revoked-runner",
			DefaultBucketID:   &bucketID,
			AllowedOperations: []string{"billing-ops:handlePush"},
			AllowedTransports: []string{"runtime"},
			BindingMode:       ExecutionTokenBindingDynamic,
		},
	})
	require.NoError(t, err)
	_, err = tokenRepo.RevokeToken(ctx, revokedToken.ID)
	require.NoError(t, err)

	parentForRevoke, err := tokenRepo.CreateRootToken(ctx, ExecutionTokenIssue{
		TokenHash: executionTokenTestHash("trig-parent-revoke-" + uuid.NewString()),
		Token: ExecutionToken{
			Name:              "delegable-parent-revoke",
			DefaultBucketID:   &bucketID,
			AllowedOperations: []string{"billing-ops:handlePush"},
			AllowedTransports: []string{"runtime"},
			BindingMode:       ExecutionTokenBindingDynamic,
			CanDelegate:       true,
		},
	})
	require.NoError(t, err)
	subForParentRevoke, err := tokenRepo.CreateSubstituteToken(ctx, ExecutionTokenIssue{
		TokenHash: executionTokenTestHash("trig-sub-revoke-" + uuid.NewString()),
		Token: ExecutionToken{
			Name:              "sub-parent-revoke",
			ParentTokenID:     &parentForRevoke.ID,
			PrincipalID:       parentForRevoke.PrincipalID,
			DefaultBucketID:   &bucketID,
			AllowedOperations: []string{"billing-ops:handlePush"},
			AllowedTransports: []string{"runtime"},
			BindingMode:       ExecutionTokenBindingDynamic,
		},
	})
	require.NoError(t, err)

	parentForExpiry, err := tokenRepo.CreateRootToken(ctx, ExecutionTokenIssue{
		TokenHash: executionTokenTestHash("trig-parent-expiry-" + uuid.NewString()),
		Token: ExecutionToken{
			Name:              "delegable-parent-expiry",
			DefaultBucketID:   &bucketID,
			AllowedOperations: []string{"billing-ops:handlePush"},
			AllowedTransports: []string{"runtime"},
			BindingMode:       ExecutionTokenBindingDynamic,
			CanDelegate:       true,
		},
	})
	require.NoError(t, err)
	subFutureExpiry := time.Now().UTC().Add(time.Hour)
	subForParentExpiry, err := tokenRepo.CreateSubstituteToken(ctx, ExecutionTokenIssue{
		TokenHash: executionTokenTestHash("trig-sub-expiry-" + uuid.NewString()),
		Token: ExecutionToken{
			Name:              "sub-parent-expiry",
			ParentTokenID:     &parentForExpiry.ID,
			PrincipalID:       parentForExpiry.PrincipalID,
			DefaultBucketID:   &bucketID,
			AllowedOperations: []string{"billing-ops:handlePush"},
			AllowedTransports: []string{"runtime"},
			BindingMode:       ExecutionTokenBindingDynamic,
			ExpiresAt:         &subFutureExpiry,
		},
	})
	require.NoError(t, err)

	createdTriggerIDs := make([]uuid.UUID, 0, 4)
	createdWebhookIDs := make([]uuid.UUID, 0, 2)
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM fused_triggers WHERE id = ANY($1::uuid[])`, createdTriggerIDs)
		_, _ = pool.Exec(cleanCtx, `DELETE FROM fused_bucket_webhooks WHERE id = ANY($1::uuid[])`, createdWebhookIDs)
		// Delete substitute children before their parents to satisfy parent_token_id ON DELETE RESTRICT.
		_, _ = pool.Exec(cleanCtx, `DELETE FROM fused_execution_tokens WHERE id = ANY($1::uuid[])`, []uuid.UUID{
			subForParentRevoke.ID, subForParentExpiry.ID,
		})
		_, _ = pool.Exec(cleanCtx, `DELETE FROM fused_execution_tokens WHERE id = ANY($1::uuid[])`, []uuid.UUID{
			authToken.ID, wrongScopeToken.ID, mcpOnlyToken.ID, webhooksOnlyToken.ID,
			revokedToken.ID, parentForRevoke.ID, parentForExpiry.ID,
		})
		_, _ = pool.Exec(cleanCtx, `DELETE FROM fused_buckets WHERE id = ANY($1::uuid[])`, []uuid.UUID{bucketID, emptyBucketID})
	})

	// 1. Two teams register distinct named webhooks for the same service in the same shared bucket.
	serviceID := uuid.New()
	versionID := uuid.New()
	hookA, err := webhookRepo.UpsertBucketWebhook(ctx, BucketWebhook{
		BucketID:            bucketID,
		ServiceID:           serviceID,
		ServiceVersionID:    versionID,
		Name:                "repo-a",
		AuthType:            "hmac_sha256",
		SignatureHeader:     "X-Hub-Signature-256",
		VerificationHeaders: []string{"X-GitHub-Event"},
		EventExtractionPath: "header.X-GitHub-Event",
		SecretRef:           "${bucket.prod.secret.github_repo_a}",
		OwningConfigKey:     "team-a/github",
	})
	require.NoError(t, err)
	createdWebhookIDs = append(createdWebhookIDs, hookA.ID)

	hookB, err := webhookRepo.UpsertBucketWebhook(ctx, BucketWebhook{
		BucketID:         bucketID,
		ServiceID:        serviceID,
		ServiceVersionID: versionID,
		Name:             "repo-b",
		OwningConfigKey:  "team-b/github",
	})
	require.NoError(t, err)
	createdWebhookIDs = append(createdWebhookIDs, hookB.ID)

	// Team A updating its own webhook preserves its immutable ingress slug.
	hookAUpdated, err := webhookRepo.UpsertBucketWebhook(ctx, BucketWebhook{
		BucketID:         bucketID,
		ServiceID:        serviceID,
		ServiceVersionID: versionID,
		Name:             "repo-a",
		AuthType:         "hmac_sha256",
		SignatureHeader:  "X-Hub-Signature-256",
		CallbackURL:      "https://engine.example.com/webhooks/" + hookA.Slug,
		OwningConfigKey:  "team-a/github",
	})
	require.NoError(t, err)
	require.Equal(t, hookA.ID, hookAUpdated.ID)
	require.Equal(t, hookA.Slug, hookAUpdated.Slug)

	// Team B attempting to overwrite or delete Team A's repo-a webhook must fail closed with owner conflict.
	_, err = webhookRepo.UpsertBucketWebhook(ctx, BucketWebhook{
		BucketID:         bucketID,
		ServiceID:        serviceID,
		ServiceVersionID: versionID,
		Name:             "repo-a",
		OwningConfigKey:  "team-b/github",
	})
	require.ErrorIs(t, err, ErrBucketWebhookOwnerConflict)
	require.ErrorIs(t, webhookRepo.DeleteBucketWebhook(ctx, bucketID, hookA.ID, "team-b/github"), ErrBucketWebhookOwnerConflict)
	require.ErrorIs(t, webhookRepo.DeleteBucketWebhook(ctx, bucketID, hookA.ID, ""), ErrBucketWebhookOwnerConflict)

	// Slug ingress lookup populates AccountID and key/list lookups return both webhooks.
	bySlug, err := webhookRepo.GetBucketWebhookBySlug(ctx, hookA.Slug)
	require.NoError(t, err)
	require.Equal(t, liveAccountID, bySlug.AccountID)
	byKey, err := webhookRepo.GetBucketWebhookByKey(ctx, bucketID, serviceID, "repo-b")
	require.NoError(t, err)
	require.Equal(t, hookB.ID, byKey.ID)
	listedHooks, err := webhookRepo.ListBucketWebhooks(ctx, bucketID)
	require.NoError(t, err)
	require.Len(t, listedHooks, 2)

	// 2. Trigger creation enforces active execution token and capability grant.
	_, err = triggerRepo.CreateTrigger(ctx, Trigger{
		Name:             "denied-scope-" + uuid.NewString()[:8],
		Kind:             TriggerKindWebhook,
		BucketWebhookID:  &hookA.ID,
		EventName:        "push",
		AppSlug:          "billing-ops",
		EntryName:        "handlePush",
		ExecutionTokenID: wrongScopeToken.ID,
		Enabled:          true,
	})
	require.ErrorIs(t, err, ErrTriggerTokenUnauthorized)

	_, err = triggerRepo.CreateTrigger(ctx, Trigger{
		Name:             "denied-revoked-" + uuid.NewString()[:8],
		Kind:             TriggerKindWebhook,
		BucketWebhookID:  &hookA.ID,
		EventName:        "push",
		AppSlug:          "billing-ops",
		EntryName:        "handlePush",
		ExecutionTokenID: revokedToken.ID,
		Enabled:          true,
	})
	require.ErrorIs(t, err, ErrTriggerTokenUnauthorized)

	// MCP-only and webhooks-only tokens lack the "runtime" transport and must fail closed on CreateTrigger.
	_, err = triggerRepo.CreateTrigger(ctx, Trigger{
		Name:             "denied-mcp-only-" + uuid.NewString()[:8],
		Kind:             TriggerKindWebhook,
		BucketWebhookID:  &hookA.ID,
		EventName:        "push",
		AppSlug:          "billing-ops",
		EntryName:        "handlePush",
		ExecutionTokenID: mcpOnlyToken.ID,
		Enabled:          true,
	})
	require.ErrorIs(t, err, ErrTriggerTokenUnauthorized)

	_, err = triggerRepo.CreateTrigger(ctx, Trigger{
		Name:             "denied-webhooks-only-" + uuid.NewString()[:8],
		Kind:             TriggerKindWebhook,
		BucketWebhookID:  &hookA.ID,
		EventName:        "push",
		AppSlug:          "billing-ops",
		EntryName:        "handlePush",
		ExecutionTokenID: webhooksOnlyToken.ID,
		Enabled:          true,
	})
	require.ErrorIs(t, err, ErrTriggerTokenUnauthorized)

	// Depth-1 substitute triggers succeed while parent is active, then fail closed on parent revocation and parent expiry.
	subRevokeTrigger, err := triggerRepo.CreateTrigger(ctx, Trigger{
		Name:             "sub-parent-revoke-" + uuid.NewString()[:8],
		Kind:             TriggerKindWebhook,
		BucketWebhookID:  &hookB.ID,
		EventName:        "push",
		AppSlug:          "billing-ops",
		EntryName:        "handlePush",
		ExecutionTokenID: subForParentRevoke.ID,
		Enabled:          true,
	})
	require.NoError(t, err)
	createdTriggerIDs = append(createdTriggerIDs, subRevokeTrigger.ID)

	subExpiryTrigger, err := triggerRepo.CreateTrigger(ctx, Trigger{
		Name:             "sub-parent-expiry-" + uuid.NewString()[:8],
		Kind:             TriggerKindWebhook,
		BucketWebhookID:  &hookB.ID,
		EventName:        "push",
		AppSlug:          "billing-ops",
		EntryName:        "handlePush",
		ExecutionTokenID: subForParentExpiry.ID,
		Enabled:          true,
	})
	require.NoError(t, err)
	createdTriggerIDs = append(createdTriggerIDs, subExpiryTrigger.ID)

	// Both substitute triggers are active while their parents remain active.
	activeSubTriggers, err := triggerRepo.ListActiveWebhookTriggers(ctx, hookB.ID, "push")
	require.NoError(t, err)
	require.Len(t, activeSubTriggers, 2)

	// Mark parentForRevoke revoked directly (leaving child row unrevoked to prove parent-JOIN enforcement).
	_, err = pool.Exec(ctx, `UPDATE fused_execution_tokens SET revoked_at = NOW() WHERE id = $1`, parentForRevoke.ID)
	require.NoError(t, err)
	// Mark parentForExpiry expired in the past while its child still has a future expires_at.
	_, err = pool.Exec(ctx, `UPDATE fused_execution_tokens SET expires_at = NOW() - INTERVAL '1 minute' WHERE id = $1`, parentForExpiry.ID)
	require.NoError(t, err)

	// ListActiveWebhookTriggers must exclude both substitute triggers immediately.
	activeSubTriggers, err = triggerRepo.ListActiveWebhookTriggers(ctx, hookB.ID, "push")
	require.NoError(t, err)
	require.Empty(t, activeSubTriggers)

	// Creating new triggers with either substitute token whose parent is revoked or expired must fail closed.
	_, err = triggerRepo.CreateTrigger(ctx, Trigger{
		Name:             "sub-after-parent-revoke-" + uuid.NewString()[:8],
		Kind:             TriggerKindWebhook,
		BucketWebhookID:  &hookB.ID,
		EventName:        "push",
		AppSlug:          "billing-ops",
		EntryName:        "handlePush",
		ExecutionTokenID: subForParentRevoke.ID,
		Enabled:          true,
	})
	require.ErrorIs(t, err, ErrTriggerTokenUnauthorized)
	_, err = triggerRepo.CreateTrigger(ctx, Trigger{
		Name:             "sub-after-parent-expiry-" + uuid.NewString()[:8],
		Kind:             TriggerKindWebhook,
		BucketWebhookID:  &hookB.ID,
		EventName:        "push",
		AppSlug:          "billing-ops",
		EntryName:        "handlePush",
		ExecutionTokenID: subForParentExpiry.ID,
		Enabled:          true,
	})
	require.ErrorIs(t, err, ErrTriggerTokenUnauthorized)

	// Clean up substitute triggers so hookB deletion at the end of the test remains unblocked.
	require.NoError(t, triggerRepo.DeleteTrigger(ctx, subRevokeTrigger.ID))
	require.NoError(t, triggerRepo.DeleteTrigger(ctx, subExpiryTrigger.ID))

	// Valid webhook trigger and scheduled trigger succeed.
	whTrigger, err := triggerRepo.CreateTrigger(ctx, Trigger{
		Name:             "github-push-" + uuid.NewString()[:8],
		Kind:             TriggerKindWebhook,
		BucketWebhookID:  &hookA.ID,
		EventName:        "push",
		AppSlug:          "billing-ops",
		EntryName:        "handlePush",
		ExecutionTokenID: authToken.ID,
		Enabled:          true,
	})
	require.NoError(t, err)
	createdTriggerIDs = append(createdTriggerIDs, whTrigger.ID)

	schedTrigger, err := triggerRepo.CreateTrigger(ctx, Trigger{
		Name:             "nightly-sync-" + uuid.NewString()[:8],
		Kind:             TriggerKindSchedule,
		CronExpr:         "0 3 * * *",
		EncryptedInput:   "enc:v1:opaque",
		AppSlug:          "billing-ops",
		EntryName:        "nightlySync",
		ExecutionTokenID: authToken.ID,
		Enabled:          true,
	})
	require.NoError(t, err)
	createdTriggerIDs = append(createdTriggerIDs, schedTrigger.ID)

	// Deleting a bucket webhook referenced by a trigger fails with ErrBucketWebhookInUse (ON DELETE RESTRICT).
	require.ErrorIs(t, webhookRepo.DeleteBucketWebhook(ctx, bucketID, hookA.ID, "team-a/github"), ErrBucketWebhookInUse)

	// Active webhook trigger matching returns the enabled trigger, pauses when disabled, and stops on token revocation.
	active, err := triggerRepo.ListActiveWebhookTriggers(ctx, hookA.ID, "push")
	require.NoError(t, err)
	require.Len(t, active, 1)
	require.Equal(t, whTrigger.ID, active[0].ID)

	paused, err := triggerRepo.SetTriggerEnabled(ctx, whTrigger.ID, false)
	require.NoError(t, err)
	require.False(t, paused.Enabled)
	active, err = triggerRepo.ListActiveWebhookTriggers(ctx, hookA.ID, "push")
	require.NoError(t, err)
	require.Empty(t, active)

	resumed, err := triggerRepo.SetTriggerEnabled(ctx, whTrigger.ID, true)
	require.NoError(t, err)
	require.True(t, resumed.Enabled)

	// Revoking the bound execution token immediately removes the trigger from active dispatch and blocks re-enable.
	_, err = tokenRepo.RevokeToken(ctx, authToken.ID)
	require.NoError(t, err)
	active, err = triggerRepo.ListActiveWebhookTriggers(ctx, hookA.ID, "push")
	require.NoError(t, err)
	require.Empty(t, active)
	_, err = triggerRepo.SetTriggerEnabled(ctx, whTrigger.ID, true)
	require.ErrorIs(t, err, ErrTriggerTokenUnauthorized)

	// Deleting triggers releases the webhook for owner-matched cleanup.
	require.NoError(t, triggerRepo.DeleteTrigger(ctx, whTrigger.ID))
	require.NoError(t, triggerRepo.DeleteTrigger(ctx, schedTrigger.ID))
	// GetBucketWebhookByID resolves the webhook's owning bucket by global UUID and rejects unknown IDs.
	byIDReader, ok := webhookRepo.(BucketWebhookByIDReader)
	require.True(t, ok, "postgres bucket webhook repo must satisfy BucketWebhookByIDReader")
	foundByID, err := byIDReader.GetBucketWebhookByID(ctx, hookA.ID)
	require.NoError(t, err)
	require.Equal(t, bucketID, foundByID.BucketID)
	require.Equal(t, hookA.ID, foundByID.ID)
	_, err = byIDReader.GetBucketWebhookByID(ctx, uuid.New())
	require.ErrorIs(t, err, ErrBucketWebhookNotFound)
	require.NoError(t, webhookRepo.DeleteBucketWebhook(ctx, bucketID, hookA.ID, "team-a/github"))
	require.NoError(t, webhookRepo.DeleteBucketWebhook(ctx, bucketID, hookB.ID, "team-b/github"))
}

// TestGetBucketWebhookByIDRejectsNilUUIDWithoutDB verifies nil webhook IDs fail closed without touching Postgres.
func TestGetBucketWebhookByIDRejectsNilUUIDWithoutDB(t *testing.T) {
	repo := &postgresBucketWebhooks{}
	_, err := repo.GetBucketWebhookByID(context.Background(), uuid.Nil)
	require.ErrorIs(t, err, ErrBucketWebhookNotFound)
}
