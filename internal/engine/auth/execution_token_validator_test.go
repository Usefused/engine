package auth

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// testClock provides a deterministic synchronized clock for token TTL and quota window unit tests.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

// Now returns the current mocked timestamp safely across concurrent test goroutines.
func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance moves the mocked clock forward by duration for TTL expiry testing.
func (c *testClock) Advance(duration time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(duration)
	c.mu.Unlock()
}

// executionTokenAuthorizerStub delegates AuthorizeToken calls to a test callback.
type executionTokenAuthorizerStub struct {
	fn func(context.Context, string) (*store.AuthorizedExecutionToken, error)
}

// AuthorizeToken invokes the injected stub function or fails closed when absent.
func (s *executionTokenAuthorizerStub) AuthorizeToken(ctx context.Context, tokenHash string) (*store.AuthorizedExecutionToken, error) {
	if s.fn == nil {
		return nil, store.ErrExecutionTokenNotFound
	}
	return s.fn(ctx, tokenHash)
}

// makeAuthorizedExecutionToken constructs a test AuthorizedExecutionToken with optional parent lineage.
func makeAuthorizedExecutionToken(tokenID uuid.UUID, parentID *uuid.UUID, expiresAt, parentExpiresAt *time.Time) *store.AuthorizedExecutionToken {
	return &store.AuthorizedExecutionToken{
		Token: store.ExecutionToken{
			ID:                tokenID,
			Name:              "test-token",
			ParentTokenID:     parentID,
			PrincipalID:       uuid.New(),
			AllowedOperations: []string{"acme-billing:getInvoice", "jira:*"},
			AllowedEvents:     []string{"github:push", "stripe:*"},
			AllowedTransports: []string{"runtime", "mcp"},
			BindingMode:       store.ExecutionTokenBindingDynamic,
			CanDelegate:       parentID == nil,
			ExpiresAt:         expiresAt,
		},
		ParentExpiresAt: parentExpiresAt,
	}
}

