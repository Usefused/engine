package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/Usefused/engine/internal/shared/models"
)

// newOperationGrantTestAppParams creates a minimal valid Unified App apply payload
// bound to a real pending config plan, bucket, and team owner for DB-backed tests.
func newOperationGrantTestAppParams(
	t *testing.T,
	ctx context.Context,
	configRepo ConfigRepository,
	poolDB *postgresStore,
	accountID uuid.UUID,
	actorSubjectID uuid.UUID,
	ownerTeamID uuid.UUID,
	serviceID uuid.UUID,
	serviceVersionID uuid.UUID,
	configKey string,
	appName string,
	version string,
	sourceHash string,
	opKey string,
	approvalRevision int64,
) ApplyAppConfigPlanParams {
	t.Helper()

	bucket, err := poolDB.CreateBucket(ctx, "grant-bucket-"+uuid.NewString()[:8], false)
	// Abort setup if the test credential bucket cannot be created.
	if err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}
	requiredPerms, err := accesscontrol.MarshalRequiredPermissions([]accesscontrol.Requirement{{
		Permission: accesscontrol.PermissionBucketUse,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucket.ID},
	}})
	// Abort setup if required permissions cannot serialize for the synthetic plan.
	if err != nil {
		t.Fatalf("MarshalRequiredPermissions: %v", err)
	}
	plan, err := configRepo.CreateConfigPlan(ctx, CreateConfigPlanParams{
		ConfigKey:           configKey,
		ConfigType:          ConfigTypeUnifiedApp,
		OwnerTeamID:         &ownerTeamID,
		SourceHash:          sourceHash,
		BaseGeneration:      0,
		Actions:             json.RawMessage(`[]`),
		DesiredState:        json.RawMessage(`{}`),
		ResolvedPayload:     json.RawMessage(`{}`),
		Blockers:            json.RawMessage(`[]`),
		Warnings:            json.RawMessage(`[]`),
		RequiredPermissions: requiredPerms,
		CreatedBy:           accountID,
	})
	// Abort setup if the pending config plan cannot be persisted.
	if err != nil {
		t.Fatalf("CreateConfigPlan: %v", err)
	}
	lease, err := configRepo.ReserveConfigPlanApply(ctx, plan.ID, plan.Revision)
	// Abort setup if the apply lease cannot be acquired for the pending plan.
	if err != nil {
		t.Fatalf("ReserveConfigPlanApply: %v", err)
	}
	appID := uuid.New()
	bundleJS := `export default function() { return "ok"; }`
	bundleDigest := UnifiedAppBundleDigest([]byte(bundleJS))
	selections, err := json.Marshal([]models.SDKSelection{{
		ServiceID:        serviceID,
		ServiceVersionID: serviceVersionID,
		SchemaVersion:    models.AppSelectionSchemaVersion,
		EndpointIDs:      []uuid.UUID{uuid.New()},
		OperationNames:   []string{"listInvoices"},
	}})
	// Fail setup early if selection metadata fails JSON encoding.
	if err != nil {
		t.Fatalf("marshal selections: %v", err)
	}
	manifestRaw := json.RawMessage(`{"schemaVersion":2}`)
	manifestHex, err := canonicaljson.HexSHA256(manifestRaw)
	// Fail setup early if canonical manifest digest computation fails.
	if err != nil {
		t.Fatalf("canonicalize manifest: %v", err)
	}
	manifestDigest := "sha256:" + manifestHex
	return ApplyAppConfigPlanParams{
		Plan: ApplyConfigPlanParams{
			State: UpsertConfigStateParams{
				ConfigKey:        configKey,
				ConfigType:       ConfigTypeUnifiedApp,
				SourceHash:       sourceHash,
				DesiredState:     json.RawMessage(`{}`),
				ManagedResources: json.RawMessage(`{}`),
				LatestResourceID: &appID,
				UpdatedBy:        accountID,
			},
			PlanID:           plan.ID,
			BaseGeneration:   plan.BaseGeneration,
			ExpectedRevision: plan.Revision,
			ApplyLeaseID:     lease.ID,
		},
		Scope: AppRuntime{
			AppID:              appID,
			AccountID:          accountID,
			OwnerTeamID:        ownerTeamID,
			BucketID:           bucket.ID,
			Kind:               AppKindUnifiedApp,
			Name:               appName,
			Version:            version,
			BundleDigest:       bundleDigest,
			ScopeSchemaVersion: models.AppSelectionSchemaVersion,
			Selections:         selections,
		},
		AuthorizedBucketName: bucket.Name,
		TokenHash:            "hash-" + appID.String(),
		TokenName:            "default",
		TokenPolicy:          AppTokenPolicy{AllowAll: true},
		TargetLanguage:       "typescript",
		ExecutionBundle: &UnifiedAppBundle{
			AppID:      appID,
			SourceHash: sourceHash,
			BundleJS:   bundleJS,
			Manifest:   manifestRaw,
		},
		OperationGrantCheck: &OperationGrantApplyInput{
			ActorSubjectID:   actorSubjectID,
			ManifestDigest:   manifestDigest,
			ApprovalRevision: approvalRevision,
			Requirements: []OperationGrantRequirement{{
				EntryID:            "listInvoicesEntry",
				OperationID:        "op_list_invoices",
				ServiceID:          serviceID,
				ServiceVersionID:   &serviceVersionID,
				StableOperationKey: opKey,
				SourceSpan:         "src/app.ts:4:1",
			}},
			SealApproval: func(res *OperationGrantCheckResult, ownerTeam, ownerSubject *uuid.UUID) (json.RawMessage, string, error) {
				ownerID := ownerTeamID.String()
				// Prefer the resolved transactional owner team UUID when present.
				if ownerTeam != nil {
					ownerID = ownerTeam.String()
				}
				return SealUnifiedAppApprovalRecord(UnifiedAppApprovalRecord{
					SchemaVersion:    UnifiedAppApprovalSchemaVersion,
					ManifestDigest:   manifestDigest,
					BundleDigest:     bundleDigest,
					SourceSetDigest:  sourceHash,
					LockDigest:       sourceHash,
					CompilerRevision: "test-compiler-v2",
					OwnerType:        "team",
					OwnerID:          ownerID,
					ApprovalRevision: int(res.ApprovalRevision),
					Grants:           []UnifiedAppApprovalGrant{},
				})
			},
		},
	}
}

