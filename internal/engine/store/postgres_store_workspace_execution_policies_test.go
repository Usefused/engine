package store

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/shared/db"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/ratelimitpolicy"
	"github.com/Usefused/engine/internal/shared/retrypolicy"
	"github.com/google/uuid"
)

// TestPostgresStore_WorkspaceExecutionPolicyOverride verifies field-level tier
// merging between service-default and version-override rows (including
// case-insensitive DefaultHeaders merging and nil vs empty {} SQL semantics),
// exact-batch separation, in-place upsert uniqueness, and independent resets.
func TestPostgresStore_WorkspaceExecutionPolicyOverride(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("Skipping workspace execution policy override test: DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool, err := db.InitEnginePostgres(ctx, dbURL)
	if err != nil {
		t.Fatalf("failed to connect to DB: %v", err)
	}
	defer pool.Close()

	base := NewPostgresStore(pool)
	s, ok := base.(WorkspaceExecutionPolicyStore)
	if !ok {
		t.Fatal("store does not implement workspace execution policy store")
	}
	batchStore, ok := base.(WorkspaceExecutionPolicyBatchStore)
	if !ok {
		t.Fatal("store does not implement effective workspace execution policy batch store")
	}
	serviceID := uuid.New()
	versionID := uuid.New()
	otherVersionID := uuid.New()
	serviceTimeoutMs := 45000
	versionTimeoutMs := 5000
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_workspace_execution_policies WHERE service_id = $1`, serviceID)
	})

	// Service-default tier: rate limit, timeout, and default headers.
	serviceDefault, err := s.UpsertWorkspaceExecutionPolicyOverride(ctx, WorkspaceExecutionPolicyOverride{
		ServiceID:      serviceID,
		RateLimit:      testWorkspaceRateLimit(5),
		TimeoutMs:      &serviceTimeoutMs,
		DefaultHeaders: models.DefaultHeaders{"X-Tenant": "base-tenant", "X-Env": "prod"},
	})
	if err != nil {
		t.Fatalf("upsert service-default override: %v", err)
	}
	if serviceDefault.ServiceVersionID != nil {
		t.Fatalf("service-default override should have nil ServiceVersionID, got %v", serviceDefault.ServiceVersionID)
	}
	if serviceDefault.RetryConfig != nil {
		t.Fatalf("unset RetryConfig should decode as nil, got %#v", serviceDefault.RetryConfig)
	}
	if serviceDefault.DefaultHeaders["X-Tenant"] != "base-tenant" {
		t.Fatalf("service-default DefaultHeaders = %#v", serviceDefault.DefaultHeaders)
	}

	// A version with no override of its own falls back to the service default.
	effective, err := s.GetEffectiveWorkspaceExecutionPolicyOverride(ctx, serviceID, otherVersionID)
	if err != nil {
		t.Fatalf("get effective (fallback to service-default): %v", err)
	}
	if effective == nil || workspaceRateLimitValue(effective.RateLimit) != 5 {
		t.Fatalf("expected service-default fallback, got %#v", effective)
	}
	if effective.TimeoutMs == nil || *effective.TimeoutMs != serviceTimeoutMs {
		t.Fatalf("expected service-default timeout fallback, got %v", effective.TimeoutMs)
	}

	// Version-tier override sets retry, timeout, and one header (different casing).
	// Unset rate_limit and remaining default_headers stay inherited on effective reads,
	// while the exact version row stores only what was written to that tier.
	versionOverride, err := s.UpsertWorkspaceExecutionPolicyOverride(ctx, WorkspaceExecutionPolicyOverride{
		ServiceID:        serviceID,
		ServiceVersionID: &versionID,
		RetryConfig:      testWorkspaceRetry(3),
		TimeoutMs:        &versionTimeoutMs,
		DefaultHeaders:   models.DefaultHeaders{"x-tenant": "version-tenant", "X-Version": "v2"},
	})
	if err != nil {
		t.Fatalf("upsert version-tier override: %v", err)
	}
	if versionOverride.ServiceVersionID == nil || *versionOverride.ServiceVersionID != versionID {
		t.Fatalf("version-tier override ServiceVersionID = %v, want %s", versionOverride.ServiceVersionID, versionID)
	}
	if versionOverride.RateLimit != nil {
		t.Fatalf("version-tier row should not inherit the service-default's rate_limit, got %#v", versionOverride.RateLimit)
	}
	exactStore, ok := base.(WorkspaceExecutionPolicyExactBatchStore)
	if !ok {
		t.Fatal("store does not implement exact workspace execution policy batches")
	}
	serviceRef := WorkspaceExecutionPolicyRef{ServiceID: serviceID}
	versionRef := WorkspaceExecutionPolicyRef{ServiceID: serviceID, ServiceVersionID: versionID}
	missingRef := WorkspaceExecutionPolicyRef{ServiceID: serviceID, ServiceVersionID: otherVersionID}
	exact, err := exactStore.GetWorkspaceExecutionPolicyOverrides(ctx, []WorkspaceExecutionPolicyRef{serviceRef, versionRef, missingRef})
	if err != nil {
		t.Fatalf("get exact override batch: %v", err)
	}
	if exact[serviceRef] == nil || exact[versionRef] == nil || exact[missingRef] != nil {
		t.Fatalf("exact override tiers = %#v", exact)
	}
	if exact[versionRef].RateLimit != nil {
		t.Fatalf("exact version-tier row should not inherit rate_limit, got %#v", exact[versionRef].RateLimit)
	}

	// Effective singular read field-merges version over service-default.
	effective, err = s.GetEffectiveWorkspaceExecutionPolicyOverride(ctx, serviceID, versionID)
	if err != nil {
		t.Fatalf("get effective (field-merged): %v", err)
	}
	if effective == nil || effective.RetryConfig == nil || effective.RetryConfig.Rules[0].Action.MaxAttempts != 3 {
		t.Fatalf("expected version-tier retry to win, got %#v", effective)
	}
	if effective.TimeoutMs == nil || *effective.TimeoutMs != versionTimeoutMs {
		t.Fatalf("expected version-tier timeout to win, got %v", effective.TimeoutMs)
	}
	if workspaceRateLimitValue(effective.RateLimit) != 5 {
		t.Fatalf("expected service-default rate_limit to be inherited, got %#v", effective.RateLimit)
	}
	assertMergedDefaultHeaders(t, effective.DefaultHeaders)

	// Effective batch read must apply the same field-level tier merge.
	effectiveBatch, err := batchStore.GetEffectiveWorkspaceExecutionPolicyOverrides(ctx, []WorkspaceExecutionPolicyRef{versionRef, missingRef})
	if err != nil {
		t.Fatalf("get effective batch: %v", err)
	}
	mergedBatch := effectiveBatch[versionRef]
	if mergedBatch == nil || workspaceRateLimitValue(mergedBatch.RateLimit) != 5 || mergedBatch.RetryConfig == nil || mergedBatch.RetryConfig.Rules[0].Action.MaxAttempts != 3 {
		t.Fatalf("effective batch version merged = %#v", mergedBatch)
	}
	assertMergedDefaultHeaders(t, mergedBatch.DefaultHeaders)
	if effectiveBatch[missingRef] == nil || workspaceRateLimitValue(effectiveBatch[missingRef].RateLimit) != 5 {
		t.Fatalf("effective batch fallback = %#v", effectiveBatch[missingRef])
	}

	// The other version is unaffected and still falls back to service-default.
	effective, err = s.GetEffectiveWorkspaceExecutionPolicyOverride(ctx, serviceID, otherVersionID)
	if err != nil {
		t.Fatalf("get effective (unaffected version): %v", err)
	}
	if effective == nil || workspaceRateLimitValue(effective.RateLimit) != 5 {
		t.Fatalf("expected unaffected version to still see service-default, got %#v", effective)
	}

	// Re-upserting the version tier with only timeout_ms inherits service-default
	// retry_config (added below) and verifies nil default_headers stores SQL NULL.
	_, err = s.UpsertWorkspaceExecutionPolicyOverride(ctx, WorkspaceExecutionPolicyOverride{
		ServiceID:      serviceID,
		RetryConfig:    testWorkspaceRetry(4),
		DefaultHeaders: models.DefaultHeaders{"X-Tenant": "base-tenant", "X-Env": "prod"},
	})
	if err != nil {
		t.Fatalf("update service-default with retry_config: %v", err)
	}
	onlyTimeoutMs := 9000
	reUpserted, err := s.UpsertWorkspaceExecutionPolicyOverride(ctx, WorkspaceExecutionPolicyOverride{
		ServiceID:        serviceID,
		ServiceVersionID: &versionID,
		TimeoutMs:        &onlyTimeoutMs,
		DefaultHeaders:   nil,
	})
	if err != nil {
		t.Fatalf("re-upsert version-tier timeout only: %v", err)
	}
	if reUpserted.DefaultHeaders != nil {
		t.Fatalf("expected nil DefaultHeaders to round-trip as nil (SQL NULL), got %#v", reUpserted.DefaultHeaders)
	}
	var versionTierRowCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM fused_workspace_execution_policies WHERE service_version_id = $1`, versionID).Scan(&versionTierRowCount); err != nil {
		t.Fatalf("count version-tier rows: %v", err)
	}
	if versionTierRowCount != 1 {
		t.Fatalf("expected exactly one version-tier row after re-upsert, found %d", versionTierRowCount)
	}
	effective, err = s.GetEffectiveWorkspaceExecutionPolicyOverride(ctx, serviceID, versionID)
	if err != nil {
		t.Fatalf("get effective (timeout-only version inherits retry): %v", err)
	}
	if effective.TimeoutMs == nil || *effective.TimeoutMs != onlyTimeoutMs {
		t.Fatalf("expected version timeout_ms=%d, got %v", onlyTimeoutMs, effective.TimeoutMs)
	}
	if effective.RetryConfig == nil || effective.RetryConfig.Rules[0].Action.MaxAttempts != 4 {
		t.Fatalf("expected service-default retry_config max_attempts=4 to be inherited, got %#v", effective.RetryConfig)
	}
	if effective.DefaultHeaders["X-Tenant"] != "base-tenant" || effective.DefaultHeaders["X-Env"] != "prod" {
		t.Fatalf("expected service-default headers to be inherited, got %#v", effective.DefaultHeaders)
	}

	// Explicit empty {} default_headers must stay non-nil empty instead of SQL NULL.
	emptyRow, err := s.UpsertWorkspaceExecutionPolicyOverride(ctx, WorkspaceExecutionPolicyOverride{
		ServiceID:        serviceID,
		ServiceVersionID: &versionID,
		DefaultHeaders:   models.DefaultHeaders{},
	})
	if err != nil {
		t.Fatalf("upsert empty default_headers: %v", err)
	}
	if emptyRow.DefaultHeaders == nil || len(emptyRow.DefaultHeaders) != 0 {
		t.Fatalf("expected explicit empty DefaultHeaders {}, got %#v", emptyRow.DefaultHeaders)
	}

	// Resetting the version tier leaves the service-default tier untouched.
	if err := s.ResetWorkspaceExecutionPolicyOverride(ctx, serviceID, &versionID); err != nil {
		t.Fatalf("reset version-tier override: %v", err)
	}
	effective, err = s.GetEffectiveWorkspaceExecutionPolicyOverride(ctx, serviceID, versionID)
	if err != nil {
		t.Fatalf("get effective (after version-tier reset): %v", err)
	}
	if effective == nil || effective.RetryConfig == nil || effective.RetryConfig.Rules[0].Action.MaxAttempts != 4 {
		t.Fatalf("expected fallback to service-default after version-tier reset, got %#v", effective)
	}

	// Resetting the service-default tier leaves nothing behind.
	if err := s.ResetWorkspaceExecutionPolicyOverride(ctx, serviceID, nil); err != nil {
		t.Fatalf("reset service-default override: %v", err)
	}
	effective, err = s.GetEffectiveWorkspaceExecutionPolicyOverride(ctx, serviceID, versionID)
	if err != nil {
		t.Fatalf("get effective (after full reset): %v", err)
	}
	if effective != nil {
		t.Fatalf("expected no override after full reset, got %#v", effective)
	}
}

