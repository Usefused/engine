package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// sdkGenerationBuildSelect retains rows with missing plan authority so scan fails visibly instead of silently stranding a build.
const sdkGenerationBuildSelect = `
	SELECT family.display_name, app.version, app.app_family_id, app.app_id,
	       app.source_hash, COALESCE(app.generator_version, ''),
	       family.target_language, app.selections,
	       COALESCE(plan.resolved_payload->>'description', ''),
	       COALESCE((plan.resolved_payload->>'include_mcp')::boolean, false),
	       COALESCE((plan.resolved_payload->>'skip_sandbox')::boolean, false),
	       COALESCE(plan.resolved_payload->>'default_engine_url', ''),
	       COALESCE(plan.resolved_payload->'contract_bindings', '[]'::jsonb),
	       plan.id, COALESCE(app.sdk_generation_job_id, ''),
	       app.account_id,
	       COALESCE(app.sdk_generation_status, ''),
           COALESCE(plan.resolved_payload->'unified_apps', '[]'::jsonb), COALESCE(plan.resolved_payload->'bridges', '[]'::jsonb), COALESCE(plan.resolved_payload->'agents', '[]'::jsonb)
	FROM fused_apps app
	JOIN fused_app_families family
	  ON family.app_family_id = app.app_family_id
	 AND family.account_id = app.account_id
	LEFT JOIN LATERAL (
		SELECT applied.id, applied.resolved_payload
		FROM fused_config_plans applied
		WHERE applied.config_key = app.config_key
		  AND applied.source_hash = app.source_hash
		  AND applied.status = 'applied'
		  AND NOT COALESCE((applied.resolved_payload->>'noop')::boolean, false)
		ORDER BY applied.applied_at DESC, applied.created_at DESC
		LIMIT 1
	) plan ON true
`

// GetSDKGenerationBuild recovers one exact SDK build and its durable Registry
// job identity without admitting the non-runnable app as execution scope.
func (s *postgresStore) GetSDKGenerationBuild(ctx context.Context, accountID, appID uuid.UUID) (*SDKGenerationBuild, error) {
	row := s.db.QueryRow(ctx, sdkGenerationBuildSelect+`
		WHERE app.account_id = $1 AND app.app_id = $2
		  AND family.kind = 'sdk'
	`, accountID, appID)
	build, err := scanSDKGenerationBuild(row)
	// Exact absence remains distinct from a malformed retained build.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrAppNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get SDK generation build: %w", err)
	}
	return build, nil
}

// ListPendingSDKGenerationBuilds returns one bounded keyset page for startup
// and periodic recovery without loading completed or failed jobs.
func (s *postgresStore) ListPendingSDKGenerationBuilds(ctx context.Context, after uuid.UUID, limit int) ([]SDKGenerationBuild, error) {
	// The package lease batch limit is also a safe upper bound for generation recovery pages.
	if limit <= 0 || limit > models.SDKPackageLeaseBatchLimit {
		limit = models.SDKPackageLeaseBatchLimit
	}
	rows, err := s.db.Query(ctx, sdkGenerationBuildSelect+`
		WHERE family.kind = 'sdk'
		  AND app.status = 'building'
		  AND app.sdk_generation_status = 'pending'
		  AND ($1 = '00000000-0000-0000-0000-000000000000'::uuid OR app.app_id > $1)
		ORDER BY app.app_id
		LIMIT $2
	`, after, limit)
	if err != nil {
		return nil, fmt.Errorf("list pending SDK generation builds: %w", err)
	}
	defer rows.Close()
	builds := make([]SDKGenerationBuild, 0, limit)
	for rows.Next() {
		build, scanErr := scanSDKGenerationBuild(rows)
		// One malformed build invalidates the page so the worker never skips it silently.
		if scanErr != nil {
			return nil, fmt.Errorf("scan pending SDK generation build: %w", scanErr)
		}
		builds = append(builds, *build)
	}
	return builds, rows.Err()
}

type sdkGenerationBuildScanner interface {
	Scan(...any) error
}

