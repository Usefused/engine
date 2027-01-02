package db

import (
	"strings"
	"testing"
)

// engineSchemaTable extracts one canonical CREATE TABLE statement for focused invariant checks.
func engineSchemaTable(t *testing.T, tableName string) string {
	t.Helper()
	schema := strings.Join(engineSchemaQueries(), "\n")
	marker := "CREATE TABLE IF NOT EXISTS " + tableName + " ("
	start := strings.Index(schema, marker)
	// Missing tables must fail explicitly instead of returning a neighboring definition.
	if start < 0 {
		t.Fatalf("Engine schema table %q is missing", tableName)
	}
	remainder := schema[start:]
	end := strings.Index(remainder, ");")
	// Unterminated definitions cannot be inspected safely.
	if end < 0 {
		t.Fatalf("Engine schema table %q is unterminated", tableName)
	}
	return remainder[:end+2]
}

// assertSchemaContainsAll keeps related schema fragments readable in table-driven assertions.
func assertSchemaContainsAll(t *testing.T, schema, failureFormat string, expectedFragments []string) {
	t.Helper()
	for _, expected := range expectedFragments {
		// Every listed fragment is part of the current persistence contract.
		if !strings.Contains(schema, expected) {
			t.Fatalf(failureFormat, expected)
		}
	}
}

// indexOfSchemaFragment locates ordering-sensitive schema statements without executing PostgreSQL.
func indexOfSchemaFragment(queries []string, fragment string) int {
	for index, query := range queries {
		// Schema order matters when later constraints reference earlier tables.
		if strings.Contains(query, fragment) {
			return index
		}
	}
	return -1
}

// TestEngineSchemaUsesCleanBaseline proves numbered migrations and their retired table are no longer bootstrapped.
func TestEngineSchemaUsesCleanBaseline(t *testing.T) {
	schema := strings.Join(engineSchemaQueries(), "\n")
	for _, forbidden := range []string{
		"fused_engine_schema_migrations",
		"fused_workspace_auth_references",
		"chk_fused_connect_sessions_service_version",
	} {
		// A clean baseline must not recreate or preserve historical admission paths.
		if strings.Contains(schema, forbidden) {
			t.Fatalf("clean Engine schema retained %q", forbidden)
		}
	}
	assertSchemaContainsAll(t, schema, "sensitive cutover ledger missing %q", []string{
		"CREATE TABLE IF NOT EXISTS fused_sensitive_data_migrations",
		"rows_migrated bigint NOT NULL DEFAULT 0",
		"completed_at timestamptz NOT NULL DEFAULT NOW()",
	})
}

// TestEngineSchemaSelectsOneReadyUnifiedAppVersion protects the Capability App family traffic pointer and safe backfill.
func TestEngineSchemaSelectsOneReadyUnifiedAppVersion(t *testing.T) {
	families := engineSchemaTable(t, "fused_app_families")
	assertSchemaContainsAll(t, families, "capability app family schema missing %q", []string{
		"kind                       text NOT NULL CHECK (kind = 'unified_app')",
		"unified_active_app_id      uuid",
		"unified_target_initialized boolean NOT NULL DEFAULT false",
	})
	schema := strings.Join(engineSchemaQueries(), "\n")
	assertSchemaContainsAll(t, schema, "capability app target migration missing %q", []string{
		"ALTER TABLE fused_app_families ADD COLUMN IF NOT EXISTS unified_active_app_id uuid",
		"ALTER TABLE fused_app_families ADD COLUMN IF NOT EXISTS unified_target_initialized boolean NOT NULL DEFAULT false",
		"JOIN fused_unified_app_bundles bundle ON bundle.app_id = app.app_id",
		"NOT family.unified_target_initialized",
		"FOREIGN KEY (unified_active_app_id, app_family_id)",
		"ON DELETE SET NULL (unified_active_app_id)",
	})
}