// assertMergedDefaultHeaders verifies case-insensitive header override
// semantics without duplicating differently cased keys.
func assertMergedDefaultHeaders(t *testing.T, headers models.DefaultHeaders) {
	t.Helper()
	if len(headers) != 3 {
		t.Fatalf("merged DefaultHeaders len = %d, got %#v", len(headers), headers)
	}
	if _, legacyPresent := headers["X-Tenant"]; legacyPresent {
		t.Fatalf("expected base casing X-Tenant to be replaced by x-tenant, got %#v", headers)
	}
	if headers["x-tenant"] != "version-tenant" || headers["X-Env"] != "prod" || headers["X-Version"] != "v2" {
		t.Fatalf("unexpected merged DefaultHeaders: %#v", headers)
	}
}

// testWorkspaceRateLimit constructs a minimal valid fixed-window rate-limit
// config fixture for workspace execution policy store tests.
func testWorkspaceRateLimit(limit int64) *fusedobject.RateLimitConfig {
	return &fusedobject.RateLimitConfig{Version: ratelimitpolicy.Version, Policies: []ratelimitpolicy.Policy{{
		Name: "requests", Mode: ratelimitpolicy.ModeEnforce, Unit: ratelimitpolicy.UnitRequests,
		Identity: ratelimitpolicy.BucketIdentity{Inputs: []ratelimitpolicy.IdentityInput{{Kind: ratelimitpolicy.IdentityServiceVersion}}}, Cost: ratelimitpolicy.CostPlan{Default: 1}, Algorithm: ratelimitpolicy.AlgorithmFixedWindow,
		FixedWindow: &ratelimitpolicy.FixedWindow{Limit: limit, DurationMs: 1_000},
	}}}
}

