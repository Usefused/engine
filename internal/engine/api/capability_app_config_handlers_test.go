package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

// testCapabilityAppSource synthesizes minimal valid v1 TypeScript Capability App source for handler tests.
func testCapabilityAppSource(name, version string) string {
	return fmt.Sprintf(`import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";

export default app(%q, { version: %q }, () => {
  const ping = useFunction({
    description: "Health probe",
    input: z.object({}),
    output: z.object({ ok: z.boolean() }),
    idempotency: "off",
    async execute() {
      return { ok: true };
    },
  });
  return { ping };
});`, name, version)
}

// capabilityAppTestStore models the exact subset of store.Store, teamSlugResolver, and
// store.AppAccessRepository needed to exercise Capability App ownership preflight and v2+ inheritance.
type capabilityAppTestStore struct {
	store.Store
	accountID         uuid.UUID
	teamsBySlug       map[string]store.Team
	familiesByName    map[string]store.AppFamily
	appsByFamily      map[uuid.UUID][]store.App
	appsByID          map[uuid.UUID]store.App
	preflightDecision store.AppOwnershipDecision
	preflightErr      error
	preflightInputs   []store.AppOwnershipPreflight
}

// VerifyWorkspaceOwner confirms the request actor belongs to this fixture's workspace account.
func (s *capabilityAppTestStore) VerifyWorkspaceOwner(_ context.Context, accountID uuid.UUID) error {
	// Reject foreign workspace accounts fail-closed.
	if accountID != s.accountID {
		return store.ErrWorkspaceOwnerMismatch
	}
	return nil
}

// GetTeamBySlug resolves a seeded team slug for owner_team validation.
func (s *capabilityAppTestStore) GetTeamBySlug(_ context.Context, slug string) (store.Team, error) {
	team, ok := s.teamsBySlug[slug]
	// Missing teams fail owner resolution cleanly.
	if !ok {
		return store.Team{}, store.ErrTeamNotFound
	}
	return team, nil
}

// GetAppFamilyByIdentity looks up a live Capability App family by account, kind, and canonical name.
func (s *capabilityAppTestStore) GetAppFamilyByIdentity(_ context.Context, accountID uuid.UUID, kind, canonicalName string) (*store.AppFamily, error) {
	family, ok := s.familiesByName[canonicalName]
	// Require exact account and unified_app kind identity match.
	if !ok || family.AccountID != accountID || family.Kind.String() != kind {
		return nil, store.ErrAppFamilyNotFound
	}
	copied := family
	return &copied, nil
}

// ListApps returns seeded live versions for a Capability App family.
func (s *capabilityAppTestStore) ListApps(_ context.Context, appFamilyID uuid.UUID) ([]store.App, error) {
	return append([]store.App(nil), s.appsByFamily[appFamilyID]...), nil
}

// GetApp returns a seeded Capability App version by app_id.
func (s *capabilityAppTestStore) GetApp(_ context.Context, appID uuid.UUID) (*store.App, error) {
	app, ok := s.appsByID[appID]
	// Return standard not-found sentinel when the version does not exist.
	if !ok {
		return nil, store.ErrAppNotFound
	}
	copied := app
	return &copied, nil
}

// PreflightAppOwnership records each preflight call and returns the configured ownership decision.
func (s *capabilityAppTestStore) PreflightAppOwnership(_ context.Context, input store.AppOwnershipPreflight) (store.AppOwnershipDecision, error) {
	s.preflightInputs = append(s.preflightInputs, input)
	return s.preflightDecision, s.preflightErr
}

// ListAppBuildSelectors satisfies store.AppAccessRepository for capability app handler tests.
func (s *capabilityAppTestStore) ListAppBuildSelectors(context.Context, store.AppSelectorQuery) (store.AppSelectorPage, error) {
	return store.AppSelectorPage{}, nil
}

// ListAppOwningTeams satisfies store.AppAccessRepository for capability app handler tests.
func (s *capabilityAppTestStore) ListAppOwningTeams(context.Context, store.ActorTeamSelectorQuery) (store.AppOwningTeamPage, error) {
	return store.AppOwningTeamPage{}, nil
}

// ResolveAppOwningTeamReference satisfies store.AppAccessRepository for capability app handler tests.
func (s *capabilityAppTestStore) ResolveAppOwningTeamReference(context.Context, store.AppOwningTeamReferenceQuery) (uuid.UUID, error) {
	return uuid.Nil, store.ErrResourceReferenceNotFound
}

