package db

// executionTokenSchemaQueries declares the workspace-level Token Policy,
// Execution Token, depth-1 delegation, and fixed end-user binding tables.
func executionTokenSchemaQueries() []string {
	return []string{
		// Named Token Policies separate reviewed capability allowlists and bucket
		// assignments from individual rotatable runtime credentials.
		`CREATE TABLE IF NOT EXISTS fused_token_policies (
			id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			name               text NOT NULL UNIQUE,
			owner_subject_id   uuid REFERENCES fused_subjects(id) ON DELETE RESTRICT,
			owner_team_id      uuid REFERENCES fused_teams(id) ON DELETE RESTRICT,
			default_bucket_id  uuid REFERENCES fused_buckets(id) ON DELETE RESTRICT,
			service_buckets    jsonb NOT NULL DEFAULT '{}'::jsonb,
			webhook_buckets    jsonb NOT NULL DEFAULT '{}'::jsonb,
			allowed_operations text[] NOT NULL DEFAULT '{}',
			version_pins       jsonb NOT NULL DEFAULT '{}'::jsonb,
			allowed_events     text[] NOT NULL DEFAULT '{}',
			allowed_transports text[] NOT NULL DEFAULT '{runtime,mcp}',
			can_delegate       boolean NOT NULL DEFAULT false,
			max_child_ttl_sec  integer CHECK (max_child_ttl_sec IS NULL OR max_child_ttl_sec > 0),
			rate_limit_rpm     integer CHECK (rate_limit_rpm IS NULL OR rate_limit_rpm > 0),
			concurrency_limit  integer CHECK (concurrency_limit IS NULL OR concurrency_limit > 0),
			created_at         timestamptz NOT NULL DEFAULT NOW(),
			updated_at         timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT chk_token_policies_name_non_empty
				CHECK (btrim(name) <> ''),
			CONSTRAINT chk_token_policies_non_empty
				CHECK (cardinality(allowed_operations) > 0 OR cardinality(allowed_events) > 0)
		);`,

		// Execution Tokens are workspace-scoped runtime credentials carrying only
		// a SHA-256 verifier hash, bucket bindings, flat-catalog grants, and a
		// database-enforced depth-1 delegation ceiling.
		`CREATE TABLE IF NOT EXISTS fused_execution_tokens (
			id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			token_hash         text NOT NULL UNIQUE,
			name               text NOT NULL,
			policy_id          uuid REFERENCES fused_token_policies(id) ON DELETE SET NULL,
			parent_token_id    uuid REFERENCES fused_execution_tokens(id) ON DELETE RESTRICT,
			principal_id       uuid NOT NULL,
			default_bucket_id  uuid REFERENCES fused_buckets(id) ON DELETE RESTRICT,
			service_buckets    jsonb NOT NULL DEFAULT '{}'::jsonb,
			webhook_buckets    jsonb NOT NULL DEFAULT '{}'::jsonb,
			allowed_operations text[] NOT NULL DEFAULT '{}',
			version_pins       jsonb NOT NULL DEFAULT '{}'::jsonb,
			allowed_events     text[] NOT NULL DEFAULT '{}',
			allowed_transports text[] NOT NULL DEFAULT '{runtime,mcp}',
			binding_mode       text NOT NULL DEFAULT 'dynamic'
			                   CHECK (binding_mode IN ('dynamic', 'fixed')),
			verified_actor_fingerprint text NOT NULL DEFAULT '',
			can_delegate       boolean NOT NULL DEFAULT false,
			max_child_ttl_sec  integer CHECK (max_child_ttl_sec IS NULL OR max_child_ttl_sec > 0),
			rate_limit_rpm     integer CHECK (rate_limit_rpm IS NULL OR rate_limit_rpm > 0),
			concurrency_limit  integer CHECK (concurrency_limit IS NULL OR concurrency_limit > 0),
			issued_by_subject  uuid REFERENCES fused_subjects(id) ON DELETE SET NULL,
			expires_at         timestamptz,
			revoked_at         timestamptz,
			last_used_at       timestamptz,
			created_at         timestamptz NOT NULL DEFAULT NOW(),
			-- Hard depth-1 invariant: substitute tokens can never delegate further.
			CONSTRAINT chk_execution_tokens_depth_one
				CHECK (parent_token_id IS NULL OR NOT can_delegate),
			-- Require at least one operation or event grant so empty dead tokens are rejected.
			CONSTRAINT chk_execution_tokens_non_empty
				CHECK (cardinality(allowed_operations) > 0 OR cardinality(allowed_events) > 0)
		);`,
		// Index substitute tokens by parent so cascading revocation updates and lineage queries stay O(children).
		`CREATE INDEX IF NOT EXISTS idx_fused_execution_tokens_parent
			ON fused_execution_tokens(parent_token_id) WHERE parent_token_id IS NOT NULL;`,
		// Partial expiry index keeps bounded cleanup and expiry lookups off non-expiring credentials.
		`CREATE INDEX IF NOT EXISTS idx_fused_execution_tokens_expiry
			ON fused_execution_tokens(expires_at, id) WHERE expires_at IS NOT NULL;`,
		// Ensure verified actor isolation fingerprints exist on upgraded databases for OIDC actor-bound opaque tokens.
		`ALTER TABLE fused_execution_tokens
			ADD COLUMN IF NOT EXISTS verified_actor_fingerprint text NOT NULL DEFAULT '';`,

		// Fixed end-user bindings pin a token to exact OAuth/OIDC connections and
		// optional active provider resources without storing credential material.
		`CREATE TABLE IF NOT EXISTS fused_execution_token_bindings (
			token_id           uuid NOT NULL REFERENCES fused_execution_tokens(id) ON DELETE CASCADE,
			service_id         uuid NOT NULL,
			auth_name          text NOT NULL DEFAULT '',
			auth_connection_id uuid NOT NULL REFERENCES fused_auth_connections(id) ON DELETE CASCADE,
			resource_id        uuid REFERENCES fused_connection_resources(id) ON DELETE CASCADE,
			created_at         timestamptz NOT NULL DEFAULT NOW(),
			PRIMARY KEY (token_id, service_id, auth_name)
		);`,
		// Reverse index supports fast connection-disconnect inspection and cascading cleanup.
		`CREATE INDEX IF NOT EXISTS idx_fused_execution_token_bindings_connection
			ON fused_execution_token_bindings(auth_connection_id);`,
	}
}