// TestEngineSchemaRequiresExactConnectedAuthVersions removes the v8 nullable-version compatibility state.
func TestEngineSchemaRequiresExactConnectedAuthVersions(t *testing.T) {
	for name, table := range map[string]string{
		"auth connections": engineSchemaTable(t, "fused_auth_connections"),
		"connect sessions": engineSchemaTable(t, "fused_connect_sessions"),
	} {
		assertSchemaContainsAll(t, table, name+" schema missing %q", []string{
			"service_version_id uuid NOT NULL",
			"credential_source_service_id uuid NOT NULL",
			"credential_source_auth_type text NOT NULL",
			"credential_source_auth_name text NOT NULL",
		})
	}
	schema := strings.Join(engineSchemaQueries(), "\n")
	assertSchemaContainsAll(t, schema, "exact-version convergence missing %q", []string{
		"ALTER TABLE fused_auth_connections ALTER COLUMN service_version_id SET NOT NULL",
		"ALTER TABLE fused_connect_sessions ALTER COLUMN service_version_id SET NOT NULL",
		"COALESCE(LEAST(expires_at, refresh_token_expires_at), expires_at, refresh_token_expires_at)",
		"oauth2_authorization_code",
		"open_id_connect",
	})
	// A NOT NULL column must not retain a partial-index branch for unsupported legacy grants.
	if strings.Contains(schema, "AND service_version_id IS NOT NULL") {
		t.Fatal("connected-auth refresh index retained nullable-version compatibility")
	}
}

// TestEngineSchemaDefinesIsolatedConnectInputSessions locks pre-OAuth state to a one-time token without callback secrets.
func TestEngineSchemaDefinesIsolatedConnectInputSessions(t *testing.T) {
	table := engineSchemaTable(t, "fused_connect_input_sessions")
	assertSchemaContainsAll(t, table, "connect input session schema missing %q", []string{
		"token_hash         text NOT NULL UNIQUE",
		"contract_hash      text NOT NULL CHECK",
		"expires_at         timestamptz NOT NULL",
		"used_at            timestamptz",
		"credential_source_service_id uuid NOT NULL",
	})
	for _, forbidden := range []string{"state_hash", "nonce_hash", "pkce_verifier", "encrypted_dek"} {
		// OAuth callback material belongs only to the post-input session.
		if strings.Contains(table, forbidden) {
			t.Fatalf("connect input session schema contains OAuth field %q", forbidden)
		}
	}
}

// TestEngineSchemaDefinesActivityShape validates canonical execution event activity persistence without legacy MCP sessions.
func TestEngineSchemaDefinesActivityShape(t *testing.T) {
	events := engineSchemaTable(t, "fused_engine_execution_events")
	assertSchemaContainsAll(t, events, "execution activity schema missing %q", []string{
		"execution_kind text NOT NULL DEFAULT 'physical'", "parent_execution_id uuid",
		"unified_target text NOT NULL DEFAULT ''", "execution_phase text NOT NULL DEFAULT ''",
		"unified_steps jsonb NOT NULL DEFAULT '[]'",
	})
	schema := strings.Join(engineSchemaQueries(), "\n")
	assertSchemaContainsAll(t, schema, "runtime activity index missing %q", []string{
		"idx_fused_execution_parent", "idx_fused_engine_execution_events_token_started",
	})
}

// TestAppSchemaUsesCompiledCapabilities keeps fresh app storage free of retired graph and SDK generation payloads.
func TestAppSchemaUsesCompiledCapabilities(t *testing.T) {
	schema := engineSchemaTable(t, "fused_apps")
	assertSchemaContainsAll(t, schema, "App schema missing %q", []string{"bundle_digest", "selections", "capability_hash", "CHECK (status IN ('active', 'deprecated'))"})
	full := strings.Join(engineSchemaQueries(), "\n")
	for _, obsolete := range []string{
		"unified_definitions", "unified_definition_hash", "unified_definition_schema_version",
		"unified_codegen_descriptor_hash", "sdk_generation_job_id", "sdk_generation_status",
		"hosted_mcp", "mcp_stable_app_id", "delivery_mode",
	} {
		// Removed legacy payloads must not return through fresh-schema creation or startup backfill.
		if strings.Contains(full, obsolete) {
			t.Fatalf("app schema still provisions retired field %q", obsolete)
		}
	}
}

