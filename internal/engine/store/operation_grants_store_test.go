package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/shared/fusedobject"
)

// seedOperationGrantWorkspace bootstraps an isolated workspace, owner actor, and active team.
func seedOperationGrantWorkspace(t *testing.T, ctx context.Context, repository *postgresStore, key string) (uuid.UUID, uuid.UUID, MutationActor, Team) {
	t.Helper()
	accountID := uuid.New()
	workspaceID, err := repository.BootstrapWorkspace(ctx, accountID, "Operation Grant Test Workspace")
	// Fail immediately if workspace bootstrap cannot complete.
	if err != nil {
		t.Fatalf("BootstrapWorkspace: %v", err)
	}
	owner, err := accesscontrol.BootstrapOwner(ctx, repository, accountID, key)
	// BootstrapOwner creates the active subject and control credential needed for mutations.
	if err != nil {
		t.Fatalf("BootstrapOwner: %v", err)
	}
	actor := MutationActor{SubjectID: owner.SubjectID, CredentialID: owner.CredentialID, TraceID: "trace-" + key}
	createdTeam, err := repository.CreateTeam(ctx, TeamMutation{Name: "Ops Team", Slug: "ops-team", Actor: actor})
	// Team creation provides an active team principal for grant and archive tests.
	if err != nil {
		t.Fatalf("CreateTeam: %v", err)
	}
	return accountID, workspaceID, actor, createdTeam.Team
}

// insertActiveTestSubject inserts a minimal active subject row without control credentials.
func insertActiveTestSubject(t *testing.T, ctx context.Context, pool *pgxpool.Pool, displayName string) uuid.UUID {
	t.Helper()
	subjectID := uuid.New()
	_, err := pool.Exec(ctx, `
		INSERT INTO fused_subjects (id, kind, display_name, status)
		VALUES ($1, 'user', $2, 'active')
	`, subjectID, displayName)
	// Abort setup if the test subject cannot be persisted.
	if err != nil {
		t.Fatalf("insert active subject: %v", err)
	}
	return subjectID
}

// insertWorkspaceServiceRow registers a workspace service row so role bindings can reference it.
func insertWorkspaceServiceRow(t *testing.T, ctx context.Context, pool *pgxpool.Pool, slug, name string) uuid.UUID {
	t.Helper()
	serviceID := uuid.New()
	_, err := pool.Exec(ctx, `
		INSERT INTO fused_workspace_services (service_id, service_slug, service_name)
		VALUES ($1, $2, $3)
	`, serviceID, slug, name)
	// Service rows are required for service-scoped role bindings in FK/selector queries.
	if err != nil {
		t.Fatalf("insert workspace service: %v", err)
	}
	return serviceID
}

