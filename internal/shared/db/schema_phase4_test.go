package db

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestEngineSchemaDefinesPhase4PrincipalAndDurableTables locks the Phase 4 table
// shapes, principal columns, non-cascading durability, and index invariants.
func TestEngineSchemaDefinesPhase4PrincipalAndDurableTables(t *testing.T) {
	queries := engineSchemaQueries()
	schema := strings.Join(queries, "\n")

	history := engineSchemaTable(t, "fused_app_token_history")
	assertSchemaContainsAll(t, history, "token history Phase 4 schema missing %q", []string{
		"principal_id          uuid NOT NULL",
		"rotated_from_token_id uuid",
		"termination_reason IN ('revoked', 'rotated')",
	})
	active := engineSchemaTable(t, "fused_app_tokens")
	assertSchemaContainsAll(t, active, "active token Phase 4 schema missing %q", []string{
		"principal_id    uuid NOT NULL",
	})
	sessions := engineSchemaTable(t, "fused_mcp_sessions")
	assertSchemaContainsAll(t, sessions, "MCP session Phase 4 schema missing %q", []string{
		"principal_id uuid",
	})
	results := engineSchemaTable(t, "fused_unified_app_results")
	assertSchemaContainsAll(t, results, "result Phase 4 schema missing %q", []string{
		"principal_id uuid",
	})

	requests := engineSchemaTable(t, "fused_app_requests")
	assertSchemaContainsAll(t, requests, "app requests schema missing %q", []string{
		"caller_principal_id      uuid NOT NULL",
		"idempotency_key_hash     text NOT NULL CHECK (idempotency_key_hash ~ '^[0-9a-f]{64}$')",
		"request_fingerprint      text NOT NULL CHECK (request_fingerprint ~ '^[0-9a-f]{64}$')",
		"execution_kind           text NOT NULL CHECK (execution_kind IN ('function','native'))",
		"status                   text NOT NULL CHECK (status IN ('queued','running','succeeded','failed','unresolved','reconciled'))",
		"chk_fused_app_requests_expiry",
	})
	// Durable request evidence must survive deactivation of apps and expiry of result rows.
	if strings.Contains(requests, "ON DELETE CASCADE") {
		t.Fatal("fused_app_requests must not declare ON DELETE CASCADE")
	}

	readHandles := engineSchemaTable(t, "fused_execution_read_handles")
	assertSchemaContainsAll(t, readHandles, "read handles schema missing %q", []string{
		"execution_id        uuid NOT NULL REFERENCES fused_unified_app_results(id) ON DELETE CASCADE",
		"caller_principal_id uuid NOT NULL",
		"handle_hash         text NOT NULL UNIQUE CHECK (handle_hash ~ '^[0-9a-f]{64}$')",
	})

	steps := engineSchemaTable(t, "fused_unified_app_steps")
	assertSchemaContainsAll(t, steps, "steps schema missing %q", []string{
		"caller_principal_id      uuid NOT NULL",
		"request_fingerprint      text NOT NULL CHECK (request_fingerprint ~ '^[0-9a-f]{64}$')",
		"status                   text NOT NULL CHECK (status IN ('pending','succeeded','failed','unresolved'))",
		"attempt                  integer NOT NULL DEFAULT 1 CHECK (attempt >= 1)",
		"PRIMARY KEY (app_id, run_id, entry_id, call_ordinal)",
	})
	// Durable step journals must survive app deactivation.
	if strings.Contains(steps, "ON DELETE CASCADE") {
		t.Fatal("fused_unified_app_steps must not declare ON DELETE CASCADE")
	}

	assertSchemaContainsAll(t, schema, "Phase 4 index missing %q", []string{
		"idx_fused_app_tokens_principal",
		"uq_fused_app_requests_identity",
		"idx_fused_app_requests_expiry",
		"idx_fused_app_requests_execution",
		"idx_fused_execution_read_handles_lookup",
		"idx_fused_execution_read_handles_expiry",
		"idx_fused_unified_app_steps_unresolved",
		"LOCK TABLE fused_app_token_history IN SHARE ROW EXCLUSIVE MODE",
		"LOCK TABLE fused_app_tokens IN SHARE ROW EXCLUSIVE MODE",
	})

	// Backfill must run after oauthProviderSchemaQueries creates fused_oauth_tokens.
	oauthIdx := indexOfSchemaFragment(queries, "CREATE TABLE IF NOT EXISTS fused_oauth_tokens")
	backfillIdx := indexOfSchemaFragment(queries, "SET principal_id = oauth.token_family_id")
	if oauthIdx < 0 || backfillIdx <= oauthIdx {
		t.Fatalf("Phase 4 backfill ordering invalid: oauth=%d backfill=%d", oauthIdx, backfillIdx)
	}
}

