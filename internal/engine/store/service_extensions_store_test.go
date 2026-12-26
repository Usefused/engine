package store

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/Usefused/engine/internal/shared/db"
	"github.com/Usefused/engine/internal/shared/retrypolicy"
	"github.com/google/uuid"
)

// TestPublishedServiceStorePostgres covers publishing, idempotency, conflicts, validation, and compatible major resolution.
func TestPublishedServiceStorePostgres(t *testing.T) {
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Fatal("DATABASE_URL is required for TestPublishedServiceStorePostgres")
	}
	ctx := context.Background()
	pool, err := db.InitEnginePostgres(ctx, url)
	if err != nil {
		t.Fatalf("InitEnginePostgres: %v", err)
	}
	t.Cleanup(pool.Close)
	s := NewPostgresStore(pool).(ServiceExtensionStore)

	teamID := uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO fused_teams(id, name, slug) VALUES ($1, 'Platform', $2)`, teamID, "svc-ext-"+teamID.String())
	if err != nil {
		t.Fatalf("seed team: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_published_services WHERE owner_team_id = $1`, teamID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_teams WHERE id = $1`, teamID)
	})

	parentSvc := uuid.New()
	parentVer := uuid.New()
	timeout := 5000
	ref := "acme/payments-" + teamID.String()[:8]

	base := PublishedService{
		ServiceRef:             ref,
		Version:                "1.0.0",
		OwnerTeamID:            &teamID,
		ParentServiceID:        parentSvc,
		ParentServiceVersionID: parentVer,
		DefaultHeaders:         map[string]string{"x-tenant": "acme"},
		RetryConfig: &retrypolicy.Config{
			Version: retrypolicy.Version,
			Rules: []retrypolicy.Rule{{
				Predicates: retrypolicy.Predicates{
					Methods:           []string{"GET"},
					Statuses:          []retrypolicy.StatusRange{{Min: 500, Max: 599}},
					BodyReplayability: retrypolicy.BodyReplayable,
					IdempotencyKey:    retrypolicy.IdempotencyKeyPredicate{Requirement: retrypolicy.IdempotencyKeyAny},
				},
				Action: retrypolicy.Action{
					MaxAttempts:  3,
					MaxElapsedMs: 5000,
					Backoff: retrypolicy.Backoff{
						Strategy:    retrypolicy.BackoffExponential,
						BaseDelayMs: 100,
						MaxDelayMs:  1000,
						JitterMs:    50,
					},
				},
			}},
		},
		TimeoutMs:  &timeout,
		SourceHash: "sha256:v100",
	}

	// First publish inserts the immutable version cleanly.
	pub, err := s.PublishService(ctx, base)
	if err != nil {
		t.Fatalf("PublishService 1.0.0: %v", err)
	}
	if pub.ServiceRef != ref || pub.Version != "1.0.0" || pub.DefaultHeaders["x-tenant"] != "acme" {
		t.Fatalf("unexpected published service: %+v", pub)
	}

	// Identical republish is idempotent.
	if _, err := s.PublishService(ctx, base); err != nil {
		t.Fatalf("idempotent republish failed: %v", err)
	}

	// Conflicting source hash for the same immutable version must fail with ErrPublishedServiceConflict.
	conflict := base
	conflict.SourceHash = "sha256:different"
	if _, err := s.PublishService(ctx, conflict); !errors.Is(err, ErrPublishedServiceConflict) {
		t.Fatalf("expected ErrPublishedServiceConflict, got %v", err)
	}

	// Protected header and bad principal XOR must be rejected before persistence.
	badHeader := base
	badHeader.Version = "1.0.1"
	badHeader.DefaultHeaders = map[string]string{"Authorization": "Bearer leak"}
	if _, err := s.PublishService(ctx, badHeader); !errors.Is(err, ErrInvalidPublishedService) {
		t.Fatalf("expected ErrInvalidPublishedService for protected header, got %v", err)
	}
	subj := uuid.New()
	badOwner := base
	badOwner.Version = "1.0.2"
	badOwner.OwnerSubjectID = &subj
	if _, err := s.PublishService(ctx, badOwner); !errors.Is(err, ErrInvalidPublishedService) {
		t.Fatalf("expected ErrInvalidPublishedService for principal XOR, got %v", err)
	}

	// Publish 1.2.0 and 2.0.0 to exercise compatible major-version resolution.
	v120 := base
	v120.Version = "1.2.0"
	v120.SourceHash = "sha256:v120"
	if _, err := s.PublishService(ctx, v120); err != nil {
		t.Fatalf("PublishService 1.2.0: %v", err)
	}
	v200 := base
	v200.Version = "2.0.0"
	v200.SourceHash = "sha256:v200"
	if _, err := s.PublishService(ctx, v200); err != nil {
		t.Fatalf("PublishService 2.0.0: %v", err)
	}

	// Caret constraint ^1.0.0 resolves to 1.2.0 (never crossing into 2.0.0).
	gotCaret, err := s.ResolveLatestCompatiblePublishedService(ctx, ref, "^1.0.0")
	if err != nil || gotCaret.Version != "1.2.0" {
		t.Fatalf("caret ^1.0.0 got=%+v err=%v, want 1.2.0", gotCaret, err)
	}
	// Major selector "1.x" also stays within major 1.
	gotMajor, err := s.ResolveLatestCompatiblePublishedService(ctx, ref, "1.x")
	if err != nil || gotMajor.Version != "1.2.0" {
		t.Fatalf("1.x got=%+v err=%v, want 1.2.0", gotMajor, err)
	}
	// Empty constraint resolves to newest overall version (2.0.0).
	gotLatest, err := s.ResolveLatestCompatiblePublishedService(ctx, ref, "")
	if err != nil || gotLatest.Version != "2.0.0" {
		t.Fatalf("latest got=%+v err=%v, want 2.0.0", gotLatest, err)
	}
	// Exact SemVer pin returns 1.0.0 verbatim.
	gotExact, err := s.ResolveLatestCompatiblePublishedService(ctx, ref, "1.0.0")
	if err != nil || gotExact.Version != "1.0.0" {
		t.Fatalf("exact 1.0.0 got=%+v err=%v, want 1.0.0", gotExact, err)
	}

	// Publish 2.1.0 carrying full C2 policy and hook_bundle columns and verify round-trip decoding.
	v210 := base
	v210.Version = "2.1.0"
	v210.SourceHash = "sha256:v210-full"
	v210.DynamicHeaders = map[string]string{"x-region": "${bucket.values.REGION}"}
	v210.AuthPolicy = map[string]any{"authConfigs": []any{map[string]any{"name": "bearer", "type": "http", "scheme": "bearer"}}}
	v210.CachePolicy = map[string]any{"ttlMs": float64(60000), "scope": "tenant", "key": []any{}, "clearedBy": []any{"editIssue"}}
	v210.OperationPolicies = map[string]map[string]any{
		"getIssue": {"timeoutMs": float64(2000)},
	}
	v210.HookBundle = &PublishedServiceHookBundle{
		EntryPath:        "fused/services/jira.ts",
		ParentServiceRef: "@public/jira",
		RootLine:         4,
		RootColumn:       16,
		Files:            []PublishedServiceSourceFile{{Path: "fused/services/jira.ts", Content: "export default {};"}},
		Declarations: []PublishedServiceHookDecl{
			{Phase: "connect", Operations: []string{"getMyself"}},
			{Phase: "webhook_register", Operations: []string{"createWebhook"}},
		},
	}
	// Persist the full C2 policy and hook_bundle record into PostgreSQL.
	if _, err := s.PublishService(ctx, v210); err != nil {
		t.Fatalf("PublishService 2.1.0 with C2 fields: %v", err)
	}
	got210, err := s.GetPublishedService(ctx, ref, "2.1.0")
	// Fail immediately if the freshly inserted 2.1.0 row cannot be read back.
	if err != nil {
		t.Fatalf("GetPublishedService 2.1.0: %v", err)
	}
	// Verify every C2 JSONB column round-tripped through PostgreSQL without data loss.
	if got210.DynamicHeaders["x-region"] != "${bucket.values.REGION}" ||
		len(got210.AuthPolicy) == 0 ||
		got210.CachePolicy["scope"] != "tenant" ||
		got210.OperationPolicies["getIssue"]["timeoutMs"] != float64(2000) ||
		got210.HookBundle == nil ||
		len(got210.HookBundle.Declarations) != 2 {
		t.Fatalf("C2 fields failed round-trip: %+v", got210)
	}

	// Protected dynamic headers must fail ValidatePublishedService before hitting SQL.
	badDyn := v210
	badDyn.Version = "2.1.1"
	badDyn.DynamicHeaders = map[string]string{"Cookie": "${bucket.secrets.SESSION}"}
	if _, err := s.PublishService(ctx, badDyn); !errors.Is(err, ErrInvalidPublishedService) {
		t.Fatalf("expected ErrInvalidPublishedService for protected dynamic header, got %v", err)
	}
	badHook := v210
	badHook.Version = "2.1.2"
	badHook.HookBundle = &PublishedServiceHookBundle{
		EntryPath:    "fused/services/jira.ts",
		Declarations: []PublishedServiceHookDecl{{Phase: "unknown_phase"}},
	}
	// Unsupported lifecycle hook phases must fail closed during validation before SQL insertion.
	if _, err := s.PublishService(ctx, badHook); !errors.Is(err, ErrInvalidPublishedService) {
		t.Fatalf("expected ErrInvalidPublishedService for invalid hook phase, got %v", err)
	}
}
