package store

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/shared/db"
	"github.com/Usefused/engine/internal/shared/retrypolicy"
	"github.com/google/uuid"
)

// newValidPublishedServiceFixture constructs a valid baseline PublishedService for store validation tests.
func newValidPublishedServiceFixture(teamID, parentSvc, parentVer uuid.UUID) PublishedService {
	timeout := 5000
	return PublishedService{
		ServiceRef:             "acme-billing-managed",
		Version:                "1.0.0",
		OwnerTeamID:            &teamID,
		ParentServiceID:        parentSvc,
		ParentServiceVersionID: parentVer,
		DefaultHeaders:         map[string]string{"X-Api-Version": "2026-01"},
		DynamicHeaders:         map[string]string{"X-Region": "${bucket.values.REGION}"},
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
		TimeoutMs: &timeout,
		CachePolicy: map[string]any{
			"ttlMs":     60_000,
			"staleMs":   120_000,
			"scope":     "tenant",
			"key":       []string{"invoiceId"},
			"clearedBy": []string{"createRefund"},
		},
		OperationPolicies: map[string]map[string]any{
			"getInvoice": {
				"timeoutMs": 3000,
				"retry":     map[string]any{"attempts": 2},
				"cache": map[string]any{
					"ttlMs":     300_000,
					"staleMs":   600_000,
					"scope":     "global",
					"clearedBy": []string{"createRefund"},
				},
			},
		},
		SourceHash: "sha256:v100",
	}
}

// TestValidatePublishedServiceInvariants verifies happy-path normalization and fail-closed rejection
// across principal XOR, SemVer, protected/CRLF headers, retry config, timeout, cache, and operation policies.
func TestValidatePublishedServiceInvariants(t *testing.T) {
	teamID, subjID, parentSvc, parentVer := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	valid := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
	// Baseline valid fixture must pass canonical validation cleanly.
	if err := ValidatePublishedService(&valid); err != nil {
		t.Fatalf("ValidatePublishedService(valid) failed: %v", err)
	}

	// Principal XOR must reject both-set and neither-set owners.
	bothOwners := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
	bothOwners.OwnerSubjectID = &subjID
	if err := ValidatePublishedService(&bothOwners); !errors.Is(err, ErrInvalidPublishedService) {
		t.Fatalf("expected ErrInvalidPublishedService for dual owners, got %v", err)
	}
	noOwner := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
	noOwner.OwnerTeamID = nil
	if err := ValidatePublishedService(&noOwner); !errors.Is(err, ErrInvalidPublishedService) {
		t.Fatalf("expected ErrInvalidPublishedService for missing owner, got %v", err)
	}

	// Protected headers and CRLF injection must fail closed on default, dynamic, and per-op headers.
	badDefault := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
	badDefault.DefaultHeaders = map[string]string{"Authorization": "Bearer secret"}
	if err := ValidatePublishedService(&badDefault); !errors.Is(err, ErrInvalidPublishedService) {
		t.Fatalf("expected ErrInvalidPublishedService for protected default header, got %v", err)
	}
	badDynamic := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
	badDynamic.DynamicHeaders = map[string]string{"Cookie": "${bucket.secrets.SESSION}"}
	if err := ValidatePublishedService(&badDynamic); !errors.Is(err, ErrInvalidPublishedService) {
		t.Fatalf("expected ErrInvalidPublishedService for protected dynamic header, got %v", err)
	}
	badOpHeader := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
	badOpHeader.OperationPolicies = map[string]map[string]any{
		"getInvoice": {"defaultHeaders": map[string]any{"X-Bad": "ok\r\nX-Evil: 1"}},
	}
	if err := ValidatePublishedService(&badOpHeader); !errors.Is(err, ErrInvalidPublishedService) {
		t.Fatalf("expected ErrInvalidPublishedService for CRLF per-op header, got %v", err)
	}

	// Invalid cache scopes, zero TTL, out-of-range timeouts, and non-SemVer versions must fail closed.
	badCacheScope := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
	badCacheScope.CachePolicy = map[string]any{"ttlMs": 1000, "scope": "world"}
	if err := ValidatePublishedService(&badCacheScope); !errors.Is(err, ErrInvalidPublishedService) {
		t.Fatalf("expected ErrInvalidPublishedService for invalid cache scope, got %v", err)
	}
	badVersion := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
	badVersion.Version = "not-semver"
	if err := ValidatePublishedService(&badVersion); !errors.Is(err, ErrInvalidPublishedService) {
		t.Fatalf("expected ErrInvalidPublishedService for non-SemVer version, got %v", err)
	}
	zeroTimeout := 0
	badTimeout := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
	badTimeout.TimeoutMs = &zeroTimeout
	if err := ValidatePublishedService(&badTimeout); !errors.Is(err, ErrInvalidPublishedService) {
		t.Fatalf("expected ErrInvalidPublishedService for timeout_ms=0, got %v", err)
	}
}

