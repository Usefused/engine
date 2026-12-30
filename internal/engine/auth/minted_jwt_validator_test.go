package auth

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/oidcverify"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

// stubGrantLoader serves mutable in-memory Execution Grants while counting DB lookups.
type stubGrantLoader struct {
	mu     sync.RWMutex
	grants map[uuid.UUID]*store.ExecutionGrant
	loads  atomic.Int64
}

// GetExecutionGrantByID returns a deep copy of the stored Grant and increments the load counter.
func (s *stubGrantLoader) GetExecutionGrantByID(_ context.Context, grantID uuid.UUID) (*store.ExecutionGrant, error) {
	s.loads.Add(1)
	s.mu.RLock()
	defer s.mu.RUnlock()
	g, ok := s.grants[grantID]
	// Return domain not-found error when no Grant matches grantID.
	if !ok {
		return nil, store.ErrExecutionGrantNotFound
	}
	return cloneExecutionGrantSnapshot(g), nil
}

// stubStaticAuthorizer stubs static opaque token lookup for CompositeExecutionTokenValidator tests.
type stubStaticAuthorizer struct {
	tokenID uuid.UUID
	now     func() time.Time
	calls   atomic.Int64
}

// AuthorizeToken accepts any non-empty hash and returns an active static root Execution Token.
func (s *stubStaticAuthorizer) AuthorizeToken(_ context.Context, _ string) (*store.AuthorizedExecutionToken, error) {
	s.calls.Add(1)
	// Derive expiry relative to the injected test clock so deterministic clocks never treat the stub token as expired.
	exp := s.now().UTC().Add(time.Hour)
	return &store.AuthorizedExecutionToken{
		Token: store.ExecutionToken{
			ID:                s.tokenID,
			Name:              "static-root",
			PrincipalID:       uuid.New(),
			AllowedOperations: []string{"billing:getInvoice"},
			AllowedEvents:     []string{},
			AllowedTransports: []string{ExecutionTransportRuntime},
			BindingMode:       store.ExecutionTokenBindingDynamic,
			ExpiresAt:         &exp,
		},
	}, nil
}

// newTestSigningRing generates a fresh Ed25519 key pair wrapped in a SigningKeyRing.
func newTestSigningRing(t *testing.T) (*SigningKeyRing, string) {
	t.Helper()
	gen, err := oidcverify.GenerateEd25519SigningKey()
	// Fail test immediately if Ed25519 key generation fails.
	if err != nil {
		t.Fatalf("GenerateEd25519SigningKey: %v", err)
	}
	ring := NewStaticSigningKeyRing(
		gen.KID,
		gen.PrivateKey,
		map[string]ed25519.PublicKey{gen.KID: gen.PublicKey},
		[]json.RawMessage{gen.PublicKeyJWK},
	)
	return ring, gen.KID
}

