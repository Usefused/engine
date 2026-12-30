package db

// executionGrantSchemaQueries declares Engine Ed25519 signing keys, trusted OIDC
// providers, Execution Grants, OIDC trust bindings, staged widening change requests,
// per-service team approvals, bounded revoked JTI entries, and Grant links on existing tables.
func executionGrantSchemaQueries() []string {
	return []string{
		// 1. Engine-owned Ed25519 JWT signing keys (private seed envelope-encrypted via FUSED_ENCRYPTION_KEY).
		`CREATE TABLE IF NOT EXISTS fused_signing_keys (
			kid                   text PRIMARY KEY,
			algorithm             text NOT NULL DEFAULT 'EdDSA' CHECK (algorithm = 'EdDSA'),
			public_key_jwk        jsonb NOT NULL CHECK (jsonb_typeof(public_key_jwk) = 'object'),
			encrypted_dek         text NOT NULL,
			encrypted_private_key text NOT NULL,
			status                text NOT NULL DEFAULT 'active'
			                      CHECK (status IN ('active', 'retiring', 'retired', 'revoked')),
			activated_at          timestamptz NOT NULL DEFAULT NOW(),
			retire_at             timestamptz,
			expires_at            timestamptz,
			created_at            timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT chk_fused_signing_keys_kid CHECK (kid ~ '^fk_[a-zA-Z0-9_-]{8,64}$')
		);`,
		// Guarantee at most one active signing key at any instant across multi-replica Engine boots.
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_signing_keys_single_active
			ON fused_signing_keys((1)) WHERE status = 'active';`,

		// 2. Trusted external OIDC providers for workload assertions and/or end-user actor assertions.
		`CREATE TABLE IF NOT EXISTS fused_oidc_providers (
			id                    uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			name                  text NOT NULL UNIQUE,
			issuer                text NOT NULL UNIQUE,
			jwks_uri              text NOT NULL DEFAULT '',
			discovery_uri         text NOT NULL DEFAULT '',
			usage                 text NOT NULL DEFAULT 'workload'
			                      CHECK (usage IN ('workload', 'actor', 'both')),
			expected_audience     text NOT NULL,
			allowed_algs          text[] NOT NULL DEFAULT '{RS256,ES256,EdDSA}',
			network_policy        text NOT NULL DEFAULT 'public_only'
			                      CHECK (network_policy IN ('public_only', 'pinned_ca_private', 'static_jwks')),
			ca_bundle_pem         text NOT NULL DEFAULT '',
			static_jwks           jsonb,
			max_clock_skew_sec    integer NOT NULL DEFAULT 30 CHECK (max_clock_skew_sec BETWEEN 0 AND 60),
			jwks_cache_ttl_sec    integer NOT NULL DEFAULT 900 CHECK (jwks_cache_ttl_sec BETWEEN 60 AND 86400),
			max_assertion_ttl_sec integer NOT NULL DEFAULT 86400 CHECK (max_assertion_ttl_sec BETWEEN 60 AND 86400),
			enabled               boolean NOT NULL DEFAULT true,
			created_by_subject    uuid REFERENCES fused_subjects(id) ON DELETE SET NULL,
			created_at            timestamptz NOT NULL DEFAULT NOW(),
			updated_at            timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT chk_oidc_providers_non_empty
				CHECK (btrim(name) <> '' AND btrim(issuer) <> '' AND btrim(expected_audience) <> ''),
			-- Strictly forbid symmetric HMAC and alg=none at the schema layer.
			CONSTRAINT chk_oidc_providers_asymmetric_algs
				CHECK (
					cardinality(allowed_algs) > 0
					AND allowed_algs <@ ARRAY['RS256','RS384','RS512','PS256','PS384','PS512','ES256','ES384','ES512','EdDSA']::text[]
				),
			CONSTRAINT chk_oidc_providers_network_requirements
				CHECK (
					(network_policy = 'static_jwks' AND static_jwks IS NOT NULL AND jsonb_typeof(static_jwks) = 'object') OR
					(network_policy = 'pinned_ca_private' AND btrim(ca_bundle_pem) <> '' AND btrim(jwks_uri) <> '') OR
					(network_policy = 'public_only' AND btrim(jwks_uri) <> '')
				)
		);`,

		// 3. Service team ownership & approval policy columns on fused_workspace_services (idempotent with service approvals).
		`ALTER TABLE fused_workspace_services
			ADD COLUMN IF NOT EXISTS owner_team_id uuid REFERENCES fused_teams(id) ON DELETE RESTRICT;`,
		`ALTER TABLE fused_workspace_services
			ADD COLUMN IF NOT EXISTS access_policy text NOT NULL DEFAULT 'open'
			CHECK (access_policy IN ('open', 'team_approval_required'));`,

		// 4. Execution Grants hold reviewed, team-approved, secret-free authority with a durable principal_id and monotonic grant_rev.
		`CREATE TABLE IF NOT EXISTS fused_execution_grants (
			id                     uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			name                   text NOT NULL UNIQUE,
			principal_id           uuid NOT NULL UNIQUE DEFAULT gen_random_uuid(),
			grant_rev              bigint NOT NULL DEFAULT 1 CHECK (grant_rev >= 1),
			owner_subject_id       uuid REFERENCES fused_subjects(id) ON DELETE RESTRICT,
			owner_team_id          uuid REFERENCES fused_teams(id) ON DELETE RESTRICT,
			default_bucket_id      uuid REFERENCES fused_buckets(id) ON DELETE RESTRICT,
			service_buckets        jsonb NOT NULL DEFAULT '{}'::jsonb,
			webhook_buckets        jsonb NOT NULL DEFAULT '{}'::jsonb,
			allowed_operations     text[] NOT NULL DEFAULT '{}',
			version_pins           jsonb NOT NULL DEFAULT '{}'::jsonb,
			allowed_events         text[] NOT NULL DEFAULT '{}',
			allowed_transports     text[] NOT NULL DEFAULT '{runtime,mcp}',
			binding_mode           text NOT NULL DEFAULT 'dynamic'
			                       CHECK (binding_mode IN ('dynamic', 'fixed')),
			actor_mode             text NOT NULL DEFAULT 'none'
			                       CHECK (actor_mode IN ('none', 'optional', 'required')),
			default_ttl_sec        integer NOT NULL DEFAULT 600 CHECK (default_ttl_sec BETWEEN 60 AND 3600),
			max_ttl_sec            integer NOT NULL DEFAULT 900 CHECK (max_ttl_sec BETWEEN 60 AND 3600),
			cap_ttl_to_subject_exp boolean NOT NULL DEFAULT true,
			allow_static_tokens    boolean NOT NULL DEFAULT false,
			allow_developer_mint   boolean NOT NULL DEFAULT false,
			can_delegate           boolean NOT NULL DEFAULT false,
			max_child_ttl_sec      integer CHECK (max_child_ttl_sec IS NULL OR max_child_ttl_sec > 0),
			rate_limit_rpm         integer CHECK (rate_limit_rpm IS NULL OR rate_limit_rpm > 0),
			concurrency_limit      integer CHECK (concurrency_limit IS NULL OR concurrency_limit > 0),
			approval_status        text NOT NULL DEFAULT 'approved'
			                       CHECK (approval_status IN ('pending_approval', 'approved', 'rejected', 'revoked')),
			scope_digest           text NOT NULL CHECK (scope_digest ~ '^[0-9a-f]{64}$'),
			revoked_at             timestamptz,
			revoked_by_subject     uuid REFERENCES fused_subjects(id) ON DELETE SET NULL,
			created_at             timestamptz NOT NULL DEFAULT NOW(),
			updated_at             timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT chk_execution_grants_name_non_empty CHECK (btrim(name) <> ''),
			CONSTRAINT chk_execution_grants_non_empty
				CHECK (cardinality(allowed_operations) > 0 OR cardinality(allowed_events) > 0),
			CONSTRAINT chk_execution_grants_ttl_bounds
				CHECK (default_ttl_sec <= max_ttl_sec AND (max_child_ttl_sec IS NULL OR max_child_ttl_sec <= max_ttl_sec)),
			CONSTRAINT chk_execution_grants_revocation_state
				CHECK ((revoked_at IS NULL) OR (approval_status = 'revoked'))
		);`,
		// Partial index speeds pending, rejected, and revoked Grant queries without indexing approved Grants.
		`CREATE INDEX IF NOT EXISTS idx_fused_execution_grants_approval_status
			ON fused_execution_grants(approval_status) WHERE approval_status <> 'approved';`,

		// 5. Optional fixed connection pins on binding_mode='fixed' Grants.
		`CREATE TABLE IF NOT EXISTS fused_grant_fixed_bindings (
			grant_id           uuid NOT NULL REFERENCES fused_execution_grants(id) ON DELETE CASCADE,
			service_id         uuid NOT NULL,
			auth_name          text NOT NULL DEFAULT '',
			auth_connection_id uuid NOT NULL REFERENCES fused_auth_connections(id) ON DELETE CASCADE,
			resource_id        uuid REFERENCES fused_connection_resources(id) ON DELETE CASCADE,
			created_at         timestamptz NOT NULL DEFAULT NOW(),
			PRIMARY KEY (grant_id, service_id, auth_name)
		);`,

		// 6. OIDC Workload Trust Bindings mapping an approved Grant to an OIDC Provider and strict claim predicates.
		`CREATE TABLE IF NOT EXISTS fused_grant_oidc_bindings (
			id                       uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			grant_id                 uuid NOT NULL REFERENCES fused_execution_grants(id) ON DELETE CASCADE,
			oidc_provider_id         uuid NOT NULL REFERENCES fused_oidc_providers(id) ON DELETE RESTRICT,
			name                     text NOT NULL,
			claim_rules              jsonb NOT NULL
			                         CHECK (jsonb_typeof(claim_rules) = 'array' AND jsonb_array_length(claim_rules) BETWEEN 1 AND 32),
			actor_provider_id        uuid REFERENCES fused_oidc_providers(id) ON DELETE RESTRICT,
			actor_expected_audience  text NOT NULL DEFAULT '',
			actor_claim_rules        jsonb NOT NULL DEFAULT '[]'::jsonb
			                         CHECK (jsonb_typeof(actor_claim_rules) = 'array' AND jsonb_array_length(actor_claim_rules) <= 32),
			actor_end_user_ref_claim text NOT NULL DEFAULT 'sub' CHECK (btrim(actor_end_user_ref_claim) <> ''),
			max_ttl_override_sec     integer CHECK (max_ttl_override_sec IS NULL OR max_ttl_override_sec BETWEEN 60 AND 3600),
			enabled                  boolean NOT NULL DEFAULT true,
			created_by_subject       uuid REFERENCES fused_subjects(id) ON DELETE SET NULL,
			created_at               timestamptz NOT NULL DEFAULT NOW(),
			updated_at               timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT uq_grant_oidc_bindings_name UNIQUE (grant_id, name)
		);`,
		// Partial index accelerates runtime token exchange lookup across enabled bindings for one Grant.
		`CREATE INDEX IF NOT EXISTS idx_fused_grant_oidc_bindings_lookup
			ON fused_grant_oidc_bindings(grant_id, oidc_provider_id) WHERE enabled;`,

		// 7. Staged widening change requests enable zero-downtime approvals for live Grants.
		`CREATE TABLE IF NOT EXISTS fused_grant_change_requests (
			id                    uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			grant_id              uuid NOT NULL REFERENCES fused_execution_grants(id) ON DELETE CASCADE,
			base_grant_rev        bigint NOT NULL,
			proposed_spec         jsonb NOT NULL CHECK (jsonb_typeof(proposed_spec) = 'object'),
			proposed_scope_digest text NOT NULL CHECK (proposed_scope_digest ~ '^[0-9a-f]{64}$'),
			status                text NOT NULL DEFAULT 'pending'
			                      CHECK (status IN ('pending', 'applied', 'rejected', 'superseded')),
			requested_by_subject  uuid REFERENCES fused_subjects(id) ON DELETE SET NULL,
			created_at            timestamptz NOT NULL DEFAULT NOW(),
			resolved_at           timestamptz
		);`,
		// Enforce at most one pending staged widening request per Grant to keep approval reviews unambiguous.
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_fused_grant_change_requests_one_pending
			ON fused_grant_change_requests(grant_id) WHERE status = 'pending';`,

		// 8. Per-service and per-app team approval records for locked workspace services and team-owned Capability Apps.
		`CREATE TABLE IF NOT EXISTS fused_grant_service_approvals (
			id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			grant_id            uuid NOT NULL REFERENCES fused_execution_grants(id) ON DELETE CASCADE,
			change_request_id   uuid REFERENCES fused_grant_change_requests(id) ON DELETE CASCADE,
			service_id          uuid REFERENCES fused_workspace_services(service_id) ON DELETE CASCADE,
			app_family_id       uuid REFERENCES fused_app_families(app_family_id) ON DELETE CASCADE,
			approving_team_id   uuid NOT NULL REFERENCES fused_teams(id) ON DELETE RESTRICT,
			scope_digest        text NOT NULL CHECK (scope_digest ~ '^[0-9a-f]{64}$'),
			status              text NOT NULL DEFAULT 'pending'
			                    CHECK (status IN ('pending', 'approved', 'rejected', 'revoked')),
			decided_by_subject  uuid REFERENCES fused_subjects(id) ON DELETE SET NULL,
			decision_reason     text NOT NULL DEFAULT '',
			decided_at          timestamptz,
			created_at          timestamptz NOT NULL DEFAULT NOW(),
			CONSTRAINT chk_grant_approval_target CHECK ((service_id IS NOT NULL) <> (app_family_id IS NOT NULL))
		);`,
		// Idempotently upgrade existing fused_grant_service_approvals tables to admit team-owned Capability App approvals.
		`ALTER TABLE fused_grant_service_approvals
			ALTER COLUMN service_id DROP NOT NULL;`,
		`ALTER TABLE fused_grant_service_approvals
			ADD COLUMN IF NOT EXISTS app_family_id uuid REFERENCES fused_app_families(app_family_id) ON DELETE CASCADE;`,
		`ALTER TABLE fused_grant_service_approvals DROP CONSTRAINT IF EXISTS chk_grant_approval_target;
		ALTER TABLE fused_grant_service_approvals ADD CONSTRAINT chk_grant_approval_target
			CHECK ((service_id IS NOT NULL) <> (app_family_id IS NOT NULL));`,
		// Enforce one live approval row per (grant, service) outside staged change requests.
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_grant_service_approvals_live
			ON fused_grant_service_approvals(grant_id, service_id) WHERE change_request_id IS NULL AND service_id IS NOT NULL;`,
		// Enforce one approval row per (change_request, service) inside a staged widening request.
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_grant_service_approvals_change
			ON fused_grant_service_approvals(change_request_id, service_id) WHERE change_request_id IS NOT NULL AND service_id IS NOT NULL;`,
		// Enforce one live approval row per (grant, app_family) outside staged change requests.
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_grant_app_approvals_live
			ON fused_grant_service_approvals(grant_id, app_family_id) WHERE change_request_id IS NULL AND app_family_id IS NOT NULL;`,
		// Enforce one approval row per (change_request, app_family) inside a staged widening request.
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_grant_app_approvals_change
			ON fused_grant_service_approvals(change_request_id, app_family_id) WHERE change_request_id IS NOT NULL AND app_family_id IS NOT NULL;`,
		// Partial index supports fast team approval inbox queries and team-archival blocker counts.
		`CREATE INDEX IF NOT EXISTS idx_grant_service_approvals_team_pending
			ON fused_grant_service_approvals(approving_team_id, created_at DESC) WHERE status = 'pending';`,

		// 9. Short-lived bounded denylist for individual minted JWT (jti) kills (auto-pruned after expires_at).
		`CREATE TABLE IF NOT EXISTS fused_revoked_tokens (
			jti                uuid PRIMARY KEY,
			grant_id           uuid NOT NULL REFERENCES fused_execution_grants(id) ON DELETE CASCADE,
			parent_token_id    uuid,
			revoked_by_subject uuid REFERENCES fused_subjects(id) ON DELETE SET NULL,
			revoked_at         timestamptz NOT NULL DEFAULT NOW(),
			expires_at         timestamptz NOT NULL
		);`,
		// Expiry index keeps periodic pruning of expired JTI tombstones O(expired).
		`CREATE INDEX IF NOT EXISTS idx_fused_revoked_tokens_expires
			ON fused_revoked_tokens(expires_at);`,

		// 10. Link static execution tokens (with revision fencing), triggers, and execution requests cleanly to Execution Grants.
		`ALTER TABLE fused_execution_tokens
			ADD COLUMN IF NOT EXISTS grant_id uuid REFERENCES fused_execution_grants(id) ON DELETE RESTRICT;`,
		`ALTER TABLE fused_execution_tokens
			ADD COLUMN IF NOT EXISTS grant_rev bigint;`,
		`ALTER TABLE fused_triggers
			ADD COLUMN IF NOT EXISTS grant_id uuid REFERENCES fused_execution_grants(id) ON DELETE RESTRICT;`,
		`ALTER TABLE fused_execution_requests
			ADD COLUMN IF NOT EXISTS grant_id uuid;`,
	}
}
