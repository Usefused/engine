package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestApplyAppConfigPlanConcurrentWinnerKeepsRuntime verifies concurrent Capability App applies admit exactly one coherent winner.
func TestApplyAppConfigPlanConcurrentWinnerKeepsRuntime(t *testing.T) {
	fixture := newConcurrentArtifactApplyFixture(t)
	start := make(chan struct{})
	errorsByApply := make([]error, 2)
	var wait sync.WaitGroup
	for index := range errorsByApply {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			<-start
			_, errorsByApply[index] = fixture.repository.ApplyAppConfigPlan(fixture.ctx, fixture.params)
		}(index)
	}
	close(start)
	wait.Wait()

	succeeded := 0
	for _, err := range errorsByApply {
		// Exactly one apply must succeed while the concurrent loser receives a clean fencing rejection.
		if err == nil {
			succeeded++
			continue
		}
		if !errors.Is(err, ErrConfigPlanNotFound) && !errors.Is(err, ErrConfigPlanRevisionMismatch) && !strings.Contains(err.Error(), "config generation changed") {
			t.Fatalf("concurrent loser error = %v", err)
		}
	}
	if succeeded != 1 {
		t.Fatalf("successful applies = %d, errors=%v", succeeded, errorsByApply)
	}
	assertAtomicArtifactApplyState(t, fixture)
}

