package db

import (
	"context"
	"strings"
	"testing"
)

// TestExecutionRequestSchemaQueriesDefinesTablesConstraintsAndIndexes verifies every column,
// status/kind CHECK constraint, partial idempotency unique index, expiry index, and FK bootstrap order.
func TestExecutionRequestSchemaQueriesDefinesTablesConstraintsAndIndexes(t *testing.T) {
	queries := engineSchemaQueries()
	schema := strings.Join(queries, "\n")

	requests := engineSchemaTable(t, "fused_execution_requests")
	assertSchemaContainsAll(t, requests, "execution requests schema missing %q", []string{
		"execution_id       uuid PRIMARY KEY",
		"principal_id       uuid NOT NULL",
		"token_id           uuid NOT NULL",
		"parent_token_id    uuid",
		"scope_fingerprint  text NOT NULL",
		"operation          text NOT NULL",
		"operation_kind     text NOT NULL CHECK (operation_kind IN ('service', 'app'))",
		"operation_version  text NOT NULL",
		"idempotency_key_hash text",
		"request_hash       text NOT NULL",
		"canonical_input    bytea NOT NULL",
		"request_selector   jsonb",
		"request_pagination jsonb",
		"read_handle_hash   text NOT NULL",
		"status             text NOT NULL CHECK (status IN ('queued', 'running', 'completed', 'failed', 'indeterminate', 'action_required'))",
		"status_code        integer NOT NULL DEFAULT 200",
		"output_json        bytea",
		"error_code         text",
		"error_message      text",
		"error_retryable    boolean NOT NULL DEFAULT false",
		"attempt            integer NOT NULL DEFAULT 1 CHECK (attempt >= 1)",
		"created_at         timestamptz NOT NULL DEFAULT NOW()",
		"updated_at         timestamptz NOT NULL DEFAULT NOW()",
		"completed_at       timestamptz",
		"expires_at         timestamptz NOT NULL",
		"CONSTRAINT chk_fused_execution_requests_non_empty",
		"scope_fingerprint ~ '^[0-9a-f]{64}$'",
		"request_hash ~ '^[0-9a-f]{64}$'",
		"read_handle_hash ~ '^[0-9a-f]{64}$'",
		"CONSTRAINT chk_fused_execution_requests_idempotency_hash",
		"idempotency_key_hash IS NULL OR idempotency_key_hash ~ '^[0-9a-f]{64}$'",
	})

	deliveries := engineSchemaTable(t, "fused_trigger_deliveries")
	assertSchemaContainsAll(t, deliveries, "trigger deliveries schema missing %q", []string{
		"trigger_id   uuid NOT NULL REFERENCES fused_triggers(id) ON DELETE CASCADE",
		"delivery_key text NOT NULL CHECK (btrim(delivery_key) <> '')",
		"execution_id uuid NOT NULL",
		"created_at   timestamptz NOT NULL DEFAULT NOW()",
		"PRIMARY KEY (trigger_id, delivery_key)",
	})

	assertSchemaContainsAll(t, schema, "execution request or trigger delivery index missing %q", []string{
		"CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_execution_requests_idempotency",
		"ON fused_execution_requests(principal_id, scope_fingerprint, operation, idempotency_key_hash)",
		"WHERE idempotency_key_hash IS NOT NULL",
		"CREATE INDEX IF NOT EXISTS idx_fused_execution_requests_expires",
		"ON fused_execution_requests(expires_at)",
		"WHERE status IN ('completed', 'failed', 'action_required')",
		"ADD COLUMN IF NOT EXISTS provider_latency_ms integer",
		"CREATE INDEX IF NOT EXISTS idx_fused_trigger_deliveries_created_at",
	})

	// Foreign-key ordering invariant: fused_triggers must precede fused_trigger_deliveries in engineSchemaQueries.
	triggersIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_triggers")
	requestsIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_execution_requests")
	deliveriesIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_trigger_deliveries")
	// Reject invalid bootstrap ordering before Postgres execution can fail on missing trigger references.
	if triggersIdx < 0 || requestsIdx <= triggersIdx || deliveriesIdx <= triggersIdx {
		t.Fatalf("invalid execution request schema order: triggers=%d requests=%d deliveries=%d", triggersIdx, requestsIdx, deliveriesIdx)
	}
}

// TestInitExecutionRequestSchemaRejectsNilPool ensures nil pools fail closed instead of panicking.
func TestInitExecutionRequestSchemaRejectsNilPool(t *testing.T) {
	// Calling InitExecutionRequestSchema without a live pool must return an explicit validation error.
	if err := InitExecutionRequestSchema(context.Background(), nil); err == nil {
		t.Fatal("expected error when initializing execution request schema with nil pool")
	}
}
