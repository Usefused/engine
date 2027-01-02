package db

// serviceApprovalSchemaQueries declares workspace service team-ownership locks and lookup indexes.
// Execution Grant approvals (covering both locked workspace services and team-owned Capability Apps)
// live exclusively in fused_grant_service_approvals (schema_execution_grants.go).
func serviceApprovalSchemaQueries() []string {
	return []string{
		// Optional team ownership locks a workspace service so non-members must
		// obtain owning-team approval on Execution Grants targeting it.
		`ALTER TABLE fused_workspace_services
			ADD COLUMN IF NOT EXISTS owner_team_id uuid REFERENCES fused_teams(id) ON DELETE RESTRICT;`,
		// Partial index keeps team archive checks and ownership lookups fast while skipping unlocked services.
		`CREATE INDEX IF NOT EXISTS idx_fused_workspace_services_owner_team
			ON fused_workspace_services (owner_team_id)
			WHERE owner_team_id IS NOT NULL;`,
	}
}