// TestMintedJWTValidatorCachesHotPathAndEnforcesGrantRevAndJTIKill verifies zero-DB hot-path caching,
// instant Grant revision fencing, parent->child JTI kill, and emergency signing key revocation.
func TestMintedJWTValidatorCachesHotPathAndEnforcesGrantRevAndJTIKill(t *testing.T) {
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	ring, kid := newTestSigningRing(t)
	grantID := uuid.New()
	principalID := uuid.New()
	rpm := 10
	con := 2
	loader := &stubGrantLoader{
		grants: map[uuid.UUID]*store.ExecutionGrant{
			grantID: {
				ID:                grantID,
				Name:              "checkout-backend",
				PrincipalID:       principalID,
				GrantRev:          1,
				AllowedOperations: []string{"billing:getInvoice", "billing:refundInvoice"},
				AllowedEvents:     []string{"billing:invoice.paid"},
				AllowedTransports: []string{ExecutionTransportRuntime, ExecutionTransportMCP},
				BindingMode:       store.ExecutionTokenBindingDynamic,
				ActorMode:         store.ExecutionGrantActorOptional,
				DefaultTTLSec:     600,
				MaxTTLSec:         900,
				CanDelegate:       true,
				RateLimitRPM:      &rpm,
				ConcurrencyLimit:  &con,
				ApprovalStatus:    store.ExecutionGrantApproved,
			},
		},
	}

	grantCache := NewGrantStateCacheWithClock(loader, clock, 30*time.Second)
	mintedValidator := NewMintedJWTValidator(MintedJWTValidatorOptions{
		KeyRing:          ring,
		GrantCache:       grantCache,
		ExpectedIssuer:   "https://engine.acme.internal",
		ExpectedAudience: "https://engine.acme.internal",
		Now:              clock,
		TTL:              30 * time.Second,
	})
	staticAuth := &stubStaticAuthorizer{tokenID: uuid.New(), now: clock}
	staticValidator := NewExecutionTokenValidatorWithClock(staticAuth, clock, 30*time.Second)
	composite := NewCompositeExecutionTokenValidator(staticValidator, mintedValidator)

	// Mint depth-0 JWT and depth-1 child JWT referencing the same Grant revision.
	parentJTI := uuid.New()
	parentJWT, err := ring.SignMintedJWT(oidcverify.MintedJWTClaims{
		Issuer:      "https://engine.acme.internal",
		Audience:    "https://engine.acme.internal",
		JTI:         parentJTI.String(),
		GrantID:     grantID.String(),
		GrantRev:    1,
		PrincipalID: principalID.String(),
		IssuedAt:    now.Unix(),
		NotBefore:   now.Unix(),
		ExpiresAt:   now.Add(10 * time.Minute).Unix(),
		CanDelegate: true,
		Actor: &oidcverify.MintedActorClaim{
			ProviderID:         uuid.NewString(),
			SubjectFingerprint: "alice-sfp",
		},
	})
	if err != nil {
		t.Fatalf("SignMintedJWT parent: %v", err)
	}

	childJTI := uuid.New()
	childJWT, err := ring.SignMintedJWT(oidcverify.MintedJWTClaims{
		Issuer:          "https://engine.acme.internal",
		Audience:        "https://engine.acme.internal",
		JTI:             childJTI.String(),
		GrantID:         grantID.String(),
		GrantRev:        1,
		PrincipalID:     principalID.String(),
		IssuedAt:        now.Unix(),
		NotBefore:       now.Unix(),
		ExpiresAt:       now.Add(5 * time.Minute).Unix(),
		CanDelegate:     false,
		ParentTokenID:   parentJTI.String(),
		ParentExpiresAt: now.Add(10 * time.Minute).Unix(),
		Narrowing: &oidcverify.MintedNarrowing{
			Operations: []string{"billing:getInvoice"},
			Events:     []string{},
			Transports: []string{ExecutionTransportRuntime},
		},
	})
	if err != nil {
		t.Fatalf("SignMintedJWT child: %v", err)
	}

	// Validate parent and child multiple times; Grant loader must be hit exactly ONCE across both tokens!
	idParent, err := composite.ValidateExecutionToken(context.Background(), parentJWT)
	if err != nil {
		t.Fatalf("ValidateExecutionToken parent failed: %v", err)
	}
	if !idParent.IsMintedJWT || idParent.PrincipalID != principalID || idParent.GrantID == nil || *idParent.GrantID != grantID {
		t.Fatalf("unexpected parent identity: %+v", idParent)
	}
	if idParent.VerifiedActorFingerprint != "alice-sfp" || !idParent.AllowsOperation("billing:refundInvoice") {
		t.Fatalf("missing actor fingerprint or full Grant ops: %+v", idParent)
	}

	idChild, err := composite.ValidateExecutionToken(context.Background(), childJWT)
	if err != nil {
		t.Fatalf("ValidateExecutionToken child failed: %v", err)
	}
	// Verify narrowed child drops refundInvoice and webhook events while preserving Grant quota ceilings.
	if !idChild.AllowsOperation("billing:getInvoice") || idChild.AllowsOperation("billing:refundInvoice") || len(idChild.AllowedEvents) != 0 {
		t.Fatalf("narrowed child scope mismatch: ops=%v events=%v", idChild.AllowedOperations, idChild.AllowedEvents)
	}
	if idChild.GrantRateLimitRPM == nil || *idChild.GrantRateLimitRPM != rpm {
		t.Fatalf("expected Grant RPM ceiling %d on child identity, got %v", rpm, idChild.GrantRateLimitRPM)
	}
	if loader.loads.Load() != 1 {
		t.Fatalf("GrantStateCache loads = %d, want 1 (zero DB hot-path queries)", loader.loads.Load())
	}

	// Verify static prefix dispatch still routes fused-tok- exclusively to staticValidator.
	staticPlain, _, _ := NewRootExecutionToken()
	staticID, err := composite.ValidateExecutionToken(context.Background(), staticPlain)
	if err != nil || staticID.IsMintedJWT || staticAuth.calls.Load() != 1 {
		t.Fatalf("static token dispatch failed: err=%v isMinted=%v calls=%d", err, staticID.IsMintedJWT, staticAuth.calls.Load())
	}

	// Revoking parentJTI via InvalidateToken must immediately kill BOTH parentJWT and depth-1 childJWT!
	composite.InvalidateToken(parentJTI)
	if _, err := composite.ValidateExecutionToken(context.Background(), parentJWT); !errors.Is(err, ErrExecutionTokenUnauthorized) {
		t.Fatalf("revoked parent JWT unexpectedly succeeded: %v", err)
	}
	if _, err := composite.ValidateExecutionToken(context.Background(), childJWT); !errors.Is(err, ErrExecutionTokenUnauthorized) {
		t.Fatalf("child of revoked parent JWT unexpectedly succeeded: %v", err)
	}

	// Mint a fresh rev-1 JWT, validate it, then bump Grant to rev-2 and invoke InvalidateGrant -> instant kill!
	freshRev1JWT, err := ring.SignMintedJWT(oidcverify.MintedJWTClaims{
		Issuer:      "https://engine.acme.internal",
		Audience:    "https://engine.acme.internal",
		JTI:         uuid.NewString(),
		GrantID:     grantID.String(),
		GrantRev:    1,
		PrincipalID: principalID.String(),
		IssuedAt:    now.Unix(),
		NotBefore:   now.Unix(),
		ExpiresAt:   now.Add(10 * time.Minute).Unix(),
	})
	if err != nil {
		t.Fatalf("SignMintedJWT freshRev1: %v", err)
	}
	if _, err := composite.ValidateExecutionToken(context.Background(), freshRev1JWT); err != nil {
		t.Fatalf("freshRev1 validation failed: %v", err)
	}
	loader.mu.Lock()
	loader.grants[grantID].GrantRev = 2
	loader.mu.Unlock()
	composite.InvalidateGrant(grantID, 2)
	if _, err := composite.ValidateExecutionToken(context.Background(), freshRev1JWT); !errors.Is(err, ErrExecutionTokenUnauthorized) {
		t.Fatalf("stale grant_rev=1 JWT unexpectedly survived InvalidateGrant(rev=2): %v", err)
	}

	// Mint a rev-2 JWT, verify it works, then simulate emergency compromise signing-key revocation.
	rev2JWT, err := ring.SignMintedJWT(oidcverify.MintedJWTClaims{
		Issuer:      "https://engine.acme.internal",
		Audience:    "https://engine.acme.internal",
		JTI:         uuid.NewString(),
		GrantID:     grantID.String(),
		GrantRev:    2,
		PrincipalID: principalID.String(),
		IssuedAt:    now.Unix(),
		NotBefore:   now.Unix(),
		ExpiresAt:   now.Add(10 * time.Minute).Unix(),
	})
	if err != nil {
		t.Fatalf("SignMintedJWT rev2: %v", err)
	}
	if _, err := composite.ValidateExecutionToken(context.Background(), rev2JWT); err != nil {
		t.Fatalf("rev2 JWT validation failed: %v", err)
	}
	ring.RevokeLocalKey(kid)
	composite.InvalidateSigningKey(kid)
	if _, err := composite.ValidateExecutionToken(context.Background(), rev2JWT); !errors.Is(err, ErrExecutionTokenUnauthorized) {
		t.Fatalf("JWT signed by revoked kid unexpectedly survived revocation: %v", err)
	}
}