// TestEngineSchemaDefinesCurrentProductTablesDirectly protects clean v1 tables and forbids retired draft tables.
func TestEngineSchemaDefinesCurrentProductTablesDirectly(t *testing.T) {
	schema := strings.Join(engineSchemaQueries(), "\n")
	assertSchemaContainsAll(t, schema, "current Engine schema missing %q", []string{
		"archived_at", "archived_by_subject_id", "uq_fused_app_families_active_identity",
		"WHERE archived_at IS NULL", "UNIQUE (app_family_id, version)",
		"CHECK (config_type IN ('workspace', 'unified_app', 'grant'))",
		"(owner_subject_id IS NOT NULL)::int + (owner_team_id IS NOT NULL)::int = 1",
		"required_permissions jsonb NOT NULL",
		"contract_version   integer NOT NULL", "required_capabilities text[] NOT NULL",
		"generation_contract_hash text NOT NULL DEFAULT ''", "timeout_ms              integer",
		"CHECK (timeout_ms IS NULL OR timeout_ms BETWEEN 1 AND 86400000)",
		"CHECK (severity IN ('breaking', 'non-breaking'))",
		"bucket_id        uuid NOT NULL REFERENCES fused_buckets(id) ON DELETE CASCADE",
		"CONSTRAINT uq_workspace_secrets UNIQUE (bucket_id, service_id, key_name)",
		"CREATE INDEX IF NOT EXISTS idx_fused_workspace_secrets_lookup",
		"CREATE TABLE IF NOT EXISTS fused_execution_tokens",
		"CREATE TABLE IF NOT EXISTS fused_bucket_webhooks",
		"CREATE TABLE IF NOT EXISTS fused_triggers",
		"CREATE TABLE IF NOT EXISTS fused_execution_requests",
		"CREATE TABLE IF NOT EXISTS fused_trigger_deliveries",
	})
	for _, table := range []string{
		"fused_artifact_scopes", "fused_artifact_tokens", "fused_artifact_buckets",
		"fused_artifact_snapshots", "fused_app_family_migrations", "fused_bucket_bindings",
		"fused_bucket_profile_attachments", "fused_workspace_webhooks",
		"fused_app_tokens", "fused_app_token_history", "fused_app_token_bindings",
		"fused_app_family_buckets", "fused_mcp_sessions",
		"fused_unified_app_results", "fused_unified_app_schedules",
		"fused_unified_app_webhook_deliveries", "fused_unified_app_recovery",
		"fused_unified_app_replay_evidence", "fused_webhook_consumptions",
		"fused_engine_idempotency_keys", "fused_engine_idempotency_runs",
		"fused_registered_agents", "fused_agent_revisions", "fused_agent_tokens",
		"fused_agent_grants", "fused_agent_objects", "fused_agent_activity",
		"fused_connect_configs", "fused_app_entry_grants",
	} {
		// Retired persistence must never return through the clean v1 baseline.
		if strings.Contains(schema, "CREATE TABLE IF NOT EXISTS "+table) {
			t.Fatalf("clean Engine schema creates retired table %s", table)
		}
	}
}

// TestEngineSchemaDefinesAccessAndRuntimeFoundations checks the remaining cross-cutting contracts.
func TestEngineSchemaDefinesAccessAndRuntimeFoundations(t *testing.T) {
	schema := strings.Join(engineSchemaQueries(), "\n")
	assertSchemaContainsAll(t, schema, "Engine foundation schema missing %q", []string{
		"CREATE TABLE IF NOT EXISTS fused_engine_installation",
		"installation_id uuid NOT NULL UNIQUE DEFAULT gen_random_uuid()",
		"subject_type IN ('subject', 'team', 'workspace')",
		"'attempted', 'allowed', 'denied', 'succeeded', 'failed', 'rolled_back', 'cancelled'",
		"CREATE TABLE IF NOT EXISTS fused_runtime_entitlements",
		"max_api_families integer NOT NULL DEFAULT -1",
		"max_unified_app_concurrency integer NOT NULL DEFAULT 4",
		"ALTER TABLE fused_runtime_entitlements ADD COLUMN IF NOT EXISTS max_unified_app_concurrency integer NOT NULL DEFAULT 4",
		"CREATE TABLE IF NOT EXISTS fused_engine_usage_accounted_events",
		"NOT EXISTS (SELECT 1 FROM fused_engine_usage_accounted_events LIMIT 1)",
		"CREATE TABLE IF NOT EXISTS fused_engine_usage_counter_reports",
		"CREATE TABLE IF NOT EXISTS fused_provider_rate_limit_states",
		"rate_limit_unit_totals bigint[] NOT NULL DEFAULT '{}'",
		"CREATE TABLE IF NOT EXISTS fused_workspace_connection_profiles",
		"CREATE TABLE IF NOT EXISTS fused_workspace_connection_bindings",
	})
}

