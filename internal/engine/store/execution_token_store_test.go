package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/shared/db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// executionTokenTestHash returns a deterministic SHA-256 hex digest for test fixtures.
func executionTokenTestHash(label string) string {
	sum := sha256.Sum256([]byte(label))
	return hex.EncodeToString(sum[:])
}

// intPtr allocates a pointer to an integer literal for optional ceiling fields.
func intPtr(v int) *int {
	return &v
}

// TestValidateTokenPolicyAndIssueInvariants verifies structural and depth-1 validation before SQL runs.
func TestValidateTokenPolicyAndIssueInvariants(t *testing.T) {
	// Valid policy with operations and transports passes validation.
	validPolicy := TokenPolicy{
		Name:              "checkout-backend",
		AllowedOperations: []string{"acme-billing:getInvoice"},
		AllowedTransports: []string{"runtime", "mcp"},
		RateLimitRPM:      intPtr(60),
		ConcurrencyLimit:  intPtr(4),
	}
	require.NoError(t, validateTokenPolicy(validPolicy))

	// Blank name, empty capability scope, empty transports, and non-positive ceilings fail closed.
	invalidPolicies := []TokenPolicy{
		{Name: "   ", AllowedOperations: []string{"a:b"}, AllowedTransports: []string{"runtime"}},
		{Name: "empty-caps", AllowedTransports: []string{"runtime"}},
		{Name: "empty-transports", AllowedOperations: []string{"a:b"}},
		{Name: "zero-ttl", AllowedOperations: []string{"a:b"}, AllowedTransports: []string{"runtime"}, MaxChildTTLSec: intPtr(0)},
		{Name: "neg-rpm", AllowedOperations: []string{"a:b"}, AllowedTransports: []string{"runtime"}, RateLimitRPM: intPtr(-5)},
		{Name: "zero-conc", AllowedOperations: []string{"a:b"}, AllowedTransports: []string{"runtime"}, ConcurrencyLimit: intPtr(0)},
	}
	for _, candidate := range invalidPolicies {
		// Each malformed policy must return ErrTokenPolicyInvalid.
		require.ErrorIs(t, validateTokenPolicy(candidate), ErrTokenPolicyInvalid)
	}

	parentID := uuid.New()
	serviceID := uuid.New()
	connID := uuid.New()
	// Valid root issue passes persistence validation.
	rootIssue := ExecutionTokenIssue{
		TokenHash: executionTokenTestHash("root-1"),
		Token: ExecutionToken{
			Name:              "root",
			AllowedOperations: []string{"acme-billing:getInvoice"},
			AllowedTransports: []string{"runtime"},
			BindingMode:       ExecutionTokenBindingDynamic,
			CanDelegate:       true,
			MaxChildTTLSec:    intPtr(900),
		},
	}
	require.NoError(t, validateExecutionTokenIssue(rootIssue, false))

	// Root issue cannot carry parent_token_id.
	badRoot := rootIssue
	badRoot.Token.ParentTokenID = &parentID
	require.ErrorIs(t, validateExecutionTokenIssue(badRoot, false), ErrExecutionTokenInvalid)

	// Substitute issue with can_delegate = true or max_child_ttl_sec fails with ErrExecutionTokenDelegationForbidden.
	subDelegating := ExecutionTokenIssue{
		TokenHash: executionTokenTestHash("sub-del"),
		Token: ExecutionToken{
			Name:              "sub",
			ParentTokenID:     &parentID,
			AllowedOperations: []string{"acme-billing:getInvoice"},
			AllowedTransports: []string{"mcp"},
			BindingMode:       ExecutionTokenBindingDynamic,
			CanDelegate:       true,
		},
	}
	require.ErrorIs(t, validateExecutionTokenIssue(subDelegating, true), ErrExecutionTokenDelegationForbidden)

	subWithChildTTL := subDelegating
	subWithChildTTL.Token.CanDelegate = false
	subWithChildTTL.Token.MaxChildTTLSec = intPtr(300)
	require.ErrorIs(t, validateExecutionTokenIssue(subWithChildTTL, true), ErrExecutionTokenDelegationForbidden)

	// Dynamic binding mode rejects pre-pinned bindings; fixed mode rejects empty or duplicate bindings.
	dynWithBinding := rootIssue
	dynWithBinding.Bindings = []ExecutionTokenBinding{{ServiceID: serviceID, AuthName: "oauth", AuthConnectionID: connID}}
	require.ErrorIs(t, validateExecutionTokenIssue(dynWithBinding, false), ErrExecutionTokenBindingInvalid)

	fixedWithoutBinding := rootIssue
	fixedWithoutBinding.Token.BindingMode = ExecutionTokenBindingFixed
	require.ErrorIs(t, validateExecutionTokenIssue(fixedWithoutBinding, false), ErrExecutionTokenBindingInvalid)

	fixedWithDup := rootIssue
	fixedWithDup.Token.BindingMode = ExecutionTokenBindingFixed
	fixedWithDup.Bindings = []ExecutionTokenBinding{
		{ServiceID: serviceID, AuthName: "oauth", AuthConnectionID: connID},
		{ServiceID: serviceID, AuthName: "oauth", AuthConnectionID: uuid.New()},
	}
	require.ErrorIs(t, validateExecutionTokenIssue(fixedWithDup, false), ErrExecutionTokenBindingInvalid)
}

