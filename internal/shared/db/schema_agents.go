package db

// agentSchemaQueries keeps registrations, credentials, directed grants, and task ownership durable across replicas.
func agentSchemaQueries() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS fused_registered_agents (
		 id uuid PRIMARY KEY, account_id uuid NOT NULL, name text NOT NULL, environment text NOT NULL,
		 revision bigint NOT NULL CHECK(revision > 0), status text NOT NULL CHECK(status IN ('active','disabled')),
		 binding_hash text NOT NULL, document jsonb NOT NULL, card_source bytea NOT NULL,
		 UNIQUE(account_id,id), UNIQUE(account_id,name,environment));`,
		`CREATE TABLE IF NOT EXISTS fused_agent_revisions (
		 account_id uuid NOT NULL, agent_id uuid NOT NULL, revision bigint NOT NULL, document jsonb NOT NULL,
		 card_source bytea NOT NULL, actor_id uuid NOT NULL, created_at timestamptz NOT NULL DEFAULT now(),
		 PRIMARY KEY(agent_id,revision), FOREIGN KEY(account_id,agent_id) REFERENCES fused_registered_agents(account_id,id));`,
		`CREATE TABLE IF NOT EXISTS fused_agent_tokens (
		 id uuid PRIMARY KEY, account_id uuid NOT NULL, agent_id uuid NOT NULL, name text NOT NULL,
		 token_hash text NOT NULL UNIQUE, expires_at timestamptz NOT NULL, revoked_at timestamptz,
		 FOREIGN KEY(account_id,agent_id) REFERENCES fused_registered_agents(account_id,id));`,
		`CREATE TABLE IF NOT EXISTS fused_agent_grants (
		 account_id uuid NOT NULL, caller_kind text NOT NULL CHECK(caller_kind IN ('agent','app')),
		 caller_id uuid NOT NULL, target_id uuid NOT NULL, active boolean NOT NULL,
		 revision bigint NOT NULL DEFAULT 1, actor_id uuid NOT NULL, updated_at timestamptz NOT NULL DEFAULT now(),
		 PRIMARY KEY(account_id,caller_kind,caller_id,target_id),
		 FOREIGN KEY(account_id,target_id) REFERENCES fused_registered_agents(account_id,id));`,
		`CREATE TABLE IF NOT EXISTS fused_agent_objects (
		 account_id uuid NOT NULL, caller_kind text NOT NULL CHECK(caller_kind IN ('agent','app')),
		 caller_id uuid NOT NULL, app_id uuid NOT NULL, target_id uuid NOT NULL,
		 binding_hash text NOT NULL, kind text NOT NULL CHECK(kind IN ('task','context')),
		 local_id text NOT NULL UNIQUE, remote_id text NOT NULL,
		 PRIMARY KEY(account_id,caller_kind,caller_id,app_id,target_id,binding_hash,kind,remote_id),
		 FOREIGN KEY(account_id,target_id) REFERENCES fused_registered_agents(account_id,id));`,
		`CREATE TABLE IF NOT EXISTS fused_agent_activity (
		 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), account_id uuid NOT NULL,
		 actor_kind text NOT NULL, actor_id uuid NOT NULL, target_id uuid NOT NULL,
		 action text NOT NULL, outcome text NOT NULL, created_at timestamptz NOT NULL DEFAULT now());`,
		`CREATE INDEX IF NOT EXISTS idx_fused_agent_activity_target ON fused_agent_activity(account_id,target_id,created_at DESC);`,
	}
}