// TestEngineSchemaDefinesWebhookLifecycleSubscriptions verifies managed webhook columns on
// fused_bucket_webhooks, FK bootstrap ordering, lifecycle subscription table, and all four indexes.
func TestEngineSchemaDefinesWebhookLifecycleSubscriptions(t *testing.T) {
	queries := engineSchemaQueries()
	schema := strings.Join(queries, "\n")
	// Bucket webhooks must be created before lifecycle subscriptions and webhook relay tables reference them.
	bucketHooksIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_bucket_webhooks")
	lifecycleIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_webhook_lifecycle_subscriptions")
	grantsIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_webhook_grants")
	receiversIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_webhook_receivers")
	receiptsIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_webhook_relay_receipts")
	if bucketHooksIdx < 0 || lifecycleIdx <= bucketHooksIdx || grantsIdx <= bucketHooksIdx || receiversIdx <= bucketHooksIdx || receiptsIdx <= bucketHooksIdx {
		t.Fatalf("bucket webhook FK ordering broken: bucket=%d lifecycle=%d grants=%d receivers=%d receipts=%d",
			bucketHooksIdx, lifecycleIdx, grantsIdx, receiversIdx, receiptsIdx)
	}
	assertSchemaContainsAll(t, schema, "managed webhook schema missing %q", []string{
		"ALTER TABLE fused_bucket_webhooks ADD COLUMN IF NOT EXISTS relay_config jsonb;",
		"ALTER TABLE fused_bucket_webhooks ADD COLUMN IF NOT EXISTS lifecycle_policy jsonb;",
		"ALTER TABLE fused_bucket_webhooks ADD COLUMN IF NOT EXISTS managed_config jsonb;",
		"CREATE UNIQUE INDEX IF NOT EXISTS idx_fused_webhook_subs_primary",
		"CREATE UNIQUE INDEX IF NOT EXISTS idx_fused_webhook_subs_channel",
		"CREATE INDEX IF NOT EXISTS idx_fused_webhook_subs_due",
		"CREATE INDEX IF NOT EXISTS idx_fused_webhook_subs_hydrate",
	})
	table := engineSchemaTable(t, "fused_webhook_lifecycle_subscriptions")
	assertSchemaContainsAll(t, table, "webhook lifecycle subscriptions schema missing %q", []string{
		"webhook_id               uuid REFERENCES fused_bucket_webhooks(id) ON DELETE SET NULL",
		"teardown_lifecycle_policy jsonb",
		"teardown_managed_config   jsonb",
		"bucket_id                uuid NOT NULL REFERENCES fused_buckets(id) ON DELETE RESTRICT",
		"auth_connection_id       uuid REFERENCES fused_auth_connections(id) ON DELETE SET NULL",
		"scope                    text NOT NULL CHECK (scope IN ('workspace', 'connection'))",
		"'pending', 'active', 'rotating', 'renew_failed', 'reconnect_required', 'draining', 'stopped'",
		"secret_ciphertext        bytea",
		"state                    jsonb NOT NULL DEFAULT '{}'::jsonb",
		"hydrate_pending          boolean NOT NULL DEFAULT false",
		"hydrate_lease_owner      text NOT NULL DEFAULT ''",
		"hydrate_lease_expires_at timestamptz",
		"superseded_by            uuid REFERENCES fused_webhook_lifecycle_subscriptions(id) ON DELETE SET NULL",
		"drain_until              timestamptz",
	})
	assertSchemaContainsAll(t, engineSchemaTable(t, "fused_webhook_grants"), "webhook grants FK missing %q", []string{
		"registration_id uuid NOT NULL REFERENCES fused_bucket_webhooks(id) ON DELETE CASCADE",
	})
	assertSchemaContainsAll(t, engineSchemaTable(t, "fused_webhook_receivers"), "webhook receivers FK missing %q", []string{
		"registration_id uuid UNIQUE REFERENCES fused_bucket_webhooks(id) ON DELETE SET NULL",
	})
	assertSchemaContainsAll(t, engineSchemaTable(t, "fused_webhook_relay_receipts"), "webhook relay receipts FK missing %q", []string{
		"registration_id uuid NOT NULL REFERENCES fused_bucket_webhooks(id) ON DELETE CASCADE",
	})
}

