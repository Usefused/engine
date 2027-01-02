package db

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// InitExecutionRequestSchema applies the durable execution request and trigger delivery
// deduplication DDL idempotently so standalone tests and Engine bootstrap share one schema source.
func InitExecutionRequestSchema(ctx context.Context, pool *pgxpool.Pool) error {
	// Reject nil database pools immediately rather than panicking during DDL execution.
	if pool == nil {
		return fmt.Errorf("execution request schema initialization requires a non-nil database pool")
	}
	for _, q := range executionRequestSchemaQueries() {
		// Abort on the first DDL failure so partial table or index setup is never masked.
		if _, err := pool.Exec(ctx, q); err != nil {
			return fmt.Errorf("failed to execute execution request schema query: %w", err)
		}
	}
	return nil
}

// executionRequestSchemaQueries declares cross-replica execution receipts (fused_execution_requests)
// and atomic webhook/cron trigger delivery deduplication fences (fused_trigger_deliveries).
func executionRequestSchemaQueries() []string {
	return []string{
		// Durable execution requests provide cross-replica Idempotency-Key deduplication,
		// indeterminate side-effect fences, and async receipt polling/rerun without adding
		// multi-step snapshot overhead to single-step native service calls.
		`CREATE TABLE IF NOT EXISTS fused_execution_requests (
			execution_id       uuid PRIMARY KEY,
			principal_id       uuid NOT NULL,
			token_id           uuid NOT NULL,
			parent_token_id    uuid,
			grant_id           uuid,
			transport          text NOT NULL DEFAULT 'runtime',
			scope_fingerprint  text NOT NULL,
			operation          text NOT NULL,
			operation_kind     text NOT NULL CHECK (operation_kind IN ('service', 'app')),
			operation_version  text NOT NULL,
			service_id         uuid,
			service_slug       text NOT NULL DEFAULT '',
			idempotency_key_hash text,
			request_hash       text NOT NULL,
			canonical_input    bytea NOT NULL,
			request_selector   jsonb,
			request_pagination jsonb,
			read_handle_hash   text NOT NULL,
			status             text NOT NULL CHECK (status IN ('queued', 'running', 'completed', 'failed', 'indeterminate', 'action_required')),
			status_code        integer NOT NULL DEFAULT 200,
			output_json        bytea,
			action_required    jsonb,
			bucket_id          uuid,
			auth_connection_id uuid,
			error_code         text,
			error_message      text,
			error_retryable    boolean NOT NULL DEFAULT false,
			attempt            integer NOT NULL DEFAULT 1 CHECK (attempt >= 1),
			created_at         timestamptz NOT NULL DEFAULT NOW(),
			updated_at         timestamptz NOT NULL DEFAULT NOW(),
			completed_at       timestamptz,
			expires_at         timestamptz NOT NULL,
			-- Require non-blank operation names and exact 64-lowercase-hex SHA-256 digests on ownership/hash columns.
			CONSTRAINT chk_fused_execution_requests_non_empty CHECK (
				btrim(operation) <> '' AND
				scope_fingerprint ~ '^[0-9a-f]{64}$' AND
				request_hash ~ '^[0-9a-f]{64}$' AND
				read_handle_hash ~ '^[0-9a-f]{64}$'
			),
			-- Enforce exact 64-lowercase-hex SHA-256 digest when an idempotency key is present.
			CONSTRAINT chk_fused_execution_requests_idempotency_hash CHECK (
				idempotency_key_hash IS NULL OR idempotency_key_hash ~ '^[0-9a-f]{64}$'
			)
		);`,
		// Enforce cross-replica at-most-once admission per (principal, bucket/binding scope, operation, idempotency hash).
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_execution_requests_idempotency
			ON fused_execution_requests(principal_id, scope_fingerprint, operation, idempotency_key_hash)
			WHERE idempotency_key_hash IS NOT NULL;`,
		// Partial expiry index scopes bounded cleanup strictly to expirable terminal receipts.
		`CREATE INDEX IF NOT EXISTS idx_fused_execution_requests_expires
			ON fused_execution_requests(expires_at)
			WHERE status IN ('completed', 'failed', 'action_required');`,
		// Ensure grant attribution, transport, and action_required metadata exist on upgraded databases as well as standalone tests.
		`ALTER TABLE fused_execution_requests
			ADD COLUMN IF NOT EXISTS grant_id uuid;`,
		`ALTER TABLE fused_execution_requests
			ADD COLUMN IF NOT EXISTS transport text NOT NULL DEFAULT 'runtime';`,
		`ALTER TABLE fused_execution_requests
			ADD COLUMN IF NOT EXISTS action_required jsonb;`,
		`ALTER TABLE fused_execution_requests
			ADD COLUMN IF NOT EXISTS provider_latency_ms integer;`,
		// Upgrade legacy status CHECK constraints so action_required receipts persist cleanly on existing databases.
		`ALTER TABLE fused_execution_requests
			DROP CONSTRAINT IF EXISTS fused_execution_requests_status_check;`,
		`ALTER TABLE fused_execution_requests
			ADD CONSTRAINT fused_execution_requests_status_check
			CHECK (status IN ('queued', 'running', 'completed', 'failed', 'indeterminate', 'action_required'));`,

		// Trigger delivery fences provide atomic cross-replica at-most-once dispatch for both
		// inbound webhook events (trigger_id, event_id) and cron occurrences (trigger_id, schedule:<id>:<minute>).
		`CREATE TABLE IF NOT EXISTS fused_trigger_deliveries (
			trigger_id   uuid NOT NULL REFERENCES fused_triggers(id) ON DELETE CASCADE,
			delivery_key text NOT NULL CHECK (btrim(delivery_key) <> ''),
			execution_id uuid NOT NULL,
			created_at   timestamptz NOT NULL DEFAULT NOW(),
			PRIMARY KEY (trigger_id, delivery_key)
		);`,
		// Support bounded time-ordered inspection and future retention pruning of trigger deliveries.
		`CREATE INDEX IF NOT EXISTS idx_fused_trigger_deliveries_created_at
			ON fused_trigger_deliveries(created_at);`,
	}
}