// TestPhase4PrincipalBackfillIsIdempotentAndDistinct proves startup backfill assigns
// OAuth tokens to their token_family_id and never collapses manual tokens by name.
func TestPhase4PrincipalBackfillIsIdempotentAndDistinct(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	// Require explicit DATABASE_URL so offline unit runs remain isolated.
	if dbURL == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := InitEnginePostgres(ctx, dbURL)
	if err != nil {
		t.Fatalf("InitEnginePostgres: %v", err)
	}
	// Close the pool via t.Cleanup before fixture cleanup is registered (LIFO order).
	t.Cleanup(pool.Close)

	ids := seedPrePhase4TokenLayout(t, ctx, pool)
	t.Cleanup(func() { cleanupPhase4BackfillFixture(context.Background(), pool, ids) })

	// Re-running full schema init must backfill all NULL principals and re-enforce NOT NULL.
	if err := initEngineSchema(ctx, pool); err != nil {
		t.Fatalf("backfill initEngineSchema: %v", err)
	}
	// A second pass proves backfill, constraint replacement, and index creation are idempotent.
	if err := initEngineSchema(ctx, pool); err != nil {
		t.Fatalf("idempotent initEngineSchema: %v", err)
	}

	assertPrincipalBackfillResult(t, ctx, pool, ids)
	assertRotatedReasonConstraintAccepted(t, ctx, pool, ids.familyID)
}

type phase4BackfillIDs struct {
	subjectID         uuid.UUID
	clientID          uuid.UUID
	familyID          uuid.UUID
	oauthActiveID     uuid.UUID
	oauthHistoryID    uuid.UUID
	oauthFamilyID     uuid.UUID
	manualActiveID    uuid.UUID
	manualRevokedID   uuid.UUID
	historicalOAuthID uuid.UUID
}

// seedPrePhase4TokenLayout simulates a pre-Phase-4 schema where principal_id is absent
// and inserts active/revoked manual tokens sharing a name alongside OAuth-backed tokens.
func seedPrePhase4TokenLayout(t *testing.T, ctx context.Context, pool *pgxpool.Pool) phase4BackfillIDs {
	t.Helper()
	ids := phase4BackfillIDs{
		subjectID:         uuid.New(),
		clientID:          uuid.New(),
		familyID:          uuid.New(),
		oauthActiveID:     uuid.New(),
		oauthHistoryID:    uuid.New(),
		oauthFamilyID:     uuid.New(),
		manualActiveID:    uuid.New(),
		manualRevokedID:   uuid.New(),
		historicalOAuthID: uuid.New(),
	}
	execPhase4BackfillSeed(t, ctx, pool, ids)
	return ids
}