// testSHA256Digest formats a deterministic sha256 digest matching the database CHECK constraint.
func testSHA256Digest(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// TestOperationGrantsCRUDIdempotencyAndList verifies grant/revoke lifecycle, revision bumps, re-granting, and filtering.
func TestOperationGrantsCRUDIdempotencyAndList(t *testing.T) {
	ctx, cancel, pool, repository := accessControlTestRepository(t)
	defer cancel()
	defer pool.Close()

	accountID, _, actor, team := seedOperationGrantWorkspace(t, ctx, repository, "fsk_opgrant_crud")
	serviceID := insertWorkspaceServiceRow(t, ctx, pool, "billing", "Billing")
	versionID := uuid.New()
	opKey := "rest:GET:/invoices/{}"

	// Reject malformed inputs before opening database mutations.
	for _, invalid := range []OperationGrantInput{
		{AccountID: accountID, TeamID: &team.ID, SubjectID: &actor.SubjectID, ServiceID: serviceID, StableOperationKey: opKey},
		{AccountID: accountID, ServiceID: serviceID, StableOperationKey: opKey},
		{AccountID: accountID, TeamID: &team.ID, ServiceID: serviceID, StableOperationKey: "bad:key"},
	} {
		// Every invalid principal or key shape must return ErrInvalidOperationGrantRequest.
		if _, _, err := repository.GrantOperationAccess(ctx, actor, invalid); !errors.Is(err, ErrInvalidOperationGrantRequest) {
			t.Fatalf("GrantOperationAccess(%#v) err = %v, want ErrInvalidOperationGrantRequest", invalid, err)
		}
	}

	input := OperationGrantInput{
		AccountID:          accountID,
		TeamID:             &team.ID,
		ServiceID:          serviceID,
		StableOperationKey: opKey,
		ServiceVersionID:   &versionID,
	}
	grant, changed, err := repository.GrantOperationAccess(ctx, actor, input)
	// First grant must create a new active row and advance authorization revision.
	if err != nil || !changed || grant == nil || grant.RevokedAt != nil {
		t.Fatalf("GrantOperationAccess = (%#v, %v, %v)", grant, changed, err)
	}
	dupGrant, dupChanged, err := repository.GrantOperationAccess(ctx, actor, input)
	// Repeating an identical active grant must be idempotent without creating a second row.
	if err != nil || dupChanged || dupGrant.GrantID != grant.GrantID || dupGrant.CreatedRevision != grant.CreatedRevision {
		t.Fatalf("duplicate GrantOperationAccess = (%#v, %v, %v)", dupGrant, dupChanged, err)
	}

	revoked, revokedChanged, err := repository.RevokeOperationAccess(ctx, actor, grant.GrantID)
	// Revocation must transition the row to revoked and bump revision above created_revision.
	if err != nil || !revokedChanged || revoked.RevokedAt == nil || revoked.RevokedRevision == nil || *revoked.RevokedRevision <= grant.CreatedRevision {
		t.Fatalf("RevokeOperationAccess = (%#v, %v, %v)", revoked, revokedChanged, err)
	}
	revokedAgain, revokedAgainChanged, err := repository.RevokeOperationAccess(ctx, actor, grant.GrantID)
	// Revoking an already-revoked grant must remain idempotent.
	if err != nil || revokedAgainChanged || revokedAgain.GrantID != grant.GrantID {
		t.Fatalf("idempotent RevokeOperationAccess = (%#v, %v, %v)", revokedAgain, revokedAgainChanged, err)
	}

	// Missing grant IDs must return ErrOperationGrantNotFound.
	if _, _, err := repository.RevokeOperationAccess(ctx, actor, uuid.New()); !errors.Is(err, ErrOperationGrantNotFound) {
		t.Fatalf("RevokeOperationAccess(missing) err = %v, want ErrOperationGrantNotFound", err)
	}

	// Single-row lookup must return historical revoked rows, reject nil UUIDs, and map missing IDs.
	fetched, err := repository.GetOperationGrant(ctx, accountID, grant.GrantID)
	// Confirm GetOperationGrant finds the revoked grant within the matching account scope.
	if err != nil || fetched == nil || fetched.GrantID != grant.GrantID || fetched.RevokedAt == nil {
		t.Fatalf("GetOperationGrant(revoked) = (%#v, %v)", fetched, err)
	}
	// Missing grant IDs must map cleanly to ErrOperationGrantNotFound.
	if _, err := repository.GetOperationGrant(ctx, accountID, uuid.New()); !errors.Is(err, ErrOperationGrantNotFound) {
		t.Fatalf("GetOperationGrant(missing) err = %v, want ErrOperationGrantNotFound", err)
	}
	// Zero UUID inputs must fail validation before hitting PostgreSQL.
	if _, err := repository.GetOperationGrant(ctx, uuid.Nil, grant.GrantID); !errors.Is(err, ErrInvalidOperationGrantRequest) {
		t.Fatalf("GetOperationGrant(nil account) err = %v, want ErrInvalidOperationGrantRequest", err)
	}

	// Re-granting the same tuple after revocation must succeed as a new active row.
	regranted, regrantedChanged, err := repository.GrantOperationAccess(ctx, actor, input)
	// Re-granting after revocation must insert a distinct active row rather than reviving the revoked record.
	if err != nil || !regrantedChanged || regranted.GrantID == grant.GrantID {
		t.Fatalf("re-grant after revoke = (%#v, %v, %v)", regranted, regrantedChanged, err)
	}

	activeOnly, err := repository.ListOperationGrants(ctx, accountID, OperationGrantFilter{TeamID: &team.ID, ServiceID: &serviceID})
	// Active-only listing must exclude the revoked historical grant.
	if err != nil || len(activeOnly) != 1 || activeOnly[0].GrantID != regranted.GrantID {
		t.Fatalf("ListOperationGrants(active) = (%#v, %v)", activeOnly, err)
	}
	allGrants, err := repository.ListOperationGrants(ctx, accountID, OperationGrantFilter{IncludeRevoked: true, StableOperationKey: opKey})
	// IncludeRevoked listing must return both historical and active rows deterministically.
	if err != nil || len(allGrants) != 2 || allGrants[0].GrantID != grant.GrantID || allGrants[1].GrantID != regranted.GrantID {
		t.Fatalf("ListOperationGrants(all) = (%#v, %v)", allGrants, err)
	}

	var auditCount int
	// Verify every grant/revoke call emitted an audit row inside its transaction.
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM fused_audit_events WHERE action IN ('operation_grant.grant', 'operation_grant.revoke')`).Scan(&auditCount); err != nil {
		t.Fatalf("count audit events: %v", err)
	}
	// Expect 5 audit rows: initial grant, idempotent grant, revoke, idempotent revoke, and post-revoke re-grant.
	if auditCount != 5 {
		t.Fatalf("operation grant audit count = %d, want 5", auditCount)
	}
}

// TestCheckOperationGrantsTwoTierAndIndependentEvaluation verifies wildcard precedence,
// exact operation grants, version pinning, and independent actor/owner gap reporting.
func TestCheckOperationGrantsTwoTierAndIndependentEvaluation(t *testing.T) {
	ctx, cancel, pool, repository := accessControlTestRepository(t)
	defer cancel()
	defer pool.Close()

	accountID, _, adminActor, ownerTeam := seedOperationGrantWorkspace(t, ctx, repository, "fsk_opgrant_check")
	actorSubject := insertActiveTestSubject(t, ctx, pool, "Builder Actor")
	otherSubject := insertActiveTestSubject(t, ctx, pool, "Solo Owner")
	svcConsume := insertWorkspaceServiceRow(t, ctx, pool, "crm", "CRM")
	svcOpOnly := insertWorkspaceServiceRow(t, ctx, pool, "tickets", "Tickets")
	versionV1, versionV2 := uuid.New(), uuid.New()

	// Grant wildcard service.consume on svcConsume to both actorSubject (via member team) and ownerTeam.
	_, err := pool.Exec(ctx, `INSERT INTO fused_team_memberships (team_id, member_subject_id) VALUES ($1, $2)`, ownerTeam.ID, actorSubject)
	// Abort setup if actor membership cannot be established on the owner team.
	if err != nil {
		t.Fatalf("add team membership: %v", err)
	}
	// Bind service_user on svcConsume so both team and member satisfy tier-1 wildcard access.
	if _, err := repository.AddTeamBinding(ctx, TeamBindingMutation{
		TeamID:   ownerTeam.ID,
		RoleSlug: accesscontrol.RoleServiceUser,
		Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceService, ID: svcConsume},
		Actor:    adminActor,
	}); err != nil {
		t.Fatalf("AddTeamBinding(service_user): %v", err)
	}

	// Grant exact operation access on svcOpOnly (versionV1 pinned) to ownerTeam AND actorSubject.
	opGrantTeam, _, err := repository.GrantOperationAccess(ctx, adminActor, OperationGrantInput{
		AccountID: accountID, TeamID: &ownerTeam.ID, ServiceID: svcOpOnly,
		StableOperationKey: "mcp:tool:create_ticket", ServiceVersionID: &versionV1,
	})
	// Fail setup if the version-pinned team grant cannot be persisted.
	if err != nil {
		t.Fatalf("GrantOperationAccess(team): %v", err)
	}
	// Grant the actor direct A2A access without granting the owner team, exercising asymmetric gaps.
	if _, _, err := repository.GrantOperationAccess(ctx, adminActor, OperationGrantInput{
		AccountID: accountID, SubjectID: &actorSubject, ServiceID: svcOpOnly,
		StableOperationKey: "a2a:action:getTask",
	}); err != nil {
		t.Fatalf("GrantOperationAccess(actor a2a): %v", err)
	}

	// Allowed check: svcConsume uses tier-1 wildcard; svcOpOnly mcp:tool:create_ticket uses tier-2 grant.
	res, err := CheckOperationGrantsTx(ctx, pool, accountID, actorSubject, &ownerTeam.ID, nil, []OperationGrantRequirement{
		{EntryID: "e1", OperationID: "op_crm", ServiceID: svcConsume, ServiceVersionID: &versionV1, StableOperationKey: "rest:GET:/contacts"},
		{EntryID: "e2", OperationID: "op_ticket", ServiceID: svcOpOnly, ServiceVersionID: &versionV1, StableOperationKey: "mcp:tool:create_ticket"},
	})
	// Both requirements must succeed with exact grant sources recorded.
	if err != nil || !res.Allowed || len(res.Missing) != 0 || len(res.AuditEntries) != 2 {
		t.Fatalf("CheckOperationGrantsTx(allowed) = (%#v, %v)", res, err)
	}
	// Tier-1 wildcard authorizations must not attach an operation_grant ID.
	if res.AuditEntries[0].GrantSource != GrantSourceServiceConsume || res.AuditEntries[0].GrantID != nil {
		t.Fatalf("audit[0] = %#v, want service_consume with nil grant_id", res.AuditEntries[0])
	}
	// Tier-2 authorizations must record the exact grant ID that satisfied the operation.
	if res.AuditEntries[1].GrantSource != GrantSourceOperationGrant || res.AuditEntries[1].GrantID == nil || *res.AuditEntries[1].GrantID != opGrantTeam.GrantID {
		t.Fatalf("audit[1] = %#v, want operation_grant %s", res.AuditEntries[1], opGrantTeam.GrantID)
	}

	// Version mismatch + missing owner grant must report exact missing sides and spans.
	denied, err := CheckOperationGrantsTx(ctx, pool, accountID, actorSubject, &ownerTeam.ID, nil, []OperationGrantRequirement{
		{EntryID: "e2", OperationID: "op_ticket_v2", ServiceID: svcOpOnly, ServiceVersionID: &versionV2, StableOperationKey: "mcp:tool:create_ticket", SourceSpan: "app.yaml:12"},
		{EntryID: "e3", OperationID: "op_a2a", ServiceID: svcOpOnly, StableOperationKey: "a2a:action:getTask", SourceSpan: "app.yaml:18"},
	})
	// Version mismatch fails both actor and owner_team; a2a fails only owner_team (actor has subject grant).
	if err != nil || denied.Allowed || len(denied.Missing) != 3 {
		t.Fatalf("CheckOperationGrantsTx(denied) = (%#v, %v)", denied, err)
	}
	// Confirm diagnostics preserve both the missing principal side and source span for the third gap.
	if denied.Missing[2].MissingOn != MissingGrantOnOwnerTeam || denied.Missing[2].SourceSpan != "app.yaml:18" {
		t.Fatalf("denied.Missing[2] = %#v, want owner_team at app.yaml:18", denied.Missing[2])
	}

	// Subject-owned check reports owner_subject when solo owner lacks the grant.
	subjDenied, err := CheckOperationGrantsTx(ctx, pool, accountID, actorSubject, nil, &otherSubject, []OperationGrantRequirement{
		{EntryID: "e3", OperationID: "op_a2a", ServiceID: svcOpOnly, StableOperationKey: "a2a:action:getTask", SourceSpan: "app.yaml:22"},
	})
	// Verify subject-owned apps emit owner_subject rather than owner_team on shortfalls.
	if err != nil || subjDenied.Allowed || len(subjDenied.Missing) != 1 || subjDenied.Missing[0].MissingOn != MissingGrantOnOwnerSubject {
		t.Fatalf("CheckOperationGrantsTx(owner_subject) = (%#v, %v)", subjDenied, err)
	}
}

// TestPreviewOperationGrantImpactAndArchiveBlocker verifies impact previews, promoted flags,
// and that active operation grants block team archival until revoked.
func TestPreviewOperationGrantImpactAndArchiveBlocker(t *testing.T) {
	ctx, cancel, pool, repository := accessControlTestRepository(t)
	defer cancel()
	defer pool.Close()

	accountID, _, actor, team := seedOperationGrantWorkspace(t, ctx, repository, "fsk_opgrant_impact")
	serviceID := insertWorkspaceServiceRow(t, ctx, pool, "bridge-svc", "Bridge Service")
	opKey := "bridge:prod:crm:upsertLead"

	grant, _, err := repository.GrantOperationAccess(ctx, actor, OperationGrantInput{
		AccountID: accountID, TeamID: &team.ID, ServiceID: serviceID, StableOperationKey: opKey,
	})
	// Abort if the team grant required for archive and impact assertions fails to persist.
	if err != nil {
		t.Fatalf("GrantOperationAccess: %v", err)
	}

	// Active operation grant must block archiving the owning team.
	if _, err := repository.ArchiveTeam(ctx, team.ID, actor); !errors.Is(err, ErrTeamArchiveConflict) {
		t.Fatalf("ArchiveTeam with active operation grant err = %v, want ErrTeamArchiveConflict", err)
	} else {
		var conflict *TeamArchiveConflictError
		// Conflict payload must expose the exact count of blocking active operation grants.
		if !errors.As(err, &conflict) || conflict.OperationGrantCount != 1 {
			t.Fatalf("ArchiveTeam conflict = %#v, want OperationGrantCount=1", conflict)
		}
	}

	// Seed an MCP family with one promoted version and one older non-promoted version.
	familyID, promotedAppID, oldAppID := uuid.New(), uuid.New(), uuid.New()
	// Create the owning MCP family so version promotion flags can be evaluated.
	if _, err := pool.Exec(ctx, `
		INSERT INTO fused_app_families (app_family_id, account_id, kind, canonical_name, display_name, owner_team_id)
		VALUES ($1, $2, 'mcp', 'ops-mcp', 'Ops MCP', $3)
	`, familyID, accountID, team.ID); err != nil {
		t.Fatalf("insert app family: %v", err)
	}
	for _, appRow := range []struct {
		id      uuid.UUID
		version string
	}{
		{promotedAppID, "2.0.0"},
		{oldAppID, "1.0.0"},
	} {
		// Insert both app versions under the same family to contrast promoted vs. unpromoted rows.
		if _, err := pool.Exec(ctx, `
			INSERT INTO fused_apps (app_id, app_family_id, account_id, version, config_key, status)
			VALUES ($1, $2, $3, $4, $5, 'active')
		`, appRow.id, familyID, accountID, appRow.version, "mcp:ops:"+appRow.version); err != nil {
			t.Fatalf("insert app %s: %v", appRow.version, err)
		}
	}
	// Mark only version 2.0.0 as the stable promoted route for the MCP family.
	if _, err := pool.Exec(ctx, `
		UPDATE fused_app_families SET mcp_stable_app_id = $2, mcp_stable_route_initialized = true WHERE app_family_id = $1
	`, familyID, promotedAppID); err != nil {
		t.Fatalf("promote mcp version: %v", err)
	}

	digest := testSHA256Digest("manifest-v1")
	tx, err := pool.Begin(ctx)
	// Audit entry insertion is transactional, so setup must abort if Begin fails.
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	entries := []GrantAuditEntry{{
		EntryID: "entry_main", OperationID: "upsert", ServiceID: serviceID,
		StableOperationKey: opKey, GrantSource: GrantSourceOperationGrant, GrantID: &grant.GrantID,
	}}
	// Record audit rows for the promoted app version inside the transaction.
	if err := InsertAppEntryGrantsTx(ctx, tx, promotedAppID, grant.CreatedRevision, digest, entries); err != nil {
		t.Fatalf("InsertAppEntryGrantsTx(promoted): %v", err)
	}
	// Record audit rows for the older unpromoted version sharing the same grant.
	if err := InsertAppEntryGrantsTx(ctx, tx, oldAppID, grant.CreatedRevision, digest, entries); err != nil {
		t.Fatalf("InsertAppEntryGrantsTx(old): %v", err)
	}
	// Commit seeded audit bindings so PreviewOperationGrantImpact reads durable state.
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit entry grants: %v", err)
	}

	impacts, err := repository.PreviewOperationGrantImpact(ctx, accountID, grant.GrantID)
	// Impact preview must return both versions sorted deterministically with accurate Promoted flags.
	if err != nil || len(impacts) != 2 {
		t.Fatalf("PreviewOperationGrantImpact = (%#v, %v)", impacts, err)
	}
	// Older version 1.0.0 sorts first and must remain marked unpromoted.
	if impacts[0].AppID != oldAppID || impacts[0].Promoted {
		t.Fatalf("impacts[0] = %#v, want oldAppID Promoted=false", impacts[0])
	}
	// Stable route version 2.0.0 sorts second and must report Promoted=true.
	if impacts[1].AppID != promotedAppID || !impacts[1].Promoted {
		t.Fatalf("impacts[1] = %#v, want promotedAppID Promoted=true", impacts[1])
	}

	// Delete app versions before removing the family so only the operation-grant blocker is exercised.
	if _, err := pool.Exec(ctx, `DELETE FROM fused_apps WHERE app_family_id = $1`, familyID); err != nil {
		t.Fatalf("cleanup apps: %v", err)
	}
	// Remove the app family so team archival is unblocked once the operation grant is revoked.
	if _, err := pool.Exec(ctx, `DELETE FROM fused_app_families WHERE app_family_id = $1`, familyID); err != nil {
		t.Fatalf("cleanup family: %v", err)
	}
	// Revoke the active operation grant to clear the final archive conflict.
	if _, _, err := repository.RevokeOperationAccess(ctx, actor, grant.GrantID); err != nil {
		t.Fatalf("RevokeOperationAccess: %v", err)
	}
	archived, err := repository.ArchiveTeam(ctx, team.ID, actor)
	// Once no active grants remain, archiving the team must succeed.
	if err != nil || archived.Team.Status != TeamStatusArchived {
		t.Fatalf("ArchiveTeam after revoke = (%#v, %v)", archived, err)
	}
}

// TestServiceContractEndpointStoresStableKey verifies snapshot writes persist stable_key in the indexed column.
func TestServiceContractEndpointStoresStableKey(t *testing.T) {
	ctx, cancel, pool, repository := accessControlTestRepository(t)
	defer cancel()
	defer pool.Close()

	serviceID, versionID := uuid.New(), uuid.New()
	epWithKey, epWithoutKey := uuid.New(), uuid.New()
	snapshot := ServiceContractSnapshot{
		ExecutionContractEnvelope: fusedobject.EngineExecutionContractSupport(),
		ServiceID:                 serviceID,
		ServiceVersionID:          versionID,
		Version:                   "1.0.0",
		Revision:                  1,
		SourceHash:                "hash-1",
		ServiceMetadata:           fusedobject.ServiceMetadata{Name: "billing", BaseURL: "https://api.example.com"},
		Endpoints: []fusedobject.Endpoint{
			{ID: epWithKey, Name: "getInvoice", Method: "GET", Path: "/invoices/{id}", NormalizedPath: "/invoices/{}", StableKey: "rest:GET:/invoices/{}"},
			{ID: epWithoutKey, Name: "legacyOp", Method: "GET", Path: "/legacy", NormalizedPath: "/legacy"},
		},
	}
	// Persist both keyed and unkeyed endpoints in one snapshot upsert.
	if _, err := repository.UpsertServiceContractSnapshot(ctx, snapshot); err != nil {
		t.Fatalf("UpsertServiceContractSnapshot: %v", err)
	}
	var storedWithKey, storedWithoutKey *string
	// Verify the indexed stable_key column received the canonical key for the keyed endpoint.
	if err := pool.QueryRow(ctx, `SELECT stable_key FROM fused_service_contract_endpoints WHERE endpoint_id = $1`, epWithKey).Scan(&storedWithKey); err != nil {
		t.Fatalf("query stable_key(with): %v", err)
	}
	// Verify omitted stable keys persist as SQL NULL instead of empty strings.
	if err := pool.QueryRow(ctx, `SELECT stable_key FROM fused_service_contract_endpoints WHERE endpoint_id = $1`, epWithoutKey).Scan(&storedWithoutKey); err != nil {
		t.Fatalf("query stable_key(without): %v", err)
	}
	// Non-empty stable keys must populate the column while empty values remain NULL.
	if storedWithKey == nil || *storedWithKey != "rest:GET:/invoices/{}" {
		t.Fatalf("storedWithKey = %v, want rest:GET:/invoices/{}", storedWithKey)
	}
	// Legacy endpoints without a stable key must stay NULL so partial indexes exclude them.
	if storedWithoutKey != nil {
		t.Fatalf("storedWithoutKey = %v, want nil", *storedWithoutKey)
	}
}