// TestMapExecutionTokenPGErrorTranslatesConstraintCodes ensures SQL failures surface safe domain errors.
func TestMapExecutionTokenPGErrorTranslatesConstraintCodes(t *testing.T) {
	// Unique token hash violation maps to conflict sentinel.
	require.ErrorIs(t, mapExecutionTokenPGError(&pgconn.PgError{Code: "23505"}), ErrExecutionTokenHashConflict)
	// Depth-1 check violation maps explicitly to delegation forbidden.
	require.ErrorIs(t, mapExecutionTokenPGError(&pgconn.PgError{Code: "23514", ConstraintName: "chk_execution_tokens_depth_one"}), ErrExecutionTokenDelegationForbidden)
	// Other check violations map to generic invalid sentinel.
	require.ErrorIs(t, mapExecutionTokenPGError(&pgconn.PgError{Code: "23514", ConstraintName: "chk_execution_tokens_non_empty"}), ErrExecutionTokenInvalid)
	// Policy name collisions map to policy conflict sentinel.
	require.ErrorIs(t, mapTokenPolicyPGError(&pgconn.PgError{Code: "23505"}), ErrTokenPolicyNameConflict)
	// Unrelated errors pass through unchanged.
	sentinel := errors.New("connection reset")
	require.ErrorIs(t, mapExecutionTokenPGError(sentinel), sentinel)
}

// executionTokenStoreStub wraps Store with a direct ExecutionTokenRepository for cachedStore delegation tests.
type executionTokenStoreStub struct {
	Store
	repo ExecutionTokenRepository
}

// ExecutionTokens returns the injected repository double.
func (s *executionTokenStoreStub) ExecutionTokens() ExecutionTokenRepository {
	return s.repo
}

// TestCachedStoreForwardsExecutionTokensDirectly ensures cachedStore delegates without wrapping or caching.
func TestCachedStoreForwardsExecutionTokensDirectly(t *testing.T) {
	// A minimal Store without ExecutionTokenStore returns nil instead of fabricating a cache.
	unsupported := &cachedStore{Store: struct{ Store }{}}
	require.Nil(t, unsupported.ExecutionTokens())

	// A supporting backing store returns the exact underlying repository pointer.
	repo := &postgresExecutionTokens{}
	supported := &cachedStore{Store: &executionTokenStoreStub{repo: repo}}
	require.Same(t, repo, supported.ExecutionTokens())
}

