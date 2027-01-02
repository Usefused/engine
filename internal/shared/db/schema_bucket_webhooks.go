package db

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// InitBucketWebhookSchema applies the bucket-owned webhook and decoupled trigger DDL
// idempotently against pool so standalone tests and bootstrap wiring share one source of truth.
func InitBucketWebhookSchema(ctx context.Context, pool *pgxpool.Pool) error {
	// Refuse initialization against a nil pool instead of panicking inside query execution.
	if pool == nil {
		return fmt.Errorf("bucket webhook schema initialization requires a non-nil database pool")
	}
	for _, q := range bucketWebhookSchemaQueries() {
		// Abort on the first DDL failure so partial table creation is never masked.
		if _, err := pool.Exec(ctx, q); err != nil {
			return fmt.Errorf("failed to execute bucket webhook schema query: %w", err)
		}
	}
	return nil
}

// bucketWebhookSchemaQueries declares the bucket-owned inbound webhook registration
// and decoupled webhook/cron trigger tables alongside their isolation constraints and indexes.
func bucketWebhookSchemaQueries() []string {
	return []string{
		// Bucket-owned webhooks tie every inbound provider registration and its
		// signing-secret pointer directly to an immutable bucket boundary while
		// isolating per-row ownership via owning_config_key so independent teams
		// sharing a bucket cannot overwrite or prune one another's named hooks.
		`CREATE TABLE IF NOT EXISTS fused_bucket_webhooks (
			id                    uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			bucket_id             uuid NOT NULL REFERENCES fused_buckets(id) ON DELETE RESTRICT,
			service_id            uuid NOT NULL,
			service_version_id    uuid NOT NULL,
			name                  text NOT NULL DEFAULT 'default',
			-- UNIQUE supplies the hot-path ingress B-tree index on slug without a redundant secondary index.
			slug                  text NOT NULL UNIQUE,
			auth_type             text NOT NULL DEFAULT '',
			auth_location         text NOT NULL DEFAULT '',
			auth_key_name         text NOT NULL DEFAULT '',
			signature_header      text NOT NULL DEFAULT '',
			verification_headers  text[] NOT NULL DEFAULT '{}',
			event_extraction_path text NOT NULL DEFAULT '',
			signature_policy      jsonb,
			callback_url          text NOT NULL DEFAULT '',
			secret_ref            text NOT NULL DEFAULT '',
			owning_config_key     text NOT NULL DEFAULT '',
			relay_config          jsonb,
			lifecycle_policy      jsonb,
			managed_config        jsonb,
			created_at            timestamptz NOT NULL DEFAULT NOW(),
			updated_at            timestamptz NOT NULL DEFAULT NOW(),
			-- Enforce normalized lowercase NATS-safe slugs (no dots, wildcards, or whitespace).
			CONSTRAINT chk_fused_bucket_webhooks_name_non_empty
				CHECK (btrim(name) <> '' AND name = lower(name) AND name ~ '^[a-z0-9][a-z0-9_-]{0,127}$'),
			-- Reject blank ingress URL slugs so every row has an opaque public route.
			CONSTRAINT chk_fused_bucket_webhooks_slug_non_empty
				CHECK (btrim(slug) <> ''),
			-- Allow multiple independently named webhooks per service within one bucket.
			CONSTRAINT uq_fused_bucket_webhooks_identity
				UNIQUE (bucket_id, service_id, name)
		);`,
		// Ensure existing bucket webhook tables gain optional relay and managed lifecycle policy columns idempotently.
		`ALTER TABLE fused_bucket_webhooks ADD COLUMN IF NOT EXISTS relay_config jsonb;`,
		`ALTER TABLE fused_bucket_webhooks ADD COLUMN IF NOT EXISTS lifecycle_policy jsonb;`,
		`ALTER TABLE fused_bucket_webhooks ADD COLUMN IF NOT EXISTS managed_config jsonb;`,
		// Index bucket + service lookups for bucket inventory and per-service webhook queries.
		`CREATE INDEX IF NOT EXISTS idx_fused_bucket_webhooks_bucket_service
			ON fused_bucket_webhooks(bucket_id, service_id);`,

		// Decoupled triggers bind either an inbound bucket webhook event or a cron
		// schedule to an environment-agnostic App capability and its explicit Execution Token.
		`CREATE TABLE IF NOT EXISTS fused_triggers (
			id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			name               text NOT NULL UNIQUE,
			kind               text NOT NULL CHECK (kind IN ('webhook', 'schedule')),
			bucket_webhook_id  uuid REFERENCES fused_bucket_webhooks(id) ON DELETE RESTRICT,
			event_name         text NOT NULL DEFAULT '',
			cron_expr          text NOT NULL DEFAULT '',
			encrypted_input    text NOT NULL DEFAULT '',
			app_slug           text NOT NULL,
			entry_name         text NOT NULL,
			execution_token_id uuid NOT NULL REFERENCES fused_execution_tokens(id) ON DELETE RESTRICT,
			enabled            boolean NOT NULL DEFAULT true,
			created_at         timestamptz NOT NULL DEFAULT NOW(),
			updated_at         timestamptz NOT NULL DEFAULT NOW(),
			-- Reject blank trigger names so operator management handles remain addressable.
			CONSTRAINT chk_fused_triggers_name_non_empty
				CHECK (btrim(name) <> ''),
			-- Every trigger must target a concrete app capability entry point.
			CONSTRAINT chk_fused_triggers_target_non_empty
				CHECK (btrim(app_slug) <> '' AND btrim(entry_name) <> ''),
			-- Webhook triggers require a bucket webhook and concrete event name with no cron expression.
			CONSTRAINT chk_fused_triggers_webhook_fields
				CHECK (kind <> 'webhook' OR (bucket_webhook_id IS NOT NULL AND event_name <> '' AND btrim(event_name) <> '' AND cron_expr = '')),
			-- Scheduled triggers require a cron expression with no webhook reference or event name.
			CONSTRAINT chk_fused_triggers_schedule_fields
				CHECK (kind <> 'schedule' OR (cron_expr <> '' AND btrim(cron_expr) <> '' AND bucket_webhook_id IS NULL AND event_name = ''))
		);`,
		// Partial index serves hot-path inbound webhook fan-out to active webhook triggers.
		`CREATE INDEX IF NOT EXISTS idx_fused_triggers_active_webhook
			ON fused_triggers(bucket_webhook_id, event_name)
			WHERE kind = 'webhook' AND enabled;`,
		// Token index supports fast revocation impact checks and ON DELETE RESTRICT verification.
		`CREATE INDEX IF NOT EXISTS idx_fused_triggers_execution_token
			ON fused_triggers(execution_token_id);`,
		// Partial index scopes scheduler scans strictly to enabled scheduled triggers.
		`CREATE INDEX IF NOT EXISTS idx_fused_triggers_active_schedule
			ON fused_triggers(id)
			WHERE kind = 'schedule' AND enabled;`,
	}
}