// capabilityAppTestConfigStore models store.ConfigRepository faithfully without mutating personal owners into teams.
type capabilityAppTestConfigStore struct {
	store.ConfigRepository
	states         map[string]*store.ConfigState
	plans          map[uuid.UUID]*store.ConfigPlan
	createdPlans   []store.CreateConfigPlanParams
	reserveCalls   int
	releaseCalls   int
	releasedLeases []uuid.UUID
	activeLeaseID  uuid.UUID
	reserveErr     error
	applyParams    *store.ApplyAppConfigPlanParams
	applyErr       error
	applyFamilyID  uuid.UUID
}

// GetConfigState returns the persisted ConfigState for configKey or nil when absent.
func (c *capabilityAppTestConfigStore) GetConfigState(_ context.Context, configKey string) (*store.ConfigState, error) {
	return c.states[configKey], nil
}

// CreateConfigPlan persists a pending ConfigPlan preserving exact personal or team ownership fields.
func (c *capabilityAppTestConfigStore) CreateConfigPlan(_ context.Context, params store.CreateConfigPlanParams) (*store.ConfigPlan, error) {
	c.createdPlans = append(c.createdPlans, params)
	// Lazily initialize plan storage so tests can construct concise literals.
	if c.plans == nil {
		c.plans = make(map[uuid.UUID]*store.ConfigPlan)
	}
	plan := &store.ConfigPlan{
		ID:                  uuid.New(),
		Revision:            1,
		ConfigKey:           params.ConfigKey,
		ConfigType:          params.ConfigType,
		OwnerSubjectID:      params.OwnerSubjectID,
		OwnerTeamID:         params.OwnerTeamID,
		SourceHash:          params.SourceHash,
		BaseGeneration:      params.BaseGeneration,
		Status:              store.ConfigPlanStatusPending,
		Actions:             params.Actions,
		DesiredState:        params.DesiredState,
		ResolvedPayload:     params.ResolvedPayload,
		RequiredPermissions: params.RequiredPermissions,
		CreatedBy:           params.CreatedBy,
	}
	c.plans[plan.ID] = plan
	return plan, nil
}

// GetConfigPlan loads a stored ConfigPlan by ID without altering its persisted owner columns.
func (c *capabilityAppTestConfigStore) GetConfigPlan(_ context.Context, planID uuid.UUID) (*store.ConfigPlan, error) {
	plan, ok := c.plans[planID]
	// Return standard not-found sentinel when the plan ID is unknown.
	if !ok {
		return nil, store.ErrConfigPlanNotFound
	}
	copied := *plan
	return &copied, nil
}

// ReserveConfigPlanApply records apply lease reservation and enforces single-writer fencing.
func (c *capabilityAppTestConfigStore) ReserveConfigPlanApply(_ context.Context, _ uuid.UUID, expectedRevision int) (*store.ConfigPlanApplyLease, error) {
	c.reserveCalls++
	// Propagate explicit test-injected reservation errors first.
	if c.reserveErr != nil {
		return nil, c.reserveErr
	}
	// Reject non-positive revisions identically to PostgreSQL.
	if expectedRevision <= 0 {
		return nil, store.ErrConfigPlanRevisionMismatch
	}
	// Fence concurrent applies while an active lease is held.
	if c.activeLeaseID != uuid.Nil {
		return nil, store.ErrConfigPlanApplyInProgress
	}
	c.activeLeaseID = uuid.New()
	return &store.ConfigPlanApplyLease{ID: c.activeLeaseID, ExpiresAt: time.Now().Add(time.Minute)}, nil
}

// ReleaseConfigPlanApply clears the active apply lease and records the release for test assertions.
func (c *capabilityAppTestConfigStore) ReleaseConfigPlanApply(_ context.Context, _ uuid.UUID, _ int, leaseID uuid.UUID) error {
	c.releaseCalls++
	c.releasedLeases = append(c.releasedLeases, leaseID)
	// Clear only when the caller holds the currently active lease ID.
	if c.activeLeaseID == leaseID {
		c.activeLeaseID = uuid.Nil
	}
	return nil
}