// scanSDKGenerationBuild decodes the shared exact and paginated build query
// while keeping its JSON validation identical for both callers.
func scanSDKGenerationBuild(row sdkGenerationBuildScanner) (*SDKGenerationBuild, error) {
	var build SDKGenerationBuild
	var selections, bindings, attachments, bridges, agents []byte
	var planID uuid.UUID
	err := row.Scan(
		&build.Request.Name, &build.Request.Version, &build.Request.AppFamilyID, &build.Request.AppID,
		&build.Request.SourceHash, &build.Request.GeneratorVersion, &build.Request.TargetLanguage,
		&selections, &build.Request.Description, &build.Request.IncludeMCP, &build.Request.SkipSandbox,
		&build.Request.DefaultEngineURL, &bindings, &planID, &build.JobID, &build.AccountID, &build.Status, &attachments, &bridges, &agents,
	)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(selections, &build.Request.Selections); err != nil {
		return nil, fmt.Errorf("decode SDK package selections: %w", err)
	}
	if err := json.Unmarshal(bindings, &build.Request.ContractBindings); err != nil {
		return nil, fmt.Errorf("decode SDK package contract bindings: %w", err)
	}
	// Recovery must replay the same hosted methods as the originally submitted package.
	if err := json.Unmarshal(attachments, &build.Request.UnifiedApps); err != nil {
		return nil, fmt.Errorf("decode SDK hosted app bindings: %w", err)
	}
	// Recovery retains the exact local contracts admitted at plan time.
	if err := json.Unmarshal(bridges, &build.Request.Bridges); err != nil {
		return nil, err
	}
	build.Request.IdempotencyKey = planID.String()
	// Recovery must not lose agent methods or substitute the target's current mutable registration.
	if err := json.Unmarshal(agents, &build.Request.Agents); err != nil {
		return nil, err
	}
	build.Request.TargetType = AppKindSDK.String()
	return &build, nil
}

// CompleteSDKGeneration atomically promotes only the still-pending matching
// SDK job, preventing a late old worker from activating a newer retry.
func (s *postgresStore) CompleteSDKGeneration(ctx context.Context, appID uuid.UUID, jobID, idempotencyKey string) (bool, error) {
	return s.transitionSDKGeneration(ctx, appID, jobID, idempotencyKey, models.SDKGenerationStatusComplete)
}

// FailSDKGeneration records a terminal package failure while retaining the
// immutable building version for explicit replan and retry.
func (s *postgresStore) FailSDKGeneration(ctx context.Context, appID uuid.UUID, jobID, idempotencyKey string) (bool, error) {
	return s.transitionSDKGeneration(ctx, appID, jobID, idempotencyKey, models.SDKGenerationStatusFailed)
}

// sdkGenerationTransitionSQL binds terminal state to the newest applied non-noop plan so an old attempt cannot finish a reclaimed job.
const sdkGenerationTransitionSQL = `
		UPDATE fused_apps
		SET status = $3,
		    sdk_generation_status = $4,
		    activated_at = CASE WHEN $3 = 'active' THEN COALESCE(activated_at, NOW()) ELSE activated_at END
		WHERE app_id = $1
		  AND sdk_generation_job_id = $2
		  AND status = 'building'
		  AND sdk_generation_status = 'pending'
		  AND $5 = (
			SELECT plan.id
			FROM fused_config_plans plan
			WHERE plan.config_key = fused_apps.config_key
			  AND plan.source_hash = fused_apps.source_hash
			  AND plan.status = 'applied'
			  AND NOT COALESCE((plan.resolved_payload->>'noop')::boolean, false)
			ORDER BY plan.applied_at DESC, plan.created_at DESC
			LIMIT 1
		  )`