// TestEngineSchemaDefinesOperationGrantsAndStableKey protects operation-grant constraints, partial unique indexes, and FK ordering.
func TestEngineSchemaDefinesOperationGrantsAndStableKey(t *testing.T) {
	queries := engineSchemaQueries()
	schema := strings.Join(queries, "\n")
	endpoints := engineSchemaTable(t, "fused_service_contract_endpoints")
	assertSchemaContainsAll(t, endpoints, "contract endpoints schema missing %q", []string{
		"stable_key      text",
	})
	assertSchemaContainsAll(t, schema, "stable_key convergence missing %q", []string{
		"ALTER TABLE fused_service_contract_endpoints ADD COLUMN IF NOT EXISTS stable_key text",
		"idx_fused_service_contract_endpoints_stable_key",
		"WHERE stable_key IS NOT NULL",
	})

	grants := engineSchemaTable(t, "fused_operation_grants")
	assertSchemaContainsAll(t, grants, "operation grants schema missing %q", []string{
		"grant_id              uuid PRIMARY KEY",
		"team_id               uuid NULL REFERENCES fused_teams(id)",
		"chk_fused_operation_grants_principal",
		"CHECK ((team_id IS NOT NULL) <> (subject_id IS NOT NULL))",
		"chk_fused_operation_grants_revocation_pair",
		"CHECK ((revoked_at IS NULL) = (revoked_revision IS NULL))",
	})
	assertSchemaContainsAll(t, schema, "operation grants index missing %q", []string{
		"uq_fused_operation_grants_active_team",
		"uq_fused_operation_grants_active_subject",
		"idx_fused_operation_grants_service_op",
	})

	teamsIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_teams")
	grantsIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_operation_grants")
	// Referenced fused_teams parent table must appear before fused_operation_grants during clean bootstrap.
	if teamsIdx < 0 || grantsIdx <= teamsIdx {
		t.Fatalf("operation grant table order = teams:%d grants:%d", teamsIdx, grantsIdx)
	}
}

// TestEngineSchemaDefinesServiceLevelOperationCache protects the app-free service-level response cache and generation tables.
func TestEngineSchemaDefinesServiceLevelOperationCache(t *testing.T) {
	queries := engineSchemaQueries()
	schema := strings.Join(queries, "\n")
	cacheTable := engineSchemaTable(t, "fused_operation_cache")
	assertSchemaContainsAll(t, cacheTable, "operation cache schema missing %q", []string{
		"cache_key_digest     text PRIMARY KEY",
		"account_id           uuid NOT NULL",
		"service_id           uuid NOT NULL",
		"endpoint_id          uuid NOT NULL",
		"connection_scope_key text NOT NULL",
		"policy_digest        text NOT NULL",
		"generation           bigint NOT NULL",
		"encrypted_dek        text NOT NULL",
		"encrypted_response   text NOT NULL",
		"chk_fused_operation_cache_window CHECK (stale_until >= fresh_until)",
		"chk_fused_operation_cache_lease CHECK ((refresh_lease_owner IS NULL) = (refresh_lease_until IS NULL))",
	})
	// Clean-slate v1 service-level operation cache must never couple rows to legacy app_id or app_family_id columns.
	for _, forbidden := range []string{"app_id", "app_family_id"} {
		if strings.Contains(cacheTable, forbidden) {
			t.Fatalf("fused_operation_cache must not contain legacy column %q", forbidden)
		}
	}
	genTable := engineSchemaTable(t, "fused_operation_cache_generations")
	assertSchemaContainsAll(t, genTable, "operation cache generations schema missing %q", []string{
		"connection_scope_key text NOT NULL",
		"operation_key        text NOT NULL",
		"generation           bigint NOT NULL DEFAULT 1",
		"PRIMARY KEY (connection_scope_key, operation_key)",
	})
	assertSchemaContainsAll(t, schema, "operation cache index missing %q", []string{
		"idx_fused_operation_cache_stale_until",
		"ON fused_operation_cache(stale_until, cache_key_digest)",
		"idx_fused_operation_cache_conn_scope",
		"ON fused_operation_cache(connection_scope_key)",
	})
}
