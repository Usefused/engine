package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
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

// insertWorkspaceServiceRow registers a workspace service row so role bindings and impact queries can reference it.
func insertWorkspaceServiceRow(t *testing.T, ctx context.Context, pool *pgxpool.Pool, slug, name string) uuid.UUID {
	t.Helper()
	serviceID := uuid.New()
	_, err := pool.Exec(ctx, `
		INSERT INTO fused_workspace_services (service_id, service_slug, service_name)
		VALUES ($1, $2, $3)
	`, serviceID, slug, name)
	// Service rows are required for service-scoped role bindings and impact slug joins.
	if err != nil {
		t.Fatalf("insert workspace service: %v", err)
	}
	return serviceID
}

// testHexSHA256 computes a 64-character lowercase SHA-256 hex digest for schema-validated fixtures.
func testHexSHA256(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

// TestPreviewOperationGrantImpactSQLCoversGrantsAndCapabilityApps verifies the impact preview SQL
// binds directly to Token-Centric v1 Execution Grants and Capability App bundles without legacy tables.
func TestPreviewOperationGrantImpactSQLCoversGrantsAndCapabilityApps(t *testing.T) {
	required := []string{
		"FROM fused_operation_grants",
		"JOIN fused_execution_grants eg",
		"JOIN fused_app_families family",
		"JOIN fused_apps app",
		"JOIN fused_unified_app_bundles bundle",
		"'execution_grant'::text AS target_kind",
		"'capability_app'::text AS target_kind",
		"family.unified_active_app_id = app.app_id",
	}
	for _, fragment := range required {
		// Every required v1 table and projection must be present in the preview SQL.
		if !strings.Contains(previewOperationGrantImpactSQL, fragment) {
			t.Fatalf("previewOperationGrantImpactSQL missing %q", fragment)
		}
	}
	// Retired Manifest v2 entry-grant tables must never be queried by Token-Centric v1 impact preview.
	if strings.Contains(previewOperationGrantImpactSQL, "fused_app_entry_grants") {
		t.Fatal("previewOperationGrantImpactSQL must not reference deleted fused_app_entry_grants table")
	}
}

// TestOperationGrantsValidationAndCachedStoreFailClosed verifies unit-level input validation
// and fail-closed delegation when cachedStore wraps a nil or unsupported store.
func TestOperationGrantsValidationAndCachedStoreFailClosed(t *testing.T) {
	// Principal XOR and canonical key validation must fail closed before touching Postgres.
	svcID := uuid.New()
	accID := uuid.New()
	teamID := uuid.New()
	subjID := uuid.New()
	for _, invalid := range []OperationGrantInput{
		{AccountID: uuid.Nil, TeamID: &teamID, ServiceID: svcID, StableOperationKey: "rest:GET:/items"},
		{AccountID: accID, ServiceID: svcID, StableOperationKey: "rest:GET:/items"},
		{AccountID: accID, TeamID: &teamID, SubjectID: &subjID, ServiceID: svcID, StableOperationKey: "rest:GET:/items"},
		{AccountID: accID, TeamID: &teamID, ServiceID: svcID, StableOperationKey: "bad:key"},
	} {
		// Every malformed input must return ErrInvalidOperationGrantRequest.
		if err := validateOperationGrantInput(invalid); !errors.Is(err, ErrInvalidOperationGrantRequest) {
			t.Fatalf("validateOperationGrantInput(%#v) = %v, want ErrInvalidOperationGrantRequest", invalid, err)
		}
	}

	wrapped := NewCachedStore(nil, nil).(OperationGrantRepository)
	// Missing underlying repository must fail closed rather than returning empty slices.
	if _, err := wrapped.ListOperationGrants(context.Background(), accID, OperationGrantFilter{}); err == nil {
		t.Fatal("expected cachedStore without OperationGrantRepository to fail closed")
	}
	if _, err := wrapped.PreviewOperationGrantImpact(context.Background(), accID, uuid.New()); err == nil {
		t.Fatal("expected cachedStore impact preview without delegate to fail closed")
	}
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
	// Verify subject-owned checks emit owner_subject rather than owner_team on shortfalls.
	if err != nil || subjDenied.Allowed || len(subjDenied.Missing) != 1 || subjDenied.Missing[0].MissingOn != MissingGrantOnOwnerSubject {
		t.Fatalf("CheckOperationGrantsTx(owner_subject) = (%#v, %v)", subjDenied, err)
	}
}

// TestPreviewOperationGrantImpactAndArchiveBlocker verifies Token-Centric v1 impact previews
// across both Execution Grants and Capability Apps, promoted flags, and that active operation
// grants block team archival until revoked.
func TestPreviewOperationGrantImpactAndArchiveBlocker(t *testing.T) {
	ctx, cancel, pool, repository := accessControlTestRepository(t)
	defer cancel()
	defer pool.Close()

	accountID, _, actor, team := seedOperationGrantWorkspace(t, ctx, repository, "fsk_opgrant_impact")
	serviceID := insertWorkspaceServiceRow(t, ctx, pool, "acme-billing", "Acme Billing")
	versionID := uuid.New()
	opKey := "rest:POST:/v1/charges"

	// Persist a service contract snapshot binding opKey -> createCharge so impact preview maps catalog keys.
	if _, err := repository.UpsertServiceContractSnapshot(ctx, ServiceContractSnapshot{
		ExecutionContractEnvelope: fusedobject.EngineExecutionContractSupport(),
		ServiceID:                 serviceID,
		ServiceVersionID:          versionID,
		Version:                   "1.0.0",
		Revision:                  1,
		SourceHash:                "hash-impact-1",
		ServiceMetadata:           fusedobject.ServiceMetadata{Name: "acme-billing", BaseURL: "https://api.example.com"},
		Endpoints: []fusedobject.Endpoint{
			{ID: uuid.New(), Name: "createCharge", Method: "POST", Path: "/v1/charges", NormalizedPath: "/v1/charges", StableKey: opKey},
		},
	}); err != nil {
		t.Fatalf("UpsertServiceContractSnapshot: %v", err)
	}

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

	// Seed an active Execution Grant owned by team referencing acme-billing:createCharge.
	execGrantID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO fused_execution_grants (id, name, owner_team_id, allowed_operations, approval_status, scope_digest)
		VALUES ($1, 'billing-worker', $2, ARRAY['acme-billing:createCharge'], 'approved', $3)
	`, execGrantID, team.ID, testHexSHA256("exec-grant-1")); err != nil {
		t.Fatalf("insert execution grant: %v", err)
	}

	// Seed a Capability App family with one promoted version and one older non-promoted version.
	familyID, promotedAppID, oldAppID := uuid.New(), uuid.New(), uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO fused_app_families (app_family_id, account_id, kind, canonical_name, display_name, owner_team_id)
		VALUES ($1, $2, 'unified_app', 'ops-billing', 'Ops Billing', $3)
	`, familyID, accountID, team.ID); err != nil {
		t.Fatalf("insert app family: %v", err)
	}
	manifestJSON := `{"schemaVersion":1,"kind":"capability_app","app":{"name":"ops-billing","version":"1.0.0"},"entries":{"chargeCustomer":{"idempotency":"on","inputSchema":{},"outputSchema":{},"operations":["acme-billing:createCharge"]}}}`
	for _, appRow := range []struct {
		id      uuid.UUID
		version string
	}{
		{promotedAppID, "2.0.0"},
		{oldAppID, "1.0.0"},
	} {
		// Insert both Capability App versions and immutable bundles referencing acme-billing:createCharge.
		if _, err := pool.Exec(ctx, `
			INSERT INTO fused_apps (app_id, app_family_id, account_id, version, config_key, status)
			VALUES ($1, $2, $3, $4, $5, 'active')
		`, appRow.id, familyID, accountID, appRow.version, "unified_app:ops-billing:"+appRow.version); err != nil {
			t.Fatalf("insert app %s: %v", appRow.version, err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO fused_unified_app_bundles (app_id, bundle_js, manifest, source_hash)
			VALUES ($1, 'export {}', $2::jsonb, $3)
		`, appRow.id, manifestJSON, "src-"+appRow.version); err != nil {
			t.Fatalf("insert bundle %s: %v", appRow.version, err)
		}
	}
	// Mark only version 2.0.0 as the promoted active Capability App version.
	if _, err := pool.Exec(ctx, `
		UPDATE fused_app_families SET unified_active_app_id = $2, unified_target_initialized = true WHERE app_family_id = $1
	`, familyID, promotedAppID); err != nil {
		t.Fatalf("promote capability app version: %v", err)
	}

	impacts, err := repository.PreviewOperationGrantImpact(ctx, accountID, grant.GrantID)
	// Expect 2 Capability App rows (1.0.0 unpromoted, 2.0.0 promoted) + 1 Execution Grant row.
	if err != nil || len(impacts) != 3 {
		t.Fatalf("PreviewOperationGrantImpact = (%#v, %v), want 3 impacts", impacts, err)
	}
	// Sorted by target_kind: capability_app (1.0.0 unpromoted, 2.0.0 promoted), then execution_grant.
	if impacts[0].TargetKind != OperationGrantImpactTargetCapabilityApp || impacts[0].TargetID != oldAppID || impacts[0].Promoted || impacts[0].EntryID != "chargeCustomer" {
		t.Fatalf("impacts[0] = %#v, want unpromoted oldAppID capability_app", impacts[0])
	}
	if impacts[1].TargetKind != OperationGrantImpactTargetCapabilityApp || impacts[1].TargetID != promotedAppID || !impacts[1].Promoted {
		t.Fatalf("impacts[1] = %#v, want promoted promotedAppID capability_app", impacts[1])
	}
	if impacts[2].TargetKind != OperationGrantImpactTargetExecutionGrant || impacts[2].TargetID != execGrantID || !impacts[2].Promoted || impacts[2].CanonicalName != "billing-worker" {
		t.Fatalf("impacts[2] = %#v, want approved billing-worker execution_grant", impacts[2])
	}

	// Clean up dependent execution grant and capability app family before testing archive unblock.
	if _, err := pool.Exec(ctx, `DELETE FROM fused_execution_grants WHERE id = $1`, execGrantID); err != nil {
		t.Fatalf("cleanup execution grant: %v", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM fused_apps WHERE app_family_id = $1`, familyID); err != nil {
		t.Fatalf("cleanup apps: %v", err)
	}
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