// canonicalTestHex computes the sha256 hex digest of compact test JSON via UnifiedAppBundleDigest.
func canonicalTestHex(raw []byte) string {
	return UnifiedAppBundleDigest(raw)[len("sha256:"):]
}

// TestApplyAppConfigPlanOperationGrantsAtomic verifies live apply-time re-checking,
// approval sealing, entry-grant persistence, and full rollback on revocation or revision skew.
func TestApplyAppConfigPlanOperationGrantsAtomic(t *testing.T) {
	ctx, cancel, pool, repository := accessControlTestRepository(t)
	defer cancel()
	defer pool.Close()

	configRepo := NewPostgresConfigRepository(pool)
	accountID, _, adminActor, team := seedOperationGrantWorkspace(t, ctx, repository, "fsk_apply_opgrant")
	serviceID := insertWorkspaceServiceRow(t, ctx, pool, "billing", "Billing")
	versionID := uuid.New()
	opKey := "rest:GET:/invoices/{}"

	// Use a dedicated non-owner actor subject so wildcard Owner service.consume never masks narrow grants.
	actorSubjectID := insertActiveTestSubject(t, ctx, pool, "Builder Actor")

	// Grant the narrow operation to BOTH actor subject and owner team (no wildcard service.consume!).
	actorGrant, _, err := repository.GrantOperationAccess(ctx, adminActor, OperationGrantInput{
		AccountID: accountID, SubjectID: &actorSubjectID, ServiceID: serviceID,
		ServiceVersionID: &versionID, StableOperationKey: opKey,
	})
	// Abort if the actor's narrow operation grant cannot be persisted.
	if err != nil {
		t.Fatalf("GrantOperationAccess(actor): %v", err)
	}
	teamGrant, _, err := repository.GrantOperationAccess(ctx, adminActor, OperationGrantInput{
		AccountID: accountID, TeamID: &team.ID, ServiceID: serviceID,
		ServiceVersionID: &versionID, StableOperationKey: opKey,
	})
	// Abort if the owner team's narrow operation grant cannot be persisted.
	if err != nil {
		t.Fatalf("GrantOperationAccess(team): %v", err)
	}

	// 1. Happy path: succeeds with narrow grants only, seals approval, persists entry grants.
	okParams := newOperationGrantTestAppParams(
		t, ctx, configRepo, repository, accountID, actorSubjectID, team.ID,
		serviceID, versionID, "unified_app:billing-ok", "billing-ok", "1.0.0", "hash-ok", opKey, teamGrant.CreatedRevision,
	)
	result, err := configRepo.ApplyAppConfigPlan(ctx, okParams)
	// Confirm apply succeeds solely on matching narrow operation grants.
	if err != nil {
		t.Fatalf("ApplyAppConfigPlan(ok) err = %v", err)
	}
	// Verify the returned approval revision matches the pinned authorization revision.
	if result.ApprovalRevision != teamGrant.CreatedRevision {
		t.Fatalf("ApprovalRevision = %d, want %d", result.ApprovalRevision, teamGrant.CreatedRevision)
	}
	var entryGrantCount int
	// Fail if immutable audit rows cannot be queried after commit.
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM fused_app_entry_grants WHERE app_id = $1`, result.AppID).Scan(&entryGrantCount); err != nil {
		t.Fatalf("count fused_app_entry_grants: %v", err)
	}
	// Expect exactly one audit row corresponding to the single entry operation.
	if entryGrantCount != 1 {
		t.Fatalf("expected 1 fused_app_entry_grants row, got %d", entryGrantCount)
	}
	bundle, err := repository.GetUnifiedAppBundle(ctx, result.AppID)
	// Confirm the sealed approval record and digest persisted atomically with the bundle.
	if err != nil || len(bundle.ApprovalRecord) == 0 || bundle.ApprovalDigest == "" {
		t.Fatalf("expected sealed approval on committed bundle, got bundle=%#v err=%v", bundle, err)
	}

	// 2. Revision mismatch: another unrelated grant bumps revision between plan and apply.
	staleParams := newOperationGrantTestAppParams(
		t, ctx, configRepo, repository, accountID, actorSubjectID, team.ID,
		serviceID, versionID, "unified_app:billing-stale", "billing-stale", "1.0.0", "hash-stale", opKey, teamGrant.CreatedRevision,
	)
	// Advance authorization revision via an unrelated grant to simulate concurrent drift.
	if _, _, err := repository.GrantOperationAccess(ctx, adminActor, OperationGrantInput{
		AccountID: accountID, SubjectID: &actorSubjectID, ServiceID: serviceID,
		StableOperationKey: "rest:GET:/customers/{}",
	}); err != nil {
		t.Fatalf("bump revision via unrelated grant: %v", err)
	}
	// Apply must fail closed when live authorization revision no longer matches the plan.
	if _, err := configRepo.ApplyAppConfigPlan(ctx, staleParams); !errors.Is(err, ErrOperationGrantRevisionMismatch) {
		t.Fatalf("expected ErrOperationGrantRevisionMismatch, got %v", err)
	}
	stalePlan, err := configRepo.GetConfigPlan(ctx, staleParams.Plan.PlanID)
	// Rollback must leave the stale plan pending rather than falsely applied.
	if err != nil || stalePlan.Status != ConfigPlanStatusPending {
		t.Fatalf("expected stale plan to remain pending after rollback, got %#v err=%v", stalePlan, err)
	}

	// 3. Revoked grant: live check inside tx rejects with *OperationGrantDeniedError and rolls back cleanly.
	revokedGrant, _, err := repository.RevokeOperationAccess(ctx, adminActor, actorGrant.GrantID)
	// Abort if actor grant revocation fails before testing live apply denial.
	if err != nil {
		t.Fatalf("RevokeOperationAccess(actor): %v", err)
	}
	deniedParams := newOperationGrantTestAppParams(
		t, ctx, configRepo, repository, accountID, actorSubjectID, team.ID,
		serviceID, versionID, "unified_app:billing-denied", "billing-denied", "1.0.0", "hash-denied", opKey, *revokedGrant.RevokedRevision,
	)
	_, err = configRepo.ApplyAppConfigPlan(ctx, deniedParams)
	var denied *OperationGrantDeniedError
	// Confirm apply reports structured attribution blaming the actor for the revoked grant.
	if !errors.As(err, &denied) || len(denied.Missing) != 1 || denied.Missing[0].MissingOn != MissingGrantOnActor {
		t.Fatalf("expected OperationGrantDeniedError on actor, got %v", err)
	}
	var leakedApps int
	// Fail if post-rollback verification query cannot execute.
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM fused_apps WHERE app_id = $1`, deniedParams.Scope.AppID).Scan(&leakedApps); err != nil {
		t.Fatalf("count leaked fused_apps: %v", err)
	}
	// Transaction rollback must prevent any partial app row from surviving denial.
	if leakedApps != 0 {
		t.Fatalf("expected 0 leaked app rows after rollback, got %d", leakedApps)
	}
	// Verify impact preview surfaces the previously committed version under the recorded operation grant.
	chosenGrantID := actorGrant.GrantID
	// resolveAuditEntry chooses the lexicographically smaller UUID when both actor and owner rely on narrow grants.
	if teamGrant.GrantID.String() < chosenGrantID.String() {
		chosenGrantID = teamGrant.GrantID
	}
	impacts, err := repository.PreviewOperationGrantImpact(ctx, accountID, chosenGrantID)
	// Abort if impact preview query fails.
	if err != nil {
		t.Fatalf("PreviewOperationGrantImpact: %v", err)
	}
	// Expect the previously committed promoted app version to appear in impact preview.
	if len(impacts) != 1 || impacts[0].AppID != result.AppID || !impacts[0].Promoted {
		t.Fatalf("unexpected impact rows for grant %s: %#v", chosenGrantID, impacts)
	}
}
