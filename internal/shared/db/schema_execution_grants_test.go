package db

import (
	"strings"
	"testing"
)

// TestEngineSchemaDefinesExecutionGrants verifies signing keys, OIDC providers, Execution Grants,
// OIDC trust bindings, staged widening requests, per-service approvals, revoked JTIs, and FK order.
func TestEngineSchemaDefinesExecutionGrants(t *testing.T) {
	queries := engineSchemaQueries()
	schema := strings.Join(queries, "\n")

	signingKeys := engineSchemaTable(t, "fused_signing_keys")
	assertSchemaContainsAll(t, signingKeys, "fused_signing_keys missing %q", []string{
		"kid                   text PRIMARY KEY",
		"algorithm             text NOT NULL DEFAULT 'EdDSA' CHECK (algorithm = 'EdDSA')",
		"CHECK (status IN ('active', 'retiring', 'retired', 'revoked'))",
		"CONSTRAINT chk_fused_signing_keys_kid CHECK (kid ~ '^fk_[a-zA-Z0-9_-]{8,64}$')",
	})
	assertSchemaContainsAll(t, schema, "signing key index missing %q", []string{
		"CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_signing_keys_single_active",
	})

	providers := engineSchemaTable(t, "fused_oidc_providers")
	assertSchemaContainsAll(t, providers, "fused_oidc_providers missing %q", []string{
		"CHECK (usage IN ('workload', 'actor', 'both'))",
		"CHECK (network_policy IN ('public_only', 'pinned_ca_private', 'static_jwks'))",
		"CONSTRAINT chk_oidc_providers_asymmetric_algs",
		"CONSTRAINT chk_oidc_providers_network_requirements",
	})

	grants := engineSchemaTable(t, "fused_execution_grants")
	assertSchemaContainsAll(t, grants, "fused_execution_grants missing %q", []string{
		"principal_id           uuid NOT NULL UNIQUE DEFAULT gen_random_uuid()",
		"grant_rev              bigint NOT NULL DEFAULT 1 CHECK (grant_rev >= 1)",
		"CHECK (binding_mode IN ('dynamic', 'fixed'))",
		"CHECK (actor_mode IN ('none', 'optional', 'required'))",
		"CHECK (approval_status IN ('pending_approval', 'approved', 'rejected', 'revoked'))",
		"scope_digest           text NOT NULL CHECK (scope_digest ~ '^[0-9a-f]{64}$')",
		"CONSTRAINT chk_execution_grants_ttl_bounds",
		"CONSTRAINT chk_execution_grants_revocation_state",
	})

	approvalsTable := engineSchemaTable(t, "fused_grant_service_approvals")
	assertSchemaContainsAll(t, approvalsTable, "fused_grant_service_approvals missing %q", []string{
		"service_id          uuid REFERENCES fused_workspace_services(service_id) ON DELETE CASCADE",
		"app_family_id       uuid REFERENCES fused_app_families(app_family_id) ON DELETE CASCADE",
		"CONSTRAINT chk_grant_approval_target CHECK ((service_id IS NOT NULL) <> (app_family_id IS NOT NULL))",
	})

	assertSchemaContainsAll(t, schema, "execution grants dependent tables/indexes missing %q", []string{
		"CREATE TABLE IF NOT EXISTS fused_grant_fixed_bindings",
		"CREATE TABLE IF NOT EXISTS fused_grant_oidc_bindings",
		"CREATE INDEX IF NOT EXISTS idx_fused_grant_oidc_bindings_lookup",
		"CREATE TABLE IF NOT EXISTS fused_grant_change_requests",
		"CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_grant_change_requests_one_pending",
		"CREATE TABLE IF NOT EXISTS fused_grant_service_approvals",
		"CREATE UNIQUE INDEX IF NOT EXISTS uq_grant_service_approvals_live",
		"CREATE UNIQUE INDEX IF NOT EXISTS uq_grant_service_approvals_change",
		"CREATE UNIQUE INDEX IF NOT EXISTS uq_grant_app_approvals_live",
		"CREATE UNIQUE INDEX IF NOT EXISTS uq_grant_app_approvals_change",
		"CREATE INDEX IF NOT EXISTS idx_grant_service_approvals_team_pending",
		"CREATE TABLE IF NOT EXISTS fused_revoked_tokens",
		"CREATE INDEX IF NOT EXISTS idx_fused_revoked_tokens_expires",
		"ADD COLUMN IF NOT EXISTS access_policy text NOT NULL DEFAULT 'open'",
		"ALTER TABLE fused_execution_tokens\n\t\t\tADD COLUMN IF NOT EXISTS grant_id uuid REFERENCES fused_execution_grants(id) ON DELETE RESTRICT;",
		"ALTER TABLE fused_execution_tokens\n\t\t\tADD COLUMN IF NOT EXISTS grant_rev bigint;",
		"ALTER TABLE fused_triggers\n\t\t\tADD COLUMN IF NOT EXISTS grant_id uuid REFERENCES fused_execution_grants(id) ON DELETE RESTRICT;",
		"ALTER TABLE fused_execution_requests\n\t\t\tADD COLUMN IF NOT EXISTS grant_id uuid;",
	})

	// Foreign-key parent tables must precede dependent Execution Grant tables and ALTER TABLE statements.
	tokensIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_execution_tokens")
	triggersIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_triggers")
	requestsIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_execution_requests")
	providersIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_oidc_providers")
	grantsIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_execution_grants")
	bindingsIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_grant_oidc_bindings")
	changesIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_grant_change_requests")
	approvalsIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_grant_service_approvals")
	alterTokensIdx := indexOfSchemaFragment(queries, "ALTER TABLE fused_execution_tokens\n\t\t\tADD COLUMN IF NOT EXISTS grant_id")
	alterTriggersIdx := indexOfSchemaFragment(queries, "ALTER TABLE fused_triggers\n\t\t\tADD COLUMN IF NOT EXISTS grant_id")
	// Fail if any child table or FK alteration appears before its referenced table.
	if tokensIdx < 0 || triggersIdx < 0 || requestsIdx < 0 || providersIdx < 0 || grantsIdx < 0 ||
		bindingsIdx <= grantsIdx || bindingsIdx <= providersIdx ||
		changesIdx <= grantsIdx || approvalsIdx <= changesIdx ||
		alterTokensIdx <= grantsIdx || alterTokensIdx <= tokensIdx ||
		alterTriggersIdx <= grantsIdx || alterTriggersIdx <= triggersIdx {
		t.Fatalf("invalid execution grant schema order: tokens=%d triggers=%d requests=%d providers=%d grants=%d bindings=%d changes=%d approvals=%d alterTokens=%d alterTriggers=%d",
			tokensIdx, triggersIdx, requestsIdx, providersIdx, grantsIdx, bindingsIdx, changesIdx, approvalsIdx, alterTokensIdx, alterTriggersIdx)
	}
}