// TestTokenQuotaLimiterEnforcesSharedThreeTierGrantCeiling verifies that N distinct minted JWTs
// sharing a GrantID cannot multiply the Grant's RPM or concurrency ceilings and roll back atomically.
func TestTokenQuotaLimiterEnforcesSharedThreeTierGrantCeiling(t *testing.T) {
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	limiter := NewTokenQuotaLimiterWithClock(func() time.Time { return now })

	grantID := uuid.New()
	grantRPM := 2
	grantCon := 1
	childRPM := 5
	childCon := 5

	tokA := uuid.New()
	tokB := uuid.New()
	tokC := uuid.New()

	specFor := func(tokID uuid.UUID) TokenQuotaSpec {
		return TokenQuotaSpec{
			TokenID:               tokID,
			RateLimitRPM:          &childRPM,
			ConcurrencyLimit:      &childCon,
			GrantID:               &grantID,
			GrantRateLimitRPM:     &grantRPM,
			GrantConcurrencyLimit: &grantCon,
		}
	}

	// Token A occupies the single Grant concurrency slot (and 1 of 2 Grant RPM slots).
	relA, err := limiter.Acquire(specFor(tokA))
	if err != nil {
		t.Fatalf("tokA acquire failed: %v", err)
	}

	// Token B must be denied on Grant concurrency AND roll back tokB's own child RPM & concurrency reservations atomically!
	if _, err := limiter.Acquire(specFor(tokB)); !errors.Is(err, ErrTokenConcurrencyLimitExceeded) {
		t.Fatalf("tokB error = %v, want ErrTokenConcurrencyLimitExceeded", err)
	}
	if inFlight, rpm := limiter.Snapshot(tokB); inFlight != 0 || rpm != 0 {
		t.Fatalf("tokB failed to roll back child quota on Grant denial: inFlight=%d rpm=%d", inFlight, rpm)
	}

	// Release A's concurrency slot -> Token B succeeds (2 of 2 Grant RPM slots used).
	relA()
	relB, err := limiter.Acquire(specFor(tokB))
	if err != nil {
		t.Fatalf("tokB acquire after release failed: %v", err)
	}
	relB()

	// Token C must be denied on Grant RPM (2/2 exhausted across distinct minted JWTs!) and roll back cleanly.
	if _, err := limiter.Acquire(specFor(tokC)); !errors.Is(err, ErrTokenRateLimitExceeded) {
		t.Fatalf("tokC error = %v, want ErrTokenRateLimitExceeded", err)
	}
	if inFlight, rpm := limiter.Snapshot(tokC); inFlight != 0 || rpm != 0 {
		t.Fatalf("tokC failed to roll back child quota on Grant RPM denial: inFlight=%d rpm=%d", inFlight, rpm)
	}
}