// TestApplyAppConfigPlanUsesAuthorizationBeforeTeamLockOrder prevents lock-order deadlocks between apply and team archival.
func TestApplyAppConfigPlanUsesAuthorizationBeforeTeamLockOrder(t *testing.T) {
	fixture := newConcurrentArtifactApplyFixture(t)
	blocker, err := fixture.repository.db.Begin(fixture.ctx)
	if err != nil {
		t.Fatalf("begin blocker: %v", err)
	}
	defer blocker.Rollback(fixture.ctx)
	if _, err := lockAuthorizationState(fixture.ctx, blocker); err != nil {
		t.Fatalf("lock authorization state: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, applyErr := fixture.repository.ApplyAppConfigPlan(fixture.ctx, fixture.params)
		done <- applyErr
	}()
	// If apply ever locks the team before authorization again, this query and the apply form a deadlock cycle.
	time.Sleep(75 * time.Millisecond)
	teamCtx, cancel := context.WithTimeout(fixture.ctx, 500*time.Millisecond)
	defer cancel()
	var status TeamStatus
	if err := blocker.QueryRow(teamCtx, `SELECT status FROM fused_teams WHERE id = $1 FOR UPDATE`, fixture.params.Scope.OwnerTeamID).Scan(&status); err != nil {
		t.Fatalf("team lock blocked behind apply's authorization wait: %v", err)
	}
	if err := blocker.Commit(fixture.ctx); err != nil {
		t.Fatalf("commit blocker: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("apply after lock release: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("artifact apply did not finish after ordered locks were released")
	}
}

// TestApplyUnifiedAppConfigPlanPublishesCompiledBundleAtomically covers the plan-to-traffic transaction with a real PostgreSQL repository.
func TestApplyUnifiedAppConfigPlanPublishesCompiledBundleAtomically(t *testing.T) {
	fixture := newConcurrentArtifactApplyFixture(t)
	bundle := UnifiedAppBundle{AppID: fixture.params.Scope.AppID, SourceHash: fixture.params.Plan.State.SourceHash, BundleJS: "globalThis.FusedCapabilityApp={};", Manifest: json.RawMessage(`{"schemaVersion":1}`)}
	fixture.params.Scope.BundleDigest = UnifiedAppBundleDigest([]byte(bundle.BundleJS))
	fixture.params.ExecutionBundle = &bundle
	result, err := fixture.repository.ApplyAppConfigPlan(fixture.ctx, fixture.params)
	// Apply may report success only after the exact bundle and traffic pointer commit together.
	if err != nil {
		t.Fatalf("ApplyAppConfigPlan: %v", err)
	}
	appStore := NewPostgresStore(fixture.pool).(*postgresStore)
	target, err := appStore.UnifiedAppTrafficTarget(fixture.ctx, result.AppFamilyID)
	// The family pointer must advance to the published version atomically.
	if err != nil || target != result.AppID {
		t.Fatalf("traffic target = %s, err = %v; want %s", target, err, result.AppID)
	}
	stored, err := appStore.GetUnifiedAppBundle(fixture.ctx, result.AppID)
	// The returned version must already have its immutable compiled code.
	if err != nil || stored.BundleJS != bundle.BundleJS {
		t.Fatalf("stored bundle = %#v, err = %v", stored, err)
	}
}

// TestApplyUnifiedAppConfigPlanRollsBackBundleFailure proves a late artifact failure cannot publish an app or applied plan.
func TestApplyUnifiedAppConfigPlanRollsBackBundleFailure(t *testing.T) {
	fixture := newConcurrentArtifactApplyFixture(t)
	bundle := UnifiedAppBundle{AppID: fixture.params.Scope.AppID, SourceHash: "different-source", BundleJS: "globalThis.FusedCapabilityApp={};", Manifest: json.RawMessage(`{"schemaVersion":1}`)}
	fixture.params.Scope.BundleDigest = UnifiedAppBundleDigest([]byte(bundle.BundleJS))
	fixture.params.ExecutionBundle = &bundle
	tx, err := fixture.repository.db.Begin(fixture.ctx)
	if err != nil {
		t.Fatalf("begin transaction: %v", err)
	}
	defer tx.Rollback(fixture.ctx)
	// Calling the inner transaction helper injects a late bundle write failure after app publication logic.
	if _, err := lockAuthorizationState(fixture.ctx, tx); err != nil {
		t.Fatalf("lock authorization: %v", err)
	}
	_, err = applyAppConfigPlanTx(fixture.ctx, tx, &fixture.params)
	if err == nil {
		t.Fatal("late bundle mismatch was admitted")
	}
	if err := tx.Rollback(fixture.ctx); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	assertExecutionBundleApplyRolledBack(t, fixture)
}

// assertExecutionBundleApplyRolledBack verifies no app, artifact, or applied plan survived the failed transaction.
func assertExecutionBundleApplyRolledBack(t *testing.T, fixture concurrentArtifactApplyFixture) {
	t.Helper()
	var apps, bundles int
	if err := fixture.pool.QueryRow(fixture.ctx, `SELECT COUNT(*) FROM fused_apps WHERE app_id=$1`, fixture.params.Scope.AppID).Scan(&apps); err != nil {
		t.Fatalf("count apps: %v", err)
	}
	if err := fixture.pool.QueryRow(fixture.ctx, `SELECT COUNT(*) FROM fused_unified_app_bundles WHERE app_id=$1`, fixture.params.Scope.AppID).Scan(&bundles); err != nil {
		t.Fatalf("count bundles: %v", err)
	}
	// Both rows must be absent because the bundle and app shared one transaction.
	if apps != 0 || bundles != 0 {
		t.Fatalf("rolled-back rows: apps=%d bundles=%d", apps, bundles)
	}
	plan, err := fixture.repository.GetConfigPlan(fixture.ctx, fixture.params.Plan.PlanID)
	// A failed attachment cannot mark the reviewed plan applied.
	if err != nil || plan.Status != ConfigPlanStatusPending {
		t.Fatalf("plan after rollback = %#v, err=%v", plan, err)
	}
}

type concurrentArtifactApplyFixture struct {
	ctx        context.Context
	repository *postgresConfigRepository
	pool       *pgxpool.Pool
	params     ApplyAppConfigPlanParams
}

// newConcurrentArtifactApplyFixture creates an isolated database and pending Capability App plan for apply concurrency tests.
func newConcurrentArtifactApplyFixture(t *testing.T) concurrentArtifactApplyFixture {
	t.Helper()
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("DATABASE_URL is required for artifact apply integration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	pool := isolatedBootstrapPool(t, ctx, dbURL)
	t.Cleanup(pool.Close)
	accountID := uuid.New()
	accessRepository := NewPostgresStore(pool).(*postgresStore)
	if _, err := accessRepository.BootstrapWorkspace(ctx, accountID, "Artifact Apply Workspace"); err != nil {
		t.Fatalf("BootstrapWorkspace: %v", err)
	}
	if _, err := accesscontrol.BootstrapOwner(ctx, accessRepository, accountID, "fsk_artifact_apply_"+uuid.NewString()); err != nil {
		t.Fatalf("BootstrapOwner: %v", err)
	}
	ownerTeamID := seedAppOwnerTeam(t, ctx, pool)
	repository := NewPostgresConfigRepository(pool).(*postgresConfigRepository)
	configKey := "unified_app:concurrent:" + uuid.NewString()
	required, err := accesscontrol.MarshalRequiredPermissions([]accesscontrol.Requirement{{
		Permission: accesscontrol.PermissionAppUnifiedAppCreate,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: uuid.New()},
	}})
	if err != nil {
		t.Fatalf("required permissions: %v", err)
	}
	plan, err := repository.CreateConfigPlan(ctx, CreateConfigPlanParams{
		ConfigKey: configKey, ConfigType: ConfigTypeUnifiedApp, OwnerTeamID: &ownerTeamID,
		SourceHash: "source", BaseGeneration: 0, Actions: []byte("[]"), DesiredState: []byte("{}"),
		ResolvedPayload: []byte(`{"description":"Coordinate work through the connected service."}`), Blockers: []byte("[]"), Warnings: []byte("[]"),
		RequiredPermissions: required, CreatedBy: accountID,
	})
	if err != nil {
		t.Fatalf("CreateConfigPlan: %v", err)
	}
	lease, err := repository.ReserveConfigPlanApply(ctx, plan.ID, plan.Revision)
	if err != nil {
		t.Fatalf("ReserveConfigPlanApply: %v", err)
	}
	appID := uuid.New()
	version := uuid.NewString()
	return concurrentArtifactApplyFixture{
		ctx: ctx, repository: repository, pool: pool,
		params: ApplyAppConfigPlanParams{
			Plan: ApplyConfigPlanParams{
				State:  UpsertConfigStateParams{ConfigKey: configKey, ConfigType: ConfigTypeUnifiedApp, SourceHash: "source", DesiredState: []byte("{}"), ManagedResources: []byte("{}"), LatestResourceID: &appID, UpdatedBy: accountID},
				PlanID: plan.ID, BaseGeneration: plan.BaseGeneration, ExpectedRevision: plan.Revision, ApplyLeaseID: lease.ID,
			},
			Scope: AppRuntime{
				AccountID: accountID, AppID: appID, OwnerTeamID: ownerTeamID,
				Selections: []byte(`[]`), ScopeSchemaVersion: models.AppScopeSchemaVersion,
				Kind: AppKindUnifiedApp, Name: "concurrent", Description: "Coordinate work through the connected service.", Version: version, ConfigKey: configKey,
			},
			TargetLanguage: "typescript",
			AppStatus:      AppStatusActive,
		},
	}
}

// assertAtomicArtifactApplyState verifies runtime, config state, and plan rows committed together.
func assertAtomicArtifactApplyState(t *testing.T, fixture concurrentArtifactApplyFixture) {
	t.Helper()
	var scopes, states, applied int
	queries := []struct {
		query string
		arg   any
		out   *int
	}{
		{`SELECT COUNT(*) FROM fused_apps WHERE app_id = $1`, fixture.params.Scope.AppID, &scopes},
		{`SELECT COUNT(*) FROM fused_config_states WHERE latest_resource_id = $1`, fixture.params.Scope.AppID, &states},
		{`SELECT COUNT(*) FROM fused_config_plans WHERE id = $1 AND status = 'applied'`, fixture.params.Plan.PlanID, &applied},
	}
	for _, query := range queries {
		if err := fixture.pool.QueryRow(fixture.ctx, query.query, query.arg).Scan(query.out); err != nil {
			t.Fatalf("verify atomic state: %v", err)
		}
	}
	if scopes != 1 || states != 1 || applied != 1 {
		t.Fatalf("atomic artifact state scopes=%d states=%d applied=%d", scopes, states, applied)
	}
	assertAppRuntimeDescription(t, fixture)
}

// assertAppRuntimeDescription proves runtime reads project immutable description prose from the applied plan.
func assertAppRuntimeDescription(t *testing.T, fixture concurrentArtifactApplyFixture) {
	t.Helper()
	runtime, err := NewPostgresStore(fixture.pool).GetAppRuntime(fixture.ctx, fixture.params.Scope.AppID)
	if err != nil {
		t.Fatalf("read runtime description: %v", err)
	}
	if runtime.Description != fixture.params.Scope.Description {
		t.Fatalf("runtime description = %q, want %q", runtime.Description, fixture.params.Scope.Description)
	}
}