// ApplyAppConfigPlan records apply parameters and simulates atomic Capability App publication.
func (c *capabilityAppTestConfigStore) ApplyAppConfigPlan(_ context.Context, params store.ApplyAppConfigPlanParams) (*store.ApplyAppConfigPlanResult, error) {
	copied := params
	c.applyParams = &copied
	// Propagate explicit persistence errors before marking the plan applied.
	if c.applyErr != nil {
		return nil, c.applyErr
	}
	// Enforce the non-nil apply lease invariant required by PostgreSQL for unified_app applies.
	if params.Plan.ApplyLeaseID == uuid.Nil {
		return nil, store.ErrConfigPlanApplyInProgress
	}
	familyID := c.applyFamilyID
	// Synthesize a family ID when the fixture did not pin an existing one.
	if familyID == uuid.Nil {
		familyID = uuid.New()
	}
	return &store.ApplyAppConfigPlanResult{
		AppFamilyID:    familyID,
		AppID:          params.Scope.AppID,
		VersionCreated: true,
	}, nil
}

// actorWithCapabilityGrants constructs an authenticated actor with exact explicit grants.
func actorWithCapabilityGrants(t *testing.T, accountID, workspaceID, subjectID uuid.UUID, grants ...accesscontrol.Grant) accesscontrol.Actor {
	t.Helper()
	snapshot, err := appPermissionTestSnapshot(1, grants...)
	// Fixture grant construction must always yield a valid authorization snapshot.
	if err != nil {
		t.Fatalf("build authorization snapshot: %v", err)
	}
	return accesscontrol.Actor{
		AccountID:     accountID,
		WorkspaceID:   workspaceID,
		SubjectID:     subjectID,
		CredentialID:  uuid.New(),
		Kind:          accesscontrol.SubjectUser,
		Authorization: snapshot,
	}
}