// TestMintedJWTValidatorVerifiedActorLocksFixedBindingMode verifies B2 Vector B:
// a minted JWT carrying a verified actor fingerprint locks runtime BindingMode to fixed even when FixedBindings is empty.
func TestMintedJWTValidatorVerifiedActorLocksFixedBindingMode(t *testing.T) {
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	grant := &store.ExecutionGrant{
		ID:                uuid.New(),
		Name:              "actor-dynamic-grant",
		PrincipalID:       uuid.New(),
		GrantRev:          1,
		AllowedOperations: []string{"acme-billing:getInvoice"},
		AllowedTransports: []string{"runtime"},
		BindingMode:       store.ExecutionTokenBindingDynamic,
		ActorMode:         store.ExecutionGrantActorRequired,
		DefaultTTLSec:     300,
		MaxTTLSec:         600,
		ApprovalStatus:    store.ExecutionGrantApproved,
	}
	jti := uuid.New()
	claims := &oidcverify.MintedJWTClaims{
		Issuer:      "https://engine.acme.internal",
		Audience:    "https://engine.acme.internal",
		JTI:         jti.String(),
		GrantID:     grant.ID.String(),
		GrantRev:    1,
		PrincipalID: grant.PrincipalID.String(),
		IssuedAt:    now.Unix(),
		NotBefore:   now.Unix(),
		ExpiresAt:   now.Add(5 * time.Minute).Unix(),
		Actor: &oidcverify.MintedActorClaim{
			ProviderID:         uuid.NewString(),
			SubjectFingerprint: "actor-fp-alice-verified",
		},
		FixedBindings: nil,
	}
	identity, _, err := materializeMintedJWTIdentity(grant, claims, jti, nil, now)
	if err != nil {
		t.Fatalf("materializeMintedJWTIdentity failed: %v", err)
	}
	// Verified actor identity MUST lock runtime BindingMode to fixed even with zero FixedBindings.
	if identity.BindingMode != store.ExecutionTokenBindingFixed {
		t.Fatalf("identity.BindingMode = %q, want %q", identity.BindingMode, store.ExecutionTokenBindingFixed)
	}
	if identity.VerifiedActorFingerprint != "actor-fp-alice-verified" {
		t.Fatalf("VerifiedActorFingerprint = %q, want actor-fp-alice-verified", identity.VerifiedActorFingerprint)
	}
}
