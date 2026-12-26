package db

import (
	"context"
	"fmt"
	"log"

	"github.com/jackc/pgx/v5/pgxpool"
)

// mcpSessionEndReasonConstraint keeps every durable session termination cause on the clean schema.
const mcpSessionEndReasonConstraint = `CONSTRAINT chk_fused_mcp_sessions_end_reason CHECK (
	end_reason IS NULL OR end_reason IN (
		'client_terminated', 'client_disconnected', 'idle_timeout', 'max_lifetime', 'token_expired',
		'token_revoked', 'app_deactivated', 'engine_shutdown', 'runtime_failed', 'tool_call_timeout'
	)
)`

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

		// Connect auth config is bucket-scoped, not SDK-scoped. SDKs already
		// attach to buckets, so this lets a regenerated or sibling SDK reuse
		// the same OAuth/OIDC app setup without copying secrets.
		`CREATE TABLE IF NOT EXISTS fused_connect_configs (
			id                       uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			bucket_id                uuid NOT NULL REFERENCES fused_buckets(id) ON DELETE CASCADE,
			service_id               uuid NOT NULL,
			auth_type                text NOT NULL,
			auth_name                text NOT NULL,
			enabled                  boolean NOT NULL DEFAULT true,
			encrypted_dek            text NOT NULL,
			encrypted_client_id      text NOT NULL,
			encrypted_client_secret  text NOT NULL,
			redirect_uri             text NOT NULL,
			created_at               timestamptz DEFAULT NOW(),
			updated_at               timestamptz DEFAULT NOW(),
			CONSTRAINT uq_fused_connect_configs UNIQUE (bucket_id, service_id)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_connect_configs_bucket
		ON fused_connect_configs(bucket_id);`,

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
		// Nullable Unified App lifecycle hook pins bind one connect session to an exact
		// promoted app version and Manifest v2 connect entry without altering standalone
		// workspace connections.
		`ALTER TABLE fused_connect_sessions ADD COLUMN IF NOT EXISTS app_family_id uuid;`,
		`ALTER TABLE fused_connect_sessions ADD COLUMN IF NOT EXISTS app_id uuid;`,
		`ALTER TABLE fused_connect_sessions ADD COLUMN IF NOT EXISTS connect_hook_entry_id text;`,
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

		// Imported MCP catalogs are private actor-owned attachments; they never mutate Registry execution contracts.
		`CREATE TABLE IF NOT EXISTS fused_service_mcp_catalogs (
            service_id uuid NOT NULL, service_version_id uuid NOT NULL, subject_id uuid NOT NULL,
            current_id uuid,
            PRIMARY KEY(service_id,service_version_id,subject_id),
            FOREIGN KEY(service_id,service_version_id) REFERENCES fused_workspace_service_versions(service_id,service_version_id) ON DELETE CASCADE
        );`,
		// A server-owned preview becomes an immutable approved revision; only approval metadata changes.
		`CREATE TABLE IF NOT EXISTS fused_service_mcp_catalog_revisions (
            id uuid PRIMARY KEY, service_id uuid NOT NULL, service_version_id uuid NOT NULL, subject_id uuid NOT NULL,
            base_id uuid, bucket_id uuid, payload jsonb NOT NULL CHECK(jsonb_typeof(payload)='object'),
            expires_at timestamptz NOT NULL, applied_at timestamptz,
            FOREIGN KEY(service_id,service_version_id,subject_id) REFERENCES fused_service_mcp_catalogs(service_id,service_version_id,subject_id) ON DELETE CASCADE
        );`,
		`CREATE INDEX IF NOT EXISTS idx_fused_service_mcp_catalog_revisions_scope ON fused_service_mcp_catalog_revisions(service_id,service_version_id,subject_id);`,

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
			name            text NOT NULL,
			method          text NOT NULL DEFAULT '',
			path            text NOT NULL DEFAULT '',
			normalized_path text NOT NULL DEFAULT '',
			stable_key      text,
			operation_json  jsonb NOT NULL,
			PRIMARY KEY (snapshot_id, endpoint_id),
			UNIQUE (snapshot_id, name)
		);`,
		// Existing Engines add stable_key in place and backfill from operation_json;
		// large production databases should run the batched backfill script per the migration tracker.
		`DO $$
		BEGIN
			-- Serialize column convergence across concurrent Engine startups.
			LOCK TABLE fused_service_contract_endpoints IN SHARE ROW EXCLUSIVE MODE;
			ALTER TABLE fused_service_contract_endpoints ADD COLUMN IF NOT EXISTS stable_key text;
			UPDATE fused_service_contract_endpoints
			SET stable_key = NULLIF(operation_json->>'stable_key', '')
			WHERE stable_key IS NULL AND operation_json ? 'stable_key' AND operation_json->>'stable_key' <> '';
		END $$;`,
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

		// Webhook registrations are workspace-local so ingress resolves a request
		// with one indexed read. auth_type/auth_location/
		// auth_key_name/signature_header/verification_headers/
		// event_extraction_path are denormalized from the service's
		// IncomingWebhookConfig at apply time rather than joined per request
		// -- this is what keeps ingress to exactly one query. A workspace can
		// register multiple independent, human-labeled webhooks for the same
		// service (e.g. one per repo, one per environment); label is not an
		// event filter, just an identity so re-applying the same workspace
		// YAML updates the existing row instead of minting a new slug.
		`CREATE TABLE IF NOT EXISTS fused_workspace_webhooks (
			id                    uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			service_id            uuid NOT NULL,
			service_version_id    uuid NOT NULL,
			label                 text NOT NULL,
			slug                  text NOT NULL,
			auth_type             text NOT NULL DEFAULT '',
			auth_location         text NOT NULL DEFAULT '',
			auth_key_name         text NOT NULL DEFAULT '',
			signature_header      text NOT NULL DEFAULT '',
			verification_headers  text[] NOT NULL DEFAULT '{}',
			event_extraction_path text NOT NULL DEFAULT '',
			signature_policy      jsonb,
			callback_url          text NOT NULL DEFAULT '',
			-- The canonical reference preserves the configured key while the
			-- immutable bucket ID prevents delete/recreate of the same name from
			-- silently redirecting webhook verification to another team's bucket.
			secret_ref            text NOT NULL DEFAULT '',
			secret_bucket_id      uuid REFERENCES fused_buckets(id) ON DELETE RESTRICT,
			CHECK ((secret_ref = '' AND secret_bucket_id IS NULL)
				OR (secret_ref <> '' AND secret_bucket_id IS NOT NULL)),
			-- Every registration is owned by exactly one kind: webhook config.
			-- Ownership is immutable through the conflict-qualified batch upsert.
			owning_config_key     text NOT NULL CHECK (owning_config_key <> ''),
			created_at            timestamptz DEFAULT NOW(),
			updated_at            timestamptz DEFAULT NOW(),
			UNIQUE(service_id, label),
			UNIQUE(slug)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_workspace_webhooks_slug
		ON fused_workspace_webhooks(slug);`,

		// Config-as-code state is Engine-owned because workspace policy and SDK
		// generation plans must be checked against the workspace allowlist before
		// any Registry-side generation is allowed.
		`CREATE TABLE IF NOT EXISTS fused_config_states (
			id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			config_key        text NOT NULL,
			config_type       text NOT NULL CHECK (config_type IN ('workspace', 'sdk', 'mcp', 'unified_app', 'webhook')),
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
				(config_type = 'workspace' AND owner_subject_id IS NULL AND owner_team_id IS NULL) OR
				(config_type IN ('sdk', 'mcp', 'unified_app', 'webhook') AND
				 (owner_subject_id IS NOT NULL)::int + (owner_team_id IS NOT NULL)::int = 1)
			)
		);`,
		// Live config state must admit the same distinct hosted App kind as a fresh database.
		`ALTER TABLE fused_config_states DROP CONSTRAINT IF EXISTS fused_config_states_config_type_check;
		ALTER TABLE fused_config_states ADD CONSTRAINT fused_config_states_config_type_check CHECK (config_type IN ('workspace', 'sdk', 'mcp', 'unified_app', 'webhook'));
		ALTER TABLE fused_config_states DROP CONSTRAINT IF EXISTS chk_fused_config_states_owner;
		ALTER TABLE fused_config_states ADD CONSTRAINT chk_fused_config_states_owner CHECK (
			(config_type = 'workspace' AND owner_subject_id IS NULL AND owner_team_id IS NULL) OR
			(config_type IN ('sdk', 'mcp', 'unified_app', 'webhook') AND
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
			config_type      text NOT NULL CHECK (config_type IN ('workspace', 'sdk', 'mcp', 'unified_app', 'webhook')),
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
				(config_type = 'workspace' AND owner_subject_id IS NULL AND owner_team_id IS NULL) OR
				(config_type IN ('sdk', 'mcp', 'unified_app', 'webhook') AND
				 (owner_subject_id IS NOT NULL)::int + (owner_team_id IS NOT NULL)::int = 1)
			)
		);`,
		// Plan receipts use the same kind and owner invariant before apply can reserve a lease.
		`ALTER TABLE fused_config_plans DROP CONSTRAINT IF EXISTS fused_config_plans_config_type_check;
		ALTER TABLE fused_config_plans ADD CONSTRAINT fused_config_plans_config_type_check CHECK (config_type IN ('workspace', 'sdk', 'mcp', 'unified_app', 'webhook'));
		ALTER TABLE fused_config_plans DROP CONSTRAINT IF EXISTS chk_fused_config_plans_owner;
		ALTER TABLE fused_config_plans ADD CONSTRAINT chk_fused_config_plans_owner CHECK (
			(config_type = 'workspace' AND owner_subject_id IS NULL AND owner_team_id IS NULL) OR
			(config_type IN ('sdk', 'mcp', 'unified_app', 'webhook') AND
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
			default_headers         jsonb,
			created_at timestamptz NOT NULL DEFAULT NOW(),
			updated_at timestamptz NOT NULL DEFAULT NOW(),
			CHECK (timeout_ms IS NULL OR timeout_ms BETWEEN 1 AND 86400000)
		);`,
		// Existing databases need default_headers added idempotently before
		// workspace policy reads and upserts reference the column.
		`DO $$
		BEGIN
			-- Share row exclusive lock prevents DDL races across concurrent Engine startups.
			LOCK TABLE fused_workspace_execution_policies IN SHARE ROW EXCLUSIVE MODE;
			ALTER TABLE fused_workspace_execution_policies ADD COLUMN IF NOT EXISTS default_headers jsonb;
		END $$;`,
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
		// (headers, auth, retry, timeout, cache, per-operation policies, and lifecycle hooks)
		// shared across repos via service(...) authoring.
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
		// Idempotently add Phase 2 C2 policy and hook columns on databases initialized before full service(...) extension fields.
		`ALTER TABLE fused_published_services ADD COLUMN IF NOT EXISTS dynamic_headers jsonb;`,
		`ALTER TABLE fused_published_services ADD COLUMN IF NOT EXISTS auth_policy jsonb;`,
		`ALTER TABLE fused_published_services ADD COLUMN IF NOT EXISTS cache_policy jsonb;`,
		`ALTER TABLE fused_published_services ADD COLUMN IF NOT EXISTS operation_policies jsonb;`,
		`ALTER TABLE fused_published_services ADD COLUMN IF NOT EXISTS hook_bundle jsonb;`,
		// Lookup index accelerates resolving the latest compatible major version for a service_ref.
		`CREATE INDEX IF NOT EXISTS idx_fused_published_services_ref_created
		ON fused_published_services(service_ref, created_at DESC);`,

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

		// --- App-family tables ---

		// App families are the stable authorization and configuration boundary
		// for SDK and MCP applications. One family represents one logical SDK
		// or MCP across all its versions. Tokens, ownership, team access, and
		// credential-bucket configuration belong to the family, not to
		// individual versions.
		`CREATE TABLE IF NOT EXISTS fused_app_families (
			app_family_id       uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			account_id          uuid NOT NULL,
			kind                text NOT NULL CHECK (kind IN ('sdk', 'mcp', 'unified_app')),
			canonical_name      text NOT NULL,
			display_name        text NOT NULL,
			target_language     text,
			delivery_mode       text,
			mcp_stable_app_id       uuid,
			mcp_stable_route_initialized boolean NOT NULL DEFAULT false,
			unified_active_app_id uuid,
			unified_target_initialized boolean NOT NULL DEFAULT false,
			owner_subject_id    uuid REFERENCES fused_subjects(id) ON DELETE RESTRICT,
			owner_team_id       uuid REFERENCES fused_teams(id) ON DELETE RESTRICT,
			archived_at          timestamptz,
			archived_by_subject_id uuid REFERENCES fused_subjects(id) ON DELETE RESTRICT,
			created_at          timestamptz NOT NULL DEFAULT NOW(),
			updated_at          timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT chk_fused_app_families_owner CHECK (
				(owner_subject_id IS NOT NULL)::int +
				(owner_team_id IS NOT NULL)::int = 1
			),
			CONSTRAINT chk_fused_app_families_language CHECK (
				(kind IN ('sdk', 'unified_app') AND target_language IS NOT NULL)
				OR (kind = 'mcp' AND target_language IS NULL)
			),
			CONSTRAINT chk_fused_app_families_delivery_mode CHECK (
				(kind = 'sdk' AND (delivery_mode IS NULL OR delivery_mode IN ('sdk', 'api')))
				OR (kind IN ('mcp', 'unified_app') AND delivery_mode IS NULL)
			),
			CONSTRAINT chk_fused_app_families_stable_mcp CHECK (
				mcp_stable_app_id IS NULL OR mcp_stable_route_initialized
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
			CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_app_families_active_identity
				ON fused_app_families(account_id, kind, canonical_name)
				WHERE archived_at IS NULL;
		END $$;`,
		// Existing databases need the same family-kind admission as fresh installs before a Unified App can apply.
		`DO $$
		BEGIN
			ALTER TABLE fused_app_families DROP CONSTRAINT IF EXISTS fused_app_families_kind_check;
			ALTER TABLE fused_app_families ADD CONSTRAINT fused_app_families_kind_check CHECK (kind IN ('sdk', 'mcp', 'unified_app'));
			ALTER TABLE fused_app_families DROP CONSTRAINT IF EXISTS chk_fused_app_families_language;
			ALTER TABLE fused_app_families ADD CONSTRAINT chk_fused_app_families_language CHECK (
				(kind IN ('sdk', 'unified_app') AND target_language IS NOT NULL) OR (kind = 'mcp' AND target_language IS NULL)
			);
			ALTER TABLE fused_app_families DROP CONSTRAINT IF EXISTS chk_fused_app_families_delivery_mode;
			ALTER TABLE fused_app_families ADD CONSTRAINT chk_fused_app_families_delivery_mode CHECK (
				(kind = 'sdk' AND (delivery_mode IS NULL OR delivery_mode IN ('sdk', 'api')))
				OR (kind IN ('mcp', 'unified_app') AND delivery_mode IS NULL)
			);
		END $$;`,
		`CREATE INDEX IF NOT EXISTS idx_fused_app_families_account_kind
			ON fused_app_families(account_id, kind, created_at DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_app_families_archive
			ON fused_app_families(account_id, archived_at DESC, app_family_id)
			WHERE archived_at IS NOT NULL;`,

		// Each app is one immutable version and its exact execution scope.
		// Kind and target_language are read through the family to avoid
		// duplicating them on every version row.
		`CREATE TABLE IF NOT EXISTS fused_apps (
			app_id                 uuid PRIMARY KEY,
			app_family_id          uuid NOT NULL,
			account_id             uuid NOT NULL,
			version                text NOT NULL,
			config_key             text NOT NULL,
			source_hash            text NOT NULL DEFAULT '',
			bundle_digest          text CHECK (bundle_digest IS NULL OR bundle_digest ~ '^sha256:[0-9a-f]{64}$'),
			capability_hash        text NOT NULL DEFAULT '',
			scope_schema_version   integer NOT NULL DEFAULT 1,
			selections             jsonb NOT NULL DEFAULT '[]'::jsonb,
			generator_version      text,
			sdk_generation_job_id  text,
			sdk_generation_status  text CONSTRAINT chk_fused_apps_sdk_generation_status CHECK (sdk_generation_status IS NULL OR sdk_generation_status IN ('pending', 'complete', 'failed', 'skipped')),
			hosted_mcp             boolean NOT NULL DEFAULT false,
			status                 text NOT NULL
			                       CHECK (status IN ('building', 'active', 'deprecated')),
			CONSTRAINT chk_fused_apps_sdk_generation_state CHECK (
				(sdk_generation_job_id IS NULL AND sdk_generation_status IS NULL)
				OR (
					sdk_generation_status = 'skipped'
					AND status IN ('active', 'deprecated')
					AND (
						sdk_generation_job_id IS NULL
						OR (
							btrim(sdk_generation_job_id) <> ''
							AND octet_length(sdk_generation_job_id) <= 255
						)
					)
				)
				OR (
					sdk_generation_job_id IS NOT NULL
					AND btrim(sdk_generation_job_id) <> ''
					AND octet_length(sdk_generation_job_id) <= 255
					AND sdk_generation_status IS NOT NULL
					AND (
						(status = 'building' AND sdk_generation_status IN ('pending', 'failed'))
						OR (status IN ('active', 'deprecated') AND sdk_generation_status = 'complete')
					)
				)
			),
			CONSTRAINT chk_fused_apps_sdk_skipped_jobless CHECK (
				sdk_generation_status IS DISTINCT FROM 'skipped' OR sdk_generation_job_id IS NULL
			),
			deprecation_message    text,
			deprecated_at          timestamptz,
			planned_deactivation_at timestamptz,
			created_by             uuid REFERENCES fused_subjects(id) ON DELETE RESTRICT,
			created_at             timestamptz NOT NULL DEFAULT NOW(),
			activated_at           timestamptz,
			UNIQUE (app_family_id, version),
			UNIQUE (account_id, config_key),
			FOREIGN KEY (app_family_id, account_id)
				REFERENCES fused_app_families(app_family_id, account_id)
				ON DELETE RESTRICT
		);`,
		// Existing app-family Engines gain durable SDK build recovery columns in
		// place; no app identity or runtime selection is rewritten.
		`ALTER TABLE fused_apps ADD COLUMN IF NOT EXISTS sdk_generation_job_id text;`,
		`ALTER TABLE fused_apps ADD COLUMN IF NOT EXISTS sdk_generation_status text;`,
		// The delivery marker is immutable per version and keeps MCP route admission independent of mutable plans.
		`ALTER TABLE fused_apps ADD COLUMN IF NOT EXISTS hosted_mcp boolean NOT NULL DEFAULT false;`,
		// Existing versions have no approved compiled code identity, so they cannot attach a bundle retroactively.
		`ALTER TABLE fused_apps ADD COLUMN IF NOT EXISTS bundle_digest text CHECK (bundle_digest IS NULL OR bundle_digest ~ '^sha256:[0-9a-f]{64}$');`,
		// Existing SDK families bind to the delivery class already evidenced by their durable versions; mixed history fails closed.
		`DO $$
		BEGIN
			ALTER TABLE fused_app_families ADD COLUMN IF NOT EXISTS delivery_mode text;
			IF EXISTS (
				SELECT 1
				FROM fused_app_families family
				WHERE family.kind = 'sdk'
				  AND EXISTS (SELECT 1 FROM fused_apps app WHERE app.app_family_id = family.app_family_id AND app.sdk_generation_status = 'skipped')
				  AND EXISTS (SELECT 1 FROM fused_apps app WHERE app.app_family_id = family.app_family_id AND app.sdk_generation_status IS DISTINCT FROM 'skipped')
			) THEN
				RAISE EXCEPTION 'existing SDK family mixes API and generated-package delivery modes';
			END IF;
			UPDATE fused_app_families family
			SET delivery_mode = CASE
				WHEN EXISTS (SELECT 1 FROM fused_apps app WHERE app.app_family_id = family.app_family_id AND app.sdk_generation_status = 'skipped') THEN 'api'
				WHEN EXISTS (SELECT 1 FROM fused_apps app WHERE app.app_family_id = family.app_family_id) THEN 'sdk'
				ELSE NULL
			END
			WHERE family.kind = 'sdk' AND family.delivery_mode IS NULL;
			IF NOT EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'chk_fused_app_families_delivery_mode'
				  AND conrelid = 'fused_app_families'::regclass
			) THEN
				ALTER TABLE fused_app_families
				ADD CONSTRAINT chk_fused_app_families_delivery_mode CHECK (
					(kind = 'sdk' AND (delivery_mode IS NULL OR delivery_mode IN ('sdk', 'api')))
					OR (kind = 'mcp' AND delivery_mode IS NULL)
				);
			END IF;
		END $$;`,
		`DO $$
		BEGIN
			IF NOT EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'chk_fused_apps_sdk_generation_status'
				  AND conrelid = 'fused_apps'::regclass
			) THEN
				ALTER TABLE fused_apps
				ADD CONSTRAINT chk_fused_apps_sdk_generation_status
				CHECK (sdk_generation_status IS NULL OR sdk_generation_status IN ('pending', 'complete', 'failed', 'skipped'));
			END IF;
		END $$;`,
		// Direct API rows never acquire Registry generation authority, including on Engines upgraded from the earlier skipped-state constraint.
		`DO $$
		BEGIN
			IF NOT EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'chk_fused_apps_sdk_skipped_jobless'
				  AND conrelid = 'fused_apps'::regclass
			) THEN
				ALTER TABLE fused_apps
				ADD CONSTRAINT chk_fused_apps_sdk_skipped_jobless
				CHECK (sdk_generation_status IS DISTINCT FROM 'skipped' OR sdk_generation_job_id IS NULL);
			END IF;
		END $$;`,
		// Generation coherence prevents direct SQL or old callers from making pending SDK work runnable or terminal work building.
		`DO $$
		BEGIN
			-- The lock serializes constraint convergence across concurrent Engine startups.
			LOCK TABLE fused_apps IN SHARE ROW EXCLUSIVE MODE;
			IF EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'chk_fused_apps_sdk_generation_state'
				  AND conrelid = 'fused_apps'::regclass
				  AND pg_get_constraintdef(oid) NOT LIKE '%sdk_generation_status = ''skipped''%'
			) THEN
				ALTER TABLE fused_apps DROP CONSTRAINT chk_fused_apps_sdk_generation_state;
			END IF;
			IF NOT EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'chk_fused_apps_sdk_generation_state'
				  AND conrelid = 'fused_apps'::regclass
			) THEN
				ALTER TABLE fused_apps
				ADD CONSTRAINT chk_fused_apps_sdk_generation_state CHECK (
				(sdk_generation_job_id IS NULL AND sdk_generation_status IS NULL)
				OR (
					sdk_generation_status = 'skipped'
					AND status IN ('active', 'deprecated')
					AND (
						sdk_generation_job_id IS NULL
						OR (
							btrim(sdk_generation_job_id) <> ''
							AND octet_length(sdk_generation_job_id) <= 255
						)
					)
				)
				OR (
					sdk_generation_job_id IS NOT NULL
					AND btrim(sdk_generation_job_id) <> ''
					AND octet_length(sdk_generation_job_id) <= 255
					AND sdk_generation_status IS NOT NULL
					AND (
						(status = 'building' AND sdk_generation_status IN ('pending', 'failed'))
						OR (status IN ('active', 'deprecated') AND sdk_generation_status = 'complete')
					)
				)
			);
			END IF;
		END $$;`,
		`CREATE INDEX IF NOT EXISTS idx_fused_apps_family_status
			ON fused_apps(app_family_id, status, created_at DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_apps_account_status
			ON fused_apps(account_id, status, created_at DESC);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_fused_apps_app_family_identity
			ON fused_apps(app_id, app_family_id);`,
		// Per-language v2 app SDK artifacts track generated packages independently of fused_apps
		// so runtime identity and serving availability never depend on legacy single-language job columns.
		`CREATE TABLE IF NOT EXISTS fused_app_sdk_artifacts (
			app_id                 uuid NOT NULL REFERENCES fused_apps(app_id) ON DELETE CASCADE,
			app_family_id          uuid NOT NULL,
			account_id             uuid NOT NULL,
			target_language        text NOT NULL CHECK (target_language IN ('typescript','python','go')),
			public_contract_digest text NOT NULL CHECK (public_contract_digest ~ '^sha256:[0-9a-f]{64}$'),
			generator_version      text NOT NULL,
			job_id                 text NOT NULL,
			status                 text NOT NULL CHECK (status IN ('staged','pending','ready','failed')),
			checksum_sha256        text CHECK (checksum_sha256 IS NULL OR checksum_sha256 ~ '^[0-9a-f]{64}$'),
			size_bytes             bigint CHECK (size_bytes IS NULL OR size_bytes >= 0),
			failure_code           text NOT NULL DEFAULT '',
			staged_at              timestamptz NOT NULL DEFAULT NOW(),
			ready_at               timestamptz,
			updated_at             timestamptz NOT NULL DEFAULT NOW(),
			PRIMARY KEY (app_id, target_language),
			FOREIGN KEY (app_id, app_family_id)
				REFERENCES fused_apps(app_id, app_family_id)
				ON DELETE CASCADE,
			CONSTRAINT chk_fused_app_sdk_artifacts_ready_checksum
				CHECK (status <> 'ready' OR (checksum_sha256 IS NOT NULL AND size_bytes IS NOT NULL))
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_app_sdk_artifacts_family
			ON fused_app_sdk_artifacts(app_family_id, app_id, target_language);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_app_sdk_artifacts_lease
			ON fused_app_sdk_artifacts(app_id, target_language)
			WHERE status = 'ready';`,
		// Bundles are immutable version artifacts and follow the exact app version lifecycle.
		`CREATE TABLE IF NOT EXISTS fused_unified_app_bundles (
			app_id uuid PRIMARY KEY REFERENCES fused_apps(app_id) ON DELETE CASCADE,
			bundle_js text NOT NULL CHECK (octet_length(bundle_js) <= 2097152),
			manifest jsonb NOT NULL,
			source_hash text NOT NULL,
			approval_record jsonb,
			approval_digest text,
			created_at timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT chk_fused_unified_app_bundles_approval_digest CHECK (approval_digest IS NULL OR approval_digest ~ '^sha256:[0-9a-f]{64}$'),
			CONSTRAINT chk_fused_unified_app_bundles_approval_pair CHECK ((approval_record IS NULL) = (approval_digest IS NULL))
		);`,
		// Idempotently add Engine-sealed approval columns, digest format, and paired-NULL constraints on existing databases.
		`DO $$
		BEGIN
			-- Serialize bundle constraint convergence across concurrent Engine startups.
			LOCK TABLE fused_unified_app_bundles IN SHARE ROW EXCLUSIVE MODE;
			ALTER TABLE fused_unified_app_bundles ADD COLUMN IF NOT EXISTS approval_record jsonb;
			ALTER TABLE fused_unified_app_bundles ADD COLUMN IF NOT EXISTS approval_digest text;
			IF NOT EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'chk_fused_unified_app_bundles_approval_digest'
				  AND conrelid = 'fused_unified_app_bundles'::regclass
			) THEN
				ALTER TABLE fused_unified_app_bundles
				ADD CONSTRAINT chk_fused_unified_app_bundles_approval_digest
				CHECK (approval_digest IS NULL OR approval_digest ~ '^sha256:[0-9a-f]{64}$');
			END IF;
			IF NOT EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'chk_fused_unified_app_bundles_approval_pair'
				  AND conrelid = 'fused_unified_app_bundles'::regclass
			) THEN
				ALTER TABLE fused_unified_app_bundles
				ADD CONSTRAINT chk_fused_unified_app_bundles_approval_pair
				CHECK ((approval_record IS NULL) = (approval_digest IS NULL));
			END IF;
		END $$;`,
		// A family selects one ready Unified App version. Backfill only families
		// without a target so restarts never undo an explicit later promotion.
		`DO $$
		BEGIN
			LOCK TABLE fused_app_families IN SHARE ROW EXCLUSIVE MODE;
			ALTER TABLE fused_app_families ADD COLUMN IF NOT EXISTS unified_active_app_id uuid;
			ALTER TABLE fused_app_families ADD COLUMN IF NOT EXISTS unified_target_initialized boolean NOT NULL DEFAULT false;
			-- Existing promoted pointers are intentional even if their marker predates this schema.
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
			-- Empty families are initialized too, so a later restart cannot infer a target.
			UPDATE fused_app_families
			SET unified_target_initialized = true
			WHERE kind = 'unified_app' AND NOT unified_target_initialized;
			-- Legacy MCP promotions may have run before a bundle was ready; restore the selected version's route.
			UPDATE fused_app_families family
			SET mcp_stable_app_id = CASE WHEN app.hosted_mcp THEN app.app_id ELSE NULL END,
			    mcp_stable_route_initialized = true
			FROM fused_apps app
			WHERE family.kind = 'unified_app'
			  AND family.unified_active_app_id = app.app_id
			  AND family.mcp_stable_app_id IS DISTINCT FROM CASE WHEN app.hosted_mcp THEN app.app_id ELSE NULL END;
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
		// Result rows keep sensitive execution state after an app version is deactivated.
		// Queryable JSONB relies on the Engine database's encryption at rest.
		`CREATE TABLE IF NOT EXISTS fused_unified_app_results (
			id uuid PRIMARY KEY,
			account_id uuid NOT NULL,
			app_family_id uuid NOT NULL,
			app_id uuid NOT NULL,
			app_version text NOT NULL,
			entry_id text NOT NULL DEFAULT '',
			public_operation text NOT NULL DEFAULT '',
			app_token_id uuid NOT NULL,
			principal_id uuid,
			read_handle_hash text NOT NULL CHECK (read_handle_hash ~ '^[0-9a-f]{64}$'),
			idempotency_key_hash text CHECK (idempotency_key_hash IS NULL OR idempotency_key_hash ~ '^[0-9a-f]{64}$'),
			status text NOT NULL CHECK (status IN ('queued', 'running', 'succeeded', 'failed', 'indeterminate')),
			input jsonb NOT NULL,
			output jsonb,
			data jsonb NOT NULL DEFAULT 'null'::jsonb,
			error_code text NOT NULL DEFAULT '',
			error_message text NOT NULL DEFAULT '',
			source_execution_id uuid,
			mode text NOT NULL DEFAULT 'live' CHECK (mode IN ('live', 'replay', 'rerun')),
			created_at timestamptz NOT NULL DEFAULT NOW(),
			updated_at timestamptz NOT NULL DEFAULT NOW(),
			completed_at timestamptz,
			expires_at timestamptz,
			CHECK (octet_length(data::text) <= 524288),
			CHECK (octet_length(input::text) <= 524288),
			CHECK (output IS NULL OR octet_length(output::text) <= 524288),
			CHECK (mode <> 'rerun' OR (source_execution_id IS NOT NULL AND idempotency_key_hash IS NOT NULL)),
			CHECK ((status IN ('queued', 'running') AND completed_at IS NULL AND expires_at IS NULL)
				OR (status IN ('succeeded', 'failed', 'indeterminate') AND completed_at IS NOT NULL AND expires_at >= completed_at + INTERVAL '24 hours'))
		);`,
		`ALTER TABLE fused_unified_app_results ADD COLUMN IF NOT EXISTS idempotency_key_hash text;`,
		// Webhook provenance is retained with the private result; automatic runs carry no caller token.
		`ALTER TABLE fused_unified_app_results ADD COLUMN IF NOT EXISTS source_webhook_event_id text;`,
		// Scheduled inputs are encrypted; occurrence advancement and result reservation share a transaction.
		`ALTER TABLE fused_unified_app_results ADD COLUMN IF NOT EXISTS source_schedule_id uuid;`,
		// Credential-free caller chains allow safe recovery through SDK, MCP and nested apps.
		`ALTER TABLE fused_unified_app_results ADD COLUMN IF NOT EXISTS recovery_origin jsonb;`,
		// Retain runtime routing independently of authored input and mutable family defaults.
		`ALTER TABLE fused_unified_app_results ADD COLUMN IF NOT EXISTS runtime_bucket_id uuid;`,
		// Attribute every v2 result to its exact compiled entry and exported public operation.
		`ALTER TABLE fused_unified_app_results ADD COLUMN IF NOT EXISTS entry_id text NOT NULL DEFAULT '';`,
		`ALTER TABLE fused_unified_app_results ADD COLUMN IF NOT EXISTS public_operation text NOT NULL DEFAULT '';`,
		// Nullable caller principal retains historical result readability while Phase 4 execution binds new runs.
		`ALTER TABLE fused_unified_app_results ADD COLUMN IF NOT EXISTS principal_id uuid;`,
		`CREATE TABLE IF NOT EXISTS fused_unified_app_schedules (
			id uuid PRIMARY KEY, account_id uuid NOT NULL, app_family_id uuid NOT NULL REFERENCES fused_app_families(app_family_id),
			name text NOT NULL CHECK (octet_length(name) BETWEEN 1 AND 128),
			entry_id text NOT NULL DEFAULT '',
			cron text NOT NULL DEFAULT '', timezone text NOT NULL, run_at timestamptz,
			enabled boolean NOT NULL DEFAULT true, revision bigint NOT NULL DEFAULT 1,
			next_run_at timestamptz, last_execution_id uuid, last_app_id uuid,
			last_status text NOT NULL DEFAULT '' CHECK(last_status IN ('','running','succeeded','failed','indeterminate')),
			last_started_at timestamptz, encrypted_dek text NOT NULL, encrypted_input text NOT NULL,
			created_by uuid NOT NULL, created_at timestamptz NOT NULL DEFAULT NOW(),
			CHECK ((run_at IS NULL) <> (cron=''))
		);`,
		// Existing databases gain schedule entry attribution without rewriting historical rows.
		`ALTER TABLE fused_unified_app_schedules ADD COLUMN IF NOT EXISTS entry_id text NOT NULL DEFAULT '';`,
		`CREATE INDEX IF NOT EXISTS idx_fused_unified_app_schedules_due ON fused_unified_app_schedules(next_run_at) WHERE enabled AND last_status<>'running';`,
		`CREATE INDEX IF NOT EXISTS idx_fused_unified_app_schedules_family ON fused_unified_app_schedules(account_id,app_family_id);`,
		// Payload-free delivery fences outlive result bodies and survive app promotion or worker restart.
		`CREATE TABLE IF NOT EXISTS fused_unified_app_webhook_deliveries (
			account_id uuid NOT NULL,
			app_family_id uuid NOT NULL,
			event_id text NOT NULL CHECK (octet_length(event_id) BETWEEN 1 AND 256),
			execution_id uuid NOT NULL,
			expires_at timestamptz NOT NULL,
			PRIMARY KEY (app_family_id,event_id)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_unified_app_webhook_deliveries_expiry
			ON fused_unified_app_webhook_deliveries(expires_at);`,
		// Materialized Manifest v2 trigger bindings enable multi-handler routing without legacy webhook_attachment state.
		`CREATE TABLE IF NOT EXISTS fused_unified_app_triggers (
			app_id             uuid NOT NULL REFERENCES fused_apps(app_id) ON DELETE CASCADE,
			trigger_id         text NOT NULL,
			account_id         uuid NOT NULL,
			app_family_id      uuid NOT NULL,
			kind               text NOT NULL DEFAULT 'event',
			service_id         uuid,
			service_version_id uuid,
			event_name         text NOT NULL DEFAULT '',
			scope              text NOT NULL DEFAULT '',
			handler_entry_id   text NOT NULL,
			operation_ids      jsonb NOT NULL DEFAULT '[]'::jsonb,
			created_at         timestamptz NOT NULL DEFAULT NOW(),
			PRIMARY KEY (app_id, trigger_id)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_unified_app_triggers_lookup
			ON fused_unified_app_triggers (app_family_id, service_id, event_name);`,
		// Per-trigger delivery fences isolate deduplication across multiple handlers and survive version promotion.
		`CREATE TABLE IF NOT EXISTS fused_unified_app_trigger_deliveries (
			account_id             uuid NOT NULL,
			app_family_id          uuid NOT NULL,
			trigger_id             text NOT NULL,
			source_registration_id uuid NOT NULL,
			event_id               text NOT NULL,
			execution_id           uuid NOT NULL,
			created_at             timestamptz NOT NULL DEFAULT NOW(),
			expires_at             timestamptz NOT NULL,
			PRIMARY KEY (app_family_id, trigger_id, source_registration_id, event_id)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_unified_app_trigger_deliveries_expires
			ON fused_unified_app_trigger_deliveries (expires_at);`,
		// A deployed app has one authored execute contract, so this pre-release column must not split its result identity.
		`ALTER TABLE fused_unified_app_results DROP COLUMN IF EXISTS capability;`,
		`CREATE INDEX IF NOT EXISTS idx_fused_unified_app_results_scope
			ON fused_unified_app_results(account_id, app_id, created_at DESC, id DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_unified_app_results_status
			ON fused_unified_app_results(account_id, app_id, status, created_at DESC);`,
		// Private message bodies never enter execution-event payloads.
		// Webhook evidence can arrive before its asynchronous canonical receipt, so reads enforce the receipt join instead of a foreign key.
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
		// Per-consumer webhook receipts record which SDK, MCP, Unified App, or relay consumed an event and when.
		// Consumers may acknowledge before the asynchronous ingress receipt is flushed, so reads join without a foreign key.
		`CREATE TABLE IF NOT EXISTS fused_webhook_consumptions (
			event_id uuid NOT NULL,
			account_id uuid NOT NULL,
			consumer_kind text NOT NULL CHECK (consumer_kind IN ('sdk', 'mcp', 'unified_app', 'relay')),
			consumer_key text NOT NULL CHECK (octet_length(consumer_key) BETWEEN 1 AND 512),
			app_family_id uuid,
			app_id uuid,
			app_version text NOT NULL DEFAULT '',
			consumer_name text NOT NULL DEFAULT '',
			receiver_name text NOT NULL DEFAULT '',
			consumed_at timestamptz NOT NULL DEFAULT NOW(),
			PRIMARY KEY (event_id, consumer_kind, consumer_key)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_webhook_consumptions_account_event
			ON fused_webhook_consumptions(account_id, event_id, consumed_at ASC);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_webhook_consumptions_consumed_at
			ON fused_webhook_consumptions(consumed_at);`,
		// Unified App diagnostics share the parent result retention.
		`ALTER TABLE fused_unified_app_results ADD COLUMN IF NOT EXISTS diagnostic_dek text, ADD COLUMN IF NOT EXISTS diagnostic_payload text;`,
		`CREATE INDEX IF NOT EXISTS idx_fused_unified_app_results_expiry
			ON fused_unified_app_results(expires_at) WHERE expires_at IS NOT NULL;`,
		// Stale recovery finds only pending rows by their last state transition without scanning retained history.
		`CREATE INDEX IF NOT EXISTS idx_fused_unified_app_results_pending_age
			ON fused_unified_app_results(updated_at, id) WHERE status IN ('queued','running');`,
		`CREATE INDEX IF NOT EXISTS idx_fused_unified_app_results_data
			ON fused_unified_app_results USING GIN (data jsonb_path_ops);`,
		// One token's repeated rerun submission returns the first execution instead of dispatching twice.
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_unified_app_results_rerun
			ON fused_unified_app_results(account_id, app_id, app_token_id, source_execution_id, idempotency_key_hash)
			WHERE mode = 'rerun';`,
		// Recovery metadata belongs to retained attempts; only one attempt may own each logical run.
		`CREATE TABLE IF NOT EXISTS fused_unified_app_recovery (
			execution_id uuid PRIMARY KEY REFERENCES fused_unified_app_results(id) ON DELETE CASCADE,
			run_id uuid NOT NULL, account_id uuid NOT NULL, app_id uuid NOT NULL,
			attempt integer NOT NULL CHECK (attempt BETWEEN 1 AND 10),
			current boolean NOT NULL DEFAULT true, ready boolean NOT NULL DEFAULT false,
			mode text NOT NULL CHECK (mode IN ('manual','automatic')),
			max_attempts integer NOT NULL CHECK (max_attempts BETWEEN 1 AND 10),
			backoff_seconds integer NOT NULL CHECK (backoff_seconds BETWEEN 1 AND 300),
			lease_until timestamptz NOT NULL DEFAULT (clock_timestamp()+INTERVAL '2 minutes'),
			revision bigint NOT NULL DEFAULT 0 CHECK (revision >= 0),
			encrypted_dek text, encrypted_snapshot text,
			request_key text, request_source uuid, request_token uuid,
			UNIQUE(run_id,attempt),
			CHECK ((encrypted_dek IS NULL) = (encrypted_snapshot IS NULL))
		);`,
		`ALTER TABLE fused_unified_app_recovery ADD COLUMN IF NOT EXISTS ready boolean NOT NULL DEFAULT false;`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_unified_app_current_attempt ON fused_unified_app_recovery(run_id) WHERE current;`,
		// Explicit manual requests must remain discoverable without scanning inactive attempt history.
		`CREATE INDEX IF NOT EXISTS idx_fused_unified_app_recovery_ready ON fused_unified_app_recovery(lease_until) WHERE current AND ready;`,
		`CREATE INDEX IF NOT EXISTS idx_fused_unified_app_recovery_due ON fused_unified_app_recovery(lease_until) WHERE current AND mode='automatic';`,
		// Replay evidence is encrypted independently of queryable result data and expires with its terminal execution.
		`CREATE TABLE IF NOT EXISTS fused_unified_app_replay_evidence (
			execution_id uuid PRIMARY KEY REFERENCES fused_unified_app_results(id) ON DELETE CASCADE,
			account_id uuid NOT NULL,
			app_id uuid NOT NULL,
			encrypted_dek text NOT NULL,
			encrypted_history text NOT NULL,
			created_at timestamptz NOT NULL DEFAULT NOW(),
			expires_at timestamptz NOT NULL,
			CHECK (octet_length(encrypted_history) <= 1572864)
		);`,
		// Indefinite operator retention uses NULL consistently for results and their evidence.
		`ALTER TABLE fused_unified_app_replay_evidence ALTER COLUMN expires_at DROP NOT NULL;`,
		`CREATE INDEX IF NOT EXISTS idx_fused_unified_app_replay_expiry
			ON fused_unified_app_replay_evidence(expires_at);`,
		// Existing Engines gain one stable MCP pointer in place. The initialization
		// marker lets startup choose one initial target without later undoing an
		// intentional deactivation that cleared the pointer. One table lock closes
		// the race between backfill and constraint creation.
		`DO $$
		BEGIN
			LOCK TABLE fused_app_families IN SHARE ROW EXCLUSIVE MODE;
			LOCK TABLE fused_apps IN SHARE ROW EXCLUSIVE MODE;
			ALTER TABLE fused_app_families ADD COLUMN IF NOT EXISTS mcp_stable_app_id uuid;
			ALTER TABLE fused_app_families ADD COLUMN IF NOT EXISTS mcp_stable_route_initialized boolean NOT NULL DEFAULT false;
			UPDATE fused_app_families family
			SET mcp_stable_app_id = (
				SELECT app.app_id
				FROM fused_apps app
				WHERE app.app_family_id = family.app_family_id
				  AND app.status IN ('active', 'deprecated')
				ORDER BY app.activated_at DESC NULLS LAST, app.created_at DESC, app.app_id DESC
				LIMIT 1
			),
			    mcp_stable_route_initialized = true
			WHERE family.kind = 'mcp'
			  AND NOT family.mcp_stable_route_initialized;
			IF NOT EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'chk_fused_app_families_stable_mcp'
				  AND conrelid = 'fused_app_families'::regclass
			) THEN
				ALTER TABLE fused_app_families
				ADD CONSTRAINT chk_fused_app_families_stable_mcp
				CHECK (
					mcp_stable_app_id IS NULL OR mcp_stable_route_initialized
				);
			END IF;
			-- Existing Engines replace the old SDK exclusion once; later startups keep the canonical constraint untouched.
			IF EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'chk_fused_app_families_stable_mcp'
				  AND conrelid = 'fused_app_families'::regclass
				  AND pg_get_constraintdef(oid) LIKE '%kind%'
			) THEN
				ALTER TABLE fused_app_families DROP CONSTRAINT chk_fused_app_families_stable_mcp;
				ALTER TABLE fused_app_families ADD CONSTRAINT chk_fused_app_families_stable_mcp
					CHECK (mcp_stable_app_id IS NULL OR mcp_stable_route_initialized);
			END IF;
			IF NOT EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'fk_fused_app_families_stable_mcp'
				  AND conrelid = 'fused_app_families'::regclass
			) THEN
				ALTER TABLE fused_app_families
				ADD CONSTRAINT fk_fused_app_families_stable_mcp
				FOREIGN KEY (mcp_stable_app_id, app_family_id)
				REFERENCES fused_apps(app_id, app_family_id)
				ON DELETE SET NULL (mcp_stable_app_id);
			END IF;
		END $$;`,
		// Package retention walks only runnable SDK versions by app_id. This
		// partial index keeps each keyset page bounded as version history grows.
		`CREATE INDEX IF NOT EXISTS idx_fused_apps_package_lease
			ON fused_apps(app_id, app_family_id)
			WHERE status IN ('active', 'deprecated');`,
		`CREATE TABLE IF NOT EXISTS fused_app_capabilities (
			app_id          uuid NOT NULL REFERENCES fused_apps(app_id) ON DELETE CASCADE,
			capability_key  text NOT NULL CHECK (capability_key <> ''),
			PRIMARY KEY (app_id, capability_key)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_app_capabilities_key
			ON fused_app_capabilities(capability_key, app_id);`,

		// Tombstones prevent a deactivated (family, version) pair from being
		// reused. They contain only identity fields — no selections,
		// credentials, or runtime configuration.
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

		// All versions in a family resolve through the same connection
		// profile/credential bucket by default. An optional service_id lets
		// one service within the family override that default so an app can
		// route different services' credentials through different buckets;
		// the service_id IS NULL row is always the family default.
		// Reconfiguration changes a mapping in place without cloning version
		// scopes.
		`CREATE TABLE IF NOT EXISTS fused_app_family_buckets (
			id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			app_family_id uuid NOT NULL
			              REFERENCES fused_app_families(app_family_id)
			              ON DELETE CASCADE,
			service_id    uuid REFERENCES fused_workspace_services(service_id) ON DELETE RESTRICT,
			bucket_id     uuid NOT NULL REFERENCES fused_buckets(id) ON DELETE RESTRICT,
			created_at    timestamptz NOT NULL DEFAULT NOW(),
			updated_at    timestamptz NOT NULL DEFAULT NOW(),
			UNIQUE (app_family_id, service_id)
		);`,
		// Postgres treats every NULL as distinct under a plain UNIQUE
		// constraint, so "exactly one default (service_id IS NULL) row per
		// family" requires a partial unique index instead of relying on the
		// UNIQUE(app_family_id, service_id) constraint above.
		// Engines created before per-service bucket overrides existed have
		// app_family_id as the sole primary key and no service_id column;
		// migrate them in place to the shape declared above without losing
		// their existing default-bucket rows. This must run before the
		// partial index below so the service_id column that index filters on
		// exists on pre-override tables.
		`DO $$
		BEGIN
			-- The lock makes the primary-key replacement safe across concurrent Engine startups.
			LOCK TABLE fused_app_family_buckets IN SHARE ROW EXCLUSIVE MODE;
			ALTER TABLE fused_app_family_buckets ADD COLUMN IF NOT EXISTS id uuid DEFAULT gen_random_uuid();
			ALTER TABLE fused_app_family_buckets ADD COLUMN IF NOT EXISTS service_id uuid REFERENCES fused_workspace_services(service_id) ON DELETE RESTRICT;
			UPDATE fused_app_family_buckets SET id = gen_random_uuid() WHERE id IS NULL;
			ALTER TABLE fused_app_family_buckets ALTER COLUMN id SET NOT NULL;
			IF EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conrelid = 'fused_app_family_buckets'::regclass
				  AND contype = 'p'
				  AND conname = 'fused_app_family_buckets_pkey'
				  AND conkey = ARRAY[(
				      SELECT attnum FROM pg_attribute
				      WHERE attrelid = 'fused_app_family_buckets'::regclass AND attname = 'app_family_id'
				  )]
			) THEN
				ALTER TABLE fused_app_family_buckets DROP CONSTRAINT fused_app_family_buckets_pkey;
				ALTER TABLE fused_app_family_buckets ADD CONSTRAINT fused_app_family_buckets_pkey PRIMARY KEY (id);
			END IF;
			ALTER TABLE fused_app_family_buckets DROP CONSTRAINT IF EXISTS uq_fused_app_family_buckets_family_service;
			ALTER TABLE fused_app_family_buckets ADD CONSTRAINT uq_fused_app_family_buckets_family_service UNIQUE (app_family_id, service_id);
		END $$;`,
		// Postgres treats every NULL as distinct under a plain UNIQUE
		// constraint, so "exactly one default (service_id IS NULL) row per
		// family" requires a partial unique index instead of relying on the
		// UNIQUE(app_family_id, service_id) constraint above. It runs after
		// the ALTER migration so pre-override Engines already have service_id.
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_app_family_buckets_default
			ON fused_app_family_buckets(app_family_id)
			WHERE service_id IS NULL;`,

		// Token history is credential-free and outlives the active hash. Activity
		// can therefore explain who issued an expired token without retaining a
		// credential that could ever become executable again.
		`CREATE TABLE IF NOT EXISTS fused_app_token_history (
			id                    uuid PRIMARY KEY,
			app_family_id         uuid NOT NULL
			                      REFERENCES fused_app_families(app_family_id)
			                      ON DELETE CASCADE,
			principal_id          uuid NOT NULL,
			rotated_from_token_id uuid,
			name                  text NOT NULL,
			allow_all             boolean NOT NULL DEFAULT true,
			allowed_operations    text[] NOT NULL DEFAULT '{}',
			binding_mode          text NOT NULL DEFAULT 'dynamic',
			expires_at            timestamptz,
			issued_by_subject_id  uuid,
			issued_by_credential_id uuid,
			status                text NOT NULL DEFAULT 'active',
			terminated_at         timestamptz,
			termination_reason     text,
			terminated_by_subject_id uuid,
			terminated_by_credential_id uuid,
			created_at            timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT chk_fused_app_token_history_allow CHECK (
				(allow_all AND cardinality(allowed_operations) = 0)
				OR (NOT allow_all AND cardinality(allowed_operations) > 0 AND NOT ('*' = ANY(allowed_operations)))
			),
			CONSTRAINT chk_fused_app_token_history_binding_mode
				CHECK (binding_mode IN ('dynamic', 'fixed')),
			CONSTRAINT chk_fused_app_token_history_status
				CHECK (status IN ('active', 'expired', 'revoked')),
			CONSTRAINT chk_fused_app_token_history_terminal CHECK (
				(status = 'active' AND terminated_at IS NULL)
				OR (status <> 'active' AND terminated_at IS NOT NULL)
			),
			CONSTRAINT chk_fused_app_token_history_reason CHECK (
				(status = 'active' AND termination_reason IS NULL)
				OR (status = 'expired' AND termination_reason = 'expired')
				OR (status = 'revoked' AND termination_reason IN ('revoked', 'rotated'))
			)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_app_token_history_family
			ON fused_app_token_history(app_family_id, created_at DESC);`,

		// Family-level execution tokens authorize all active and deprecated
		// versions without duplicating credentials for each immutable app. The
		// active row is disposable: plaintext is one-time output and only the
		// hash remains until expiry or revocation removes it.
		`CREATE TABLE IF NOT EXISTS fused_app_tokens (
			id              uuid PRIMARY KEY,
			app_family_id   uuid NOT NULL
			                REFERENCES fused_app_families(app_family_id)
			                ON DELETE CASCADE,
			principal_id    uuid NOT NULL,
			token_hash      text NOT NULL UNIQUE,
			name            text NOT NULL,
			allow_all       boolean NOT NULL DEFAULT true,
			allowed_operations text[] NOT NULL DEFAULT '{}',
			binding_mode    text NOT NULL DEFAULT 'dynamic',
			expires_at      timestamptz,
			last_used_at    timestamptz,
			created_at      timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT chk_fused_app_tokens_allow CHECK (
				(allow_all AND cardinality(allowed_operations) = 0)
				OR (NOT allow_all AND cardinality(allowed_operations) > 0 AND NOT ('*' = ANY(allowed_operations)))
			),
			CONSTRAINT chk_fused_app_tokens_binding_mode
				CHECK (binding_mode IN ('dynamic', 'fixed')),
			CONSTRAINT fk_fused_app_tokens_history
				FOREIGN KEY (id) REFERENCES fused_app_token_history(id) ON DELETE RESTRICT,
			UNIQUE (app_family_id, name)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_app_tokens_expiry
			ON fused_app_tokens(expires_at, id) WHERE expires_at IS NOT NULL;`,
		// Fixed bindings resolve user-authored selectors once at issue time. The
		// runtime receives only Engine-owned connection identities and deletion
		// of the active token removes the complete executable binding set.
		`CREATE TABLE IF NOT EXISTS fused_app_token_bindings (
			token_id           uuid NOT NULL REFERENCES fused_app_tokens(id) ON DELETE CASCADE,
			service_id         uuid NOT NULL,
			auth_name          text NOT NULL DEFAULT '',
			auth_connection_id uuid NOT NULL REFERENCES fused_auth_connections(id) ON DELETE CASCADE,
			resource_id        uuid REFERENCES fused_connection_resources(id) ON DELETE CASCADE,
			created_at         timestamptz NOT NULL DEFAULT NOW(),
			PRIMARY KEY (token_id, service_id, auth_name)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_app_token_bindings_connection
			ON fused_app_token_bindings(auth_connection_id);`,
		// Idempotency rows bind directly to one immutable app version and never preserve removed artifact identity.
		`CREATE TABLE IF NOT EXISTS fused_engine_idempotency_keys (
			id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			app_id uuid NOT NULL REFERENCES fused_apps(app_id) ON DELETE CASCADE,
			idempotency_key_hash text NOT NULL,
			request_body_hash text,
			environment text,
			response_body bytea,
			response_status integer NOT NULL DEFAULT 200,
			response_media_family text NOT NULL DEFAULT 'unknown',
			created_at timestamptz NOT NULL DEFAULT NOW(),
			expires_at timestamptz NOT NULL,
			CONSTRAINT chk_fused_engine_idempotency_response_media_family CHECK (response_media_family IN ('sse', 'json', 'binary', 'xml', 'text', 'other', 'unknown')),
			UNIQUE(app_id, idempotency_key_hash)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_engine_idempotency_keys_expires
			ON fused_engine_idempotency_keys(expires_at);`,
		// Existing response rows are complete; new reservations share the same unique key and retention path.
		`ALTER TABLE fused_engine_idempotency_keys ADD COLUMN IF NOT EXISTS pending boolean NOT NULL DEFAULT false;`,
		`ALTER TABLE fused_engine_idempotency_keys ADD COLUMN IF NOT EXISTS run_id uuid;`,
		`CREATE INDEX IF NOT EXISTS idx_fused_engine_idempotency_run ON fused_engine_idempotency_keys(run_id) WHERE run_id IS NOT NULL;`,
		// Shared authored keys retain one response while each dependent logical run remains available.
		`CREATE TABLE IF NOT EXISTS fused_engine_idempotency_runs (
          idempotency_id uuid NOT NULL REFERENCES fused_engine_idempotency_keys(id) ON DELETE CASCADE,
          run_id uuid NOT NULL,
          PRIMARY KEY (idempotency_id,run_id)
        );`,
		// MCP sessions are declared after app/token identity so both foreign keys are direct clean-schema constraints.
		`CREATE TABLE IF NOT EXISTS fused_mcp_sessions (
			id uuid PRIMARY KEY,
			app_id uuid NOT NULL REFERENCES fused_apps(app_id) ON DELETE CASCADE,
			app_token_id uuid REFERENCES fused_app_token_history(id) ON DELETE SET NULL,
			principal_id uuid,
			session_id text,
			protocol_version text NOT NULL DEFAULT '2024-11-05',
			started_at timestamp with time zone DEFAULT NOW(),
			ended_at timestamp with time zone,
			last_activity_at timestamp with time zone DEFAULT NOW(),
			end_reason text,
			client_name text NOT NULL DEFAULT '' CHECK (octet_length(client_name) <= 128),
			client_version text NOT NULL DEFAULT '' CHECK (octet_length(client_version) <= 128),
			initial_client_ip inet,
			` + mcpSessionEndReasonConstraint + `
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_mcp_sessions_app_started
			ON fused_mcp_sessions(app_id, started_at DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_mcp_sessions_token_started
			ON fused_mcp_sessions(app_token_id, started_at DESC) WHERE app_token_id IS NOT NULL;`,
		`CREATE INDEX IF NOT EXISTS idx_fused_mcp_sessions_cursor
			ON fused_mcp_sessions(app_id, started_at DESC, id DESC);`,
	}
	// Existing credentials remain private until an administrator explicitly opts in.
	queries = append(queries, `ALTER TABLE fused_workspace_secrets ADD COLUMN IF NOT EXISTS exportable boolean NOT NULL DEFAULT false;`)
	// Operation grants extend core RBAC and app publication tables in the Engine lifecycle.
	queries = append(queries, operationGrantsSchemaQueries()...)
	queries = append(queries, oauthProviderSchemaQueries()...)
	// Phase 4 principal backfill depends on fused_oauth_tokens and fused_app_tokens.oauth_token_id.
	queries = append(queries, phase4PrincipalAndExecutionSchemaQueries()...)
	// Stage 6.2 durable encrypted operation cache and per-scope invalidation generations.
	queries = append(queries, operationCacheSchemaQueries()...)
	queries = append(queries, managedAuthBrokerSchemaQueries()...)
	// Bridge durability shares the Engine schema lifecycle and backup boundary.
	queries = append(queries, bridgeSchemaQueries()...)
	// Agent registry state shares Engine durability without sharing app credentials.
	queries = append(queries, agentSchemaQueries()...)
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
		// Compiler manifests remain byte-exact and runtime codes pin one immutable API app.
		`ALTER TABLE fused_oauth_clients ADD COLUMN IF NOT EXISTS runtime_manifest bytea;`,
		`ALTER TABLE fused_oauth_authorization_codes ADD COLUMN IF NOT EXISTS runtime_grant jsonb;`,
		// Deployment management retains its immutable family ceiling across token rotation.
		`ALTER TABLE fused_oauth_tokens ADD COLUMN IF NOT EXISTS runtime_grant jsonb;`,
		`ALTER TABLE fused_app_tokens ADD COLUMN IF NOT EXISTS runtime_app_id uuid REFERENCES fused_apps(app_id) ON DELETE CASCADE;`,
		`ALTER TABLE fused_app_tokens ADD COLUMN IF NOT EXISTS runtime_client_id uuid REFERENCES fused_oauth_clients(id) ON DELETE CASCADE;`,
		`ALTER TABLE fused_app_tokens ADD COLUMN IF NOT EXISTS runtime_default_bucket_id uuid REFERENCES fused_buckets(id) ON DELETE CASCADE;`,
		// Consent metadata survives rotation without expanding the approved operation set.
		`ALTER TABLE fused_oauth_authorization_codes ADD COLUMN IF NOT EXISTS mcp_grant jsonb;`,
		`ALTER TABLE fused_oauth_tokens ADD COLUMN IF NOT EXISTS mcp_grant jsonb;`,
		// OAuth cleanup must remove the executable projection rather than turn it into a manual token.
		`ALTER TABLE fused_app_tokens ADD COLUMN IF NOT EXISTS oauth_token_id uuid REFERENCES fused_oauth_tokens(id) ON DELETE CASCADE;`,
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

		// Relay state stores only provider proof hashes and receiver authorization; event payloads remain in WEBHOOKS.
		`ALTER TABLE fused_workspace_webhooks ADD COLUMN IF NOT EXISTS relay_config jsonb;`,
		// Managed webhook lifecycle policy, non-secret resolved config, and immutable bucket binding
		// are denormalized onto fused_workspace_webhooks so ingress and workers never resolve by mutable bucket name.
		`ALTER TABLE fused_workspace_webhooks ADD COLUMN IF NOT EXISTS lifecycle_policy jsonb;`,
		`ALTER TABLE fused_workspace_webhooks ADD COLUMN IF NOT EXISTS managed_config jsonb;`,
		`ALTER TABLE fused_workspace_webhooks ADD COLUMN IF NOT EXISTS managed_bucket_id uuid REFERENCES fused_buckets(id) ON DELETE RESTRICT;`,
		// Managed remote webhook subscriptions track per-workspace or per-connection provider registrations,
		// encrypted verification tokens or signing secrets, CAS leases, rotation grace windows, and hydration cursors.
		`CREATE TABLE IF NOT EXISTS fused_webhook_lifecycle_subscriptions (
			id                       uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			webhook_id               uuid REFERENCES fused_workspace_webhooks(id) ON DELETE SET NULL,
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
			-- App-owned useWebhook hook attribution and blocked-cleanup state (nullable for legacy contract subscriptions).
			registering_app_family_id uuid,
			registering_app_id        uuid,
			register_hook_entry_id    text,
			remove_hook_entry_id      text,
			cleanup_blocked_reason    text,
			-- Zero-downtime recreate rotation tracking.
			superseded_by            uuid REFERENCES fused_webhook_lifecycle_subscriptions(id) ON DELETE SET NULL,
			drain_until              timestamptz,
			created_at               timestamptz NOT NULL DEFAULT NOW(),
			updated_at               timestamptz NOT NULL DEFAULT NOW()
		);`,
		// Existing databases created before hydrate_lease_owner was added gain the isolated hydration lease column.
		`ALTER TABLE fused_webhook_lifecycle_subscriptions ADD COLUMN IF NOT EXISTS hydrate_lease_owner text NOT NULL DEFAULT '';`,
		// Existing databases gain app-owned useWebhook hook attribution and blocked-cleanup diagnostics idempotently.
		`ALTER TABLE fused_webhook_lifecycle_subscriptions ADD COLUMN IF NOT EXISTS registering_app_family_id uuid;`,
		`ALTER TABLE fused_webhook_lifecycle_subscriptions ADD COLUMN IF NOT EXISTS registering_app_id uuid;`,
		`ALTER TABLE fused_webhook_lifecycle_subscriptions ADD COLUMN IF NOT EXISTS register_hook_entry_id text;`,
		`ALTER TABLE fused_webhook_lifecycle_subscriptions ADD COLUMN IF NOT EXISTS remove_hook_entry_id text;`,
		`ALTER TABLE fused_webhook_lifecycle_subscriptions ADD COLUMN IF NOT EXISTS cleanup_blocked_reason text;`,
		// Existing databases gain teardown snapshot columns and switch webhook_id to nullable ON DELETE SET NULL
		// so pruning a parent workspace webhook never cascade-deletes active remote subscriptions before unregister.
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
				  AND pg_get_constraintdef(c.oid) NOT LIKE '%ON DELETE SET NULL%'
			) THEN
				ALTER TABLE fused_webhook_lifecycle_subscriptions DROP CONSTRAINT fused_webhook_lifecycle_subscriptions_webhook_id_fkey;
				ALTER TABLE fused_webhook_lifecycle_subscriptions
					ADD CONSTRAINT fused_webhook_lifecycle_subscriptions_webhook_id_fkey
					FOREIGN KEY (webhook_id) REFERENCES fused_workspace_webhooks(id) ON DELETE SET NULL;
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
          registration_id uuid NOT NULL REFERENCES fused_workspace_webhooks(id) ON DELETE CASCADE,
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
          id uuid PRIMARY KEY, registration_id uuid UNIQUE REFERENCES fused_workspace_webhooks(id) ON DELETE SET NULL,
          connection_id uuid REFERENCES fused_auth_connections(id) ON DELETE SET NULL,
          config_hash text NOT NULL, token_hash text NOT NULL,
          subscription_id uuid NOT NULL, broker_url text NOT NULL,
          updated_at timestamptz NOT NULL DEFAULT NOW()
        );`,
		`CREATE TABLE IF NOT EXISTS fused_webhook_relay_receipts (
          registration_id uuid NOT NULL REFERENCES fused_workspace_webhooks(id) ON DELETE CASCADE,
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
// and immutable app-entry audit bindings alongside core RBAC and app tables.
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

		// Immutable audit records binding each published app entry operation to the exact grant authorizing publication.
		`CREATE TABLE IF NOT EXISTS fused_app_entry_grants (
			app_id               uuid NOT NULL REFERENCES fused_apps(app_id) ON DELETE CASCADE,
			entry_id             text NOT NULL CHECK (btrim(entry_id) <> ''),
			operation_id         text NOT NULL CHECK (btrim(operation_id) <> ''),
			service_id           uuid NOT NULL,
			stable_operation_key text NOT NULL CHECK (btrim(stable_operation_key) <> ''),
			grant_source         text NOT NULL CHECK (grant_source IN ('service_consume', 'operation_grant')),
			grant_id             uuid NULL REFERENCES fused_operation_grants(grant_id),
			approval_revision    bigint NOT NULL CHECK (approval_revision > 0),
			manifest_digest      text NOT NULL CHECK (manifest_digest ~ '^sha256:[0-9a-f]{64}$'),
			created_at           timestamptz NOT NULL DEFAULT NOW(),
			PRIMARY KEY (app_id, entry_id, operation_id),
			CONSTRAINT chk_fused_app_entry_grants_source_id
				CHECK ((grant_source = 'operation_grant') = (grant_id IS NOT NULL))
		);`,
		// Partial index supports impact previews for revoked or expiring operation grants.
		`CREATE INDEX IF NOT EXISTS idx_fused_app_entry_grants_grant_id
		ON fused_app_entry_grants (grant_id)
		WHERE grant_id IS NOT NULL;`,
	}
}

// phase4PrincipalAndExecutionSchemaQueries converges caller principal identity across token,
// session, and result tables and declares the durable Phase 4 request, read-handle, and step tables.
func phase4PrincipalAndExecutionSchemaQueries() []string {
	return []string{
		// Nullable principal columns keep historical MCP sessions readable on existing databases.
		`ALTER TABLE fused_mcp_sessions ADD COLUMN IF NOT EXISTS principal_id uuid;`,
		// Backfill token principals idempotently under table locks so concurrent startups cannot race.
		`DO $$
		BEGIN
			-- Serialize column addition, principal backfill, and constraint replacement across Engine startups.
			LOCK TABLE fused_app_token_history IN SHARE ROW EXCLUSIVE MODE;
			LOCK TABLE fused_app_tokens IN SHARE ROW EXCLUSIVE MODE;
			ALTER TABLE fused_app_token_history ADD COLUMN IF NOT EXISTS principal_id uuid;
			ALTER TABLE fused_app_token_history ADD COLUMN IF NOT EXISTS rotated_from_token_id uuid;
			ALTER TABLE fused_app_tokens ADD COLUMN IF NOT EXISTS principal_id uuid;
			-- OAuth-backed tokens share their refresh family as one stable caller principal across refreshes.
			UPDATE fused_app_tokens active
			SET principal_id = oauth.token_family_id
			FROM fused_oauth_tokens oauth
			WHERE active.oauth_token_id IS NOT NULL
			  AND active.oauth_token_id = oauth.id
			  AND active.principal_id IS NULL;
			-- Every non-OAuth active token receives its own distinct principal (never collapsed by name).
			UPDATE fused_app_tokens
			SET principal_id = id
			WHERE principal_id IS NULL;
			-- Copy resolved principals from active rows into durable token history first.
			UPDATE fused_app_token_history history
			SET principal_id = active.principal_id
			FROM fused_app_tokens active
			WHERE history.id = active.id
			  AND history.principal_id IS NULL;
			-- Historical OAuth tokens whose active row was rotated or expired still share their token_family_id.
			UPDATE fused_app_token_history history
			SET principal_id = oauth.token_family_id
			FROM fused_oauth_tokens oauth
			WHERE history.id = oauth.id
			  AND history.principal_id IS NULL;
			-- Every remaining historical token receives its own distinct principal (never collapsed by name).
			UPDATE fused_app_token_history
			SET principal_id = id
			WHERE principal_id IS NULL;
			ALTER TABLE fused_app_token_history ALTER COLUMN principal_id SET NOT NULL;
			ALTER TABLE fused_app_tokens ALTER COLUMN principal_id SET NOT NULL;
			-- Allow 'rotated' as a revocation termination reason on existing databases.
			IF EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'chk_fused_app_token_history_reason'
				  AND conrelid = 'fused_app_token_history'::regclass
				  AND pg_get_constraintdef(oid) NOT LIKE '%rotated%'
			) THEN
				ALTER TABLE fused_app_token_history DROP CONSTRAINT chk_fused_app_token_history_reason;
				ALTER TABLE fused_app_token_history ADD CONSTRAINT chk_fused_app_token_history_reason CHECK (
					(status = 'active' AND termination_reason IS NULL)
					OR (status = 'expired' AND termination_reason = 'expired')
					OR (status = 'revoked' AND termination_reason IN ('revoked', 'rotated'))
				);
			END IF;
		END $$;`,
		// Index supports principal-scoped token lookups within an app family after backfill guarantees the column exists.
		`CREATE INDEX IF NOT EXISTS idx_fused_app_tokens_principal
			ON fused_app_tokens(app_family_id, principal_id);`,

		// Durable app request records preserve idempotency and reconciliation evidence across app deactivation.
		// Deliberately carries no ON DELETE CASCADE to fused_apps or fused_unified_app_results.
		`CREATE TABLE IF NOT EXISTS fused_app_requests (
			id                       uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			account_id               uuid NOT NULL,
			app_family_id            uuid NOT NULL,
			public_operation         text NOT NULL CHECK (octet_length(public_operation) BETWEEN 1 AND 512),
			caller_principal_id      uuid NOT NULL,
			idempotency_key_hash     text NOT NULL CHECK (idempotency_key_hash ~ '^[0-9a-f]{64}$'),
			request_fingerprint      text NOT NULL CHECK (request_fingerprint ~ '^[0-9a-f]{64}$'),
			original_app_id          uuid NOT NULL,
			original_app_version     text NOT NULL,
			original_entry_id        text NOT NULL,
			original_schema_digest   text NOT NULL,
			auth_scope_json          jsonb NOT NULL,
			execution_kind           text NOT NULL CHECK (execution_kind IN ('function','native')),
			execution_id             uuid,
			status                   text NOT NULL CHECK (status IN ('queued','running','succeeded','failed','unresolved','reconciled')),
			response_status          int,
			response_body            jsonb,
			error_code               text NOT NULL DEFAULT '',
			error_message            text NOT NULL DEFAULT '',
			reconciled_by_subject_id uuid,
			reconciled_at            timestamptz,
			reconciliation_audit_id  uuid,
			reconciliation_note      text,
			created_at               timestamptz NOT NULL DEFAULT NOW(),
			updated_at               timestamptz NOT NULL DEFAULT NOW(),
			completed_at             timestamptz,
			expires_at               timestamptz,
			CONSTRAINT chk_fused_app_requests_expiry CHECK (
				(status IN ('queued','running','unresolved') AND expires_at IS NULL)
				OR (status IN ('succeeded','failed','reconciled'))
			)
		);`,
		// Idempotency uniqueness is scoped strictly to account, family, public operation, caller principal, and key hash.
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_app_requests_identity
			ON fused_app_requests(account_id, app_family_id, public_operation, caller_principal_id, idempotency_key_hash);`,
		// Partial expiry index lets retention sweep only terminal records with an explicit expiration timestamp.
		`CREATE INDEX IF NOT EXISTS idx_fused_app_requests_expiry
			ON fused_app_requests(expires_at, id)
			WHERE expires_at IS NOT NULL AND status IN ('succeeded','failed','reconciled');`,
		// Partial execution index maps async/native execution receipts back to their originating request record.
		`CREATE INDEX IF NOT EXISTS idx_fused_app_requests_execution
			ON fused_app_requests(execution_id)
			WHERE execution_id IS NOT NULL;`,

		// Execution read handles bind opaque read capabilities strictly to one execution and caller principal.
		`CREATE TABLE IF NOT EXISTS fused_execution_read_handles (
			id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			account_id          uuid NOT NULL,
			app_family_id       uuid NOT NULL,
			execution_id        uuid NOT NULL REFERENCES fused_unified_app_results(id) ON DELETE CASCADE,
			caller_principal_id uuid NOT NULL,
			handle_hash         text NOT NULL UNIQUE CHECK (handle_hash ~ '^[0-9a-f]{64}$'),
			created_at          timestamptz NOT NULL DEFAULT NOW(),
			expires_at          timestamptz NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_execution_read_handles_lookup
			ON fused_execution_read_handles(account_id, app_family_id, execution_id, caller_principal_id);`,
		`CREATE INDEX IF NOT EXISTS idx_fused_execution_read_handles_expiry
			ON fused_execution_read_handles(expires_at);`,

		// Durable per-step outbound call journal survives app deactivation and worker crashes.
		// Deliberately carries no ON DELETE CASCADE to fused_apps.
		`CREATE TABLE IF NOT EXISTS fused_unified_app_steps (
			app_id                   uuid NOT NULL,
			run_id                   uuid NOT NULL,
			entry_id                 text NOT NULL,
			call_ordinal             integer NOT NULL CHECK (call_ordinal >= 0),
			account_id               uuid NOT NULL,
			caller_principal_id      uuid NOT NULL,
			app_token_id             uuid,
			service_id               uuid NOT NULL,
			service_version_id       uuid NOT NULL,
			endpoint_id              uuid NOT NULL,
			request_fingerprint      text NOT NULL CHECK (request_fingerprint ~ '^[0-9a-f]{64}$'),
			provider_idempotency_key text,
			status                   text NOT NULL CHECK (status IN ('pending','succeeded','failed','unresolved')),
			attempt                  integer NOT NULL DEFAULT 1 CHECK (attempt >= 1),
			response_status          int,
			media_family             text NOT NULL DEFAULT '',
			encrypted_dek            bytea,
			encrypted_response       bytea,
			error_code               text NOT NULL DEFAULT '',
			error_message            text NOT NULL DEFAULT '',
			created_at               timestamptz NOT NULL DEFAULT NOW(),
			completed_at             timestamptz,
			PRIMARY KEY (app_id, run_id, entry_id, call_ordinal)
		);`,
		// Partial index isolates unresolved steps for operator reconciliation without scanning historical successes.
		`CREATE INDEX IF NOT EXISTS idx_fused_unified_app_steps_unresolved
			ON fused_unified_app_steps(app_id, status)
			WHERE status = 'unresolved';`,
	}
}

// operationCacheSchemaQueries declares the encrypted cross-replica operation cache
// and its authoritative monotonic generation table for clearedBy write invalidation.
func operationCacheSchemaQueries() []string {
	return []string{
		// Encrypted cache entries hold finite read responses keyed by a SHA-256 digest of
		// the full tenant, app, endpoint, contract, policy, credential-revision, and input scope.
		`CREATE TABLE IF NOT EXISTS fused_operation_cache (
			cache_key_digest     text PRIMARY KEY,
			account_id           uuid NOT NULL,
			app_family_id        uuid NOT NULL,
			app_id               uuid NOT NULL,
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
		// Reconcile pre-existing Stage 6.2 tables with the paired lease CHECK constraint and composite expiry index.
		`DO $$
		BEGIN
			IF NOT EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'chk_fused_operation_cache_lease'
				  AND conrelid = 'fused_operation_cache'::regclass
			) THEN
				ALTER TABLE fused_operation_cache
					ADD CONSTRAINT chk_fused_operation_cache_lease
					CHECK ((refresh_lease_owner IS NULL) = (refresh_lease_until IS NULL));
			END IF;
			IF EXISTS (
				SELECT 1 FROM pg_indexes
				WHERE schemaname = current_schema()
				  AND indexname = 'idx_fused_operation_cache_stale_until'
				  AND indexdef NOT LIKE '%(stale_until, cache_key_digest)%'
			) THEN
				DROP INDEX idx_fused_operation_cache_stale_until;
				CREATE INDEX idx_fused_operation_cache_stale_until
					ON fused_operation_cache(stale_until, cache_key_digest);
			END IF;
		END $$;`,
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
