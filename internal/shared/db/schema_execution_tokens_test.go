package db

import (
	"strings"
	"testing"
)

// TestEngineSchemaDefinesExecutionTokensAndPolicies verifies the canonical DDL,
// depth-1 and non-empty invariants, foreign-key ordering, and hot-path indexes.
func TestEngineSchemaDefinesExecutionTokensAndPolicies(t *testing.T) {
	queries := engineSchemaQueries()
	schema := strings.Join(queries, "\n")

	policies := engineSchemaTable(t, "fused_token_policies")
	assertSchemaContainsAll(t, policies, "token policies schema missing %q", []string{
		"name               text NOT NULL UNIQUE",
		"owner_subject_id   uuid REFERENCES fused_subjects(id) ON DELETE RESTRICT",
		"owner_team_id      uuid REFERENCES fused_teams(id) ON DELETE RESTRICT",
		"default_bucket_id  uuid REFERENCES fused_buckets(id) ON DELETE RESTRICT",
		"service_buckets    jsonb NOT NULL DEFAULT '{}'::jsonb",
		"webhook_buckets    jsonb NOT NULL DEFAULT '{}'::jsonb",
		"allowed_operations text[] NOT NULL DEFAULT '{}'",
		"version_pins       jsonb NOT NULL DEFAULT '{}'::jsonb",
		"allowed_events     text[] NOT NULL DEFAULT '{}'",
		"allowed_transports text[] NOT NULL DEFAULT '{runtime,mcp}'",
		"can_delegate       boolean NOT NULL DEFAULT false",
		"max_child_ttl_sec  integer CHECK (max_child_ttl_sec IS NULL OR max_child_ttl_sec > 0)",
		"rate_limit_rpm     integer CHECK (rate_limit_rpm IS NULL OR rate_limit_rpm > 0)",
		"concurrency_limit  integer CHECK (concurrency_limit IS NULL OR concurrency_limit > 0)",
	})

	tokens := engineSchemaTable(t, "fused_execution_tokens")
	assertSchemaContainsAll(t, tokens, "execution tokens schema missing %q", []string{
		"token_hash         text NOT NULL UNIQUE",
		"policy_id          uuid REFERENCES fused_token_policies(id) ON DELETE SET NULL",
		"parent_token_id    uuid REFERENCES fused_execution_tokens(id) ON DELETE RESTRICT",
		"principal_id       uuid NOT NULL",
		"default_bucket_id  uuid REFERENCES fused_buckets(id) ON DELETE RESTRICT",
		"binding_mode       text NOT NULL DEFAULT 'dynamic'",
		"CHECK (binding_mode IN ('dynamic', 'fixed'))",
		"CONSTRAINT chk_execution_tokens_depth_one",
		"CHECK (parent_token_id IS NULL OR NOT can_delegate)",
		"CONSTRAINT chk_execution_tokens_non_empty",
		"CHECK (cardinality(allowed_operations) > 0 OR cardinality(allowed_events) > 0)",
	})

	bindings := engineSchemaTable(t, "fused_execution_token_bindings")
	assertSchemaContainsAll(t, bindings, "execution token bindings schema missing %q", []string{
		"token_id           uuid NOT NULL REFERENCES fused_execution_tokens(id) ON DELETE CASCADE",
		"auth_connection_id uuid NOT NULL REFERENCES fused_auth_connections(id) ON DELETE CASCADE",
		"resource_id        uuid REFERENCES fused_connection_resources(id) ON DELETE CASCADE",
		"PRIMARY KEY (token_id, service_id, auth_name)",
	})

	assertSchemaContainsAll(t, schema, "execution token index missing %q", []string{
		"CREATE INDEX IF NOT EXISTS idx_fused_execution_tokens_parent",
		"CREATE INDEX IF NOT EXISTS idx_fused_execution_tokens_expiry",
		"CREATE INDEX IF NOT EXISTS idx_fused_execution_token_bindings_connection",
	})

	// Foreign-key target tables must precede execution token DDL during fresh schema bootstrap.
	subjectsIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_subjects")
	teamsIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_teams")
	bucketsIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_buckets")
	connectionsIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_auth_connections")
	resourcesIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_connection_resources")
	policiesIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_token_policies")
	tokensIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_execution_tokens")
	bindingsIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_execution_token_bindings")
	// Verify every parent table is created strictly before the table referencing it.
	if subjectsIdx < 0 || teamsIdx < 0 || bucketsIdx < 0 || connectionsIdx < 0 || resourcesIdx < 0 ||
		policiesIdx <= subjectsIdx || policiesIdx <= teamsIdx || policiesIdx <= bucketsIdx ||
		tokensIdx <= policiesIdx || bindingsIdx <= tokensIdx || bindingsIdx <= connectionsIdx || bindingsIdx <= resourcesIdx {
		t.Fatalf("invalid execution token schema order: subjects=%d teams=%d buckets=%d connections=%d resources=%d policies=%d tokens=%d bindings=%d",
			subjectsIdx, teamsIdx, bucketsIdx, connectionsIdx, resourcesIdx, policiesIdx, tokensIdx, bindingsIdx)
	}

	// Clean-slate v1 cutover removes legacy fused_app_tokens completely.
	if strings.Contains(schema, "CREATE TABLE IF NOT EXISTS fused_app_tokens") {
		t.Fatal("legacy fused_app_tokens must not exist on clean-slate v1 schema")
	}
}