// transitionSDKGeneration applies one compare-and-swap generation outcome so
// concurrent status checks and background recovery remain idempotent.
func (s *postgresStore) transitionSDKGeneration(ctx context.Context, appID uuid.UUID, jobID, idempotencyKey, terminal string) (bool, error) {
	planID, err := uuid.Parse(idempotencyKey)
	// The applied plan identity fences a retried Registry job whose durable job ID is intentionally reused.
	if err != nil {
		return false, errors.New("transition SDK generation: invalid generation attempt identity")
	}
	status := AppStatusBuilding
	// Only confirmed completion makes an SDK version runnable; failure stays building.
	if terminal == models.SDKGenerationStatusComplete {
		status = AppStatusActive
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("transition SDK generation: begin: %w", err)
	}
	defer tx.Rollback(ctx)
	// Completion reacquires quota under the singleton entitlement lock so two
	// building families cannot become runnable past the workspace limit.
	if status == AppStatusActive {
		if err := admitSDKGenerationActivation(ctx, tx, appID); err != nil {
			return false, err
		}
	}
	result, err := tx.Exec(ctx, sdkGenerationTransitionSQL, appID, jobID, status, terminal, planID)
	if err != nil {
		return false, fmt.Errorf("transition SDK generation: %w", err)
	}
	changed := result.RowsAffected() == 1
	// The hosted MCP alias becomes available only after the exact SDK build makes the shared version runnable.
	if changed && status == AppStatusActive {
		app, loadErr := scanApp(tx.QueryRow(ctx, appSelect+` WHERE a.app_id = $1`, appID))
		// A successful compare-and-swap must still have its immutable version in this transaction.
		if loadErr != nil {
			return false, fmt.Errorf("transition SDK generation: load activated app: %w", loadErr)
		}
		app.ExpectedFamilyKind = AppKindSDK
		if err := promoteStableMCPVersionTx(ctx, tx, *app); err != nil {
			return false, err
		}
	}
	// An idempotent loser commits no data change but still closes its transaction cleanly.
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("transition SDK generation: commit: %w", err)
	}
	return changed, nil
}

// admitSDKGenerationActivation serializes the invokable-family count and
// permits an already-runnable sibling family without allocating another unit.
// admitSDKGenerationActivation reserves every delivery allowance before a completed build becomes runnable.
func admitSDKGenerationActivation(ctx context.Context, tx pgx.Tx, appID uuid.UUID) error {
	var accountID, familyID uuid.UUID
	var hostedMCP bool
	err := tx.QueryRow(ctx, `
		SELECT account_id, app_family_id, hosted_mcp
		FROM fused_apps
		WHERE app_id = $1
	`, appID).Scan(&accountID, &familyID, &hostedMCP)
	// Completion must bind quota admission to the exact retained app before counting its family.
	if err != nil {
		return fmt.Errorf("activate SDK generation: load app identity: %w", err)
	}
	if err := admitSDKFamilyActivation(ctx, tx, accountID, familyID, false); err != nil {
		return err
	}
	// The hosted MCP route is activated by this same compare-and-swap, so its quota must be reserved now.
	if hostedMCP {
		return admitMCPFamilyActivation(ctx, tx, accountID, familyID)
	}
	return nil
}

// admitMCPFamilyActivation serializes standalone and shared hosted MCP activation against one Engine entitlement.
func admitMCPFamilyActivation(ctx context.Context, tx pgx.Tx, accountID, familyID uuid.UUID) error {
	var limit int
	err := tx.QueryRow(ctx, `SELECT max_mcp_families FROM fused_runtime_entitlements WHERE singleton_key = 1 FOR UPDATE`).Scan(&limit)
	// Missing entitlement state cannot turn an unreviewed transport runnable.
	if err != nil {
		return fmt.Errorf("activate MCP delivery: load entitlement: %w", err)
	}
	// A negative ceiling explicitly permits unlimited hosted families.
	if limit < 0 {
		return nil
	}
	var current int
	var targetInvokable, targetExists bool
	err = tx.QueryRow(ctx, `
		WITH families AS (
			SELECT family.app_family_id,
			       EXISTS (
			         SELECT 1 FROM fused_apps app
			         WHERE app.app_family_id = family.app_family_id
			           AND app.account_id = family.account_id
			           AND app.status IN ('active', 'deprecated')
			           AND (family.kind = 'mcp' OR app.hosted_mcp)
			       ) AS invokable
			FROM fused_app_families family
			WHERE family.account_id = $1 AND family.archived_at IS NULL
			  AND family.kind IN ('mcp', 'sdk', 'unified_app')
		)
		SELECT COUNT(*) FILTER (WHERE invokable),
		       COALESCE(BOOL_OR(app_family_id = $2 AND invokable), FALSE),
		       COALESCE(BOOL_OR(app_family_id = $2), FALSE)
		FROM families
	`, accountID, familyID).Scan(&current, &targetInvokable, &targetExists)
	// A missing or foreign family cannot borrow capacity from another tenant.
	if err != nil {
		return fmt.Errorf("activate MCP delivery: count families: %w", err)
	}
	if !targetExists {
		return errors.New("activate MCP delivery: target family not found")
	}
	// Another active version in this family already occupies its unit.
	if targetInvokable {
		return nil
	}
	// Only a new runnable MCP family consumes capacity.
	if current >= limit {
		return ErrMCPFamilyLimitExceeded
	}
	return nil
}