// TestResolveExactServiceOutboundBucketPreventsCrossBucketAliasing verifies UUID/slug lookup,
// conflict rejection, and unknown-slug fail-closed behavior.
func TestResolveExactServiceOutboundBucketPreventsCrossBucketAliasing(t *testing.T) {
	serviceID := uuid.New()
	bucketA, bucketB := uuid.New(), uuid.New()

	// Slug override beats default_bucket_id even when caller started from service_id.
	bkt, err := resolveExactServiceOutboundBucket(&bucketA, map[string]uuid.UUID{"acme-billing": bucketB}, serviceID, "acme-billing")
	require.NoError(t, err)
	require.Equal(t, bucketB, bkt)

	// UUID override beats default_bucket_id even when caller started from service_slug.
	bkt, err = resolveExactServiceOutboundBucket(&bucketA, map[string]uuid.UUID{serviceID.String(): bucketB}, serviceID, "acme-billing")
	require.NoError(t, err)
	require.Equal(t, bucketB, bkt)

	// Conflicting UUID and slug overrides for the same service fail closed.
	_, err = resolveExactServiceOutboundBucket(&bucketA, map[string]uuid.UUID{
		serviceID.String(): bucketA,
		"acme-billing":     bucketB,
	}, serviceID, "acme-billing")
	require.ErrorIs(t, err, ErrExecutionTokenBindingInvalid)

	// Unknown slug with slug-keyed overrides present cannot safely fall back to default_bucket_id.
	_, err = resolveExactServiceOutboundBucket(&bucketA, map[string]uuid.UUID{"acme-billing": bucketB}, serviceID, "")
	require.ErrorIs(t, err, ErrExecutionTokenBindingInvalid)

	// Unrelated slug override does not block default fallback when canonical slug is known and distinct.
	bkt, err = resolveExactServiceOutboundBucket(&bucketA, map[string]uuid.UUID{"slack": bucketB}, serviceID, "acme-billing")
	require.NoError(t, err)
	require.Equal(t, bucketA, bkt)
}

// TestValidateProposedGrantSpecForbidsActorRequiredWithStaticTokens proves the store validator
// fails closed whenever actor_mode='required' is combined with allow_static_tokens=true.
func TestValidateProposedGrantSpecForbidsActorRequiredWithStaticTokens(t *testing.T) {
	baseSpec := ProposedGrantSpec{
		AllowedOperations: []string{"acme-billing:getInvoice"},
		AllowedTransports: []string{"runtime"},
		BindingMode:       ExecutionTokenBindingDynamic,
		ActorMode:         ExecutionGrantActorRequired,
		DefaultTTLSec:     300,
		MaxTTLSec:         900,
		AllowStaticTokens: true,
	}
	// Combining actor_mode='required' with allow_static_tokens=true MUST be rejected fail-closed.
	err := validateProposedGrantSpec(baseSpec)
	require.ErrorIs(t, err, ErrExecutionGrantInvalid)

	// Disabling allow_static_tokens under actor_mode='required' is valid.
	baseSpec.AllowStaticTokens = false
	require.NoError(t, validateProposedGrantSpec(baseSpec))

	// Enabling allow_static_tokens under actor_mode='none' or 'optional' remains valid.
	for _, mode := range []ExecutionGrantActorMode{ExecutionGrantActorNone, ExecutionGrantActorOptional} {
		spec := baseSpec
		spec.ActorMode = mode
		spec.AllowStaticTokens = true
		require.NoError(t, validateProposedGrantSpec(spec))
	}
}