// TestValidatePublishedServiceHeaderParity verifies server-side authoring-parity header checks
// across default_headers, dynamic_headers, and operation_policies[*].defaultHeaders without
// leaking secret literals in validation errors.
func TestValidatePublishedServiceHeaderParity(t *testing.T) {
	teamID, parentSvc, parentVer := uuid.New(), uuid.New(), uuid.New()

	// Auth-smuggling headers must be blocked case-insensitively in default, dynamic, and per-op headers.
	for _, headerName := range []string{"X-API-Key", "x-api-key", "X-Auth-Token", "x-auth-token", "X-Access-Token", "x-access-token"} {
		defSvc := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
		defSvc.DefaultHeaders = map[string]string{headerName: "non-secret-tag"}
		if err := ValidatePublishedService(&defSvc); !errors.Is(err, ErrInvalidPublishedService) {
			t.Fatalf("default_headers[%q] err=%v, want ErrInvalidPublishedService", headerName, err)
		}
		dynSvc := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
		dynSvc.DynamicHeaders = map[string]string{headerName: "${bucket.secrets.TOKEN}"}
		if err := ValidatePublishedService(&dynSvc); !errors.Is(err, ErrInvalidPublishedService) {
			t.Fatalf("dynamic_headers[%q] err=%v, want ErrInvalidPublishedService", headerName, err)
		}
		opSvc := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
		opSvc.OperationPolicies = map[string]map[string]any{
			"getInvoice": {"defaultHeaders": map[string]any{headerName: "non-secret-tag"}},
		}
		if err := ValidatePublishedService(&opSvc); !errors.Is(err, ErrInvalidPublishedService) {
			t.Fatalf("operation_policies.defaultHeaders[%q] err=%v, want ErrInvalidPublishedService", headerName, err)
		}
	}

	// Static headers (default_headers and operation_policies[*].defaultHeaders) must reject ${...} placeholders.
	tplDefault := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
	tplDefault.DefaultHeaders = map[string]string{"X-Region": "${bucket.values.REGION}"}
	if err := ValidatePublishedService(&tplDefault); !errors.Is(err, ErrInvalidPublishedService) {
		t.Fatalf("templated default_headers err=%v, want ErrInvalidPublishedService", err)
	}
	tplOp := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
	tplOp.OperationPolicies = map[string]map[string]any{
		"getInvoice": {"defaultHeaders": map[string]any{"X-Region": "${resource.region}"}},
	}
	if err := ValidatePublishedService(&tplOp); !errors.Is(err, ErrInvalidPublishedService) {
		t.Fatalf("templated operation defaultHeaders err=%v, want ErrInvalidPublishedService", err)
	}

	// Inline secret-shaped literals must be rejected everywhere without echoing secret values in errors.
	secretLiterals := []string{
		"Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9",
		"Basic dXNlcjpwYXNzMTIz",
		"sk_live_51H234567890abcdef",
		"sk_test_51H234567890abcdef",
		"ghp_1234567890abcdefghij1234",
		"gho_1234567890abcdefghij1234",
		"github_pat_11AAAAAA0_1234567890abcdef",
		"AKIAIOSFODNN7EXAMPLE",
		"ASIAIOSFODNN7EXAMPLE",
		"xoxb-1234567890-abcdef1234",
		"xoxp-1234567890-abcdef1234",
		"AIzaSyDaGmWKa4JsXZ-HjGw7ISLn_3namBGewQe",
		"fused-tok-abc123def4567890",
		"fused-sub-abc123def4567890",
	}
	for _, secretVal := range secretLiterals {
		defSvc := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
		defSvc.DefaultHeaders = map[string]string{"X-Custom": secretVal}
		if err := ValidatePublishedService(&defSvc); !errors.Is(err, ErrInvalidPublishedService) || containsRawString(err, secretVal) {
			t.Fatalf("default_headers secret=%q err=%v, want ErrInvalidPublishedService without secret echo", secretVal, err)
		}
		opSvc := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
		opSvc.OperationPolicies = map[string]map[string]any{
			"getInvoice": {"defaultHeaders": map[string]any{"X-Custom": secretVal}},
		}
		if err := ValidatePublishedService(&opSvc); !errors.Is(err, ErrInvalidPublishedService) || containsRawString(err, secretVal) {
			t.Fatalf("op defaultHeaders secret=%q err=%v, want ErrInvalidPublishedService without secret echo", secretVal, err)
		}
		dynSvc := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
		dynSvc.DynamicHeaders = map[string]string{"X-Custom": secretVal}
		if err := ValidatePublishedService(&dynSvc); !errors.Is(err, ErrInvalidPublishedService) || containsRawString(err, secretVal) {
			t.Fatalf("dynamic_headers non-template secret=%q err=%v, want ErrInvalidPublishedService without secret echo", secretVal, err)
		}
	}

	// Dynamic headers must accept only the strict bucket.values / bucket.secrets / resource template allowlist.
	validDyn := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
	validDyn.DynamicHeaders = map[string]string{
		"X-Region":   "${bucket.values.REGION}",
		"X-Custom":   "Bearer ${bucket.secrets.CUSTOM_TOKEN}",
		"X-Cloud-Id": "${resource.cloudId}",
		"X-Combined": "${bucket.values.ENV}-${resource.site.id}",
	}
	if err := ValidatePublishedService(&validDyn); err != nil {
		t.Fatalf("expected valid dynamic_headers to pass, got %v", err)
	}
	for _, badTpl := range []string{
		"${env.API_KEY}",
		"${process.env.SECRET}",
		"${bucket.env.FOO}",
		"${}",
		"${bucket.values.}",
		"${resource.}",
		"${bucket.values.REGION",
		"${bucket.values.A${env.B}}",
		"sk_live_51H234567890abcdef-${bucket.values.REGION}",
	} {
		badDyn := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
		badDyn.DynamicHeaders = map[string]string{"X-Bad-Tpl": badTpl}
		if err := ValidatePublishedService(&badDyn); !errors.Is(err, ErrInvalidPublishedService) {
			t.Fatalf("dynamic_headers[%q] err=%v, want ErrInvalidPublishedService", badTpl, err)
		}
	}

	// Case-insensitive duplicate header keys must fail closed in default_headers, dynamic_headers, and operation_policies.
	dupOpAny := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
	dupOpAny.OperationPolicies = map[string]map[string]any{
		"getInvoice": {"defaultHeaders": map[string]any{"X-Tier": "gold", "x-tier": "silver"}},
	}
	if err := ValidatePublishedService(&dupOpAny); !errors.Is(err, ErrInvalidPublishedService) {
		t.Fatalf("duplicate op defaultHeaders (map[string]any) err=%v, want ErrInvalidPublishedService", err)
	}
	dupOpStr := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
	dupOpStr.OperationPolicies = map[string]map[string]any{
		"getInvoice": {"defaultHeaders": map[string]string{"X-Tier": "gold", "x-tier": "silver"}},
	}
	if err := ValidatePublishedService(&dupOpStr); !errors.Is(err, ErrInvalidPublishedService) {
		t.Fatalf("duplicate op defaultHeaders (map[string]string) err=%v, want ErrInvalidPublishedService", err)
	}
	dupDefault := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
	dupDefault.DefaultHeaders = map[string]string{"X-Profile": "a", "x-profile": "b"}
	if err := ValidatePublishedService(&dupDefault); !errors.Is(err, ErrInvalidPublishedService) {
		t.Fatalf("duplicate default_headers err=%v, want ErrInvalidPublishedService", err)
	}
	dupDyn := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
	dupDyn.DynamicHeaders = map[string]string{"X-Region": "${bucket.values.A}", "x-region": "${bucket.values.B}"}
	if err := ValidatePublishedService(&dupDyn); !errors.Is(err, ErrInvalidPublishedService) {
		t.Fatalf("duplicate dynamic_headers err=%v, want ErrInvalidPublishedService", err)
	}
}

