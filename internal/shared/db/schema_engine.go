package db

import (
	"context"
	"fmt"
	"log"

	"github.com/jackc/pgx/v5/pgxpool"
)

// initEngineSchema reconciles the supported clean schema directly and does not
// attempt to upgrade databases from retired pre-baseline layouts.
func initEngineSchema(ctx context.Context, pool *pgxpool.Pool) error {
	for _, q := range engineSchemaQueries() {
		if _, err := pool.Exec(ctx, q); err != nil {
			return fmt.Errorf("failed to execute query %q: %w", q, err)
		}
	}

	log.Println("Engine database schema initialization complete.")
	return nil
}

// engineSchemaQueries declares canonical live tables and durable version markers for supported authoring migrations.
func engineSchemaQueries() []string {
	queries := []string{
		// Workspaces
		`CREATE TABLE IF NOT EXISTS fused_workspaces (
			id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			account_id uuid NOT NULL,
			name text NOT NULL,
			slug text NOT NULL UNIQUE,
			connect_display_name text NOT NULL DEFAULT 'Fused',
			connect_logo_url text NOT NULL DEFAULT '',
			connect_primary_color text NOT NULL DEFAULT '#6941ff',
			connect_primary_color_customized boolean NOT NULL DEFAULT false,
			connect_support_url text NOT NULL DEFAULT '',
			connect_privacy_url text NOT NULL DEFAULT '',
			singleton_key smallint NOT NULL DEFAULT 1 UNIQUE,
			created_at timestamptz DEFAULT NOW(),
			updated_at timestamptz DEFAULT NOW(),
			CHECK (singleton_key = 1)
		);`,

		// Installation identity belongs to the database, not a process. Every
		// Engine replica sharing this database therefore reports one stable
		// installation while retaining a distinct runtime identity in memory.
		`CREATE TABLE IF NOT EXISTS fused_engine_installation (
			singleton_key smallint PRIMARY KEY DEFAULT 1,
			installation_id uuid NOT NULL UNIQUE DEFAULT gen_random_uuid(),
			created_at timestamptz NOT NULL DEFAULT NOW(),
			CHECK (singleton_key = 1)
		);`,
		`INSERT INTO fused_engine_installation (singleton_key)
		VALUES (1)
		ON CONFLICT (singleton_key) DO NOTHING;`,
		// Sensitive migrations run after master-key loading and keep a permanent immutable ledger.
		`CREATE TABLE IF NOT EXISTS fused_sensitive_data_migrations (
			version bigint PRIMARY KEY,
			name text NOT NULL UNIQUE,
			rows_migrated bigint NOT NULL DEFAULT 0,
			completed_at timestamptz NOT NULL DEFAULT NOW()
		);`,

		// Control-plane subjects are deliberately independent of Registry
		// accounts. The Engine authenticates these local principals before it
		// uses its own licence identity for outbound Registry requests.
		`CREATE TABLE IF NOT EXISTS fused_subjects (
			id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			kind         text NOT NULL,
			display_name text NOT NULL,
			status       text NOT NULL DEFAULT 'active',
			created_at   timestamptz NOT NULL DEFAULT NOW(),
			updated_at   timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT chk_fused_subjects_kind
				CHECK (kind IN ('bootstrap', 'user', 'service_account', 'app')),
			CONSTRAINT chk_fused_subjects_status
				CHECK (status IN ('invited', 'active', 'suspended', 'archived'))
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_subjects_status
		ON fused_subjects(status, id);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_subjects_bootstrap
		ON fused_subjects(kind) WHERE kind = 'bootstrap';`,

		// User identity is an Engine-local projection over the canonical subject.
		// Display casing is preserved separately from the normalized unique key.
		`CREATE TABLE IF NOT EXISTS fused_users (
			subject_id       uuid PRIMARY KEY REFERENCES fused_subjects(id) ON DELETE CASCADE,
			email_normalized text NOT NULL UNIQUE,
			email_display    text NOT NULL,
			created_at       timestamptz NOT NULL DEFAULT NOW(),
			updated_at       timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT chk_fused_users_email_normalized CHECK (email_normalized <> ''),
			CONSTRAINT chk_fused_users_email_display CHECK (email_display <> '')
		);`,

		// External subjects are durable Engine-local bindings. Registry proves the
		// identity, but only this database decides which invited user receives the
		// existing local roles and grants.
		`CREATE TABLE IF NOT EXISTS fused_external_identities (
			issuer               text NOT NULL,
			external_subject     text NOT NULL,
			provider             text NOT NULL,
			user_subject_id      uuid NOT NULL REFERENCES fused_users(subject_id) ON DELETE CASCADE,
			created_at           timestamptz NOT NULL DEFAULT NOW(),
			last_authenticated_at timestamptz NOT NULL DEFAULT NOW(),
			PRIMARY KEY (issuer, external_subject),
			CONSTRAINT uq_fused_external_identity_user UNIQUE (user_subject_id),
			CONSTRAINT chk_fused_external_identity_values CHECK (
				issuer <> '' AND external_subject <> '' AND provider <> ''
			)
		);`,

		// The Registry verifier is encrypted for cross-process completion; poll
		// tokens are reduced to hashes. Verified assertion fields exist only until
		// the local binding transaction consumes and clears them.
		`CREATE TABLE IF NOT EXISTS fused_managed_login_transactions (
			id                           uuid PRIMARY KEY,
			registry_transaction_id      uuid NOT NULL UNIQUE,
			account_id                   uuid NOT NULL,
			installation_id              uuid NOT NULL,
			purpose                      text NOT NULL CHECK (purpose = 'browser_login'),
			poll_secret_hash             text NOT NULL UNIQUE,
			enrollment_ref               text NOT NULL,
			encrypted_dek                text NOT NULL,
			encrypted_registry_verifier  text,
			state                        text NOT NULL DEFAULT 'pending' CHECK (
				state IN ('pending', 'exchanging', 'verified', 'consumed', 'expired')
			),
			exchange_started_at          timestamptz,
			provider                     text,
			issuer                       text,
			external_subject             text,
			verified_email               text,
			display_name                 text,
			auth_method                  text,
			authenticated_at             timestamptz,
			logout_encrypted_dek         text,
			encrypted_logout_token       text,
			logout_expires_at            timestamptz,
			expires_at                   timestamptz NOT NULL,
			created_at                   timestamptz NOT NULL DEFAULT NOW(),
			consumed_at                  timestamptz,
			CONSTRAINT chk_fused_managed_login_enrollment CHECK (enrollment_ref <> '')
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_managed_login_transactions_expiry
		ON fused_managed_login_transactions(expires_at, id)
		WHERE state <> 'consumed';`,

		// Team rows and memberships exist before their management API so the
		// effective-grants query has one stable direct-plus-team shape from its
		// first release. CRUD is layered on without replacing authentication.
		`CREATE TABLE IF NOT EXISTS fused_teams (
			id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			name        text NOT NULL,
			slug        text NOT NULL UNIQUE,
			description text NOT NULL DEFAULT '',
			status      text NOT NULL DEFAULT 'active',
			created_at  timestamptz NOT NULL DEFAULT NOW(),
			updated_at  timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT chk_fused_teams_status
				CHECK (status IN ('active', 'archived'))
		);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_teams_slug_ci ON fused_teams(lower(slug));`,
		`CREATE TABLE IF NOT EXISTS fused_team_memberships (
			team_id               uuid NOT NULL REFERENCES fused_teams(id) ON DELETE CASCADE,
			member_subject_id     uuid NOT NULL REFERENCES fused_subjects(id) ON DELETE CASCADE,
			membership_role       text NOT NULL DEFAULT 'member',
			created_by_subject_id uuid REFERENCES fused_subjects(id) ON DELETE SET NULL,
			created_at            timestamptz NOT NULL DEFAULT NOW(),
			PRIMARY KEY (team_id, member_subject_id),
			CONSTRAINT chk_fused_team_memberships_role
				CHECK (membership_role IN ('member', 'manager'))
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_team_memberships_member
		ON fused_team_memberships(member_subject_id, team_id);`,

		// Raw control credentials are never stored. Authentication hashes an
		// inbound key and performs a point lookup against this table.
		`CREATE TABLE IF NOT EXISTS fused_control_credentials (
			id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			subject_id   uuid NOT NULL REFERENCES fused_subjects(id) ON DELETE RESTRICT,
			key_hash     text NOT NULL UNIQUE,
			key_prefix   text NOT NULL,
			name         text NOT NULL,
			source       text NOT NULL DEFAULT 'api_key',
			auth_method  text NOT NULL DEFAULT 'api_key',
			expires_at   timestamptz,
			last_used_at timestamptz,
			revoked_at   timestamptz,
			created_at   timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT chk_fused_control_credential_metadata CHECK (source <> '' AND auth_method <> '')
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_control_credentials_active_hash
		ON fused_control_credentials(key_hash) WHERE revoked_at IS NULL;`,
		`CREATE INDEX IF NOT EXISTS idx_fused_control_credentials_subject_recent
		ON fused_control_credentials(subject_id, created_at DESC, id);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_control_credentials_active_name_ci
		ON fused_control_credentials(subject_id, lower(name)) WHERE revoked_at IS NULL;`,

		// A managed browser credential owns exactly one opaque Registry logout
		// capability. Deleting it during local revocation makes provider logout
		// one-shot while keeping Logto tokens out of Engine storage.
		`CREATE TABLE IF NOT EXISTS fused_browser_logout_contexts (
			credential_id          uuid PRIMARY KEY REFERENCES fused_control_credentials(id) ON DELETE CASCADE,
			encrypted_dek          text NOT NULL,
			encrypted_logout_token text NOT NULL,
			expires_at             timestamptz NOT NULL,
			created_at             timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT chk_fused_browser_logout_context_values CHECK (
				encrypted_dek <> '' AND encrypted_logout_token <> ''
			)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_browser_logout_contexts_expiry
		ON fused_browser_logout_contexts(expires_at, credential_id);`,

		// CLI login precommits a credential hash before browser approval. Keeping
		// the rendezvous in PostgreSQL lets any Engine node complete the flow while
		// ensuring the browser and polling capabilities are independent and one-time.
		`CREATE TABLE IF NOT EXISTS fused_cli_login_transactions (
			id                       uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			poll_secret_hash         text NOT NULL UNIQUE,
			browser_secret_hash      text NOT NULL UNIQUE,
			credential_hash          text NOT NULL UNIQUE,
			credential_prefix        text NOT NULL,
			state                    text NOT NULL DEFAULT 'pending',
			approved_subject_id      uuid REFERENCES fused_subjects(id) ON DELETE RESTRICT,
			approved_by_credential_id uuid REFERENCES fused_control_credentials(id) ON DELETE RESTRICT,
			auth_method              text,
			expires_at               timestamptz NOT NULL,
			credential_expires_at    timestamptz NOT NULL,
			credential_id            uuid REFERENCES fused_control_credentials(id) ON DELETE RESTRICT,
			created_at                timestamptz NOT NULL DEFAULT NOW(),
			approved_at               timestamptz,
			consumed_at               timestamptz,
			CONSTRAINT chk_fused_cli_login_state
				CHECK (state IN ('pending', 'approved', 'consumed')),
			CONSTRAINT chk_fused_cli_login_prefix CHECK (credential_prefix <> '')
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_cli_login_transactions_expiry
		ON fused_cli_login_transactions(expires_at, id)
		WHERE state <> 'consumed';`,

		// Roles are stable permission bundles. A binding determines both the
		// principal (or team) receiving the role and its resource boundary.
		`CREATE TABLE IF NOT EXISTS fused_roles (
			id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			slug         text NOT NULL UNIQUE,
			display_name text NOT NULL,
			scope_type   text NOT NULL,
			system_role  boolean NOT NULL DEFAULT false,
			created_at   timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT chk_fused_roles_scope_type
				CHECK (scope_type IN ('workspace', 'service', 'bucket', 'app'))
		);`,
		`CREATE TABLE IF NOT EXISTS fused_role_permissions (
			role_id    uuid NOT NULL REFERENCES fused_roles(id) ON DELETE CASCADE,
			permission text NOT NULL,
			PRIMARY KEY (role_id, permission),
			CONSTRAINT chk_fused_role_permissions_name CHECK (permission <> '')
		);`,
		`CREATE TABLE IF NOT EXISTS fused_role_bindings (
			id                    uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			subject_type          text NOT NULL,
			subject_id            uuid NOT NULL,
			role_id               uuid NOT NULL REFERENCES fused_roles(id) ON DELETE CASCADE,
			resource_type         text NOT NULL,
			resource_id           uuid NOT NULL,
			created_by_subject_id uuid REFERENCES fused_subjects(id) ON DELETE SET NULL,
			created_at            timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT chk_fused_role_bindings_subject_type
				CHECK (subject_type IN ('subject', 'team', 'workspace')),
			CONSTRAINT chk_fused_role_bindings_resource_type
				CHECK (resource_type IN ('workspace', 'service', 'bucket', 'app')),
			CONSTRAINT uq_fused_role_binding
				UNIQUE (subject_type, subject_id, role_id, resource_type, resource_id)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_role_bindings_subject_scope
		ON fused_role_bindings(subject_type, subject_id, resource_type, resource_id);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_role_bindings_resource
		ON fused_role_bindings(resource_type, resource_id);`,

		// A singleton revision lets every process invalidate complete effective
		// authorization snapshots without querying Postgres per permission.
		`CREATE TABLE IF NOT EXISTS fused_authorization_state (
			singleton_key smallint PRIMARY KEY DEFAULT 1,
			revision      bigint NOT NULL DEFAULT 1,
			updated_at    timestamptz NOT NULL DEFAULT NOW(),
			CHECK (singleton_key = 1),
			CHECK (revision > 0)
		);`,
		`INSERT INTO fused_authorization_state (singleton_key, revision)
		VALUES (1, 1)
		ON CONFLICT (singleton_key) DO NOTHING;`,

		// Authorization audit events contain identifiers and sanitized metadata,
		// never request bodies, credentials, tokens, or provider secret values.
		// actor_credential_id deliberately carries no foreign key: it records the
		// authenticating credential's id for attribution, and that credential may
		// be a control credential OR a delegated OAuth token, which live in
		// different tables. A hard FK to fused_control_credentials would reject
		// every OAuth-token audit event and fail the audit preflight closed.
		`CREATE TABLE IF NOT EXISTS fused_audit_events (
			id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			occurred_at         timestamptz NOT NULL DEFAULT NOW(),
			actor_subject_id    uuid REFERENCES fused_subjects(id) ON DELETE SET NULL,
			actor_credential_id uuid,
			action              text NOT NULL,
			permission          text,
			resource_type       text,
			resource_id         uuid,
			request_id          text NOT NULL DEFAULT '',
			trace_id            text NOT NULL DEFAULT '',
			method              text NOT NULL DEFAULT '',
			path                text NOT NULL DEFAULT '',
			outcome             text NOT NULL,
			status_code         integer NOT NULL DEFAULT 0,
			reason_code         text NOT NULL DEFAULT '',
			source_ip           text NOT NULL DEFAULT '',
			user_agent          text NOT NULL DEFAULT '',
			missing_requirements jsonb NOT NULL DEFAULT '[]'::jsonb,
			metadata            jsonb NOT NULL DEFAULT '{}'::jsonb,
			CONSTRAINT chk_fused_audit_events_outcome
				CHECK (outcome IN ('attempted', 'allowed', 'denied', 'succeeded', 'failed', 'rolled_back', 'cancelled')),
			CONSTRAINT chk_fused_audit_events_resource_type
				CHECK (resource_type IS NULL OR resource_type IN ('workspace', 'service', 'bucket', 'app')),
			CONSTRAINT chk_fused_audit_events_status_code
				CHECK (status_code BETWEEN 0 AND 599)
		);`,
		// Engines created before OAuth delegated tokens had actor_credential_id
		// referencing fused_control_credentials; drop that FK so audit events for
		// OAuth-token actors (whose credential id lives in fused_oauth_tokens)
		// can be recorded instead of failing the audit preflight.
		`ALTER TABLE fused_audit_events DROP CONSTRAINT IF EXISTS fused_audit_events_actor_credential_id_fkey;`,
		`CREATE INDEX IF NOT EXISTS idx_fused_audit_events_occurred_at
		ON fused_audit_events(occurred_at DESC, id);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_audit_events_actor
		ON fused_audit_events(actor_subject_id, occurred_at DESC);`,

		// Buckets
		`CREATE TABLE IF NOT EXISTS fused_buckets (
			id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			name text NOT NULL,
			is_default boolean NOT NULL DEFAULT false,
			created_at timestamptz DEFAULT NOW(),
			updated_at timestamptz DEFAULT NOW(),
			CONSTRAINT uq_workspace_buckets UNIQUE (name)
		);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_buckets_name_ci ON fused_buckets(lower(name));`,

		// User connections live in the same bucket credential namespace as
		// workspace secrets. The unique key intentionally excludes app_id: SDKs
		// linked to the same bucket should share connected users.
		`CREATE TABLE IF NOT EXISTS fused_auth_connections (
			id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			bucket_id          uuid NOT NULL REFERENCES fused_buckets(id) ON DELETE CASCADE,
			service_id         uuid NOT NULL,
			service_version_id uuid NOT NULL,
			end_user_ref       text NOT NULL,
			created_by_app_id       uuid,
			auth_type          text NOT NULL,
			auth_name          text NOT NULL,
			credential_source_service_id uuid NOT NULL,
			credential_source_auth_type text NOT NULL,
			credential_source_auth_name text NOT NULL,
			encrypted_dek      text NOT NULL,
			access_token       text NOT NULL,
			refresh_token      text,
			id_token           text,
			token_type         text NOT NULL DEFAULT 'Bearer',
			scopes             text[] NOT NULL DEFAULT '{}',
			-- GitHub App user tokens deliberately have an empty scope
			-- string; scope_source lets admin/debug views distinguish that
			-- from a parser miss.
			scope_source       text NOT NULL DEFAULT 'none',
			issuer             text NOT NULL DEFAULT '',
			subject            text NOT NULL DEFAULT '',
			identity_claims    jsonb NOT NULL DEFAULT '{}'::jsonb,
			expires_at         timestamptz,
			-- Non-sensitive provider metadata that lets the Engine prompt
			-- reconnect before refresh material becomes unusable.
			refresh_token_expires_at timestamptz,
			last_used_at       timestamptz,
			last_refresh_attempt_at timestamptz,
			last_refreshed_at  timestamptz,
			refresh_retry_not_before timestamptz,
			refresh_lease_token uuid,
			refresh_lease_expires_at timestamptz,
			refresh_state      text NOT NULL DEFAULT 'ok',
			-- Failure diagnostics contain stable codes and trace
			-- correlation only; provider bodies, user references, and
			-- credentials never enter these fields.
			last_failure_code  text NOT NULL DEFAULT '',
			last_failure_at    timestamptz,
			last_failure_trace_id text NOT NULL DEFAULT '',
			created_at         timestamptz DEFAULT NOW(),
			updated_at         timestamptz DEFAULT NOW(),
			CONSTRAINT uq_fused_auth_connections UNIQUE (bucket_id, service_id, end_user_ref, auth_name),
			CONSTRAINT chk_fused_auth_connections_refresh_state
				CHECK (refresh_state IN ('ok', 'failed', 'expired', 'reconnect_required')),
			CONSTRAINT chk_fused_auth_connections_refresh_lease
				CHECK ((refresh_lease_token IS NULL) = (refresh_lease_expires_at IS NULL))
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_auth_connections_bucket_service
		ON fused_auth_connections(bucket_id, service_id);`,
		// Refresh admission mirrors the worker's exact due-time ordering and normalized OAuth/OIDC family predicate.
		`CREATE INDEX IF NOT EXISTS idx_fused_auth_connections_refresh
		ON fused_auth_connections(
			COALESCE(LEAST(expires_at, refresh_token_expires_at), expires_at, refresh_token_expires_at), id
		)
		WHERE refresh_state IN ('ok', 'failed', 'expired')
		  AND lower(replace(btrim(auth_type), '-', '_')) IN
		      ('oauth', 'oauth2', 'oauth2_authorization_code', 'oidc', 'openidconnect', 'open_id_connect');`,
		// The clean-schema boundary rejects retained unversioned grants instead of preserving an ambiguous refresh path.
		`ALTER TABLE fused_auth_connections ALTER COLUMN service_version_id SET NOT NULL;`,
		// Set only when the connecting app's config explicitly referenced
		// ${fused.bucket.auth.<service>.<authName>} -- never inferred from
		// missing local credentials. Refresh reads this persisted flag to
		// route through the managed-auth broker instead of re-deriving it.
		`ALTER TABLE fused_auth_connections ADD COLUMN IF NOT EXISTS is_managed_auth boolean NOT NULL DEFAULT false;`,

		// Provider resources carry routing context only. Keeping them separate
		// from token rows lets one connection own several tenant endpoints without
		// duplicating or exposing credential material.
		`CREATE TABLE IF NOT EXISTS fused_connection_resources (
			id                   uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			connection_id        uuid NOT NULL REFERENCES fused_auth_connections(id) ON DELETE CASCADE,
			bucket_id            uuid NOT NULL REFERENCES fused_buckets(id) ON DELETE CASCADE,
			service_id           uuid NOT NULL,
			provider_resource_id text NOT NULL,
			resource_type         text NOT NULL,
			display_name          text NOT NULL DEFAULT '',
			base_url              text NOT NULL,
			metadata_json         jsonb NOT NULL DEFAULT '{}'::jsonb,
			scopes                text[] NOT NULL DEFAULT '{}',
			is_default            boolean NOT NULL DEFAULT false,
			is_active             boolean NOT NULL DEFAULT true,
			created_at            timestamptz NOT NULL DEFAULT NOW(),
			updated_at            timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT uq_fused_connection_resource UNIQUE (connection_id, resource_type, provider_resource_id)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_connection_resources_connection
		ON fused_connection_resources(connection_id, is_active);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_connection_resources_default
		ON fused_connection_resources(connection_id) WHERE is_default AND is_active;`,

		// Connect sessions are public-browser state handles. State and nonce
		// are hashes; the PKCE verifier is encrypted because the callback
		// needs the original value for the OAuth token exchange. return_url
		// is captured before provider redirect so the callback can safely
		// return the browser after token storage without trusting a
		// callback-time query parameter. resource_input is non-secret
		// tenant context captured before redirect; storing it on the
		// one-time session binds callback routing to that start.
		// requested_scopes is the callback's fallback when a provider omits
		// scope metadata from the token response.
		`CREATE TABLE IF NOT EXISTS fused_connect_sessions (
			id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
				bucket_id          uuid NOT NULL REFERENCES fused_buckets(id) ON DELETE CASCADE,
				service_id         uuid NOT NULL,
				service_version_id uuid NOT NULL,
				auth_type          text NOT NULL,
				auth_name          text NOT NULL,
				credential_source_service_id uuid NOT NULL,
				credential_source_auth_type text NOT NULL,
				credential_source_auth_name text NOT NULL,
				end_user_ref       text NOT NULL,
				state_hash         text NOT NULL UNIQUE,
				nonce_hash         text NOT NULL DEFAULT '',
				encrypted_dek      text NOT NULL DEFAULT '',
				pkce_verifier      text NOT NULL DEFAULT '',
				redirect_uri       text NOT NULL DEFAULT '',
				created_by_app_id       uuid,
				return_url         text NOT NULL DEFAULT '',
				resource_input     jsonb NOT NULL DEFAULT '{}'::jsonb,
				requested_scopes   text[] NOT NULL DEFAULT '{}',
				expires_at         timestamptz NOT NULL,
				used_at            timestamptz,
				created_at         timestamptz DEFAULT NOW()
			);`,
		// Exact contract identity is mandatory; pre-baseline NULL sessions are unsupported.
		`ALTER TABLE fused_connect_sessions ALTER COLUMN service_version_id SET NOT NULL;`,
		// Carries the explicit managed-auth selection across the provider
		// browser redirect so the callback (which only has this persisted
		// session, not the original auth.ref string) resolves the same way.
		`ALTER TABLE fused_connect_sessions ADD COLUMN IF NOT EXISTS is_managed_auth boolean NOT NULL DEFAULT false;`,
		`CREATE INDEX IF NOT EXISTS idx_fused_connect_sessions_state_hash
			ON fused_connect_sessions(state_hash);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_connect_sessions_expires
			ON fused_connect_sessions(expires_at);`,

		// Input sessions exist only when an SDK/CLI caller omits a required
		// provider-routing field. Keeping them separate ensures OAuth state,
		// nonce, and PKCE material are not created until the browser form has
		// produced a complete validated input set. Only a hash of the one-time
		// browser token is stored.
		`CREATE TABLE IF NOT EXISTS fused_connect_input_sessions (
			id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			bucket_id          uuid NOT NULL REFERENCES fused_buckets(id) ON DELETE CASCADE,
			service_id         uuid NOT NULL,
			auth_type          text NOT NULL,
			auth_name          text NOT NULL,
			credential_source_service_id uuid NOT NULL,
			credential_source_auth_type text NOT NULL,
			credential_source_auth_name text NOT NULL,
			contract_hash      text NOT NULL CHECK (contract_hash ~ '^sha256:[0-9a-f]{64}$'),
			end_user_ref       text NOT NULL,
			token_hash         text NOT NULL UNIQUE,
			created_by_app_id  uuid,
			return_url         text NOT NULL DEFAULT '',
			resource_input     jsonb NOT NULL DEFAULT '{}'::jsonb,
			requested_scopes   text[] NOT NULL DEFAULT '{}',
			expires_at         timestamptz NOT NULL,
			used_at            timestamptz,
			created_at         timestamptz NOT NULL DEFAULT NOW()
		);`,
		// The UNIQUE token_hash constraint already supplies the exact lookup
		// index, so only expiry needs a separate cleanup index.
		`CREATE INDEX IF NOT EXISTS idx_fused_connect_input_sessions_expires
			ON fused_connect_input_sessions(expires_at);`,
		// Same explicit managed-auth carry-through as fused_connect_sessions.
		`ALTER TABLE fused_connect_input_sessions ADD COLUMN IF NOT EXISTS is_managed_auth boolean NOT NULL DEFAULT false;`,

		// Engine execution receipts are compact product/audit records. OTEL owns
		// rich step-level detail; this table keeps user history queryable even
		// when an observability backend is disabled or has shorter retention.
		`CREATE TABLE IF NOT EXISTS fused_engine_execution_events (
			id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			trace_id text,
			span_id text,
			account_id uuid,
			app_family_id uuid,
			app_id uuid,
			app_token_id uuid,
			app_version text,
			transport text NOT NULL,
			provider_protocol text,
			direction text NOT NULL DEFAULT 'outbound',
			service_id uuid,
			service_version_id text,
			operation_id uuid,
			webhook_id uuid,
			endpoint_name text NOT NULL,
			external_id text,
			event_name text,
			http_method text,
			request_path text,
			environment text,
			environment_source text,
			provider_host text,
			provider_http_status integer,
			provider_status_class text,
			status text NOT NULL,
			failure_reason text,
			failure_category text,
			failure_code text,
			latency_ms bigint NOT NULL,
			provider_latency_ms bigint,
			attempt_count integer NOT NULL DEFAULT 1,
			auth_scheme_names text[] NOT NULL DEFAULT '{}',
			auth_scheme_types text[] NOT NULL DEFAULT '{}',
			auth_scheme_count bigint NOT NULL DEFAULT 0,
			auth_selection_outcome text,
			pagination_type text,
			pagination_page_count bigint NOT NULL DEFAULT 0,
			pagination_item_count bigint NOT NULL DEFAULT 0,
			pagination_byte_count bigint NOT NULL DEFAULT 0,
			pagination_stop_reason text,
			rate_limit_decision text,
			rate_limit_policy_count bigint NOT NULL DEFAULT 0,
			rate_limit_scope_kinds text[] NOT NULL DEFAULT '{}',
			rate_limit_units text[] NOT NULL DEFAULT '{}',
			rate_limit_unit_totals bigint[] NOT NULL DEFAULT '{}',
			rate_limit_retry_outcome text,
			rate_limit_header_outcome text,
			request_bytes bigint NOT NULL DEFAULT 0,
			response_bytes bigint NOT NULL DEFAULT 0,
			verification_status text,
			delivery_status text,
			idempotency_key_hash text,
			request_body_hash text,
			timings jsonb,
			execution_kind text NOT NULL DEFAULT 'physical' CHECK (execution_kind IN ('physical','unified')),
			parent_execution_id uuid,
			unified_target text NOT NULL DEFAULT '',
			execution_phase text NOT NULL DEFAULT '',
			unified_steps jsonb NOT NULL DEFAULT '[]',
			started_at timestamp with time zone NOT NULL,
			ended_at timestamp with time zone NOT NULL,
			created_at timestamp with time zone DEFAULT NOW(),
			idempotency_replayed boolean NOT NULL DEFAULT false,
			CONSTRAINT chk_fused_unified_app_identity CHECK (
				transport NOT IN ('sdk', 'mcp', 'rest') OR (
					app_family_id IS NOT NULL AND app_id IS NOT NULL
					AND NULLIF(BTRIM(app_version), '') IS NOT NULL
				)
			),
			CONSTRAINT chk_fused_unified_app_version_length CHECK (
				app_version IS NULL OR CHAR_LENGTH(app_version) <= 128
			)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_engine_execution_events_service_version
		ON fused_engine_execution_events(service_id, service_version_id);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_engine_execution_events_service_started
		ON fused_engine_execution_events(service_id, started_at DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_engine_execution_events_started
		ON fused_engine_execution_events(started_at);`,
		// Workspace Activity always scopes date-range aggregation by account; this
		// order lets PostgreSQL bound the tenant slice before grouping dimensions.
		`CREATE INDEX IF NOT EXISTS idx_fused_engine_execution_events_account_started
		ON fused_engine_execution_events(account_id, started_at DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_engine_execution_events_direction_started
		ON fused_engine_execution_events(direction, transport, started_at DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_engine_execution_events_operation_started
		ON fused_engine_execution_events(operation_id, started_at DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_engine_execution_events_webhook_started
		ON fused_engine_execution_events(webhook_id, started_at DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_engine_execution_events_family_started
		ON fused_engine_execution_events(account_id, app_family_id, started_at DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_engine_execution_events_app_started
		ON fused_engine_execution_events(account_id, app_id, started_at DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_engine_execution_events_endpoint
		ON fused_engine_execution_events(app_id, endpoint_name, started_at DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_engine_execution_events_token_started
		ON fused_engine_execution_events(app_token_id, started_at DESC)
		WHERE app_token_id IS NOT NULL;`,
		`CREATE INDEX IF NOT EXISTS idx_fused_execution_parent
		ON fused_engine_execution_events(account_id, app_family_id, parent_execution_id, started_at, id)
		WHERE parent_execution_id IS NOT NULL;`,
		// Public-service insight reporting starts from committed canonical events.
		// The projection marker and outbox are updated in one transaction so a
		// Registry outage never blocks execution or causes double counting.
		`CREATE TABLE IF NOT EXISTS fused_public_service_insight_projected_events (
			event_id uuid PRIMARY KEY REFERENCES fused_engine_execution_events(id) ON DELETE CASCADE,
			report_id uuid NOT NULL,
			projected_at timestamptz NOT NULL DEFAULT NOW()
		);`,
		`CREATE TABLE IF NOT EXISTS fused_public_service_insight_outbox (
			report_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			service_id uuid NOT NULL,
			service_version_id uuid NOT NULL,
			registry_object_kind text NOT NULL,
			registry_object_id uuid NOT NULL,
			direction text NOT NULL,
			transport text NOT NULL,
			outcome text NOT NULL,
			provider_status_class text NOT NULL,
			bucket_start timestamptz NOT NULL,
			bucket_seconds integer NOT NULL DEFAULT 3600,
			call_count bigint NOT NULL,
			total_latency_ms_sum bigint NOT NULL,
			provider_latency_ms_sum bigint NOT NULL,
			latency_histogram jsonb NOT NULL,
			retry_attempts_sum bigint NOT NULL,
			state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'sent', 'rejected')),
			attempt_count integer NOT NULL DEFAULT 0,
			next_attempt_at timestamptz NOT NULL DEFAULT NOW(),
			last_error_code text NOT NULL DEFAULT '',
			created_at timestamptz NOT NULL DEFAULT NOW(),
			updated_at timestamptz NOT NULL DEFAULT NOW(),
			sent_at timestamptz
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_public_insight_outbox_pending
		ON fused_public_service_insight_outbox(next_attempt_at, created_at) WHERE state = 'pending';`,

		// Runtime entitlement is a singleton cache of the Registry handshake
		// contract. Engine remains useful during short Registry outages, but
		// keeping the last contract locally lets support/debug surfaces explain
		// which heartbeat and usage-reporting behavior this process believes it
		// is operating under.
		`CREATE TABLE IF NOT EXISTS fused_runtime_entitlements (
			singleton_key smallint PRIMARY KEY DEFAULT 1,
			entitlement_revision text NOT NULL DEFAULT '',
			plan text NOT NULL,
			heartbeat_required boolean NOT NULL,
			usage_reporting text NOT NULL,
			public_service_insights_enabled boolean NOT NULL DEFAULT false,
			heartbeat_interval_seconds integer NOT NULL CHECK (heartbeat_interval_seconds > 0),
			heartbeat_stale_after_seconds integer NOT NULL CHECK (heartbeat_stale_after_seconds > 0),
			refreshed_at timestamptz NOT NULL,
			updated_at timestamptz NOT NULL DEFAULT NOW(),
			-- Capability limits: negative = unlimited, 0 = not allowed
			max_buckets integer NOT NULL DEFAULT -1,
			max_api_families integer NOT NULL DEFAULT -1,
			max_sdk_families integer NOT NULL DEFAULT -1,
			max_mcp_families integer NOT NULL DEFAULT -1,
			max_unified_app_families integer NOT NULL DEFAULT -1,
			max_unified_app_concurrency integer NOT NULL DEFAULT 4,
			max_services integer NOT NULL DEFAULT -1,
			max_sandbox_concurrency integer NOT NULL DEFAULT -1,
			drift_monitoring_enabled boolean NOT NULL DEFAULT false,
			unified_app_always_on_enabled boolean NOT NULL DEFAULT false,
			webhook_ingestion_enabled boolean NOT NULL DEFAULT false,
			sso_enabled boolean NOT NULL DEFAULT false,
			local_registry_enabled boolean NOT NULL DEFAULT false,
			execution_retention_days integer NOT NULL DEFAULT 30,
			CHECK (singleton_key = 1)
		);`,
		// Existing Engines gain an independent direct-API ceiling without changing their effective capacity before the next Registry heartbeat.
		`ALTER TABLE fused_runtime_entitlements ADD COLUMN IF NOT EXISTS max_api_families integer NOT NULL DEFAULT -1;`,
		// A missing family ceiling remains unlimited until Registry refreshes an existing Engine.
		`ALTER TABLE fused_runtime_entitlements ADD COLUMN IF NOT EXISTS max_unified_app_families integer NOT NULL DEFAULT -1;`,
		// Existing workers already admit four concurrent invocations; migration must preserve that behavior.
		`ALTER TABLE fused_runtime_entitlements ADD COLUMN IF NOT EXISTS max_unified_app_concurrency integer NOT NULL DEFAULT 4;`,
		// Existing Engines keep the warm-worker gate closed until the Registry issues their plan contract.
		`ALTER TABLE fused_runtime_entitlements ADD COLUMN IF NOT EXISTS unified_app_always_on_enabled boolean NOT NULL DEFAULT false;`,
		// Existing Engines keep Local Registry disabled until an Enterprise handshake explicitly enables it.
		`ALTER TABLE fused_runtime_entitlements ADD COLUMN IF NOT EXISTS local_registry_enabled boolean NOT NULL DEFAULT false;`,
		// A default unlimited row makes activation transactions total before the
		// first handshake; Registry bootstrap atomically overwrites it with the licensed contract.
		`INSERT INTO fused_runtime_entitlements (
			singleton_key, entitlement_revision, plan, heartbeat_required, usage_reporting,
			public_service_insights_enabled, heartbeat_interval_seconds,
			heartbeat_stale_after_seconds, refreshed_at, max_buckets,
			max_api_families, max_sdk_families, max_mcp_families, max_unified_app_families, max_unified_app_concurrency, max_services, max_sandbox_concurrency,
			drift_monitoring_enabled, unified_app_always_on_enabled, webhook_ingestion_enabled, sso_enabled, local_registry_enabled,
			execution_retention_days
		) VALUES (
			1, '', 'commercial', true, 'aggregate', false, 60, 300, NOW(),
			-1, -1, -1, -1, -1, 4, -1, -1, true, false, false, false, false, 30
		) ON CONFLICT (singleton_key) DO NOTHING;`,

		// The durable receipt ID is the exactly-once accounting boundary across JetStream redelivery.
		`CREATE TABLE IF NOT EXISTS fused_engine_usage_accounted_events (
			event_id uuid PRIMARY KEY REFERENCES fused_engine_execution_events(id) ON DELETE CASCADE,
			accounted_at timestamptz NOT NULL DEFAULT NOW()
		);`,
		// Existing receipts were handled by the retired in-memory counter path; the empty-ledger gate makes this a one-time conservative backfill.
		`INSERT INTO fused_engine_usage_accounted_events (event_id)
		 SELECT id FROM fused_engine_execution_events
		 WHERE execution_kind = 'physical' AND direction = 'outbound'
		   AND NOT EXISTS (SELECT 1 FROM fused_engine_usage_accounted_events LIMIT 1)
		 ON CONFLICT (event_id) DO NOTHING;`,
		// Pending usage reports are local aggregate counters, not raw execution
		// logs. A partial unique index lets many executions in the same minute
		// fold into one pending report; once flushed, late arrivals for that
		// bucket create a new report_id so Registry idempotency stays exact.
		`CREATE TABLE IF NOT EXISTS fused_engine_usage_counter_reports (
			report_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			metric text NOT NULL,
			bucket_start timestamptz NOT NULL,
			bucket_seconds integer NOT NULL CHECK (bucket_seconds > 0),
			count bigint NOT NULL CHECK (count >= 0),
			flushed_at timestamptz,
			created_at timestamptz NOT NULL DEFAULT NOW(),
			updated_at timestamptz NOT NULL DEFAULT NOW()
		);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_engine_usage_pending_counter
		ON fused_engine_usage_counter_reports(metric, bucket_start, bucket_seconds)
		WHERE flushed_at IS NULL;`,
		`CREATE INDEX IF NOT EXISTS idx_fused_engine_usage_pending
		ON fused_engine_usage_counter_reports(created_at)
		WHERE flushed_at IS NULL;`,

		// Workspace service membership is intentionally separate from enabled
		// service versions. The parent answers "is this service available here?";
		// the child rows answer "which exact Registry service versions are usable?"
		`CREATE TABLE IF NOT EXISTS fused_workspace_services (
			id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			service_id      uuid NOT NULL,
			service_slug    text,
			service_name    text,
			registry_source text NOT NULL DEFAULT 'cloud' CHECK (registry_source IN ('local', 'cloud')),
			added_by        uuid,
			created_at      timestamptz DEFAULT clock_timestamp(),
			UNIQUE(service_id)
		);`,
		// Existing workspaces default historical services to Fused Cloud Registry while pinning future Local activations explicitly.
		`ALTER TABLE fused_workspace_services ADD COLUMN IF NOT EXISTS registry_source text NOT NULL DEFAULT 'cloud';`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_workspace_services_slug_ci
		ON fused_workspace_services(lower(service_slug)) WHERE service_slug IS NOT NULL;`,

		// clock_timestamp() records enablement order inside a single transaction;
		// NOW() would give every row in one apply the same timestamp.
		`CREATE TABLE IF NOT EXISTS fused_workspace_service_versions (
			id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			service_id         uuid NOT NULL,
			service_version_id uuid NOT NULL,
			version            text NOT NULL,
			status             text NOT NULL DEFAULT 'public',
			enabled_by         uuid,
			created_at         timestamptz DEFAULT clock_timestamp(),
			enabled_at         timestamptz DEFAULT clock_timestamp(),
			FOREIGN KEY (service_id)
				REFERENCES fused_workspace_services(service_id)
				ON DELETE CASCADE,
			UNIQUE(service_id, service_version_id)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_workspace_service_versions_latest
		ON fused_workspace_service_versions(service_id, enabled_at DESC, id DESC);`,

		// Drop retired actor-scoped MCP catalog prototype tables before ensuring bucket-scoped catalog tables exist.
		`DROP TABLE IF EXISTS fused_service_mcp_catalog_revisions;`,
		`DROP TABLE IF EXISTS fused_service_mcp_catalogs;`,
		// Bucket-scoped MCP catalogs store factual capability snapshots discovered with a specific bucket's secret or OAuth connection.
		`CREATE TABLE IF NOT EXISTS fused_bucket_mcp_catalogs (
            bucket_id uuid NOT NULL REFERENCES fused_buckets(id) ON DELETE CASCADE,
            service_id uuid NOT NULL,
            service_version_id uuid NOT NULL,
            current_id uuid,
            PRIMARY KEY(bucket_id,service_id,service_version_id),
            FOREIGN KEY(service_id,service_version_id) REFERENCES fused_workspace_service_versions(service_id,service_version_id) ON DELETE CASCADE
        );`,
		// Immutable server-owned previews become approved bucket revisions upon atomic promotion.
		`CREATE TABLE IF NOT EXISTS fused_bucket_mcp_catalog_revisions (
            id uuid PRIMARY KEY,
            bucket_id uuid NOT NULL,
            service_id uuid NOT NULL,
            service_version_id uuid NOT NULL,
            base_id uuid,
            payload jsonb NOT NULL CHECK(jsonb_typeof(payload)='object'),
            expires_at timestamptz NOT NULL,
            applied_at timestamptz,
            FOREIGN KEY(bucket_id,service_id,service_version_id) REFERENCES fused_bucket_mcp_catalogs(bucket_id,service_id,service_version_id) ON DELETE CASCADE
        );`,
		`CREATE INDEX IF NOT EXISTS idx_fused_bucket_mcp_catalog_revisions_scope ON fused_bucket_mcp_catalog_revisions(bucket_id,service_id,service_version_id);`,

		// Activated runtime contract snapshots are Engine-local copies of the
		// Registry's GraphQL projection for one exact service version. They are
		// deliberately keyed by service_version_id, not workspace/bucket/SDK, so
		// the singleton Engine workspace stores each activated provider version
		// once and every runtime surface reads the same pinned contract.
		// Lifecycle receipts retain names and deadlines independently from executable snapshots.
		`CREATE TABLE IF NOT EXISTS fused_service_lifecycle (
			service_id uuid PRIMARY KEY, service_name text NOT NULL DEFAULT '',
			delete_at timestamptz, deleted_at timestamptz, observed_at timestamptz NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS fused_deleted_service_versions (
			service_id uuid NOT NULL, id uuid PRIMARY KEY, name text NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS fused_deleted_service_operations (
			service_id uuid NOT NULL, id uuid NOT NULL, name text NOT NULL, PRIMARY KEY(service_id,id)
		);`,
		`CREATE TABLE IF NOT EXISTS fused_service_contract_snapshots (
			id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			service_id         uuid NOT NULL,
			service_version_id uuid NOT NULL UNIQUE,
			version            text NOT NULL,
			contract_version   integer NOT NULL,
			required_capabilities text[] NOT NULL,
			revision           integer NOT NULL DEFAULT 0,
			source_hash        text NOT NULL DEFAULT '',
			generation_contract_hash text NOT NULL DEFAULT '' CHECK (generation_contract_hash = '' OR generation_contract_hash ~ '^sha256:[0-9a-f]{64}$'),
			contract_hash      text NOT NULL,
			contract_status    text NOT NULL DEFAULT 'active'
				CHECK (contract_status IN ('active', 'stale', 'refresh_failed')),
			service_metadata   jsonb NOT NULL,
			fetched_at         timestamptz NOT NULL DEFAULT NOW(),
			refreshed_at       timestamptz NOT NULL DEFAULT NOW(),
			last_refresh_error text NOT NULL DEFAULT ''
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_contract_snapshots_service
		ON fused_service_contract_snapshots(service_id);`,

		`CREATE TABLE IF NOT EXISTS fused_service_contract_endpoints (
			snapshot_id     uuid NOT NULL REFERENCES fused_service_contract_snapshots(id) ON DELETE CASCADE,
			endpoint_id     uuid NOT NULL,
			surface         text NOT NULL DEFAULT '',
			name            text NOT NULL,
			method          text NOT NULL DEFAULT '',
			path            text NOT NULL DEFAULT '',
			normalized_path text NOT NULL DEFAULT '',
			stable_key      text,
			operation_json  jsonb NOT NULL,
			PRIMARY KEY (snapshot_id, endpoint_id),
			UNIQUE (snapshot_id, surface, name)
		);`,
		// Existing Engines add stable_key and surface in place, drop the legacy surface-unaware name constraint, and backfill safely across concurrent boots.
		`DO $$
		BEGIN
			-- Serialize column and uniqueness convergence across concurrent Engine startups.
			LOCK TABLE fused_service_contract_endpoints IN SHARE ROW EXCLUSIVE MODE;
			ALTER TABLE fused_service_contract_endpoints ADD COLUMN IF NOT EXISTS stable_key text;
			UPDATE fused_service_contract_endpoints
			SET stable_key = NULLIF(operation_json->>'stable_key', '')
			WHERE stable_key IS NULL AND operation_json ? 'stable_key' AND operation_json->>'stable_key' <> '';
			ALTER TABLE fused_service_contract_endpoints ADD COLUMN IF NOT EXISTS surface text NOT NULL DEFAULT '';
			UPDATE fused_service_contract_endpoints
			SET surface = lower(operation_json->>'provider_protocol')
			WHERE surface = '' AND lower(COALESCE(operation_json->>'provider_protocol', '')) IN ('mcp', 'a2a');
			ALTER TABLE fused_service_contract_endpoints DROP CONSTRAINT IF EXISTS fused_service_contract_endpoints_snapshot_id_name_key;
		END $$;`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_fused_contract_endpoints_surface_name
		ON fused_service_contract_endpoints(snapshot_id, surface, name);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_service_contract_endpoints_stable_key
		ON fused_service_contract_endpoints(stable_key)
		WHERE stable_key IS NOT NULL;`,
		// Admission and deletion share a service-scoped transaction lock so stale refreshes cannot restore purged content.
		`CREATE OR REPLACE FUNCTION fused_guard_deleted_service_contract() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			PERFORM pg_advisory_xact_lock(hashtextextended(NEW.service_id::text, 731));
			IF EXISTS (SELECT 1 FROM fused_service_lifecycle WHERE service_id=NEW.service_id
				AND (deleted_at IS NOT NULL OR delete_at<=clock_timestamp())) THEN
				RAISE EXCEPTION 'service has been deleted' USING ERRCODE='23514';
			END IF;
			RETURN NEW;
		END $$;`,
		`DROP TRIGGER IF EXISTS fused_guard_deleted_contract ON fused_service_contract_snapshots;`,
		`CREATE TRIGGER fused_guard_deleted_contract BEFORE INSERT OR UPDATE ON fused_service_contract_snapshots
		FOR EACH ROW EXECUTE FUNCTION fused_guard_deleted_service_contract();`,
		// Stale activation plans must not recreate workspace membership after their contract has been purged.
		`DROP TRIGGER IF EXISTS fused_guard_deleted_service ON fused_workspace_services;`,
		`CREATE TRIGGER fused_guard_deleted_service BEFORE INSERT OR UPDATE ON fused_workspace_services
		FOR EACH ROW EXECUTE FUNCTION fused_guard_deleted_service_contract();`,
		`DROP TRIGGER IF EXISTS fused_guard_deleted_version ON fused_workspace_service_versions;`,
		`CREATE TRIGGER fused_guard_deleted_version BEFORE INSERT OR UPDATE ON fused_workspace_service_versions
		FOR EACH ROW EXECUTE FUNCTION fused_guard_deleted_service_contract();`,
		`CREATE INDEX IF NOT EXISTS idx_fused_contract_endpoints_lookup
		ON fused_service_contract_endpoints(snapshot_id, name);`,

		`CREATE TABLE IF NOT EXISTS fused_service_contract_webhooks (
			snapshot_id  uuid NOT NULL REFERENCES fused_service_contract_snapshots(id) ON DELETE CASCADE,
			webhook_id   uuid NOT NULL,
			name         text NOT NULL,
			method       text NOT NULL DEFAULT '',
			webhook_json jsonb NOT NULL,
			PRIMARY KEY (snapshot_id, webhook_id),
			UNIQUE (snapshot_id, name)
		);`,

		// Phase 2 of plans/plan-service-changelog.md: one cursor row per
		// service, read and written once per service per tick by the
		// changelog poller (internal/engine/sandbox/service_changelog_poller.go)
		// -- a deliberate per-service round trip, not a single batched
		// read/write across every service. last_checked_at defaults to the
		// Unix epoch so a newly-activated service's very first poll fetches
		// its entire history rather than nothing.
		`CREATE TABLE IF NOT EXISTS fused_service_changelog_cursor (
			service_id       uuid PRIMARY KEY,
			last_checked_at  timestamptz NOT NULL DEFAULT 'epoch',
			updated_at       timestamptz NOT NULL DEFAULT NOW()
		);`,

		// Engine's local, queryable copy of provider-contract changelog events.
		// The changelog matcher queries this cache rather than calling the
		// Registry live, so it needs to exist whether or not a workspace
		// happens to be actively syncing when a change lands. registry_changelog_id is UNIQUE so a
		// re-fetch of the same event (e.g. a crash between insert and cursor
		// advance)
		// is a no-op via ON CONFLICT DO NOTHING, never a duplicate.
		`CREATE TABLE IF NOT EXISTS fused_service_changelog_cache (
			id                    uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			registry_changelog_id uuid NOT NULL UNIQUE,
			service_id            uuid NOT NULL,
			version               text,
			config_type           text NOT NULL,
			changelog_type        text NOT NULL,
			diff                  jsonb,
			registry_created_at   timestamptz NOT NULL,
			fetched_at            timestamptz NOT NULL DEFAULT NOW()
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_service_changelog_cache_service_id
		ON fused_service_changelog_cache(service_id, registry_created_at DESC);`,

		// Config-as-code state is Engine-owned for workspace policy, Capability App publication, and Execution Grant plans.
		`CREATE TABLE IF NOT EXISTS fused_config_states (
			id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			config_key        text NOT NULL,
			config_type       text NOT NULL CHECK (config_type IN ('workspace', 'unified_app', 'grant')),
			owner_subject_id  uuid REFERENCES fused_subjects(id) ON DELETE RESTRICT,
			owner_team_id     uuid REFERENCES fused_teams(id) ON DELETE RESTRICT,
			source_hash       text NOT NULL,
			generation        integer NOT NULL DEFAULT 1 CHECK (generation >= 1),
			desired_state     jsonb NOT NULL DEFAULT '{}'::jsonb,
			managed_resources jsonb NOT NULL DEFAULT '{}'::jsonb,
			latest_resource_id uuid,
			updated_by        uuid,
			created_at        timestamptz DEFAULT NOW(),
			updated_at        timestamptz DEFAULT NOW(),
			UNIQUE(config_key),
			CONSTRAINT chk_fused_config_states_owner CHECK (
				(config_type IN ('workspace', 'grant') AND owner_subject_id IS NULL AND owner_team_id IS NULL) OR
				(config_type = 'unified_app' AND
				 (owner_subject_id IS NOT NULL)::int + (owner_team_id IS NOT NULL)::int = 1)
			)
		);`,
		// Live config state admits workspace, Capability App, and declarative Execution Grant kinds on the clean v1 schema.
		`ALTER TABLE fused_config_states DROP CONSTRAINT IF EXISTS fused_config_states_config_type_check;
		ALTER TABLE fused_config_states ADD CONSTRAINT fused_config_states_config_type_check CHECK (config_type IN ('workspace', 'unified_app', 'grant'));
		ALTER TABLE fused_config_states DROP CONSTRAINT IF EXISTS chk_fused_config_states_owner;
		ALTER TABLE fused_config_states ADD CONSTRAINT chk_fused_config_states_owner CHECK (
			(config_type IN ('workspace', 'grant') AND owner_subject_id IS NULL AND owner_team_id IS NULL) OR
			(config_type = 'unified_app' AND
			 (owner_subject_id IS NOT NULL)::int + (owner_team_id IS NOT NULL)::int = 1)
		);`,
		`CREATE OR REPLACE FUNCTION fused_reject_config_identity_change()
		RETURNS trigger AS $$
		BEGIN
			IF OLD.config_type IS DISTINCT FROM NEW.config_type
			   OR OLD.owner_subject_id IS DISTINCT FROM NEW.owner_subject_id
			   OR OLD.owner_team_id IS DISTINCT FROM NEW.owner_team_id THEN
				RAISE EXCEPTION 'config type and owner are immutable' USING ERRCODE = '23514';
			END IF;
			RETURN NEW;
		END;
		$$ LANGUAGE plpgsql;`,
		`DROP TRIGGER IF EXISTS trg_fused_config_identity_immutable ON fused_config_states;`,
		`CREATE TRIGGER trg_fused_config_identity_immutable
		BEFORE UPDATE ON fused_config_states
		FOR EACH ROW EXECUTE FUNCTION fused_reject_config_identity_change();`,
		`CREATE INDEX IF NOT EXISTS idx_fused_config_states_workspace_type
		ON fused_config_states(config_type);`,

		// Plans are remote, immutable execution receipts except for their actions
		// JSON. The revision lets the CLI/UI refetch when a user switches from a
		// recommended deprecate action to force removal before applying.
		`CREATE TABLE IF NOT EXISTS fused_config_plans (
			id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			config_key       text NOT NULL,
			config_type      text NOT NULL CHECK (config_type IN ('workspace', 'unified_app', 'grant')),
			owner_subject_id uuid REFERENCES fused_subjects(id) ON DELETE RESTRICT,
			owner_team_id    uuid REFERENCES fused_teams(id) ON DELETE RESTRICT,
			source_hash      text NOT NULL,
			base_generation  integer NOT NULL DEFAULT 0 CHECK (base_generation >= 0),
			status           text NOT NULL DEFAULT 'pending'
				CHECK (status IN ('pending', 'applied', 'superseded', 'stale', 'failed')),
			actions          jsonb NOT NULL DEFAULT '[]'::jsonb,
			desired_state    jsonb NOT NULL DEFAULT '{}'::jsonb,
			resolved_payload jsonb NOT NULL DEFAULT '{}'::jsonb,
			blockers         jsonb NOT NULL DEFAULT '[]'::jsonb,
			warnings         jsonb NOT NULL DEFAULT '[]'::jsonb,
			required_permissions jsonb NOT NULL,
			revision         integer NOT NULL DEFAULT 1 CHECK (revision >= 1),
			apply_lease_id   uuid,
			apply_lease_expires_at timestamptz,
			created_by       uuid,
			created_at       timestamptz DEFAULT NOW(),
			applied_at       timestamptz,
			superseded_at    timestamptz,
			CONSTRAINT chk_fused_config_plans_owner CHECK (
				(config_type IN ('workspace', 'grant') AND owner_subject_id IS NULL AND owner_team_id IS NULL) OR
				(config_type = 'unified_app' AND
				 (owner_subject_id IS NOT NULL)::int + (owner_team_id IS NOT NULL)::int = 1)
			)
		);`,
		// Plan receipts enforce workspace, Capability App, and declarative Grant kinds cleanly before apply reserves a lease.
		`ALTER TABLE fused_config_plans DROP CONSTRAINT IF EXISTS fused_config_plans_config_type_check;
		ALTER TABLE fused_config_plans ADD CONSTRAINT fused_config_plans_config_type_check CHECK (config_type IN ('workspace', 'unified_app', 'grant'));
		ALTER TABLE fused_config_plans DROP CONSTRAINT IF EXISTS chk_fused_config_plans_owner;
		ALTER TABLE fused_config_plans ADD CONSTRAINT chk_fused_config_plans_owner CHECK (
			(config_type IN ('workspace', 'grant') AND owner_subject_id IS NULL AND owner_team_id IS NULL) OR
			(config_type = 'unified_app' AND
			 (owner_subject_id IS NOT NULL)::int + (owner_team_id IS NOT NULL)::int = 1)
		);`,
		// A database-owned revision detects direct configuration writes between partial apply attempts.
		`CREATE TABLE IF NOT EXISTS fused_workspace_apply_revision (
			singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton), revision bigint NOT NULL DEFAULT 0
		);`,
		`INSERT INTO fused_workspace_apply_revision(singleton) VALUES(true) ON CONFLICT DO NOTHING;`,
		`ALTER TABLE fused_config_plans ADD COLUMN IF NOT EXISTS base_workspace_revision bigint NOT NULL DEFAULT 0;`,
		`ALTER TABLE fused_config_plans ADD COLUMN IF NOT EXISTS apply_workspace_revision bigint;`,
		// Per-service receipts commit beside workspace writes and survive CLI/Engine restarts.
		`ALTER TABLE fused_config_plans ADD COLUMN IF NOT EXISTS apply_generation integer;`,
		// Historical pending plans have no durable per-service execution contract and require replanning.
		`ALTER TABLE fused_config_plans ADD COLUMN IF NOT EXISTS workspace_apply_version integer NOT NULL DEFAULT 0;`,
		`CREATE TABLE IF NOT EXISTS fused_workspace_apply_steps (
			plan_id uuid NOT NULL REFERENCES fused_config_plans(id) ON DELETE CASCADE,
			plan_revision integer NOT NULL CHECK(plan_revision > 0),
			step_key text NOT NULL,
			status text NOT NULL CHECK(status IN ('running','succeeded','failed')),
			error_code text NOT NULL DEFAULT '',
			updated_at timestamptz NOT NULL DEFAULT NOW(),
			PRIMARY KEY(plan_id,plan_revision,step_key)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_config_plans_workspace_key_created
		ON fused_config_plans(config_key, created_at DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_config_plans_owner_status
		ON fused_config_plans(owner_team_id, status, created_at DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_config_plans_subject_owner_status
		ON fused_config_plans(owner_subject_id, status, created_at DESC);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_fused_config_plans_one_pending
		ON fused_config_plans(config_key)
		WHERE status = 'pending';`,

		// Engine-local notifications are separate from Registry drift snapshots:
		// self-hosted Engines need a local inbox for workspace activation changes,
		// while Registry remains the owner of catalog endpoint/webhook drift.
		`CREATE TABLE IF NOT EXISTS fused_workspace_notifications (
			id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			type         text NOT NULL,
			severity     text NOT NULL CHECK (severity IN ('breaking', 'non-breaking')),
			status       text NOT NULL DEFAULT 'pending'
				CHECK (status IN ('pending', 'acknowledged', 'dismissed')),
			service_id   uuid,
			version      text,
			config_key   text,
			message      text NOT NULL,
			metadata     jsonb NOT NULL DEFAULT '{}'::jsonb,
			created_by   uuid,
			resolved_by  uuid,
			created_at   timestamptz DEFAULT NOW(),
			updated_at   timestamptz DEFAULT NOW()
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_workspace_notifications_workspace_status
		ON fused_workspace_notifications(status, created_at DESC);`,

		// Workspace Secrets
		`CREATE TABLE IF NOT EXISTS fused_workspace_secrets (
			id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			bucket_id        uuid NOT NULL REFERENCES fused_buckets(id) ON DELETE CASCADE,
			service_id       uuid NOT NULL,
			key_name         text NOT NULL,
			credential_type  text NOT NULL,
			encrypted_dek    text NOT NULL,
			encrypted_value  text NOT NULL,
			last_used_at     timestamptz,
			expires_at       timestamptz,
			created_at       timestamptz DEFAULT NOW(),
			updated_at       timestamptz DEFAULT NOW(),
			CONSTRAINT uq_workspace_secrets UNIQUE (bucket_id, service_id, key_name)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_workspace_secrets_lookup
		ON fused_workspace_secrets(bucket_id, service_id);`,

		// Bucket Values
		`CREATE TABLE IF NOT EXISTS fused_bucket_values (
			id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			bucket_id        uuid NOT NULL REFERENCES fused_buckets(id) ON DELETE CASCADE,
			service_id       uuid NOT NULL,
			key_name         text NOT NULL,
			location         text NOT NULL,
			value            text NOT NULL,
			created_at       timestamptz DEFAULT NOW(),
			updated_at       timestamptz DEFAULT NOW(),
			CONSTRAINT uq_bucket_values UNIQUE (bucket_id, service_id, key_name)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_bucket_values_lookup ON fused_bucket_values(bucket_id, service_id);`,

		// Connection profiles are workspace-scoped, not bucket-scoped: the
		// effective profile identity is workspace + service + service_version +
		// auth_type, and every app execution in the workspace shares it
		// regardless of which bucket the app selected. Baseline and
		// override are kept as separate rows (the "layer" column) rather than
		// one row with an override flag, so a reset is a targeted delete of the
		// override row and the pinned provider baseline survives untouched --
		// no Registry call is needed to restore it. See
		// plans/workspace_connection_profile_scope_plan.md ("Target Engine
		// Schema").
		`CREATE TABLE IF NOT EXISTS fused_workspace_connection_profiles (
			id                      uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			service_id              uuid NOT NULL,
			service_version_id      uuid NOT NULL,
			auth_type               text NOT NULL,
			layer                   text NOT NULL,
			registry_profile_id     uuid,
			profile_revision        integer NOT NULL,
			profile_hash            text NOT NULL,
			provenance              text NOT NULL,
			profile_snapshot        jsonb NOT NULL,
			-- is_public tracks whether this profile was published to the Registry
			-- via setConnectionProfile (workspace.yaml connection_profiles[*].public:
			-- true), so fused sync can round-trip that intent back into YAML
			-- without re-deriving it from Registry state. Purely local bookkeeping;
			-- does not affect resolution/reconciliation precedence.
			is_public               boolean NOT NULL DEFAULT false,
			created_at              timestamptz NOT NULL DEFAULT NOW(),
			updated_at              timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT uq_fused_workspace_connection_profile
				UNIQUE (service_id, service_version_id, auth_type, layer),
			CONSTRAINT chk_fused_workspace_connection_profile_layer
				CHECK (layer IN ('baseline', 'override')),
			CONSTRAINT chk_fused_workspace_connection_profile_provenance
				CHECK (provenance IN ('workspace', 'provider', 'fused')),
			-- A baseline is always a pinned Registry/Fused publication; only an
			-- override is workspace-authored. Keeping this closed prevents a
			-- baseline row from silently becoming untraceable local content.
			CONSTRAINT chk_fused_workspace_connection_profile_baseline_provenance
				CHECK (layer <> 'baseline' OR provenance IN ('provider', 'fused')),
			-- A baseline is a pinned Registry publication, so allowing it without
			-- the publication ID would make provenance and reset auditing unverifiable.
			CONSTRAINT chk_fused_workspace_connection_profile_baseline_registry_id
				CHECK (layer <> 'baseline' OR registry_profile_id IS NOT NULL),
			-- An override always has workspace provenance and, since it is not a
			-- Registry publication, never carries a registry_profile_id.
			CONSTRAINT chk_fused_workspace_connection_profile_override_provenance
				CHECK (layer <> 'override' OR (provenance = 'workspace' AND registry_profile_id IS NULL))
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_workspace_connection_profiles_lookup
		ON fused_workspace_connection_profiles(service_id, service_version_id, auth_type);`,

		// Compiled bindings are stored against the owning profile row (baseline
		// or override); the parent's layer -- not a per-binding flag -- decides
		// precedence, and dropping the profile drops its bindings via the FK.
		// There is no bucket_id here: routing bindings follow the same
		// workspace-scoped identity as their profile, not a bucket.
		`CREATE TABLE IF NOT EXISTS fused_workspace_connection_bindings (
			id                      uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			service_id              uuid NOT NULL,
			service_version_id      uuid NOT NULL,
			profile_id              uuid NOT NULL REFERENCES fused_workspace_connection_profiles(id) ON DELETE CASCADE,
			source_kind             text NOT NULL,
			literal_value           text,
			source_path             text,
			target_location         text NOT NULL,
			target_name             text,
			operation_ids           text[] NOT NULL DEFAULT '{}',
			mode                    text NOT NULL,
			provenance              text NOT NULL,
			source_profile_revision integer,
			created_at              timestamptz NOT NULL DEFAULT NOW(),
			updated_at              timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT chk_fused_workspace_connection_binding_source CHECK (
				(literal_value IS NOT NULL AND source_kind = 'literal' AND source_path IS NULL)
				OR
				(literal_value IS NULL AND source_kind = 'connection_resource' AND source_path IS NOT NULL)
			),
			CONSTRAINT chk_fused_workspace_connection_binding_location
				CHECK (target_location IN ('base_url', 'header', 'query', 'path', 'body')),
			CONSTRAINT chk_fused_workspace_connection_binding_mode CHECK (mode IN ('default', 'force')),
			CONSTRAINT chk_fused_workspace_connection_binding_provenance
				CHECK (provenance IN ('workspace', 'provider', 'fused'))
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_workspace_connection_bindings_execution
		ON fused_workspace_connection_bindings(service_id, service_version_id, target_location);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_workspace_connection_bindings_operations
		ON fused_workspace_connection_bindings USING GIN(operation_ids);`,

		// fused_workspace_execution_policies stores workspace-local execution
		// policy overrides. Registry-published policy still arrives through the
		// runtime contract snapshot; this table only records values a workspace
		// wants to enforce locally, so a row existing here always means
		// "workspace override", full stop. We intentionally support service and
		// version scope only: endpoint-level local policy would create a second
		// provider contract language inside Engine, while provider-owned endpoint
		// policy already reaches every workspace through the snapshot. Resolution
		// precedence -- local override wins over snapshot value when present --
		// belongs at runtime read time, beside the code that consumes the
		// contract fields.
		`CREATE TABLE IF NOT EXISTS fused_workspace_execution_policies (
			id                      uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			service_id              uuid NOT NULL,
			service_version_id      uuid,
			rate_limit              jsonb,
			retry_config            jsonb,
			timeout_ms              integer,
			pagination              jsonb,
			event_extraction_path   text,
			incoming_webhook_config jsonb,
			-- base_url is this workspace's own local override/workaround for a
			-- wrong or missing spec-derived base_url -- takes effect here
			-- immediately on apply regardless of publish, same as every other
			-- column on this table (see LocalObjectCache.applyExecutionPolicyOverride).
			base_url                text,
			server_variables        jsonb,
			-- after_hooks stores workspace-local ordered post-call PII tokenization hooks;
			-- like server_variables, these never cross Registry publication boundaries.
			after_hooks             jsonb,
			created_at timestamptz NOT NULL DEFAULT NOW(),
			updated_at timestamptz NOT NULL DEFAULT NOW(),
			CHECK (timeout_ms IS NULL OR timeout_ms BETWEEN 1 AND 86400000)
		);`,
		// Existing Engine databases gain workspace-local post-call hook storage without recreating policy rows.
		`ALTER TABLE fused_workspace_execution_policies ADD COLUMN IF NOT EXISTS after_hooks jsonb;`,
		// Every configuration write route advances the same revision; progress commits record their own resulting value.
		`CREATE OR REPLACE FUNCTION fused_bump_workspace_apply_revision() RETURNS trigger AS $$
		BEGIN
			-- Publication bookkeeping does not change the local executable profile.
			IF TG_OP='UPDATE' AND TG_TABLE_NAME='fused_workspace_connection_profiles'
			   AND (to_jsonb(NEW)-'updated_at'-'is_public')=(to_jsonb(OLD)-'updated_at'-'is_public') THEN
				RETURN NULL;
			END IF;
			UPDATE fused_workspace_apply_revision SET revision=revision+1 WHERE singleton=true;
			RETURN NULL;
		END;
		$$ LANGUAGE plpgsql;`,
		`DO $$ DECLARE table_name text; BEGIN
			FOREACH table_name IN ARRAY ARRAY['fused_workspace_services','fused_workspace_service_versions',
			'fused_workspace_secrets','fused_workspace_connection_profiles','fused_workspace_connection_bindings',
			'fused_workspace_execution_policies','fused_buckets'] LOOP
				EXECUTE format('DROP TRIGGER IF EXISTS fused_workspace_apply_revision ON %I',table_name);
				EXECUTE format('CREATE TRIGGER fused_workspace_apply_revision AFTER INSERT OR UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION fused_bump_workspace_apply_revision()',table_name);
			END LOOP;
		END $$;`,

		// Exactly one service-default override row per service.
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_fused_workspace_execution_policies_service_default
		ON fused_workspace_execution_policies(service_id) WHERE service_version_id IS NULL;`,
		// Exactly one version-override row per version.
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_fused_workspace_execution_policies_version_override
		ON fused_workspace_execution_policies(service_version_id) WHERE service_version_id IS NOT NULL;`,

		// Published cross-repo service extensions store immutable versioned defaults
		// (headers, auth, retry, timeout, cache, and per-operation policies) authored via service(...).
		`CREATE TABLE IF NOT EXISTS fused_published_services (
			service_ref               text NOT NULL,
			version                   text NOT NULL,
			owner_team_id             uuid NULL REFERENCES fused_teams(id),
			owner_subject_id          uuid NULL REFERENCES fused_subjects(id),
			parent_service_id         uuid NOT NULL,
			parent_service_version_id uuid NOT NULL,
			default_headers           jsonb,
			dynamic_headers           jsonb,
			auth_policy               jsonb,
			retry_config              jsonb,
			timeout_ms                int CHECK (timeout_ms IS NULL OR timeout_ms BETWEEN 1 AND 86400000),
			cache_policy              jsonb,
			operation_policies        jsonb,
			hook_bundle               jsonb,
			source_hash               text NOT NULL,
			created_at                timestamptz NOT NULL DEFAULT NOW(),
			PRIMARY KEY (service_ref, version),
			CONSTRAINT chk_fused_published_services_principal CHECK ((owner_team_id IS NOT NULL) <> (owner_subject_id IS NOT NULL))
		);`,
		// Lookup index accelerates resolving the latest compatible major version for a service_ref.
		`CREATE INDEX IF NOT EXISTS idx_fused_published_services_ref_created
		ON fused_published_services(service_ref, created_at DESC);`,
		// Parent version index accelerates runtime policy resolution on POST /v1/execute and Capability App fused.call(...).
		`CREATE INDEX IF NOT EXISTS idx_fused_published_services_parent_version
		ON fused_published_services(parent_service_id, parent_service_version_id, created_at DESC);`,
		// Partial owner team index accelerates team archival blocker checks in lockTeamForArchive.
		`CREATE INDEX IF NOT EXISTS idx_fused_published_services_owner_team
		ON fused_published_services(owner_team_id) WHERE owner_team_id IS NOT NULL;`,

		// JetStream coordinates live provider limits. This table is its eventual
		// projection for recovery and audit queries; the complete scope key keeps
		// connection-scoped policies separated without joining on execution data.
		`CREATE TABLE IF NOT EXISTS fused_provider_rate_limit_states (
			account_id                uuid NOT NULL,
			service_version_id        uuid NOT NULL,
			policy_name               text NOT NULL,
			scope_kind                text NOT NULL,
			scope_id                  uuid NOT NULL,
			config_hash               text NOT NULL,
			algorithm                 text NOT NULL,
			fixed_window_started_at   timestamptz,
			fixed_window_used         bigint NOT NULL DEFAULT 0,
			tokens                     bigint,
			token_refilled_at          timestamptz,
			rolling_usage              jsonb NOT NULL DEFAULT '[]'::jsonb,
			concurrency_used            bigint NOT NULL DEFAULT 0,
			concurrency_holders         jsonb NOT NULL DEFAULT '{}'::jsonb,
			cooldown_until             timestamptz,
			state_sequence             bigint NOT NULL DEFAULT 0,
			updated_at                 timestamptz NOT NULL DEFAULT NOW(),
			PRIMARY KEY (account_id, service_version_id, policy_name, scope_kind, scope_id),
			CHECK (length(scope_kind) BETWEEN 1 AND 256),
			CHECK (algorithm IN ('fixed_window', 'rolling_window', 'token_bucket', 'concurrency')),
			CHECK (fixed_window_used >= 0),
			CHECK (tokens IS NULL OR tokens >= 0)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_provider_rate_limit_states_updated
		ON fused_provider_rate_limit_states(updated_at);`,

		// --- Capability App family tables ---

		// Capability App families own logical slug identity, team/subject ownership, and
		// the promoted active version across immutable Capability App publications.
		`CREATE TABLE IF NOT EXISTS fused_app_families (
			app_family_id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			account_id                 uuid NOT NULL,
			kind                       text NOT NULL CHECK (kind = 'unified_app'),
			canonical_name             text NOT NULL,
			display_name               text NOT NULL,
			target_language            text,
			unified_active_app_id      uuid,
			unified_target_initialized boolean NOT NULL DEFAULT false,
			owner_subject_id           uuid REFERENCES fused_subjects(id) ON DELETE RESTRICT,
			owner_team_id              uuid REFERENCES fused_teams(id) ON DELETE RESTRICT,
			archived_at                timestamptz,
			archived_by_subject_id     uuid REFERENCES fused_subjects(id) ON DELETE RESTRICT,
			created_at                 timestamptz NOT NULL DEFAULT NOW(),
			updated_at                 timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT chk_fused_app_families_owner CHECK (
				(owner_subject_id IS NOT NULL)::int +
				(owner_team_id IS NOT NULL)::int = 1
			),
			UNIQUE (app_family_id, account_id)
		);`,
		// Archived identities retain historical foreign-key targets while the
		// partial unique index releases their canonical names for new families.
		`DO $$
		BEGIN
			-- The lock makes constraint replacement safe across concurrent Engine startups.
			LOCK TABLE fused_app_families IN SHARE ROW EXCLUSIVE MODE;
			ALTER TABLE fused_app_families ADD COLUMN IF NOT EXISTS archived_at timestamptz;
			ALTER TABLE fused_app_families ADD COLUMN IF NOT EXISTS archived_by_subject_id uuid REFERENCES fused_subjects(id) ON DELETE RESTRICT;
			ALTER TABLE fused_app_families DROP CONSTRAINT IF EXISTS fused_app_families_account_id_kind_canonical_name_key;
			ALTER TABLE fused_app_families DROP CONSTRAINT IF EXISTS fused_app_families_kind_check;
			ALTER TABLE fused_app_families ADD CONSTRAINT fused_app_families_kind_check CHECK (kind = 'unified_app');
			CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_app_families_active_identity
				ON fused_app_families(account_id, kind, canonical_name)
				WHERE archived_at IS NULL;
		END $$;`,
		`CREATE INDEX IF NOT EXISTS idx_fused_app_families_account_kind
			ON fused_app_families(account_id, kind, created_at DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_app_families_archive
			ON fused_app_families(account_id, archived_at DESC, app_family_id)
			WHERE archived_at IS NOT NULL;`,

		// Each app row is one immutable Capability App version and its compiled bundle digest.
		`CREATE TABLE IF NOT EXISTS fused_apps (
			app_id                  uuid PRIMARY KEY,
			app_family_id           uuid NOT NULL,
			account_id              uuid NOT NULL,
			version                 text NOT NULL,
			config_key              text NOT NULL,
			source_hash             text NOT NULL DEFAULT '',
			bundle_digest           text CHECK (bundle_digest IS NULL OR bundle_digest ~ '^sha256:[0-9a-f]{64}$'),
			capability_hash         text NOT NULL DEFAULT '',
			scope_schema_version    integer NOT NULL DEFAULT 1,
			selections              jsonb NOT NULL DEFAULT '[]'::jsonb,
			generator_version       text,
			status                  text NOT NULL
			                        CHECK (status IN ('active', 'deprecated')),
			deprecation_message     text,
			deprecated_at           timestamptz,
			planned_deactivation_at timestamptz,
			created_by              uuid REFERENCES fused_subjects(id) ON DELETE RESTRICT,
			created_at              timestamptz NOT NULL DEFAULT NOW(),
			activated_at            timestamptz,
			UNIQUE (app_family_id, version),
			UNIQUE (account_id, config_key),
			FOREIGN KEY (app_family_id, account_id)
				REFERENCES fused_app_families(app_family_id, account_id)
				ON DELETE RESTRICT
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_apps_family_status
			ON fused_apps(app_family_id, status, created_at DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_apps_account_status
			ON fused_apps(account_id, status, created_at DESC);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_fused_apps_app_family_identity
			ON fused_apps(app_id, app_family_id);`,
		// Bundles are immutable version artifacts and follow the exact app version lifecycle.
		`CREATE TABLE IF NOT EXISTS fused_unified_app_bundles (
			app_id uuid PRIMARY KEY REFERENCES fused_apps(app_id) ON DELETE CASCADE,
			bundle_js text NOT NULL CHECK (octet_length(bundle_js) <= 2097152),
			manifest jsonb NOT NULL,
			source_hash text NOT NULL,
			created_at timestamptz NOT NULL DEFAULT NOW()
		);`,
		// A family selects one ready Capability App version; restarts never undo an explicit promotion.
		`DO $$
		BEGIN
			LOCK TABLE fused_app_families IN SHARE ROW EXCLUSIVE MODE;
			ALTER TABLE fused_app_families ADD COLUMN IF NOT EXISTS unified_active_app_id uuid;
			ALTER TABLE fused_app_families ADD COLUMN IF NOT EXISTS unified_target_initialized boolean NOT NULL DEFAULT false;
			UPDATE fused_app_families
			SET unified_target_initialized = true
			WHERE kind = 'unified_app' AND unified_active_app_id IS NOT NULL
			  AND NOT unified_target_initialized;
			WITH ready AS (
				SELECT DISTINCT ON (app.app_family_id) app.app_family_id, app.app_id
				FROM fused_apps app
				JOIN fused_unified_app_bundles bundle ON bundle.app_id = app.app_id
				WHERE app.status IN ('active', 'deprecated')
				ORDER BY app.app_family_id, app.activated_at DESC NULLS LAST, app.created_at DESC, app.app_id DESC
			)
			UPDATE fused_app_families family
			SET unified_active_app_id = ready.app_id,
			    unified_target_initialized = true
			FROM ready
			WHERE family.kind = 'unified_app' AND family.app_family_id = ready.app_family_id
			  AND NOT family.unified_target_initialized;
			UPDATE fused_app_families
			SET unified_target_initialized = true
			WHERE kind = 'unified_app' AND NOT unified_target_initialized;
			IF NOT EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'fk_fused_app_families_execution_active'
				  AND conrelid = 'fused_app_families'::regclass
			) THEN
				ALTER TABLE fused_app_families
				ADD CONSTRAINT fk_fused_app_families_execution_active
				FOREIGN KEY (unified_active_app_id, app_family_id)
				REFERENCES fused_apps(app_id, app_family_id)
				ON DELETE SET NULL (unified_active_app_id);
			END IF;
		END $$;`,
		// Private webhook ingress diagnostic evidence stays encrypted and separate from execution receipts.
		`CREATE TABLE IF NOT EXISTS fused_webhook_diagnostics (
			event_id uuid PRIMARY KEY,
			account_id uuid NOT NULL,
			service_id uuid NOT NULL,
			registration_id uuid NOT NULL,
			diagnostic_dek text NOT NULL,
			diagnostic_payload text NOT NULL,
			created_at timestamptz NOT NULL DEFAULT NOW(),
			expires_at timestamptz NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_webhook_diagnostics_expiry ON fused_webhook_diagnostics(expires_at);`,
		`CREATE TABLE IF NOT EXISTS fused_app_capabilities (
			app_id          uuid NOT NULL REFERENCES fused_apps(app_id) ON DELETE CASCADE,
			capability_key  text NOT NULL CHECK (capability_key <> ''),
			PRIMARY KEY (app_id, capability_key)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_app_capabilities_key
			ON fused_app_capabilities(capability_key, app_id);`,

		// Tombstones prevent a deactivated (family, version) pair from being reused.
		`CREATE TABLE IF NOT EXISTS fused_app_tombstones (
			app_id             uuid PRIMARY KEY,
			app_family_id      uuid NOT NULL,
			account_id         uuid NOT NULL,
			version            text NOT NULL,
			source_hash        text NOT NULL,
			deactivated_by     uuid REFERENCES fused_subjects(id) ON DELETE RESTRICT,
			deactivated_at     timestamptz NOT NULL DEFAULT NOW(),
			UNIQUE (app_family_id, version),
			FOREIGN KEY (app_family_id, account_id)
				REFERENCES fused_app_families(app_family_id, account_id)
				ON DELETE RESTRICT
		);`,
	}
	// Existing credentials remain private until an administrator explicitly opts in.
	queries = append(queries, `ALTER TABLE fused_workspace_secrets ADD COLUMN IF NOT EXISTS exportable boolean NOT NULL DEFAULT false;`)
	// Fine-grained per-operation authorization grants extend core RBAC and team tables.
	queries = append(queries, operationGrantsSchemaQueries()...)
	// Durable encrypted service-level operation response cache and per-scope invalidation generations.
	queries = append(queries, operationCacheSchemaQueries()...)
	queries = append(queries, oauthProviderSchemaQueries()...)
	// Workspace execution tokens, policies, and depth-1 delegation share the Engine database lifecycle.
	queries = append(queries, executionTokenSchemaQueries()...)
	// Team-owned service approval gates depend on fused_workspace_services, fused_teams, and fused_execution_tokens.
	queries = append(queries, serviceApprovalSchemaQueries()...)
	// Bucket-owned named webhooks and decoupled triggers must precede managed webhook lifecycle and relay FKs.
	queries = append(queries, bucketWebhookSchemaQueries()...)
	queries = append(queries, managedAuthBrokerSchemaQueries()...)
	// Bridge durability shares the Engine schema lifecycle and backup boundary.
	queries = append(queries, bridgeSchemaQueries()...)
	// Durable execution requests and trigger delivery deduplication fences depend on fused_triggers in the Engine lifecycle.
	queries = append(queries, executionRequestSchemaQueries()...)
	// Engine signing keys, OIDC providers, Execution Grants, team approvals, and revoked JTI denylist depend on teams, buckets, services, connections, tokens, triggers, and execution requests.
	queries = append(queries, executionGrantSchemaQueries()...)
	return queries
}

// oauthProviderSchemaQueries declares Engine's own OAuth2 authorization-server
// tables: admin-managed or anonymous temporary clients obtain a delegated,
// scope-limited token only after a Fused user authorizes them with consent and
// Authorization Code + PKCE. This is the inverse of the existing hosted-connect flow, where Fused
// brokers a workspace's OAuth connection TO a third-party provider.
// oauthProviderSchemaQueries persists management and audience-bound MCP grants in the shared OAuth lifecycle.
func oauthProviderSchemaQueries() []string {
	return []string{
		// The public client_id is opaque and unique; client_secret_hash stays NULL
		// for public/native clients that authenticate with PKCE alone.
		`CREATE TABLE IF NOT EXISTS fused_oauth_clients (
			id                     uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			name                   text NOT NULL,
			client_id              text NOT NULL,
			client_secret_hash     text,
			redirect_uris          text[] NOT NULL,
			allowed_scopes         text[] NOT NULL,
			client_type            text NOT NULL,
			created_by_subject_id  uuid REFERENCES fused_subjects(id) ON DELETE SET NULL,
			created_at             timestamptz NOT NULL DEFAULT NOW(),
			revoked_at             timestamptz,
			CONSTRAINT chk_fused_oauth_clients_type CHECK (client_type IN ('confidential', 'public')),
			CONSTRAINT chk_fused_oauth_clients_redirect_uris CHECK (array_length(redirect_uris, 1) > 0),
			CONSTRAINT chk_fused_oauth_clients_secret_shape CHECK (
				(client_type = 'confidential' AND client_secret_hash IS NOT NULL)
				OR (client_type = 'public' AND client_secret_hash IS NULL)
			)
		);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_oauth_clients_client_id ON fused_oauth_clients(client_id);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_oauth_clients_active ON fused_oauth_clients(created_at DESC) WHERE revoked_at IS NULL;`,

		// Ephemeral clients minted by POST /oauth/register carry an absolute
		// expiry so unauthenticated registration cannot create permanent credentials.
		`ALTER TABLE fused_oauth_clients ADD COLUMN IF NOT EXISTS expires_at timestamptz;`,
		// Retain registration provenance after an approved MCP client becomes durable.
		`ALTER TABLE fused_oauth_clients ADD COLUMN IF NOT EXISTS is_dynamic boolean NOT NULL DEFAULT false;`,

		// A code is single-use and short-lived; consumed_at is set atomically by
		// the same statement that issues its token pair, matching the CLI login
		// transaction claim idiom used elsewhere in Engine.
		`CREATE TABLE IF NOT EXISTS fused_oauth_authorization_codes (
			id                     uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			client_id              uuid NOT NULL REFERENCES fused_oauth_clients(id) ON DELETE CASCADE,
			subject_id             uuid NOT NULL REFERENCES fused_subjects(id) ON DELETE CASCADE,
			redirect_uri           text NOT NULL,
			scope                  text[] NOT NULL,
			code_hash              text NOT NULL,
			code_challenge         text NOT NULL,
			code_challenge_method  text NOT NULL DEFAULT 'S256',
			expires_at             timestamptz NOT NULL,
			consumed_at            timestamptz,
			created_at             timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT chk_fused_oauth_authorization_codes_pkce CHECK (code_challenge_method = 'S256')
		);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_oauth_authorization_codes_hash ON fused_oauth_authorization_codes(code_hash);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_oauth_authorization_codes_expiry ON fused_oauth_authorization_codes(expires_at) WHERE consumed_at IS NULL;`,

		// Each row is the current token pair for one grant. Refresh rotates a row
		// in place is deliberately avoided: rotation instead marks this row
		// consumed_at and inserts a new row sharing token_family_id, so a reused
		// (already-consumed) refresh token is detectable and the whole family can
		// be cascade-revoked without losing the audit trail of prior generations.
		`CREATE TABLE IF NOT EXISTS fused_oauth_tokens (
			id                    uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			client_id             uuid NOT NULL REFERENCES fused_oauth_clients(id) ON DELETE CASCADE,
			subject_id            uuid NOT NULL REFERENCES fused_subjects(id) ON DELETE CASCADE,
			token_family_id       uuid NOT NULL,
			access_token_hash     text NOT NULL,
			refresh_token_hash    text NOT NULL,
			scope                 text[] NOT NULL,
			access_expires_at     timestamptz NOT NULL,
			refresh_expires_at    timestamptz NOT NULL,
			consumed_at           timestamptz,
			revoked_at            timestamptz,
			created_at            timestamptz NOT NULL DEFAULT NOW()
		);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_oauth_tokens_access_hash ON fused_oauth_tokens(access_token_hash);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_oauth_tokens_refresh_hash ON fused_oauth_tokens(refresh_token_hash);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_oauth_tokens_family ON fused_oauth_tokens(token_family_id);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_oauth_tokens_client_subject ON fused_oauth_tokens(client_id, subject_id) WHERE revoked_at IS NULL;`,

		// One row per (client, user): the consent already on file, so a repeat
		// authorize request at or below the granted scope can skip the consent
		// screen. Also backs the end-user "connected apps" list/revoke surface.
		`CREATE TABLE IF NOT EXISTS fused_oauth_user_consents (
			client_id      uuid NOT NULL REFERENCES fused_oauth_clients(id) ON DELETE CASCADE,
			subject_id     uuid NOT NULL REFERENCES fused_subjects(id) ON DELETE CASCADE,
			granted_scope  text[] NOT NULL,
			granted_at     timestamptz NOT NULL DEFAULT NOW(),
			updated_at     timestamptz NOT NULL DEFAULT NOW(),
			PRIMARY KEY (client_id, subject_id)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_oauth_user_consents_subject ON fused_oauth_user_consents(subject_id);`,
	}
}

// managedAuthBrokerSchemaQueries declares the installation-credential table
// for an Engine instance acting as the Fused-hosted managed-auth broker: the
// credential issued to a *remote* customer Engine after Registry vouches for
// it via a one-time enrollment ticket. registry_account_id intentionally
// carries no foreign key -- it identifies a row in Registry's own accounts
// table, a different database this Engine never queries directly.
func managedAuthBrokerSchemaQueries() []string {
	return []string{
		// Each verified installation has one active credential pair. Atomic hash replacement
		// rejects consumed refresh tokens without revoking sibling installations.
		`CREATE TABLE IF NOT EXISTS fused_managed_auth_installations (
			id                   uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			registry_account_id  uuid NOT NULL,
			token_family_id      uuid NOT NULL,
			access_token_hash    text NOT NULL,
			refresh_token_hash   text NOT NULL,
			scope                text[] NOT NULL,
			access_expires_at    timestamptz NOT NULL,
			refresh_expires_at   timestamptz NOT NULL,
			revoked_at           timestamptz,
			created_at           timestamptz NOT NULL DEFAULT NOW()
		);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_managed_auth_installations_access_hash ON fused_managed_auth_installations(access_token_hash);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_managed_auth_installations_refresh_hash ON fused_managed_auth_installations(refresh_token_hash);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_managed_auth_installations_family ON fused_managed_auth_installations(token_family_id);`,
		// Existing account-wide credentials cannot be mapped safely; require installation-bound re-enrollment.
		`ALTER TABLE fused_managed_auth_installations ADD COLUMN IF NOT EXISTS engine_installation_id uuid;`,
		`UPDATE fused_managed_auth_installations SET revoked_at = NOW() WHERE engine_installation_id IS NULL AND revoked_at IS NULL;`,
		`DROP INDEX IF EXISTS uq_fused_managed_auth_installations_active_account;`,
		// Bound already-issued long leases during cutover; never extend an existing expiry.
		`UPDATE fused_managed_auth_installations SET access_expires_at = LEAST(access_expires_at, NOW() + INTERVAL '5 minutes') WHERE revoked_at IS NULL AND access_expires_at > NOW() + INTERVAL '5 minutes';`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_managed_auth_installations_active_installation ON fused_managed_auth_installations(registry_account_id, engine_installation_id) WHERE revoked_at IS NULL;`,

		// This Engine's own credential for calling the (remote) managed-auth
		// broker, the client-side counterpart of
		// fused_managed_auth_installations on the broker itself. Singleton
		// row (id=1) because one Engine installation holds one broker
		// enrollment; values are envelope-encrypted, not hashed, because
		// this side must present them as bearer credentials, not verify them.
		`CREATE TABLE IF NOT EXISTS fused_managed_auth_broker_credential (
			id                        smallint PRIMARY KEY DEFAULT 1,
			encrypted_dek             text NOT NULL,
			encrypted_access_token    text NOT NULL,
			encrypted_refresh_token   text NOT NULL,
			access_expires_at         timestamptz NOT NULL,
			refresh_expires_at        timestamptz NOT NULL,
			enrolled_at               timestamptz NOT NULL DEFAULT NOW(),
			updated_at                timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT chk_fused_managed_auth_broker_credential_singleton CHECK (id = 1)
		);`,

		// Persist operator intent independently of credentials so outages and restarts cannot undo disable.
		`CREATE TABLE IF NOT EXISTS fused_managed_auth_preferences (
            id smallint PRIMARY KEY DEFAULT 1 CHECK (id = 1),
            enabled boolean NOT NULL,
            updated_at timestamptz NOT NULL DEFAULT NOW()
        );`,

		// Managed remote webhook subscriptions track per-bucket or per-connection provider registrations,
		// encrypted verification tokens or signing secrets, CAS leases, rotation grace windows, and hydration cursors.
		`CREATE TABLE IF NOT EXISTS fused_webhook_lifecycle_subscriptions (
			id                       uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			webhook_id               uuid REFERENCES fused_bucket_webhooks(id) ON DELETE SET NULL,
			service_id               uuid NOT NULL,
			service_version_id       uuid NOT NULL,
			bucket_id                uuid NOT NULL REFERENCES fused_buckets(id) ON DELETE RESTRICT,
			auth_connection_id       uuid REFERENCES fused_auth_connections(id) ON DELETE SET NULL,
			user_ref                 text NOT NULL DEFAULT '',
			scope                    text NOT NULL CHECK (scope IN ('workspace', 'connection')),
			status                   text NOT NULL CHECK (status IN (
				'pending', 'active', 'rotating', 'renew_failed', 'reconnect_required', 'draining', 'stopped'
			)),
			channel_id               text NOT NULL,
			remote_id                text NOT NULL DEFAULT '',
			resource_id              text NOT NULL DEFAULT '',
			-- Encrypted with Engine master key using AES-GCM; holds per-channel verification token
			-- OR provider-returned signing secret. Never returned in API reads.
			secret_ciphertext        bytea,
			-- Non-secret provider state (for example {"page_token": "12345"}).
			state                    jsonb NOT NULL DEFAULT '{}'::jsonb,
			expires_at               timestamptz,
			next_action_at           timestamptz NOT NULL DEFAULT NOW(),
			lease_owner              text NOT NULL DEFAULT '',
			lease_expires_at         timestamptz,
			attempt_count            integer NOT NULL DEFAULT 0,
			last_error_code          text NOT NULL DEFAULT '',
			last_error_at            timestamptz,
			-- Snapshot of lifecycle and managed config preserved when parent webhook rows are pruned before unregister finishes.
			teardown_lifecycle_policy jsonb,
			teardown_managed_config   jsonb,
			-- Serializes async post-ping hydration (cursor advancement) per subscription across replicas,
			-- isolated from the lifecycle lease owner so renewal and hydration never clobber each other.
			hydrate_pending          boolean NOT NULL DEFAULT false,
			hydrate_lease_owner      text NOT NULL DEFAULT '',
			hydrate_lease_expires_at timestamptz,
			-- Zero-downtime recreate rotation tracking.
			superseded_by            uuid REFERENCES fused_webhook_lifecycle_subscriptions(id) ON DELETE SET NULL,
			drain_until              timestamptz,
			created_at               timestamptz NOT NULL DEFAULT NOW(),
			updated_at               timestamptz NOT NULL DEFAULT NOW()
		);`,
		// Existing databases created before hydrate_lease_owner was added gain the isolated hydration lease column.
		`ALTER TABLE fused_webhook_lifecycle_subscriptions ADD COLUMN IF NOT EXISTS hydrate_lease_owner text NOT NULL DEFAULT '';`,
		// Existing databases gain teardown snapshot columns and switch webhook_id to nullable ON DELETE SET NULL
		// targeting fused_bucket_webhooks so deleting a bucket webhook never drops active remote subscriptions before unregister.
		`ALTER TABLE fused_webhook_lifecycle_subscriptions ADD COLUMN IF NOT EXISTS teardown_lifecycle_policy jsonb;`,
		`ALTER TABLE fused_webhook_lifecycle_subscriptions ADD COLUMN IF NOT EXISTS teardown_managed_config jsonb;`,
		`ALTER TABLE fused_webhook_lifecycle_subscriptions ALTER COLUMN webhook_id DROP NOT NULL;`,
		`DO $$
		BEGIN
			IF EXISTS (
				SELECT 1
				FROM pg_constraint c
				WHERE c.conname = 'fused_webhook_lifecycle_subscriptions_webhook_id_fkey'
				  AND c.conrelid = 'fused_webhook_lifecycle_subscriptions'::regclass
				  AND (pg_get_constraintdef(c.oid) NOT LIKE '%ON DELETE SET NULL%'
				       OR pg_get_constraintdef(c.oid) NOT LIKE '%fused_bucket_webhooks%')
			) THEN
				ALTER TABLE fused_webhook_lifecycle_subscriptions DROP CONSTRAINT fused_webhook_lifecycle_subscriptions_webhook_id_fkey;
				ALTER TABLE fused_webhook_lifecycle_subscriptions
					ADD CONSTRAINT fused_webhook_lifecycle_subscriptions_webhook_id_fkey
					FOREIGN KEY (webhook_id) REFERENCES fused_bucket_webhooks(id) ON DELETE SET NULL;
			END IF;
		END $$;`,
		// At most one primary (non-draining, non-stopped) subscription per (webhook_id, auth_connection_id).
		`DROP INDEX IF EXISTS idx_fused_webhook_subs_primary;`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_fused_webhook_subs_primary
		ON fused_webhook_lifecycle_subscriptions (webhook_id, COALESCE(auth_connection_id, '00000000-0000-0000-0000-000000000000'::uuid))
		WHERE webhook_id IS NOT NULL AND status IN ('pending', 'active', 'rotating', 'renew_failed', 'reconnect_required');`,
		// O(1) ingress lookup for channel_token verification across active and grace-window draining channels.
		`DROP INDEX IF EXISTS idx_fused_webhook_subs_channel;`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_fused_webhook_subs_channel
		ON fused_webhook_lifecycle_subscriptions (webhook_id, channel_id)
		WHERE webhook_id IS NOT NULL;`,
		// Efficient worker claim index for due registrations, renewals, and drains.
		`CREATE INDEX IF NOT EXISTS idx_fused_webhook_subs_due
		ON fused_webhook_lifecycle_subscriptions (next_action_at)
		WHERE status IN ('pending', 'active', 'renew_failed', 'draining');`,
		// Efficient worker claim index for pending post-ping hydration passes.
		`CREATE INDEX IF NOT EXISTS idx_fused_webhook_subs_hydrate
		ON fused_webhook_lifecycle_subscriptions (updated_at)
		WHERE hydrate_pending = true AND status IN ('active', 'rotating', 'draining');`,
		`CREATE TABLE IF NOT EXISTS fused_webhook_grants (
          id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
          installation_id uuid NOT NULL REFERENCES fused_managed_auth_installations(id) ON DELETE CASCADE,
          registration_id uuid NOT NULL REFERENCES fused_bucket_webhooks(id) ON DELETE CASCADE,
          token_hash text NOT NULL, refresh_hash text NOT NULL, resource_id text NOT NULL, provider_app_id text NOT NULL,
          policy_hash text NOT NULL, created_at timestamptz NOT NULL DEFAULT NOW(),
          UNIQUE(installation_id,registration_id,token_hash)
        );`,
		`CREATE TABLE IF NOT EXISTS fused_webhook_subscriptions (
          id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
          grant_id uuid NOT NULL REFERENCES fused_webhook_grants(id) ON DELETE CASCADE,
          receiver_id uuid NOT NULL, revoked_at timestamptz,
          UNIQUE(grant_id,receiver_id)
        );`,
		// Local receiver tombstones survive config/connection removal until remote cleanup succeeds.
		`CREATE TABLE IF NOT EXISTS fused_webhook_receivers (
          id uuid PRIMARY KEY, registration_id uuid UNIQUE REFERENCES fused_bucket_webhooks(id) ON DELETE SET NULL,
          connection_id uuid REFERENCES fused_auth_connections(id) ON DELETE SET NULL,
          config_hash text NOT NULL, token_hash text NOT NULL,
          subscription_id uuid NOT NULL, broker_url text NOT NULL,
          updated_at timestamptz NOT NULL DEFAULT NOW()
        );`,
		`CREATE TABLE IF NOT EXISTS fused_webhook_relay_receipts (
          registration_id uuid NOT NULL REFERENCES fused_bucket_webhooks(id) ON DELETE CASCADE,
          event_id text NOT NULL, published_at timestamptz NOT NULL DEFAULT NOW(),
          PRIMARY KEY(registration_id,event_id)
        );`,

		// Publications hold references and identity fences only; all secrets and auth contracts use canonical Engine storage.
		// Source deletion leaves this identity reserved, so it has no cascading bucket foreign key.
		`CREATE TABLE IF NOT EXISTS fused_oauth_publications (
 service_id uuid NOT NULL,
 auth_name text NOT NULL,
 bucket_id uuid NOT NULL,
 service_version_id uuid NOT NULL,
 flow_name text NOT NULL,
 registration_hash text NOT NULL,
 created_at timestamptz NOT NULL DEFAULT NOW(),
 PRIMARY KEY(service_id,auth_name)
 );`,
	}
}

// operationGrantsSchemaQueries declares fine-grained per-operation authorization grants
// alongside core workspace RBAC and team tables.
func operationGrantsSchemaQueries() []string {
	return []string{
		// Operation grants allow fine-grained per-operation authorization on a service
		// without granting wildcard service.consume access to the entire service.
		`CREATE TABLE IF NOT EXISTS fused_operation_grants (
			grant_id              uuid PRIMARY KEY,
			account_id            uuid NOT NULL,
			team_id               uuid NULL REFERENCES fused_teams(id),
			subject_id            uuid NULL,
			service_id            uuid NOT NULL,
			stable_operation_key  text NOT NULL CHECK (btrim(stable_operation_key) <> ''),
			service_version_id    uuid NULL,
			created_revision      bigint NOT NULL CHECK (created_revision > 0),
			revoked_revision      bigint NULL CHECK (revoked_revision IS NULL OR revoked_revision >= created_revision),
			created_by_subject_id uuid NOT NULL,
			revoked_by_subject_id uuid NULL,
			created_at            timestamptz NOT NULL DEFAULT NOW(),
			revoked_at            timestamptz NULL,
			CONSTRAINT chk_fused_operation_grants_principal
				CHECK ((team_id IS NOT NULL) <> (subject_id IS NOT NULL)),
			CONSTRAINT chk_fused_operation_grants_revocation_pair
				CHECK ((revoked_at IS NULL) = (revoked_revision IS NULL))
		);`,
		// Partial unique indexes prevent duplicate active grants per principal and exact tuple while preserving revoked history.
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_operation_grants_active_team
		ON fused_operation_grants (account_id, team_id, service_id, stable_operation_key, COALESCE(service_version_id, '00000000-0000-0000-0000-000000000000'::uuid))
		WHERE team_id IS NOT NULL AND revoked_at IS NULL;`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_operation_grants_active_subject
		ON fused_operation_grants (account_id, subject_id, service_id, stable_operation_key, COALESCE(service_version_id, '00000000-0000-0000-0000-000000000000'::uuid))
		WHERE subject_id IS NOT NULL AND revoked_at IS NULL;`,
		// Reverse-lookup index accelerates service/operation impact previews and grant checks.
		`CREATE INDEX IF NOT EXISTS idx_fused_operation_grants_service_op
		ON fused_operation_grants (account_id, service_id, stable_operation_key)
		WHERE revoked_at IS NULL;`,
	}
}

// operationCacheSchemaQueries declares the service-level encrypted cross-replica operation cache
// and its authoritative monotonic generation table for clearedBy write invalidation.
func operationCacheSchemaQueries() []string {
	return []string{
		// Encrypted cache entries hold finite read responses keyed by a SHA-256 digest of
		// the full tenant, connection scope, service, endpoint, contract, policy, and input tuple.
		`CREATE TABLE IF NOT EXISTS fused_operation_cache (
			cache_key_digest     text PRIMARY KEY,
			account_id           uuid NOT NULL,
			service_id           uuid NOT NULL,
			endpoint_id          uuid NOT NULL,
			connection_scope_key text NOT NULL,
			policy_digest        text NOT NULL,
			generation           bigint NOT NULL,
			response_status      integer NOT NULL,
			response_media_type  text NOT NULL DEFAULT 'json',
			encrypted_dek        text NOT NULL,
			encrypted_response   text NOT NULL,
			byte_count           integer NOT NULL,
			fresh_until          timestamptz NOT NULL,
			stale_until          timestamptz NOT NULL,
			refresh_lease_owner  text,
			refresh_lease_until  timestamptz,
			created_at           timestamptz NOT NULL DEFAULT NOW(),
			updated_at           timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT chk_fused_operation_cache_window CHECK (stale_until >= fresh_until),
			CONSTRAINT chk_fused_operation_cache_lease CHECK ((refresh_lease_owner IS NULL) = (refresh_lease_until IS NULL))
		);`,
		// Cleanup scans stale_until ordered by (stale_until, cache_key_digest) to expire obsolete rows in bounded batches.
		`CREATE INDEX IF NOT EXISTS idx_fused_operation_cache_stale_until
			ON fused_operation_cache(stale_until, cache_key_digest);`,
		// Scope index supports targeted inspection and maintenance per connection identity.
		`CREATE INDEX IF NOT EXISTS idx_fused_operation_cache_conn_scope
			ON fused_operation_cache(connection_scope_key);`,

		// Authoritative per-(connection_scope_key, operation_key) generation counter prevents
		// concurrent stale repopulation after a clearedBy write advances the generation.
		`CREATE TABLE IF NOT EXISTS fused_operation_cache_generations (
			connection_scope_key text NOT NULL,
			operation_key        text NOT NULL,
			generation           bigint NOT NULL DEFAULT 1,
			updated_at           timestamptz NOT NULL DEFAULT NOW(),
			PRIMARY KEY (connection_scope_key, operation_key)
		);`,
	}
}