// TestUnifiedAppConfigPlanDeniesForgedOwnerTeamBeforePersisting proves a Builder who holds workspace
// app.unified_app.create cannot plan an app owned by a team they do not belong to.
func TestUnifiedAppConfigPlanDeniesForgedOwnerTeamBeforePersisting(t *testing.T) {
	accountID, workspaceID, actorSubjectID := uuid.New(), uuid.New(), uuid.New()
	forgedTeam := store.Team{ID: uuid.New(), Slug: "forged-builders", Status: store.TeamStatusActive}
	s := &capabilityAppTestStore{
		accountID:   accountID,
		teamsBySlug: map[string]store.Team{forgedTeam.Slug: forgedTeam},
		// Deny membership so preflightConfigOwnership fails closed with 403 before compilation/persistence.
		preflightDecision: store.AppOwnershipDecision{Allowed: false, MembershipAllowed: false},
	}
	cfgStore := &capabilityAppTestConfigStore{}
	actor := actorWithCapabilityGrants(t, accountID, workspaceID, actorSubjectID, accesscontrol.Grant{
		Permission: accesscontrol.PermissionAppUnifiedAppCreate,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID},
	})

	body, _ := json.Marshal(map[string]any{
		"config": map[string]any{
			"apiVersion": "fused/v1",
			"kind":       "unified_app",
			"name":       "forged-capability",
			"version":    "1.0.0",
			"owner_team": forgedTeam.Slug,
			"source":     testCapabilityAppSource("forged-capability", "1.0.0"),
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", bytes.NewReader(body))
	req = req.WithContext(accesscontrol.ContextWithActor(req.Context(), actor))
	rec := httptest.NewRecorder()
	UnifiedAppConfigPlanHandler(cfgStore, s).ServeHTTP(rec, req)

	// Forged owner_team must be rejected with HTTP 403 Forbidden.
	if rec.Code != http.StatusForbidden {
		t.Fatalf("forged owner_team plan status = %d body=%s, want 403", rec.Code, rec.Body.String())
	}
	// Ownership preflight must execute before any plan row is persisted.
	if len(cfgStore.createdPlans) != 0 {
		t.Fatalf("denied forged-team plan persisted %d plan(s), want 0", len(cfgStore.createdPlans))
	}
	// Preflight must inspect the exact actor subject and forged team ID.
	if len(s.preflightInputs) != 1 || s.preflightInputs[0].ActorSubjectID != actorSubjectID || s.preflightInputs[0].OwnerTeamID != forgedTeam.ID {
		t.Fatalf("unexpected preflight inputs: %#v", s.preflightInputs)
	}
}

// TestUnifiedAppConfigApplyDeniesCrossSubjectPersonalPlan proves knowing another user's pending
// personal create plan receipt cannot let a different Builder apply it or reserve its lease.
func TestUnifiedAppConfigApplyDeniesCrossSubjectPersonalPlan(t *testing.T) {
	requireCompileIsolation(t)
	t.Setenv("FUSED_EXECUTION_COMPILER", "../../../runtime/execution/dist/src/cli.js")
	accountID, workspaceID := uuid.New(), uuid.New()
	aliceID, bobID := uuid.New(), uuid.New()
	s := &capabilityAppTestStore{accountID: accountID}
	cfgStore := &capabilityAppTestConfigStore{}

	createGrant := accesscontrol.Grant{
		Permission: accesscontrol.PermissionAppUnifiedAppCreate,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID},
	}
	alice := actorWithCapabilityGrants(t, accountID, workspaceID, aliceID, createGrant)
	bob := actorWithCapabilityGrants(t, accountID, workspaceID, bobID, createGrant)

	// Alice plans a new personally-owned Capability App.
	planBody, _ := json.Marshal(map[string]any{
		"config": map[string]any{
			"apiVersion": "fused/v1",
			"kind":       "unified_app",
			"name":       "alice-personal-app",
			"version":    "1.0.0",
			"source":     testCapabilityAppSource("alice-personal-app", "1.0.0"),
		},
	})
	planReq := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", bytes.NewReader(planBody))
	planReq = planReq.WithContext(accesscontrol.ContextWithActor(planReq.Context(), alice))
	planRec := httptest.NewRecorder()
	UnifiedAppConfigPlanHandler(cfgStore, s).ServeHTTP(planRec, planReq)
	// Alice's own personal plan must succeed cleanly.
	if planRec.Code != http.StatusOK {
		t.Fatalf("alice personal plan status = %d body=%s, want 200", planRec.Code, planRec.Body.String())
	}
	var planOut capabilityAppPlanResponse
	if err := json.Unmarshal(planRec.Body.Bytes(), &planOut); err != nil {
		t.Fatalf("decode alice plan response: %v", err)
	}

	// Bob attempts to apply Alice's pending personal plan even with workspace create authority.
	applyBody, _ := json.Marshal(map[string]any{
		"plan_id":       planOut.PlanID,
		"plan_revision": planOut.PlanRevision,
		"source_hash":   planOut.SourceHash,
	})
	applyReq := httptest.NewRequest(http.MethodPost, "/unified-app-config/apply", bytes.NewReader(applyBody))
	applyCtx := accesscontrol.ContextWithActor(applyReq.Context(), bob)
	applyReq = applyReq.WithContext(ContextWithAuthorizedPlanRevision(applyCtx, planOut.PlanRevision))
	applyRec := httptest.NewRecorder()
	UnifiedAppConfigApplyHandler(cfgStore, s).ServeHTTP(applyRec, applyReq)

	// Cross-subject apply of a pending personal create must fail closed with 403 Forbidden.
	if applyRec.Code != http.StatusForbidden {
		t.Fatalf("cross-subject personal apply status = %d body=%s, want 403", applyRec.Code, applyRec.Body.String())
	}
	// Preflight denial must run before acquiring an apply lease or touching runtime persistence.
	if cfgStore.reserveCalls != 0 || cfgStore.applyParams != nil {
		t.Fatalf("denied cross-subject apply touched lease/apply: reserveCalls=%d applyParams=%#v", cfgStore.reserveCalls, cfgStore.applyParams)
	}
}

// TestUnifiedAppConfigApplyEnforcesAuthorizedRevisionAndLeaseLifecycle verifies missing/mismatched
// authorized plan revisions, in-progress lease conflicts, and lease release on pre-commit failure.
func TestUnifiedAppConfigApplyEnforcesAuthorizedRevisionAndLeaseLifecycle(t *testing.T) {
	requireCompileIsolation(t)
	t.Setenv("FUSED_EXECUTION_COMPILER", "../../../runtime/execution/dist/src/cli.js")
	accountID, workspaceID, subjectID := uuid.New(), uuid.New(), uuid.New()
	s := &capabilityAppTestStore{accountID: accountID}
	cfgStore := &capabilityAppTestConfigStore{}
	actor := actorWithCapabilityGrants(t, accountID, workspaceID, subjectID, accesscontrol.Grant{
		Permission: accesscontrol.PermissionAppUnifiedAppCreate,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID},
	})

	planBody, _ := json.Marshal(map[string]any{
		"config": map[string]any{
			"apiVersion": "fused/v1",
			"kind":       "unified_app",
			"name":       "lease-check-app",
			"version":    "1.0.0",
			"source":     testCapabilityAppSource("lease-check-app", "1.0.0"),
		},
	})
	planReq := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", bytes.NewReader(planBody))
	planReq = planReq.WithContext(accesscontrol.ContextWithActor(planReq.Context(), actor))
	planRec := httptest.NewRecorder()
	UnifiedAppConfigPlanHandler(cfgStore, s).ServeHTTP(planRec, planReq)
	if planRec.Code != http.StatusOK {
		t.Fatalf("plan status = %d body=%s, want 200", planRec.Code, planRec.Body.String())
	}
	var planOut capabilityAppPlanResponse
	if err := json.Unmarshal(planRec.Body.Bytes(), &planOut); err != nil {
		t.Fatalf("decode plan response: %v", err)
	}
	applyPayload, _ := json.Marshal(map[string]any{
		"plan_id":       planOut.PlanID,
		"plan_revision": planOut.PlanRevision,
		"source_hash":   planOut.SourceHash,
	})

	// 1. Missing AuthorizedPlanRevisionFromContext must fail closed with 403 without reserving a lease.
	missingCtxReq := httptest.NewRequest(http.MethodPost, "/unified-app-config/apply", bytes.NewReader(applyPayload))
	missingCtxReq = missingCtxReq.WithContext(accesscontrol.ContextWithActor(missingCtxReq.Context(), actor))
	missingCtxRec := httptest.NewRecorder()
	UnifiedAppConfigApplyHandler(cfgStore, s).ServeHTTP(missingCtxRec, missingCtxReq)
	if missingCtxRec.Code != http.StatusForbidden || cfgStore.reserveCalls != 0 {
		t.Fatalf("missing authorized revision: status=%d reserveCalls=%d, want 403/0", missingCtxRec.Code, cfgStore.reserveCalls)
	}

	// 2. Mismatched AuthorizedPlanRevisionFromContext vs req.PlanRevision must fail with 409 without reserving a lease.
	mismatchReq := httptest.NewRequest(http.MethodPost, "/unified-app-config/apply", bytes.NewReader(applyPayload))
	mismatchCtx := accesscontrol.ContextWithActor(mismatchReq.Context(), actor)
	mismatchReq = mismatchReq.WithContext(ContextWithAuthorizedPlanRevision(mismatchCtx, planOut.PlanRevision+1))
	mismatchRec := httptest.NewRecorder()
	UnifiedAppConfigApplyHandler(cfgStore, s).ServeHTTP(mismatchRec, mismatchReq)
	if mismatchRec.Code != http.StatusConflict || cfgStore.reserveCalls != 0 {
		t.Fatalf("mismatched authorized revision: status=%d reserveCalls=%d, want 409/0", mismatchRec.Code, cfgStore.reserveCalls)
	}

	// 3. Concurrent in-progress apply lease conflict must map to HTTP 409 Conflict.
	cfgStore.reserveErr = store.ErrConfigPlanApplyInProgress
	inProgressReq := httptest.NewRequest(http.MethodPost, "/unified-app-config/apply", bytes.NewReader(applyPayload))
	inProgressCtx := accesscontrol.ContextWithActor(inProgressReq.Context(), actor)
	inProgressReq = inProgressReq.WithContext(ContextWithAuthorizedPlanRevision(inProgressCtx, planOut.PlanRevision))
	inProgressRec := httptest.NewRecorder()
	UnifiedAppConfigApplyHandler(cfgStore, s).ServeHTTP(inProgressRec, inProgressReq)
	if inProgressRec.Code != http.StatusConflict {
		t.Fatalf("in-progress apply lease conflict: status=%d body=%s, want 409", inProgressRec.Code, inProgressRec.Body.String())
	}
	cfgStore.reserveErr = nil

	// 4. Pre-commit apply persistence error must release the acquired lease and map ErrConfigPlanApplyInProgress to 409.
	cfgStore.applyErr = store.ErrConfigPlanApplyInProgress
	failReq := httptest.NewRequest(http.MethodPost, "/unified-app-config/apply", bytes.NewReader(applyPayload))
	failCtx := accesscontrol.ContextWithActor(failReq.Context(), actor)
	failReq = failReq.WithContext(ContextWithAuthorizedPlanRevision(failCtx, planOut.PlanRevision))
	failRec := httptest.NewRecorder()
	UnifiedAppConfigApplyHandler(cfgStore, s).ServeHTTP(failRec, failReq)
	if failRec.Code != http.StatusConflict || cfgStore.releaseCalls != 1 || cfgStore.activeLeaseID != uuid.Nil {
		t.Fatalf("pre-commit error lease release: status=%d releaseCalls=%d activeLease=%s", failRec.Code, cfgStore.releaseCalls, cfgStore.activeLeaseID)
	}

	// 5. Subsequent clean apply succeeds with a non-nil ApplyLeaseID populated on ApplyAppConfigPlanParams.
	cfgStore.applyErr = nil
	okReq := httptest.NewRequest(http.MethodPost, "/unified-app-config/apply", bytes.NewReader(applyPayload))
	okCtx := accesscontrol.ContextWithActor(okReq.Context(), actor)
	okReq = okReq.WithContext(ContextWithAuthorizedPlanRevision(okCtx, planOut.PlanRevision))
	okRec := httptest.NewRecorder()
	UnifiedAppConfigApplyHandler(cfgStore, s).ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK || cfgStore.applyParams == nil || cfgStore.applyParams.Plan.ApplyLeaseID == uuid.Nil {
		t.Fatalf("clean apply: status=%d body=%s applyParams=%#v", okRec.Code, okRec.Body.String(), cfgStore.applyParams)
	}
	// Successful commit must not spuriously invoke pre-commit lease rollback.
	if cfgStore.releaseCalls != 1 {
		t.Fatalf("unexpected lease release after committed apply: releaseCalls=%d, want 1", cfgStore.releaseCalls)
	}
}