// containsRawString safely checks whether err's text echoes a forbidden secret literal.
func containsRawString(err error, secret string) bool {
	// Treat nil errors as non-leaking so callers can combine error assertions cleanly.
	if err == nil {
		return false
	}
	return secret != "" && strings.Contains(err.Error(), secret)
}

// TestMatchesSemverConstraintAndParentSelection covers SemVer range matching and deterministic runtime selection.
func TestMatchesSemverConstraintAndParentSelection(t *testing.T) {
	// Caret, major, exact, and wildcard constraints obey SemVer precedence.
	if ok, err := MatchesSemverConstraint("1.4.2", "^1.2.0"); err != nil || !ok {
		t.Fatalf("expected ^1.2.0 to match 1.4.2, got ok=%v err=%v", ok, err)
	}
	if ok, err := MatchesSemverConstraint("1.1.9", "^1.2.0"); err != nil || ok {
		t.Fatalf("expected ^1.2.0 to reject 1.1.9, got ok=%v err=%v", ok, err)
	}
	if ok, err := MatchesSemverConstraint("2.0.0", "1.x"); err != nil || ok {
		t.Fatalf("expected 1.x to reject 2.0.0, got ok=%v err=%v", ok, err)
	}
	if _, err := MatchesSemverConstraint("1.0.0", "bogus"); !errors.Is(err, ErrInvalidPublishedService) {
		t.Fatalf("expected ErrInvalidPublishedService for invalid constraint, got %v", err)
	}

	now := time.Now().UTC()
	candidates := []PublishedService{
		{ServiceRef: "acme-billing-managed", Version: "1.0.0", CreatedAt: now.Add(-2 * time.Minute)},
		{ServiceRef: "acme-billing-managed", Version: "1.2.0", CreatedAt: now.Add(-time.Minute)},
		{ServiceRef: "acme-billing", Version: "1.0.5", CreatedAt: now.Add(-3 * time.Minute)},
	}
	// Exact slug match prefers acme-billing when executing acme-billing:op.
	chosen, ok := SelectPublishedServiceForParent(candidates, "@acme/acme-billing")
	if !ok || chosen.ServiceRef != "acme-billing" || chosen.Version != "1.0.5" {
		t.Fatalf("expected slug-matched acme-billing@1.0.5, got %+v ok=%v", chosen, ok)
	}
	// When no ref matches the slug directly, highest SemVer for the parent version wins deterministically.
	chosenManaged, ok := SelectPublishedServiceForParent(candidates[:2], "acme-billing")
	if !ok || chosenManaged.ServiceRef != "acme-billing-managed" || chosenManaged.Version != "1.2.0" {
		t.Fatalf("expected highest SemVer acme-billing-managed@1.2.0, got %+v ok=%v", chosenManaged, ok)
	}
}

