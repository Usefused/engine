package db

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// TestEngineSchemaDefinesStage53TriggersAndWebhookColumns verifies the Stage 5.3 schema DDL
// declarations for app-owned webhook hook columns, materialized triggers, and per-trigger
// delivery deduplication tables, including idempotent application on PostgreSQL when configured.
func TestEngineSchemaDefinesStage53TriggersAndWebhookColumns(t *testing.T) {
	allDDL := strings.Join(engineSchemaQueries(), "\n")
	required := []string{
		"registering_app_family_id uuid",
		"registering_app_id uuid",
		"register_hook_entry_id text",
		"remove_hook_entry_id text",
		"cleanup_blocked_reason text",
		"CREATE TABLE IF NOT EXISTS fused_unified_app_triggers",
		"PRIMARY KEY (app_id, trigger_id)",
		"idx_fused_unified_app_triggers_lookup",
		"CREATE TABLE IF NOT EXISTS fused_unified_app_trigger_deliveries",
		"PRIMARY KEY (app_family_id, trigger_id, source_registration_id, event_id)",
		"idx_fused_unified_app_trigger_deliveries_expires",
	}
	for _, needle := range required {
		// Fail if any Stage 5.3 column, table, index, or primary key DDL fragment is missing.
		if !strings.Contains(allDDL, needle) {
			t.Errorf("engine schema missing required Stage 5.3 DDL fragment: %q", needle)
		}
	}

	dsn := os.Getenv("DATABASE_URL")
	// Require DATABASE_URL when verifying live PostgreSQL idempotency against the test database.
	if dsn == "" {
		t.Fatal("DATABASE_URL is required for TestEngineSchemaDefinesStage53TriggersAndWebhookColumns")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Run InitEnginePostgres twice to prove ALTER TABLE and CREATE TABLE statements are idempotent.
	pool, err := InitEnginePostgres(ctx, dsn)
	// Abort immediately if the initial migration fails.
	if err != nil {
		t.Fatalf("InitEnginePostgres (first): %v", err)
	}
	pool.Close()
	pool, err = InitEnginePostgres(ctx, dsn)
	// Abort if re-running migrations against the already-migrated schema fails.
	if err != nil {
		t.Fatalf("InitEnginePostgres (second): %v", err)
	}
	defer pool.Close()

	for _, col := range []string{
		"registering_app_family_id",
		"registering_app_id",
		"register_hook_entry_id",
		"remove_hook_entry_id",
		"cleanup_blocked_reason",
	} {
		var exists bool
		err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_name = 'fused_webhook_lifecycle_subscriptions' AND column_name = $1
			)`, col).Scan(&exists)
		// Every Stage 5.3 nullable attribution column must exist on the live subscriptions table.
		if err != nil || !exists {
			t.Fatalf("column %s missing on fused_webhook_lifecycle_subscriptions: exists=%v err=%v", col, exists, err)
		}
	}
}