// TestPostgresExecutionTokenStore exercises full policy CRUD, root/substitute issuance,
// fixed bindings, single-JOIN AuthorizeToken, and transactional cascading revocation against Postgres.
func TestPostgresExecutionTokenStore(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	// Skip live database assertions unless the test runner provides DATABASE_URL.
	if dbURL == "" {
		t.Skip("Skipping Postgres execution token store test: DATABASE_URL not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool, err := db.InitEnginePostgres(ctx, dbURL)
	require.NoError(t, err)
	defer pool.Close()

	// Clean execution-token tables before running isolated assertions.
	_, err = pool.Exec(ctx, `DELETE FROM fused_execution_token_bindings; DELETE FROM fused_execution_tokens; DELETE FROM fused_token_policies;`)
	require.NoError(t, err)

	pgStore := NewPostgresStore(pool)
	cached := NewCachedStore(pgStore, nil)
	execStore, ok := cached.(ExecutionTokenStore)
	require.True(t, ok, "cached store must satisfy ExecutionTokenStore")
	repo := execStore.ExecutionTokens()
	require.NotNil(t, repo)

	// Create two distinct buckets to test outbound, webhook, and cross-bucket binding isolation.
	bucketAName := "exec-tok-a-" + uuid.NewString()[:8]
	bucketBName := "exec-tok-b-" + uuid.NewString()[:8]
	var bucketAID, bucketBID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO fused_buckets (name) VALUES ($1) RETURNING id`, bucketAName).Scan(&bucketAID))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO fused_buckets (name) VALUES ($1) RETURNING id`, bucketBName).Scan(&bucketBID))
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM fused_execution_token_bindings; DELETE FROM fused_execution_tokens; DELETE FROM fused_token_policies;`)
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM fused_buckets WHERE id = ANY($1::uuid[])`, []uuid.UUID{bucketAID, bucketBID})
	})

	// Seed a workspace service, an OAuth connection in bucket A, another in bucket B, and active/inactive resources.
	serviceID := uuid.New()
	serviceVersionID := uuid.New()
	serviceSlug := "acme-billing-" + uuid.NewString()[:8]
	_, err = pool.Exec(ctx, `INSERT INTO fused_workspace_services (service_id, service_slug, service_name) VALUES ($1, $2, 'Acme Billing')`, serviceID, serviceSlug)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM fused_workspace_services WHERE service_id = $1`, serviceID)
	})

	var connAID, connBID, activeResID, inactiveResID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO fused_auth_connections (
			bucket_id, service_id, service_version_id, end_user_ref, auth_type, auth_name,
			credential_source_service_id, credential_source_auth_type, credential_source_auth_name,
			encrypted_dek, access_token
		) VALUES ($1, $2, $3, 'cust_42', 'oauth2', 'acme_oauth', $2, 'oauth2', 'acme_oauth', 'dek', 'tok')
		RETURNING id
	`, bucketAID, serviceID, serviceVersionID).Scan(&connAID))
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO fused_auth_connections (
			bucket_id, service_id, service_version_id, end_user_ref, auth_type, auth_name,
			credential_source_service_id, credential_source_auth_type, credential_source_auth_name,
			encrypted_dek, access_token
		) VALUES ($1, $2, $3, 'cust_other', 'oauth2', 'acme_oauth', $2, 'oauth2', 'acme_oauth', 'dek', 'tok')
		RETURNING id
	`, bucketBID, serviceID, serviceVersionID).Scan(&connBID))
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO fused_connection_resources (
			connection_id, bucket_id, service_id, provider_resource_id, resource_type, base_url, is_active
		) VALUES ($1, $2, $3, 'res-1', 'tenant', 'https://api.example.com', true)
		RETURNING id
	`, connAID, bucketAID, serviceID).Scan(&activeResID))
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO fused_connection_resources (
			connection_id, bucket_id, service_id, provider_resource_id, resource_type, base_url, is_active
		) VALUES ($1, $2, $3, 'res-2', 'tenant', 'https://api.example.com', false)
		RETURNING id
	`, connAID, bucketAID, serviceID).Scan(&inactiveResID))

	// 1. Policy CRUD
	policyName := "checkout-policy-" + uuid.NewString()[:8]
	createdPolicy, err := repo.CreatePolicy(ctx, TokenPolicy{
		Name:              policyName,
		DefaultBucketID:   &bucketAID,
		ServiceBuckets:    map[string]uuid.UUID{serviceSlug: bucketAID},
		WebhookBuckets:    map[string]uuid.UUID{"github": bucketBID},
		AllowedOperations: []string{serviceSlug + ":getInvoice", "billing-ops:refundInvoice"},
		VersionPins:       map[string]string{serviceSlug: "1.0.0"},
		AllowedEvents:     []string{"github:push"},
		AllowedTransports: []string{"runtime", "mcp", "webhooks"},
		CanDelegate:       true,
		MaxChildTTLSec:    intPtr(900),
		RateLimitRPM:      intPtr(120),
		ConcurrencyLimit:  intPtr(8),
	})
	require.NoError(t, err)
	require.Equal(t, policyName, createdPolicy.Name)
	require.Equal(t, bucketAID, createdPolicy.ServiceBuckets[serviceSlug])
	require.Equal(t, bucketBID, createdPolicy.WebhookBuckets["github"])

	// Duplicate policy name must fail with ErrTokenPolicyNameConflict.
	_, err = repo.CreatePolicy(ctx, TokenPolicy{
		Name:              policyName,
		AllowedOperations: []string{serviceSlug + ":getInvoice"},
		AllowedTransports: []string{"runtime"},
	})
	require.ErrorIs(t, err, ErrTokenPolicyNameConflict)

	// Nonexistent bucket referenced in service_buckets must fail closed.
	_, err = repo.CreatePolicy(ctx, TokenPolicy{
		Name:              "bad-bucket-" + uuid.NewString()[:8],
		ServiceBuckets:    map[string]uuid.UUID{"svc": uuid.New()},
		AllowedOperations: []string{"svc:op"},
		AllowedTransports: []string{"runtime"},
	})
	require.ErrorIs(t, err, ErrTokenPolicyInvalid)

	gotByID, err := repo.GetPolicy(ctx, createdPolicy.ID)
	require.NoError(t, err)
	require.Equal(t, createdPolicy.Name, gotByID.Name)

	gotByName, err := repo.GetPolicyByName(ctx, policyName)
	require.NoError(t, err)
	require.Equal(t, createdPolicy.ID, gotByName.ID)

	policies, err := repo.ListPolicies(ctx)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(policies), 1)

	createdPolicy.RateLimitRPM = intPtr(60)
	updatedPolicy, err := repo.UpdatePolicy(ctx, *createdPolicy)
	require.NoError(t, err)
	require.Equal(t, 60, *updatedPolicy.RateLimitRPM)

	// 2. Root token + fixed binding resolution + cross-bucket smuggling prevention (Path A & Path B).
	resolvedBinding, err := repo.ResolveBinding(ctx, ExecutionTokenBindingLookup{
		DefaultBucketID: &bucketAID, ServiceRef: serviceSlug, AuthName: "acme_oauth",
		EndUserRef: "cust_42", ResourceID: &activeResID,
	})
	require.NoError(t, err)
	require.Equal(t, connAID, resolvedBinding.AuthConnectionID)
	require.Equal(t, activeResID, *resolvedBinding.ResourceID)

	// Verify oracle-free service identity and resource ownership helpers directly.
	resolvedSvcID, resolvedSlug, err := repo.ResolveServiceIdentity(ctx, serviceID.String())
	require.NoError(t, err)
	require.Equal(t, serviceID, resolvedSvcID)
	require.Equal(t, serviceSlug, resolvedSlug)
	require.NoError(t, repo.VerifyConnectionResource(ctx, connAID, activeResID))
	require.ErrorIs(t, repo.VerifyConnectionResource(ctx, connAID, inactiveResID), ErrExecutionTokenBindingInvalid)
	require.ErrorIs(t, repo.VerifyConnectionResource(ctx, connBID, activeResID), ErrExecutionTokenBindingInvalid)

	// Inactive resource must fail closed.
	_, err = repo.ResolveBinding(ctx, ExecutionTokenBindingLookup{
		DefaultBucketID: &bucketAID, ServiceRef: serviceSlug, AuthName: "acme_oauth",
		EndUserRef: "cust_42", ResourceID: &inactiveResID,
	})
	require.ErrorIs(t, err, ErrExecutionTokenBindingInvalid)

	// Path A: Token has default=bucketA AND service_buckets={"slack": bucketB}.
	// Binding acme-billing (whose exact bucket is bucketA) to connB (living in bucketB) MUST fail closed.
	_, err = repo.CreateRootToken(ctx, ExecutionTokenIssue{
		TokenHash: executionTokenTestHash("cross-bucket-smuggle-path-a"),
		Token: ExecutionToken{
			Name:              "smuggle-path-a",
			DefaultBucketID:   &bucketAID,
			ServiceBuckets:    map[string]uuid.UUID{"slack": bucketBID},
			AllowedOperations: []string{serviceSlug + ":getInvoice", "slack:postMessage"},
			AllowedTransports: []string{"runtime"},
			BindingMode:       ExecutionTokenBindingFixed,
		},
		Bindings: []ExecutionTokenBinding{{
			ServiceID: serviceID, AuthName: "acme_oauth", AuthConnectionID: connBID,
		}},
	})
	require.ErrorIs(t, err, ErrExecutionTokenBindingInvalid)

	// Path B: Token has default=bucketA AND slug-keyed service_buckets={serviceSlug: bucketB}.
	// Resolving or binding by service_id UUID MUST resolve the canonical slug to bucketB and reject connA (in bucketA).
	_, err = repo.ResolveBinding(ctx, ExecutionTokenBindingLookup{
		DefaultBucketID: &bucketAID,
		ServiceBuckets:  map[string]uuid.UUID{serviceSlug: bucketBID},
		ServiceRef:      serviceID.String(),
		AuthName:        "acme_oauth",
		EndUserRef:      "cust_42",
	})
	require.ErrorIs(t, err, ErrExecutionTokenBindingInvalid)

	_, err = repo.CreateRootToken(ctx, ExecutionTokenIssue{
		TokenHash: executionTokenTestHash("cross-bucket-smuggle-path-b"),
		Token: ExecutionToken{
			Name:              "smuggle-path-b",
			DefaultBucketID:   &bucketAID,
			ServiceBuckets:    map[string]uuid.UUID{serviceSlug: bucketBID},
			AllowedOperations: []string{serviceSlug + ":getInvoice"},
			AllowedTransports: []string{"runtime"},
			BindingMode:       ExecutionTokenBindingFixed,
		},
		Bindings: []ExecutionTokenBinding{{
			ServiceID: serviceID, AuthName: "acme_oauth", AuthConnectionID: connAID,
		}},
	})
	require.ErrorIs(t, err, ErrExecutionTokenBindingInvalid)

	// Path B positive control: binding connB (in bucketB) via service_id succeeds when service_buckets={serviceSlug: bucketB}.
	pathBResolved, err := repo.ResolveBinding(ctx, ExecutionTokenBindingLookup{
		DefaultBucketID: &bucketAID,
		ServiceBuckets:  map[string]uuid.UUID{serviceSlug: bucketBID},
		ServiceRef:      serviceID.String(),
		AuthName:        "acme_oauth",
		EndUserRef:      "cust_other",
	})
	require.NoError(t, err)
	require.Equal(t, connBID, pathBResolved.AuthConnectionID)

	parentExpiry := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Microsecond)
	parentHash := executionTokenTestHash("parent-root-secret")
	parentTok, err := repo.CreateRootToken(ctx, ExecutionTokenIssue{
		TokenHash: parentHash,
		Token: ExecutionToken{
			Name:              "checkout-root",
			PolicyID:          &createdPolicy.ID,
			DefaultBucketID:   &bucketAID,
			WebhookBuckets:    map[string]uuid.UUID{"github": bucketBID},
			AllowedOperations: []string{serviceSlug + ":getInvoice", "billing-ops:refundInvoice"},
			VersionPins:       map[string]string{serviceSlug: "1.0.0"},
			AllowedEvents:     []string{"github:push"},
			AllowedTransports: []string{"runtime", "mcp", "webhooks"},
			BindingMode:       ExecutionTokenBindingDynamic,
			CanDelegate:       true,
			MaxChildTTLSec:    intPtr(900),
			RateLimitRPM:      intPtr(60),
			ConcurrencyLimit:  intPtr(4),
			ExpiresAt:         &parentExpiry,
		},
	})
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, parentTok.ID)
	require.NotEqual(t, uuid.Nil, parentTok.PrincipalID)

	// 3. Substitute token (depth 1) with fixed user binding.
	childExpiry := time.Now().UTC().Add(15 * time.Minute).Truncate(time.Microsecond)
	childHash := executionTokenTestHash("child-sub-secret")
	childTok, err := repo.CreateSubstituteToken(ctx, ExecutionTokenIssue{
		TokenHash: childHash,
		Token: ExecutionToken{
			Name:              "triage-agent-session-1",
			ParentTokenID:     &parentTok.ID,
			PrincipalID:       parentTok.PrincipalID,
			DefaultBucketID:   &bucketAID,
			AllowedOperations: []string{serviceSlug + ":getInvoice"},
			VersionPins:       map[string]string{serviceSlug: "1.0.0"},
			AllowedTransports: []string{"mcp"},
			BindingMode:       ExecutionTokenBindingFixed,
			CanDelegate:       false,
			RateLimitRPM:      intPtr(20),
			ConcurrencyLimit:  intPtr(2),
			ExpiresAt:         &childExpiry,
		},
		Bindings: []ExecutionTokenBinding{*resolvedBinding},
	})
	require.NoError(t, err)
	require.Equal(t, parentTok.ID, *childTok.ParentTokenID)

	// Depth-2 delegation MUST fail closed at the repository boundary.
	_, err = repo.CreateSubstituteToken(ctx, ExecutionTokenIssue{
		TokenHash: executionTokenTestHash("grandchild-secret"),
		Token: ExecutionToken{
			Name:              "grandchild",
			ParentTokenID:     &childTok.ID,
			DefaultBucketID:   &bucketAID,
			AllowedOperations: []string{serviceSlug + ":getInvoice"},
			AllowedTransports: []string{"mcp"},
			BindingMode:       ExecutionTokenBindingDynamic,
		},
	})
	require.ErrorIs(t, err, ErrExecutionTokenDelegationForbidden)

	// Verify DB CHECK constraint chk_execution_tokens_depth_one directly resists raw SQL bypass.
	_, rawErr := pool.Exec(ctx, `
		INSERT INTO fused_execution_tokens (
			token_hash, name, parent_token_id, principal_id, allowed_operations, can_delegate
		) VALUES ($1, 'bad-depth', $2, $3, ARRAY['svc:op'], true)
	`, executionTokenTestHash("raw-depth-bypass"), parentTok.ID, uuid.New())
	require.Error(t, rawErr)

	// 4. Hot-path single-JOIN AuthorizeToken on child returns parent ceilings, bindings, and updates last_used_at.
	authzChild, err := repo.AuthorizeToken(ctx, childHash)
	require.NoError(t, err)
	require.Equal(t, childTok.ID, authzChild.Token.ID)
	require.NotNil(t, authzChild.Token.LastUsedAt)
	require.NotNil(t, authzChild.ParentExpiresAt)
	require.Equal(t, 60, *authzChild.ParentRateLimitRPM)
	require.Equal(t, 4, *authzChild.ParentConcurrencyLimit)
	require.Len(t, authzChild.Bindings, 1)
	require.Equal(t, connAID, authzChild.Bindings[0].AuthConnectionID)
	require.Equal(t, activeResID, *authzChild.Bindings[0].ResourceID)

	bindings, err := repo.ListTokenBindings(ctx, childTok.ID)
	require.NoError(t, err)
	require.Len(t, bindings, 1)

	// ListTokens filters by parent_token_id cleanly.
	children, err := repo.ListTokens(ctx, ExecutionTokenListFilter{ParentTokenID: &parentTok.ID})
	require.NoError(t, err)
	require.Len(t, children, 1)
	require.Equal(t, childTok.ID, children[0].ID)

	// 5. Expired parent immediately blocks child in single-JOIN AuthorizeToken even while child is unexpired.
	_, err = pool.Exec(ctx, `UPDATE fused_execution_tokens SET expires_at = NOW() - INTERVAL '1 minute' WHERE id = $1`, parentTok.ID)
	require.NoError(t, err)
	_, err = repo.AuthorizeToken(ctx, childHash)
	require.ErrorIs(t, err, ErrExecutionTokenNotFound)
	// Restore parent expiry to verify cascading revocation next.
	_, err = pool.Exec(ctx, `UPDATE fused_execution_tokens SET expires_at = $2 WHERE id = $1`, parentTok.ID, parentExpiry)
	require.NoError(t, err)
	_, err = repo.AuthorizeToken(ctx, childHash)
	require.NoError(t, err)

	// 6. Revoking parent cascades revoked_at to active substitute children in one transaction.
	revocation, err := repo.RevokeToken(ctx, parentTok.ID)
	require.NoError(t, err)
	require.Equal(t, parentTok.ID, revocation.TokenID)
	require.EqualValues(t, 1, revocation.RevokedChildren)
	require.False(t, revocation.AlreadyRevoked)

	// Both parent and child are immediately rejected by AuthorizeToken and carry revoked_at on GetToken.
	_, err = repo.AuthorizeToken(ctx, parentHash)
	require.ErrorIs(t, err, ErrExecutionTokenNotFound)
	_, err = repo.AuthorizeToken(ctx, childHash)
	require.ErrorIs(t, err, ErrExecutionTokenNotFound)

	revokedChild, err := repo.GetToken(ctx, childTok.ID)
	require.NoError(t, err)
	require.NotNil(t, revokedChild.RevokedAt)

	// Subsequent substitute minting from revoked parent fails closed.
	_, err = repo.CreateSubstituteToken(ctx, ExecutionTokenIssue{
		TokenHash: executionTokenTestHash("after-parent-revoke"),
		Token: ExecutionToken{
			Name:              "too-late",
			ParentTokenID:     &parentTok.ID,
			DefaultBucketID:   &bucketAID,
			AllowedOperations: []string{serviceSlug + ":getInvoice"},
			AllowedTransports: []string{"mcp"},
			BindingMode:       ExecutionTokenBindingDynamic,
		},
	})
	require.ErrorIs(t, err, ErrExecutionTokenDelegationForbidden)

	// Deleting policy succeeds and sets policy_id = NULL on issued tokens without deleting them.
	require.NoError(t, repo.DeletePolicy(ctx, createdPolicy.ID))
	afterPolicyDelete, err := repo.GetToken(ctx, parentTok.ID)
	require.NoError(t, err)
	require.Nil(t, afterPolicyDelete.PolicyID)
}
