package db

import (
	"context"
	"strings"
	"testing"
)

// extractSchemaTable locates one CREATE TABLE block inside a DDL slice for focused invariant assertions.
func extractSchemaTable(t *testing.T, queries []string, tableName string) string {
	t.Helper()
	schema := strings.Join(queries, "\n")
	marker := "CREATE TABLE IF NOT EXISTS " + tableName + " ("
	start := strings.Index(schema, marker)
	// Missing target tables fail explicitly rather than matching unrelated fragments.
	if start < 0 {
		t.Fatalf("schema table %q is missing", tableName)
	}
	remainder := schema[start:]
	end := strings.Index(remainder, ");")
	// Unterminated table definitions indicate broken DDL formatting.
	if end < 0 {
		t.Fatalf("schema table %q is unterminated", tableName)
	}
	return remainder[:end+2]
}

// TestBucketWebhookSchemaQueriesDefinesTablesConstraintsAndIndexes verifies every column,
// ownership isolation key, foreign key, kind CHECK constraint, and hot-path index.
func TestBucketWebhookSchemaQueriesDefinesTablesConstraintsAndIndexes(t *testing.T) {
	queries := bucketWebhookSchemaQueries()
	schema := strings.Join(queries, "\n")

	webhooks := extractSchemaTable(t, queries, "fused_bucket_webhooks")
	assertSchemaContainsAll(t, webhooks, "bucket webhooks schema missing %q", []string{
		"id                    uuid PRIMARY KEY DEFAULT gen_random_uuid()",
		"bucket_id             uuid NOT NULL REFERENCES fused_buckets(id) ON DELETE RESTRICT",
		"service_id            uuid NOT NULL",
		"service_version_id    uuid NOT NULL",
		"name                  text NOT NULL DEFAULT 'default'",
		"slug                  text NOT NULL UNIQUE",
		"auth_type             text NOT NULL DEFAULT ''",
		"auth_location         text NOT NULL DEFAULT ''",
		"auth_key_name         text NOT NULL DEFAULT ''",
		"signature_header      text NOT NULL DEFAULT ''",
		"verification_headers  text[] NOT NULL DEFAULT '{}'",
		"event_extraction_path text NOT NULL DEFAULT ''",
		"signature_policy      jsonb",
		"callback_url          text NOT NULL DEFAULT ''",
		"secret_ref            text NOT NULL DEFAULT ''",
		"owning_config_key     text NOT NULL DEFAULT ''",
		"CONSTRAINT chk_fused_bucket_webhooks_name_non_empty",
		"UNIQUE (bucket_id, service_id, name)",
	})

	triggers := extractSchemaTable(t, queries, "fused_triggers")
	assertSchemaContainsAll(t, triggers, "triggers schema missing %q", []string{
		"id                 uuid PRIMARY KEY DEFAULT gen_random_uuid()",
		"name               text NOT NULL UNIQUE",
		"kind               text NOT NULL CHECK (kind IN ('webhook', 'schedule'))",
		"bucket_webhook_id  uuid REFERENCES fused_bucket_webhooks(id) ON DELETE RESTRICT",
		"event_name         text NOT NULL DEFAULT ''",
		"cron_expr          text NOT NULL DEFAULT ''",
		"encrypted_input    text NOT NULL DEFAULT ''",
		"app_slug           text NOT NULL",
		"entry_name         text NOT NULL",
		"execution_token_id uuid NOT NULL REFERENCES fused_execution_tokens(id) ON DELETE RESTRICT",
		"enabled            boolean NOT NULL DEFAULT true",
		"CONSTRAINT chk_fused_triggers_webhook_fields",
		"bucket_webhook_id IS NOT NULL AND event_name <> '' AND btrim(event_name) <> '' AND cron_expr = ''",
		"CONSTRAINT chk_fused_triggers_schedule_fields",
		"cron_expr <> '' AND btrim(cron_expr) <> '' AND bucket_webhook_id IS NULL AND event_name = ''",
	})

	assertSchemaContainsAll(t, schema, "bucket webhook or trigger index missing %q", []string{
		"CREATE INDEX IF NOT EXISTS idx_fused_bucket_webhooks_bucket_service",
		"CREATE INDEX IF NOT EXISTS idx_fused_triggers_active_webhook",
		"CREATE INDEX IF NOT EXISTS idx_fused_triggers_execution_token",
		"CREATE INDEX IF NOT EXISTS idx_fused_triggers_active_schedule",
	})

	// Reject a redundant secondary slug index because the UNIQUE constraint already indexes slug.
	if strings.Contains(schema, "idx_fused_bucket_webhooks_slug") {
		t.Fatal("bucket webhook schema should not create a redundant secondary index on UNIQUE slug")
	}

	// Foreign-key ordering invariant: fused_bucket_webhooks must precede fused_triggers.
	webhooksIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_bucket_webhooks")
	triggersIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_triggers")
	// Reject invalid bootstrap ordering before Postgres execution can fail on missing references.
	if webhooksIdx < 0 || triggersIdx <= webhooksIdx {
		t.Fatalf("invalid bucket webhook schema order: webhooks=%d triggers=%d", webhooksIdx, triggersIdx)
	}
}

// TestInitBucketWebhookSchemaRejectsNilPool guarantees nil pools fail closed with an error instead of panicking.
func TestInitBucketWebhookSchemaRejectsNilPool(t *testing.T) {
	// Calling InitBucketWebhookSchema without a live pool must return an explicit validation error.
	if err := InitBucketWebhookSchema(context.Background(), nil); err == nil {
		t.Fatal("expected error when initializing bucket webhook schema with nil pool")
	}
}