// TestUnifiedAppConfigFamilyManagerCanPlanAndApplyV2WithoutCreateOrOwnerTeam proves a family manager
// without workspace-wide app.unified_app.create can plan and apply version 1.0.1 on an existing
// team-owned family without re-specifying owner_team, while rejecting a mismatched owner_team.
func TestUnifiedAppConfigFamilyManagerCanPlanAndApplyV2WithoutCreateOrOwnerTeam(t *testing.T) {
	requireCompileIsolation(t)
	t.Setenv("FUSED_EXECUTION_COMPILER", "../../../runtime/execution/dist/src/cli.js")
	accountID, workspaceID, managerSubjectID := uuid.New(), uuid.New(), uuid.New()
	ownerTeamID, otherTeamID := uuid.New(), uuid.New()
	familyID, v1AppID := uuid.New(), uuid.New()

	s := &capabilityAppTestStore{
		accountID: accountID,
		teamsBySlug: map[string]store.Team{
			"owner-team": {ID: ownerTeamID, Slug: "owner-team", Status: store.TeamStatusActive},
			"other-team": {ID: otherTeamID, Slug: "other-team", Status: store.TeamStatusActive},
		},
		familiesByName: map[string]store.AppFamily{
			"billing-ops": {
				AppFamilyID:   familyID,
				AccountID:     accountID,
				Kind:          store.AppKindUnifiedApp,
				CanonicalName: "billing-ops",
				DisplayName:   "billing-ops",
				OwnerTeamID:   ownerTeamID,
			},
		},
		appsByFamily: map[uuid.UUID][]store.App{
			familyID: {{AppID: v1AppID, AppFamilyID: familyID, AccountID: accountID, Version: "1.0.0", Status: store.AppStatusActive}},
		},
		appsByID: map[uuid.UUID]store.App{
			v1AppID: {AppID: v1AppID, AppFamilyID: familyID, AccountID: accountID, Version: "1.0.0", Status: store.AppStatusActive},
		},
		preflightDecision: store.AppOwnershipDecision{Allowed: true, MembershipAllowed: true},
	}
	cfgStore := &capabilityAppTestConfigStore{applyFamilyID: familyID}

	// Grant ONLY family-scoped app.unified_app.manage (explicitly NO workspace app.unified_app.create).
	managerActor := actorWithCapabilityGrants(t, accountID, workspaceID, managerSubjectID, accesscontrol.Grant{
		Permission: accesscontrol.PermissionAppUnifiedAppManage,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: familyID},
	})

	// 1. Mismatched owner_team on v1.0.1 must fail with 409 Conflict (family ownership is immutable).
	v2Source := testCapabilityAppSource("billing-ops", "1.0.1")
	mismatchBody, _ := json.Marshal(map[string]any{
		"config": map[string]any{
			"apiVersion": "fused/v1",
			"kind":       "unified_app",
			"name":       "billing-ops",
			"version":    "1.0.1",
			"owner_team": "other-team",
			"source":     v2Source,
		},
	})
	mismatchReq := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", bytes.NewReader(mismatchBody))
	mismatchReq = mismatchReq.WithContext(accesscontrol.ContextWithActor(mismatchReq.Context(), managerActor))
	mismatchRec := httptest.NewRecorder()
	UnifiedAppConfigPlanHandler(cfgStore, s).ServeHTTP(mismatchRec, mismatchReq)
	if mismatchRec.Code != http.StatusConflict {
		t.Fatalf("mismatched owner_team on existing family: status=%d body=%s, want 409", mismatchRec.Code, mismatchRec.Body.String())
	}

	// 2. Plan v1.0.1 WITHOUT specifying owner_team must inherit ownerTeamID and anchor preflight to v1AppID.
	planBody, _ := json.Marshal(map[string]any{
		"config_key": "unified_app:billing-ops:1.0.1",
		"config": map[string]any{
			"apiVersion": "fused/v1",
			"kind":       "unified_app",
			"name":       "billing-ops",
			"version":    "1.0.1",
			"source":     v2Source,
		},
	})
	planReq := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", bytes.NewReader(planBody))
	planReq = planReq.WithContext(accesscontrol.ContextWithActor(planReq.Context(), managerActor))
	planRec := httptest.NewRecorder()
	UnifiedAppConfigPlanHandler(cfgStore, s).ServeHTTP(planRec, planReq)
	if planRec.Code != http.StatusOK {
		t.Fatalf("v1.0.1 family manager plan status=%d body=%s, want 200", planRec.Code, planRec.Body.String())
	}
	if len(cfgStore.createdPlans) != 1 || cfgStore.createdPlans[0].OwnerTeamID == nil || *cfgStore.createdPlans[0].OwnerTeamID != ownerTeamID {
		t.Fatalf("v1.0.1 plan did not inherit family OwnerTeamID: %#v", cfgStore.createdPlans)
	}
	if len(s.preflightInputs) != 1 || s.preflightInputs[0].OwnerTeamID != ownerTeamID || s.preflightInputs[0].ExistingAppID == nil || *s.preflightInputs[0].ExistingAppID != v1AppID {
		t.Fatalf("plan ownership preflight did not receive inherited team/anchor: %#v", s.preflightInputs)
	}
	var planOut capabilityAppPlanResponse
	if err := json.Unmarshal(planRec.Body.Bytes(), &planOut); err != nil {
		t.Fatalf("decode v1.0.1 plan response: %v", err)
	}

	// 3. Apply v1.0.1 with AuthorizedPlanRevisionFromContext must pass preflight with v1AppID anchor and commit under ownerTeamID.
	applyBody, _ := json.Marshal(map[string]any{
		"plan_id":       planOut.PlanID,
		"plan_revision": planOut.PlanRevision,
		"source_hash":   planOut.SourceHash,
	})
	applyReq := httptest.NewRequest(http.MethodPost, "/unified-app-config/apply", bytes.NewReader(applyBody))
	applyCtx := accesscontrol.ContextWithActor(applyReq.Context(), managerActor)
	applyReq = applyReq.WithContext(ContextWithAuthorizedPlanRevision(applyCtx, planOut.PlanRevision))
	applyRec := httptest.NewRecorder()
	UnifiedAppConfigApplyHandler(cfgStore, s).ServeHTTP(applyRec, applyReq)
	if applyRec.Code != http.StatusOK {
		t.Fatalf("v1.0.1 family manager apply status=%d body=%s, want 200", applyRec.Code, applyRec.Body.String())
	}
	if len(s.preflightInputs) != 2 || s.preflightInputs[1].OwnerTeamID != ownerTeamID || s.preflightInputs[1].ExistingAppID == nil || *s.preflightInputs[1].ExistingAppID != v1AppID {
		t.Fatalf("apply ownership preflight did not receive stored family anchor: %#v", s.preflightInputs)
	}
	// Apply must preserve inherited owner team, active lease, and Engine-compiled execution bundle.
	if cfgStore.applyParams == nil || cfgStore.applyParams.Scope.OwnerTeamID != ownerTeamID || cfgStore.applyParams.Plan.ApplyLeaseID == uuid.Nil || cfgStore.applyParams.ExecutionBundle == nil {
		t.Fatalf("apply params missing inherited owner team, lease, or compiled bundle: %#v", cfgStore.applyParams)
	}
}