// TestPublishedServiceStorePostgres covers publishing, idempotency, conflicts, compatible resolution,
// parent workspace service owner_team_id enforcement, and ArchiveTeam archival blocking.
func TestPublishedServiceStorePostgres(t *testing.T) {
	url := os.Getenv("DATABASE_URL")
	// Skip live database assertions unless DATABASE_URL is configured in the test environment.
	if url == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := db.InitEnginePostgres(ctx, url)
	if err != nil {
		t.Fatalf("InitEnginePostgres: %v", err)
	}
	t.Cleanup(pool.Close)
	pgStore := NewPostgresStore(pool)
	s := pgStore.(ServiceExtensionStore)

	teamID := uuid.New()
	otherTeamID := uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO fused_teams(id, name, slug) VALUES ($1, 'Platform', $2), ($3, 'Other', $4)`,
		teamID, "svc-ext-"+teamID.String()[:8], otherTeamID, "svc-ext-other-"+otherTeamID.String()[:8])
	if err != nil {
		t.Fatalf("seed teams: %v", err)
	}
	parentSvc := uuid.New()
	parentVer := uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO fused_workspace_services(service_id, service_slug, service_name, owner_team_id) VALUES ($1, $2, 'Billing', $3)`,
		parentSvc, "billing-"+teamID.String()[:8], teamID)
	if err != nil {
		t.Fatalf("seed workspace service: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_published_services WHERE parent_service_id = $1`, parentSvc)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_workspace_services WHERE service_id = $1`, parentSvc)
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_teams WHERE id IN ($1, $2)`, teamID, otherTeamID)
	})

	ref := "acme/payments-" + teamID.String()[:8]
	base := newValidPublishedServiceFixture(teamID, parentSvc, parentVer)
	base.ServiceRef = ref

	// 1. First publish succeeds and aligns with the parent workspace service's owner_team_id.
	pub, err := s.PublishService(ctx, base)
	if err != nil {
		t.Fatalf("PublishService 1.0.0: %v", err)
	}
	if pub.ServiceRef != ref || pub.Version != "1.0.0" {
		t.Fatalf("unexpected published service: %+v", pub)
	}

	// 2. Identical republish is idempotent; conflicting source hash fails with ErrPublishedServiceConflict.
	if _, err := s.PublishService(ctx, base); err != nil {
		t.Fatalf("idempotent republish failed: %v", err)
	}
	conflict := base
	conflict.SourceHash = "sha256:different"
	if _, err := s.PublishService(ctx, conflict); !errors.Is(err, ErrPublishedServiceConflict) {
		t.Fatalf("expected ErrPublishedServiceConflict, got %v", err)
	}

	// 3. Publishing with a mismatched owner_team_id against a team-locked workspace service fails closed.
	wrongOwner := base
	wrongOwner.Version = "1.0.1"
	wrongOwner.OwnerTeamID = &otherTeamID
	if _, err := s.PublishService(ctx, wrongOwner); !errors.Is(err, ErrPublishedServiceOwnerMismatch) {
		t.Fatalf("expected ErrPublishedServiceOwnerMismatch, got %v", err)
	}

	// 4. Parent-version runtime resolution finds the newest published version.
	v120 := base
	v120.Version = "1.2.0"
	v120.SourceHash = "sha256:v120"
	if _, err := s.PublishService(ctx, v120); err != nil {
		t.Fatalf("PublishService 1.2.0: %v", err)
	}
	resolved, err := s.ResolvePublishedServiceForParent(ctx, parentSvc, parentVer, ref)
	if err != nil || resolved.Version != "1.2.0" {
		t.Fatalf("ResolvePublishedServiceForParent got=%+v err=%v, want 1.2.0", resolved, err)
	}

	// 5. lockTeamForArchive counts fused_published_services rows even after workspace service removal.
	_, _ = pool.Exec(ctx, `DELETE FROM fused_workspace_services WHERE service_id = $1`, parentSvc)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	_, blockers, err := lockTeamForArchive(ctx, tx, teamID)
	if err != nil {
		t.Fatalf("lockTeamForArchive: %v", err)
	}
	if blockers.OwnedServiceCount < 2 {
		t.Fatalf("expected OwnedServiceCount >= 2 from published services, got %+v", blockers)
	}
}
