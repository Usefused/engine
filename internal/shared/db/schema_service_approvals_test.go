package db

import (
	"strings"
	"testing"
)

// TestEngineSchemaDefinesServiceApprovals verifies the workspace service ownership column,
// lookup index, foreign-key creation ordering, and clean removal of duplicate token-request tables.
func TestEngineSchemaDefinesServiceApprovals(t *testing.T) {
	queries := engineSchemaQueries()
	schema := strings.Join(queries, "\n")

	assertSchemaContainsAll(t, schema, "service ownership column/index missing %q", []string{
		"ALTER TABLE fused_workspace_services",
		"ADD COLUMN IF NOT EXISTS owner_team_id uuid REFERENCES fused_teams(id) ON DELETE RESTRICT",
		"CREATE INDEX IF NOT EXISTS idx_fused_workspace_services_owner_team",
	})

	// Duplicate split token-request approval tables must not exist once static tokens unify under Execution Grants.
	for _, removed := range []string{
		"fused_execution_token_requests",
		"fused_execution_token_request_approvals",
	} {
		if strings.Contains(schema, removed) {
			t.Fatalf("retired duplicate token approval table %q still present in schema", removed)
		}
	}

	// Foreign-key targets must precede dependent DDL statements on fresh Engine databases.
	teamsIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_teams")
	servicesIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_workspace_services")
	alterServicesIdx := indexOfSchemaFragment(queries, "ADD COLUMN IF NOT EXISTS owner_team_id")
	// Fail if the ownership ALTER TABLE appears before its parent tables.
	if teamsIdx < 0 || servicesIdx < 0 || alterServicesIdx <= teamsIdx || alterServicesIdx <= servicesIdx {
		t.Fatalf("invalid service ownership schema order: teams=%d services=%d alterServices=%d",
			teamsIdx, servicesIdx, alterServicesIdx)
	}
}