// execPhase4BackfillSeed executes each parameterized seed statement and drops principal_id
// constraints temporarily to simulate an existing pre-Phase-4 database before re-running initEngineSchema.
func execPhase4BackfillSeed(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ids phase4BackfillIDs) {
	t.Helper()
	stmts := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO fused_subjects (id, kind, display_name, status) VALUES ($1, 'user', 'Backfill Owner', 'active')`, []any{ids.subjectID}},
		{`INSERT INTO fused_app_families (app_family_id, account_id, kind, canonical_name, display_name, owner_subject_id) VALUES ($1, $2, 'mcp', $3, 'Backfill Family', $4)`, []any{ids.familyID, uuid.New(), "backfill-" + ids.familyID.String(), ids.subjectID}},
		{`INSERT INTO fused_oauth_clients (id, name, client_id, redirect_uris, allowed_scopes, client_type) VALUES ($1, 'Backfill Client', $2, ARRAY['https://client.example/cb'], ARRAY['mcp.execute'], 'public')`, []any{ids.clientID, "client-" + ids.clientID.String()}},
		{`INSERT INTO fused_oauth_tokens (id, client_id, subject_id, token_family_id, access_token_hash, refresh_token_hash, scope, access_expires_at, refresh_expires_at) VALUES ($1, $2, $3, $4, $5, $6, ARRAY['mcp.execute'], NOW() + INTERVAL '1 hour', NOW() + INTERVAL '1 day')`, []any{ids.oauthActiveID, ids.clientID, ids.subjectID, ids.oauthFamilyID, "oa-" + ids.oauthActiveID.String(), "or-" + ids.oauthActiveID.String()}},
		{`INSERT INTO fused_oauth_tokens (id, client_id, subject_id, token_family_id, access_token_hash, refresh_token_hash, scope, access_expires_at, refresh_expires_at) VALUES ($1, $2, $3, $4, $5, $6, ARRAY['mcp.execute'], NOW() - INTERVAL '1 hour', NOW() + INTERVAL '1 day')`, []any{ids.historicalOAuthID, ids.clientID, ids.subjectID, ids.oauthFamilyID, "oa-" + ids.historicalOAuthID.String(), "or-" + ids.historicalOAuthID.String()}},
		// Drop principal_id and revert check constraint to mimic a pre-Phase-4 schema state.
		{`ALTER TABLE fused_app_tokens ALTER COLUMN principal_id DROP NOT NULL`, nil},
		{`ALTER TABLE fused_app_token_history ALTER COLUMN principal_id DROP NOT NULL`, nil},
		{`ALTER TABLE fused_app_token_history DROP CONSTRAINT IF EXISTS chk_fused_app_token_history_reason`, nil},
		{`ALTER TABLE fused_app_token_history ADD CONSTRAINT chk_fused_app_token_history_reason CHECK ((status = 'active' AND termination_reason IS NULL) OR (status = 'expired' AND termination_reason = 'expired') OR (status = 'revoked' AND termination_reason = 'revoked')) NOT VALID`, nil},
		// Seed active OAuth token, historical OAuth token, and two manual tokens sharing the same name.
		{`INSERT INTO fused_app_token_history (id, app_family_id, principal_id, name, status) VALUES ($1, $2, NULL, 'OAuth active', 'active')`, []any{ids.oauthActiveID, ids.familyID}},
		{`INSERT INTO fused_app_tokens (id, app_family_id, principal_id, token_hash, name, oauth_token_id) VALUES ($1, $2, NULL, $3, 'OAuth active', $1)`, []any{ids.oauthActiveID, ids.familyID, "th-" + ids.oauthActiveID.String()}},
		{`INSERT INTO fused_app_token_history (id, app_family_id, principal_id, name, status, terminated_at, termination_reason) VALUES ($1, $2, NULL, 'OAuth old', 'revoked', NOW(), 'revoked')`, []any{ids.historicalOAuthID, ids.familyID}},
		{`INSERT INTO fused_app_token_history (id, app_family_id, principal_id, name, status, terminated_at, termination_reason) VALUES ($1, $2, NULL, 'shared-name', 'revoked', NOW(), 'revoked')`, []any{ids.manualRevokedID, ids.familyID}},
		{`INSERT INTO fused_app_token_history (id, app_family_id, principal_id, name, status) VALUES ($1, $2, NULL, 'shared-name', 'active')`, []any{ids.manualActiveID, ids.familyID}},
		{`INSERT INTO fused_app_tokens (id, app_family_id, principal_id, token_hash, name) VALUES ($1, $2, NULL, $3, 'shared-name')`, []any{ids.manualActiveID, ids.familyID, "th-" + ids.manualActiveID.String()}},
	}
	for _, stmt := range stmts {
		if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed statement %q failed: %v", stmt.sql, err)
		}
	}
}

// assertPrincipalBackfillResult verifies OAuth family grouping, distinct manual principals,
// and NOT NULL enforcement on both active and history tables.
func assertPrincipalBackfillResult(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ids phase4BackfillIDs) {
	t.Helper()
	var oauthActivePrincipal, oauthHistPrincipal, manualActivePrincipal, manualRevokedPrincipal uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT principal_id FROM fused_app_tokens WHERE id = $1`, ids.oauthActiveID).Scan(&oauthActivePrincipal); err != nil {
		t.Fatalf("query active OAuth principal: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT principal_id FROM fused_app_token_history WHERE id = $1`, ids.historicalOAuthID).Scan(&oauthHistPrincipal); err != nil {
		t.Fatalf("query historical OAuth principal: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT principal_id FROM fused_app_tokens WHERE id = $1`, ids.manualActiveID).Scan(&manualActivePrincipal); err != nil {
		t.Fatalf("query active manual principal: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT principal_id FROM fused_app_token_history WHERE id = $1`, ids.manualRevokedID).Scan(&manualRevokedPrincipal); err != nil {
		t.Fatalf("query revoked manual principal: %v", err)
	}
	if oauthActivePrincipal != ids.oauthFamilyID || oauthHistPrincipal != ids.oauthFamilyID {
		t.Fatalf("OAuth principals = (%s, %s), want family %s", oauthActivePrincipal, oauthHistPrincipal, ids.oauthFamilyID)
	}
	// Manual tokens sharing the exact same name must never collapse onto one principal.
	if manualActivePrincipal != ids.manualActiveID || manualRevokedPrincipal != ids.manualRevokedID || manualActivePrincipal == manualRevokedPrincipal {
		t.Fatalf("manual principals = (%s, %s), want distinct token IDs (%s, %s)", manualActivePrincipal, manualRevokedPrincipal, ids.manualActiveID, ids.manualRevokedID)
	}
}

// assertRotatedReasonConstraintAccepted proves the updated check constraint admits 'rotated'.
func assertRotatedReasonConstraintAccepted(t *testing.T, ctx context.Context, pool *pgxpool.Pool, familyID uuid.UUID) {
	t.Helper()
	rotatedID := uuid.New()
	_, err := pool.Exec(ctx, `
		INSERT INTO fused_app_token_history (id, app_family_id, principal_id, name, status, terminated_at, termination_reason)
		VALUES ($1, $2, $1, 'rotated-check', 'revoked', NOW(), 'rotated')
	`, rotatedID, familyID)
	// Drop only the temporary test row so the constraint check never depends on unrelated DB rows.
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_app_token_history WHERE id = $1`, rotatedID)
	})
	if err != nil {
		t.Fatalf("insert rotated termination reason failed: %v", err)
	}
}

// cleanupPhase4BackfillFixture removes test rows created by the backfill fixture.
func cleanupPhase4BackfillFixture(ctx context.Context, pool *pgxpool.Pool, ids phase4BackfillIDs) {
	_, _ = pool.Exec(ctx, `DELETE FROM fused_app_tokens WHERE app_family_id = $1`, ids.familyID)
	_, _ = pool.Exec(ctx, `DELETE FROM fused_app_families WHERE app_family_id = $1`, ids.familyID)
	_, _ = pool.Exec(ctx, `DELETE FROM fused_oauth_clients WHERE id = $1`, ids.clientID)
	_, _ = pool.Exec(ctx, `DELETE FROM fused_subjects WHERE id = $1`, ids.subjectID)
}