// admitSDKFamilyActivation serializes every path that can make an SDK or direct-API family invokable.
func admitSDKFamilyActivation(ctx context.Context, tx pgx.Tx, accountID, familyID uuid.UUID, directAPI bool) error {
	return admitPackageFamilyActivation(ctx, tx, accountID, familyID, AppKindSDK, directAPI)
}

// admitExecutionFamilyActivation reserves the Unified App's independent family quota.
func admitExecutionFamilyActivation(ctx context.Context, tx pgx.Tx, accountID, familyID uuid.UUID) error {
	return admitPackageFamilyActivation(ctx, tx, accountID, familyID, AppKindUnifiedApp, false)
}

// admitPackageFamilyActivation serializes both package and Engine-hosted activations against their existing entitlement.
func admitPackageFamilyActivation(ctx context.Context, tx pgx.Tx, accountID, familyID uuid.UUID, kind AppKind, directAPI bool) error {
	var limit int
	err := tx.QueryRow(ctx, `
		SELECT CASE WHEN $2 = 'unified_app' THEN max_unified_app_families
		            WHEN $1 THEN max_api_families ELSE max_sdk_families END
		FROM fused_runtime_entitlements
		WHERE singleton_key = 1
		FOR UPDATE
	`, directAPI, kind).Scan(&limit)
	// Missing entitlement state cannot safely turn a non-runnable version active.
	if err != nil {
		return fmt.Errorf("activate SDK generation: load entitlement: %w", err)
	}
	// A negative limit is explicitly unlimited and needs no count query.
	if limit < 0 {
		return nil
	}
	var current int
	var targetInvokable bool
	var targetExists bool
	err = tx.QueryRow(ctx, `
		WITH families AS (
			SELECT family.app_family_id,
			       EXISTS (
				 SELECT 1 FROM fused_apps app
				 WHERE app.app_family_id = family.app_family_id
				   AND app.account_id = family.account_id
				   AND app.status IN ('active', 'deprecated')
				   AND (
				     $4 = 'unified_app'
				     OR ($3 AND app.sdk_generation_status = 'skipped')
				     OR (NOT $3 AND app.sdk_generation_status IS DISTINCT FROM 'skipped')
				   )
			       ) AS invokable
			FROM fused_app_families family
			WHERE family.account_id = $1
			  AND family.kind = $4
		)
		SELECT COUNT(*) FILTER (WHERE invokable),
		       COALESCE(BOOL_OR(app_family_id = $2 AND invokable), FALSE),
		       COALESCE(BOOL_OR(app_family_id = $2), FALSE)
		FROM families
	`, accountID, familyID, directAPI, kind).Scan(&current, &targetInvokable, &targetExists)
	if err != nil {
		return fmt.Errorf("activate SDK generation: count families: %w", err)
	}
	// A missing or cross-account target family cannot consume or inherit quota.
	if !targetExists {
		return errors.New("activate SDK generation: target family not found")
	}
	// A sibling active version means this family already owns its quota unit.
	if targetInvokable {
		return nil
	}
	// Only a genuinely new runnable family is rejected at the selected delivery-class ceiling.
	if current >= limit {
		// Adapter-specific errors preserve stable remediation and telemetry at the API boundary.
		if kind == AppKindUnifiedApp {
			return ErrUnifiedAppFamilyLimitExceeded
		}
		if directAPI {
			return ErrAPIFamilyLimitExceeded
		}
		return ErrSDKFamilyLimitExceeded
	}
	return nil
}