// TestUnifiedAppConfigPlanEnvelopeAndConfigKeyParity verifies the handler accepts {"config": {...}}
// with an optional matching config_key and fails closed on mismatched keys, unknown/bundle_digest fields, missing source, or unwrapped docs.
func TestUnifiedAppConfigPlanEnvelopeAndConfigKeyParity(t *testing.T) {
	requireCompileIsolation(t)
	t.Setenv("FUSED_EXECUTION_COMPILER", "../../../runtime/execution/dist/src/cli.js")
	accountID, workspaceID, subjectID := uuid.New(), uuid.New(), uuid.New()
	s := &capabilityAppTestStore{accountID: accountID}
	actor := actorWithCapabilityGrants(t, accountID, workspaceID, subjectID, accesscontrol.Grant{
		Permission: accesscontrol.PermissionAppUnifiedAppCreate,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID},
	})
	validSource := testCapabilityAppSource("billing-ops", "1.0.0")
	digest := "sha256:" + strings.Repeat("f", 64)
	validDoc := map[string]any{
		"apiVersion": "fused/v1",
		"kind":       "unified_app",
		"name":       "billing-ops",
		"version":    "1.0.0",
		"source":     validSource,
	}

	tests := []struct {
		name       string
		payload    any
		wantStatus int
	}{
		{
			name:       "envelope_without_config_key",
			payload:    map[string]any{"config": validDoc},
			wantStatus: http.StatusOK,
		},
		{
			name:       "envelope_with_matching_config_key",
			payload:    map[string]any{"config_key": "unified_app:billing-ops:1.0.0", "config": validDoc},
			wantStatus: http.StatusOK,
		},
		{
			name:       "envelope_with_mismatched_config_key",
			payload:    map[string]any{"config_key": "unified_app:other-app:1.0.0", "config": validDoc},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "envelope_with_unknown_top_level_field",
			payload:    map[string]any{"config": validDoc, "unexpected": true},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "unwrapped_direct_config_document",
			payload:    validDoc,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "envelope_with_null_config",
			payload:    map[string]any{"config": nil},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "bundle_digest_only_without_source_rejected",
			payload: map[string]any{"config": map[string]any{
				"apiVersion": "fused/v1", "kind": "unified_app", "name": "billing-ops", "version": "1.0.0", "bundle_digest": digest,
			}},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "caller_supplied_bundle_digest_with_source_rejected",
			payload: map[string]any{"config": map[string]any{
				"apiVersion": "fused/v1", "kind": "unified_app", "name": "billing-ops", "version": "1.0.0", "source": validSource, "bundle_digest": digest,
			}},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "missing_source_rejected",
			payload: map[string]any{"config": map[string]any{
				"apiVersion": "fused/v1", "kind": "unified_app", "name": "billing-ops", "version": "1.0.0",
			}},
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfgStore := &capabilityAppTestConfigStore{}
			raw, _ := json.Marshal(tc.payload)
			req := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", bytes.NewReader(raw))
			req = req.WithContext(accesscontrol.ContextWithActor(req.Context(), actor))
			rec := httptest.NewRecorder()
			UnifiedAppConfigPlanHandler(cfgStore, s).ServeHTTP(rec, req)
			// Handler must enforce the exact canonical envelope contract shared with middleware.
			if rec.Code != tc.wantStatus {
				t.Fatalf("%s: status=%d body=%s, want %d", tc.name, rec.Code, rec.Body.String(), tc.wantStatus)
			}
		})
	}
}

// TestAppApplyPersistenceErrorMapsApplyInProgress verifies ErrConfigPlanApplyInProgress translates to HTTP 409 Conflict.
func TestAppApplyPersistenceErrorMapsApplyInProgress(t *testing.T) {
	mapped := appApplyPersistenceError(context.Background(), store.ErrConfigPlanApplyInProgress, uuid.New())
	var httpErr workspaceConfigHTTPError
	// Concurrent apply lease contention must surface as a retryable 409 Conflict envelope.
	if !errors.As(mapped, &httpErr) || httpErr.status != http.StatusConflict {
		t.Fatalf("mapped error = %#v, want 409 Conflict", mapped)
	}
}