// testWorkspaceRetry constructs a minimal valid retrypolicy v3 config fixture
// for workspace execution policy store tests.
func testWorkspaceRetry(maxAttempts int) *fusedobject.RetryConfig {
	return &fusedobject.RetryConfig{Version: retrypolicy.Version, Rules: []retrypolicy.Rule{{
		Predicates: retrypolicy.Predicates{
			Methods: []string{"GET"}, OperationKinds: []retrypolicy.OperationKind{retrypolicy.OperationRead},
			Statuses: []retrypolicy.StatusRange{{Min: 500, Max: 599}}, BodyReplayability: retrypolicy.BodyAny,
			IdempotencyKey: retrypolicy.IdempotencyKeyPredicate{Requirement: retrypolicy.IdempotencyKeyAny},
		},
		Action: retrypolicy.Action{MaxAttempts: maxAttempts, MaxElapsedMs: 5_000, Backoff: retrypolicy.Backoff{Strategy: retrypolicy.BackoffExponential, BaseDelayMs: 100, MaxDelayMs: 500}},
	}}}
}

// workspaceRateLimitValue extracts the first fixed-window limit from config,
// returning 0 when unset so test assertions stay concise.
func workspaceRateLimitValue(config *fusedobject.RateLimitConfig) int64 {
	if config == nil || len(config.Policies) == 0 || config.Policies[0].FixedWindow == nil {
		return 0
	}
	return config.Policies[0].FixedWindow.Limit
}