// TestExecutionTokenValidatorCachesAndChecksLookupSets verifies digest-keyed caching, immutability, and O(1) helpers.
func TestExecutionTokenValidatorCachesAndChecksLookupSets(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
	tokenID := uuid.New()
	var calls atomic.Int32
	validator := NewExecutionTokenValidatorWithClock(&executionTokenAuthorizerStub{
		fn: func(_ context.Context, _ string) (*store.AuthorizedExecutionToken, error) {
			calls.Add(1)
			return makeAuthorizedExecutionToken(tokenID, nil, nil, nil), nil
		},
	}, clock.Now, 30*time.Second)

	first, err := validator.ValidateExecutionToken(context.Background(), "fused-tok-secret-value")
	if err != nil {
		t.Fatalf("first ValidateExecutionToken: %v", err)
	}
	// Mutate returned slice to confirm cached entries remain isolated.
	first.AllowedOperations[0] = "tampered:op"

	second, err := validator.ValidateExecutionToken(context.Background(), "fused-tok-secret-value")
	if err != nil {
		t.Fatalf("second ValidateExecutionToken: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("AuthorizeToken calls = %d, want 1", calls.Load())
	}
	if second.AllowedOperations[0] != "acme-billing:getInvoice" {
		t.Fatalf("cache was mutated through returned slice: %v", second.AllowedOperations)
	}
	if !second.AllowsOperation("acme-billing:getInvoice") || !second.AllowsOperation("jira:searchIssues") || second.AllowsOperation("acme-billing:createRefund") {
		t.Fatal("AllowsOperation did not enforce exact + target wildcard semantics")
	}
	if !second.AllowsEvent("github:push") || !second.AllowsEvent("stripe:invoice.paid") || second.AllowsEvent("github:issues") {
		t.Fatal("AllowsEvent did not enforce exact + source wildcard semantics")
	}
	if !second.AllowsTransport("mcp") || second.AllowsTransport("webhooks") {
		t.Fatal("AllowsTransport did not enforce admitted transports")
	}
}

// TestExecutionTokenValidatorCapsTTLByChildAndParentExpiry verifies min(30s, child.ExpiresAt, parent.ExpiresAt).
func TestExecutionTokenValidatorCapsTTLByChildAndParentExpiry(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
	parentID, childID := uuid.New(), uuid.New()
	childExp := clock.Now().Add(20 * time.Second)
	parentExp := clock.Now().Add(7 * time.Second) // Tightest cap!
	var calls atomic.Int32
	validator := NewExecutionTokenValidatorWithClock(&executionTokenAuthorizerStub{
		fn: func(_ context.Context, _ string) (*store.AuthorizedExecutionToken, error) {
			if calls.Add(1) > 1 {
				return nil, store.ErrExecutionTokenNotFound
			}
			return makeAuthorizedExecutionToken(childID, &parentID, &childExp, &parentExp), nil
		},
	}, clock.Now, 30*time.Second)

	if _, err := validator.ValidateExecutionToken(context.Background(), "fused-sub-child"); err != nil {
		t.Fatalf("initial validation failed: %v", err)
	}
	// Still valid at +6s (1s before parent expiry).
	clock.Advance(6 * time.Second)
	if _, err := validator.ValidateExecutionToken(context.Background(), "fused-sub-child"); err != nil {
		t.Fatalf("validation before parent expiry failed: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected cache hit before parent expiry, got %d DB calls", calls.Load())
	}
	// Expired at +8s (past parent expiry even though child expiry is +20s and default TTL is 30s).
	clock.Advance(2 * time.Second)
	if _, err := validator.ValidateExecutionToken(context.Background(), "fused-sub-child"); !errors.Is(err, ErrExecutionTokenUnauthorized) {
		t.Fatalf("validation after parent expiry err = %v, want ErrExecutionTokenUnauthorized", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected re-validation DB call after parent expiry, got %d", calls.Load())
	}
	// Verify all cache and secondary indexes were swept cleanly.
	validator.mu.Lock()
	entries, byToken, byParent := len(validator.entries), len(validator.byToken), len(validator.byParent)
	validator.mu.Unlock()
	if entries != 0 || byToken != 0 || byParent != 0 {
		t.Fatalf("stale index state after expiry: entries=%d byToken=%d byParent=%d", entries, byToken, byParent)
	}
}

// TestExecutionTokenValidatorParentInvalidationEvictsParentAndAllChildren verifies synchronous cascade eviction.
func TestExecutionTokenValidatorParentInvalidationEvictsParentAndAllChildren(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
	parentID, child1ID, child2ID, otherID := uuid.New(), uuid.New(), uuid.New(), uuid.New()

	var mu sync.Mutex
	revoked := map[uuid.UUID]bool{}
	tokensByHash := map[string]*store.AuthorizedExecutionToken{
		HashToken("fused-tok-parent"): makeAuthorizedExecutionToken(parentID, nil, nil, nil),
		HashToken("fused-sub-c1"):     makeAuthorizedExecutionToken(child1ID, &parentID, nil, nil),
		HashToken("fused-sub-c2"):     makeAuthorizedExecutionToken(child2ID, &parentID, nil, nil),
		HashToken("fused-tok-other"):  makeAuthorizedExecutionToken(otherID, nil, nil, nil),
	}
	var dbCalls atomic.Int32
	validator := NewExecutionTokenValidatorWithClock(&executionTokenAuthorizerStub{
		fn: func(_ context.Context, tokenHash string) (*store.AuthorizedExecutionToken, error) {
			dbCalls.Add(1)
			mu.Lock()
			defer mu.Unlock()
			tok, ok := tokensByHash[tokenHash]
			if !ok || revoked[tok.Token.ID] || (tok.Token.ParentTokenID != nil && revoked[*tok.Token.ParentTokenID]) {
				return nil, store.ErrExecutionTokenNotFound
			}
			return tok, nil
		},
	}, clock.Now, 30*time.Second)

	// Warm all four tokens into cache.
	for _, raw := range []string{"fused-tok-parent", "fused-sub-c1", "fused-sub-c2", "fused-tok-other"} {
		if _, err := validator.ValidateExecutionToken(context.Background(), raw); err != nil {
			t.Fatalf("warm %s: %v", raw, err)
		}
	}
	if dbCalls.Load() != 4 {
		t.Fatalf("warm DB calls = %d, want 4", dbCalls.Load())
	}

	// Mark parent revoked in DB and call InvalidateToken(parentID).
	mu.Lock()
	revoked[parentID] = true
	mu.Unlock()
	evicted := validator.InvalidateToken(parentID)
	// Parent + 2 children = 3 evicted entries; unrelated token remains cached.
	if evicted != 3 {
		t.Fatalf("InvalidateToken(parentID) evicted = %d, want 3", evicted)
	}

	// Parent and both children must fail immediately; unrelated token must still hit cache with 0 DB calls.
	for _, raw := range []string{"fused-tok-parent", "fused-sub-c1", "fused-sub-c2"} {
		if _, err := validator.ValidateExecutionToken(context.Background(), raw); !errors.Is(err, ErrExecutionTokenUnauthorized) {
			t.Fatalf("%s after parent revoke err = %v, want ErrExecutionTokenUnauthorized", raw, err)
		}
	}
	callsBeforeOther := dbCalls.Load()
	if _, err := validator.ValidateExecutionToken(context.Background(), "fused-tok-other"); err != nil {
		t.Fatalf("unrelated token failed: %v", err)
	}
	if dbCalls.Load() != callsBeforeOther {
		t.Fatal("unrelated token should have remained cached")
	}
}

// TestExecutionTokenValidatorGenerationFenceBlocksMidFlightParentRevocation proves an in-flight
// child DB load cannot populate the cache if its parent is invalidated before the query returns.
func TestExecutionTokenValidatorGenerationFenceBlocksMidFlightParentRevocation(t *testing.T) {
	parentID, childID := uuid.New(), uuid.New()
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	validator := NewExecutionTokenValidator(&executionTokenAuthorizerStub{
		fn: func(_ context.Context, _ string) (*store.AuthorizedExecutionToken, error) {
			if calls.Add(1) == 1 {
				close(started)
				<-release
				// Simulate a stale DB snapshot returning the child before observing parent revocation.
				return makeAuthorizedExecutionToken(childID, &parentID, nil, nil), nil
			}
			return nil, store.ErrExecutionTokenNotFound
		},
	})

	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, errs[0] = validator.ValidateExecutionToken(context.Background(), "fused-sub-racing")
	}()

	// Wait until the singleflight leader is mid-flight, then launch the coalesced follower so it joins the same load.
	<-started
	followerStarted := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		close(followerStarted)
		_, errs[1] = validator.ValidateExecutionToken(context.Background(), "fused-sub-racing")
	}()
	<-followerStarted
	// Yield briefly so the follower enters acquire() while the leader is still blocked on release.
	time.Sleep(5 * time.Millisecond)

	validator.InvalidateToken(parentID)
	close(release)
	wg.Wait()

	// Both coalesced callers must fail closed and the stale snapshot must never enter cache.
	for i, err := range errs {
		if !errors.Is(err, ErrExecutionTokenUnauthorized) {
			t.Fatalf("caller %d err = %v, want ErrExecutionTokenUnauthorized", i, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("singleflight DB calls = %d, want 1", calls.Load())
	}
	validator.mu.Lock()
	cachedCount := len(validator.entries)
	validator.mu.Unlock()
	if cachedCount != 0 {
		t.Fatalf("stale invalidated child leaked into cache: entries=%d", cachedCount)
	}
}

// TestExecutionTokenValidatorTelemetryNeverLeaksSecrets proves OTEL spans omit plaintext, digests, and allowlists.
func TestExecutionTokenValidatorTelemetryNeverLeaksSecrets(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	secret := "fused-tok-super-secret-plaintext-12345"
	digestHex := HashToken(secret)
	validator := NewExecutionTokenValidator(&executionTokenAuthorizerStub{
		fn: func(_ context.Context, _ string) (*store.AuthorizedExecutionToken, error) {
			return makeAuthorizedExecutionToken(uuid.New(), nil, nil, nil), nil
		},
	})

	if _, err := validator.ValidateExecutionToken(context.Background(), secret); err != nil {
		t.Fatalf("ValidateExecutionToken: %v", err)
	}
	for _, span := range recorder.Ended() {
		for _, attr := range span.Attributes() {
			val := attr.Value.Emit()
			// Never leak bearer plaintext, SHA-256 hex digest, or operation allowlist entries.
			if strings.Contains(val, secret) || strings.Contains(val, digestHex) || strings.Contains(val, "acme-billing:getInvoice") {
				t.Fatalf("span %q leaked sensitive token data in attribute %q", span.Name(), attr.Key)
			}
		}
	}
}

// TestExecutionTokenValidatorNormalizesMixedCaseStoredGrants verifies MINOR 9: mixed-case
// stored targets/sources match case-normalized runtime checks cleanly.
func TestExecutionTokenValidatorNormalizesMixedCaseStoredGrants(t *testing.T) {
	authz := &store.AuthorizedExecutionToken{
		Token: store.ExecutionToken{
			ID:                uuid.New(),
			Name:              "mixed-case",
			PrincipalID:       uuid.New(),
			AllowedOperations: []string{"Acme-Billing:getInvoice", "Jira:*"},
			AllowedEvents:     []string{"GitHub/Repo-A:push", "Stripe:*"},
			AllowedTransports: []string{"Runtime", "MCP"},
			BindingMode:       store.ExecutionTokenBindingDynamic,
		},
	}
	validator := NewExecutionTokenValidator(&executionTokenAuthorizerStub{
		fn: func(_ context.Context, _ string) (*store.AuthorizedExecutionToken, error) {
			return authz, nil
		},
	})
	identity, err := validator.ValidateExecutionToken(context.Background(), "fused-tok-mixed")
	if err != nil {
		t.Fatalf("ValidateExecutionToken: %v", err)
	}
	if !identity.AllowsOperation("acme-billing:getInvoice") || !identity.AllowsOperation("jira:searchIssues") {
		t.Fatal("mixed-case stored operations failed normalized lookup")
	}
	if !identity.AllowsEvent("github/repo-a:push") || !identity.AllowsEvent("stripe:invoice.paid") {
		t.Fatal("mixed-case stored events failed normalized lookup")
	}
	if !identity.AllowsTransport("runtime") || !identity.AllowsTransport("mcp") {
		t.Fatal("mixed-case stored transports failed normalized lookup")
	}
}

// TestExecutionTokenValidatorGrantInvalidationAndRevisionFence proves InvalidateGrant evicts cached static root
// and substitute tokens under a Grant, populates Grant quotas on identity, and fences stale mid-flight DB snapshots.
func TestExecutionTokenValidatorGrantInvalidationAndRevisionFence(t *testing.T) {
	grantID := uuid.New()
	otherGrantID := uuid.New()
	rootID, childID, otherID := uuid.New(), uuid.New(), uuid.New()
	rev1 := int64(1)
	rpm, conc := 120, 8

	var mu sync.Mutex
	active := map[string]*store.AuthorizedExecutionToken{
		HashToken("fused-tok-grant-root"): {
			Token: store.ExecutionToken{
				ID: rootID, Name: "root", GrantID: &grantID, GrantRev: &rev1, PrincipalID: uuid.New(),
				AllowedOperations: []string{"billing:list"}, AllowedTransports: []string{"runtime"}, BindingMode: store.ExecutionTokenBindingDynamic,
			},
			GrantRateLimitRPM: &rpm, GrantConcurrencyLimit: &conc,
		},
		HashToken("fused-sub-grant-child"): {
			Token: store.ExecutionToken{
				ID: childID, Name: "child", GrantID: &grantID, GrantRev: &rev1, ParentTokenID: &rootID, PrincipalID: uuid.New(),
				AllowedOperations: []string{"billing:list"}, AllowedTransports: []string{"runtime"}, BindingMode: store.ExecutionTokenBindingDynamic,
			},
			GrantRateLimitRPM: &rpm, GrantConcurrencyLimit: &conc,
		},
		HashToken("fused-tok-other-grant"): {
			Token: store.ExecutionToken{
				ID: otherID, Name: "other", GrantID: &otherGrantID, GrantRev: &rev1, PrincipalID: uuid.New(),
				AllowedOperations: []string{"billing:list"}, AllowedTransports: []string{"runtime"}, BindingMode: store.ExecutionTokenBindingDynamic,
			},
		},
	}

	var dbCalls atomic.Int32
	staticValidator := NewExecutionTokenValidator(&executionTokenAuthorizerStub{
		fn: func(_ context.Context, tokenHash string) (*store.AuthorizedExecutionToken, error) {
			dbCalls.Add(1)
			mu.Lock()
			defer mu.Unlock()
			if tok, ok := active[tokenHash]; ok {
				return tok, nil
			}
			return nil, store.ErrExecutionTokenNotFound
		},
	})
	composite := NewCompositeExecutionTokenValidator(staticValidator, nil)

	// Warm cache for Grant root, Grant substitute child, and unrelated Grant token.
	rootIdent, err := composite.ValidateExecutionToken(context.Background(), "fused-tok-grant-root")
	if err != nil {
		t.Fatalf("validate root: %v", err)
	}
	// Verify Grant metadata and shared 3-tier Grant quotas flow cleanly onto the static token identity.
	if rootIdent.GrantID == nil || *rootIdent.GrantID != grantID || rootIdent.GrantRev != 1 {
		t.Fatalf("unexpected root Grant lineage: id=%v rev=%d", rootIdent.GrantID, rootIdent.GrantRev)
	}
	if rootIdent.GrantRateLimitRPM == nil || *rootIdent.GrantRateLimitRPM != rpm || rootIdent.GrantConcurrencyLimit == nil || *rootIdent.GrantConcurrencyLimit != conc {
		t.Fatalf("unexpected root Grant quotas: rpm=%v conc=%v", rootIdent.GrantRateLimitRPM, rootIdent.GrantConcurrencyLimit)
	}
	if _, err := composite.ValidateExecutionToken(context.Background(), "fused-sub-grant-child"); err != nil {
		t.Fatalf("validate child: %v", err)
	}
	if _, err := composite.ValidateExecutionToken(context.Background(), "fused-tok-other-grant"); err != nil {
		t.Fatalf("validate other: %v", err)
	}

	// Simulate Grant revocation / revision bump to rev 2 via CompositeExecutionTokenValidator.InvalidateGrant.
	evicted := composite.InvalidateGrant(grantID, 2)
	if evicted != 2 {
		t.Fatalf("InvalidateGrant evicted = %d, want 2 (root + child)", evicted)
	}

	// Even if a stale DB replica still returned grant_rev=1, the monotonic grantMinRev=2 fence rejects both tokens fail-closed.
	for _, raw := range []string{"fused-tok-grant-root", "fused-sub-grant-child"} {
		if _, err := composite.ValidateExecutionToken(context.Background(), raw); !errors.Is(err, ErrExecutionTokenUnauthorized) {
			t.Fatalf("%s after InvalidateGrant(rev=2) err = %v, want ErrExecutionTokenUnauthorized", raw, err)
		}
	}

	// Unrelated Grant's static token must stay cached with zero DB round trips.
	beforeOther := dbCalls.Load()
	if _, err := composite.ValidateExecutionToken(context.Background(), "fused-tok-other-grant"); err != nil {
		t.Fatalf("unrelated grant static token failed: %v", err)
	}
	if dbCalls.Load() != beforeOther {
		t.Fatal("unrelated grant static token should have remained cached")
	}
}
