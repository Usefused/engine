package store

import (
	"errors"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestAppTokenCreateAlwaysMintsDistinctPrincipal proves CreateAppToken ignores any
// caller-supplied principal_id and never collapses reused token names onto one principal.
func TestAppTokenCreateAlwaysMintsDistinctPrincipal(t *testing.T) {
	fixture := newAppTokenPolicyFixture(t)
	spoofed := uuid.New()
	first, err := fixture.repository.CreateAppToken(fixture.ctx, AppTokenIssue{
		ID: uuid.New(), AppFamilyID: fixture.familyID, PrincipalID: spoofed,
		TokenHash: "first-hash", Name: "reusable", Policy: AppTokenPolicy{AllowAll: true},
		BindingMode: AppTokenBindingDynamic,
	})
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, first.PrincipalID)
	require.NotEqual(t, spoofed, first.PrincipalID)

	fixture.revokeAndAssertDenied(t, first.ID, first.Name, "first-hash")

	second, err := fixture.repository.CreateAppToken(fixture.ctx, AppTokenIssue{
		ID: uuid.New(), AppFamilyID: fixture.familyID, PrincipalID: first.PrincipalID,
		TokenHash: "second-hash", Name: "reusable", Policy: AppTokenPolicy{AllowAll: true},
		BindingMode: AppTokenBindingDynamic,
	})
	require.NoError(t, err)
	require.NotEqual(t, first.PrincipalID, second.PrincipalID)

	proj, err := fixture.repository.AuthorizeApp(fixture.ctx, fixture.appID, "second-hash")
	require.NoError(t, err)
	require.Equal(t, second.PrincipalID, proj.PrincipalID)
}

// TestRotateAppTokenPreservesPrincipalPolicyAndBindings exercises in-place rotation,
// renamed rotation, fixed binding preservation, old-token termination, and failure rollback.
func TestRotateAppTokenPreservesPrincipalPolicyAndBindings(t *testing.T) {
	fixture := newAppTokenPolicyFixture(t)
	target := fixture.seedFixedBindingTarget(t)
	defer fixture.removeFixedBindingTarget(t, target)
	var accountID uuid.UUID
	require.NoError(t, fixture.pool.QueryRow(fixture.ctx, `SELECT account_id FROM fused_app_families WHERE app_family_id = $1`, fixture.familyID).Scan(&accountID))

	future := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	original, err := fixture.repository.CreateAppToken(fixture.ctx, AppTokenIssue{
		ID: uuid.New(), AppFamilyID: fixture.familyID, TokenHash: "orig-hash",
		Name: "fixed-agent", BindingMode: AppTokenBindingFixed,
		Policy: AppTokenPolicy{AllowedOperations: []string{"create", "list"}, ExpiresAt: &future},
		Bindings: []AppTokenBindingRequest{
			{ServiceSlug: target.serviceSlugB, AuthName: "drive", EndUserRef: "drive-user", ResourceID: &target.resourceB},
		},
	})
	require.NoError(t, err)

	// Cross-account rotation must fail without touching the live credential.
	_, err = fixture.repository.RotateAppToken(fixture.ctx, AppTokenRotateRequest{
		AccountID: uuid.New(), AppFamilyID: fixture.familyID, CurrentName: "fixed-agent",
		NewID: uuid.New(), NewTokenHash: "wrong-acct-hash",
	})
	require.ErrorIs(t, err, ErrAppTokenNotFound)

	// In-place rotation reuses the name, carries principal_id, and copies bindings.
	rotated, err := fixture.repository.RotateAppToken(fixture.ctx, AppTokenRotateRequest{
		AccountID: accountID, AppFamilyID: fixture.familyID, CurrentName: "fixed-agent",
		NewID: uuid.New(), NewTokenHash: "rotated-hash-1",
	})
	require.NoError(t, err)
	require.Equal(t, original.ID, rotated.OldToken.TokenID)
	require.Equal(t, original.PrincipalID, rotated.NewToken.PrincipalID)
	require.NotNil(t, rotated.NewToken.RotatedFromTokenID)
	require.Equal(t, original.ID, *rotated.NewToken.RotatedFromTokenID)
	require.Equal(t, "fixed-agent", rotated.NewToken.Name)
	require.Equal(t, original.AllowedOperations, rotated.NewToken.AllowedOperations)
	require.Equal(t, AppTokenBindingFixed, rotated.NewToken.BindingMode)

	// Old token must fail authorization and retain termination_reason='rotated'.
	_, err = fixture.repository.AuthorizeApp(fixture.ctx, fixture.appID, "orig-hash")
	require.Error(t, err)
	var oldStatus, oldReason string
	require.NoError(t, fixture.pool.QueryRow(fixture.ctx, `SELECT status, termination_reason FROM fused_app_token_history WHERE id = $1`, original.ID).Scan(&oldStatus, &oldReason))
	require.Equal(t, "revoked", oldStatus)
	require.Equal(t, "rotated", oldReason)

	// New token authorizes with the same principal and retains the exact resolved binding.
	proj, err := fixture.repository.AuthorizeApp(fixture.ctx, fixture.appID, "rotated-hash-1")
	require.NoError(t, err)
	require.Equal(t, original.PrincipalID, proj.PrincipalID)
	copied, err := fixture.repository.GetAppTokenBinding(fixture.ctx, rotated.NewToken.ID, target.serviceB, "drive")
	require.NoError(t, err)
	require.NotNil(t, copied)
	require.Equal(t, target.connectionB, copied.AuthConnectionID)
	require.NotNil(t, copied.ResourceID)
	require.Equal(t, target.resourceB, *copied.ResourceID)

	// Name collision with another live token must roll back and keep the rotated token active.
	_, err = fixture.repository.CreateAppToken(fixture.ctx, AppTokenIssue{
		ID: uuid.New(), AppFamilyID: fixture.familyID, TokenHash: "other-hash",
		Name: "occupied", Policy: AppTokenPolicy{AllowAll: true}, BindingMode: AppTokenBindingDynamic,
	})
	require.NoError(t, err)
	_, err = fixture.repository.RotateAppToken(fixture.ctx, AppTokenRotateRequest{
		AccountID: accountID, AppFamilyID: fixture.familyID, CurrentName: "fixed-agent",
		NewID: uuid.New(), NewName: "occupied", NewTokenHash: "collide-hash",
	})
	require.True(t, errors.Is(err, ErrAppTokenNameConflict))
	_, err = fixture.repository.AuthorizeApp(fixture.ctx, fixture.appID, "rotated-hash-1")
	require.NoError(t, err)

	// Renamed rotation keeps the same principal across a second hop.
	renamed, err := fixture.repository.RotateAppToken(fixture.ctx, AppTokenRotateRequest{
		AccountID: accountID, AppFamilyID: fixture.familyID, CurrentName: "fixed-agent",
		NewID: uuid.New(), NewName: "fixed-agent-v2", NewTokenHash: "rotated-hash-2",
	})
	require.NoError(t, err)
	require.Equal(t, original.PrincipalID, renamed.NewToken.PrincipalID)
	require.Equal(t, "fixed-agent-v2", renamed.NewToken.Name)
}

// TestOAuthMCPPrincipalCarriedAcrossRefreshAndManualRotateRejected verifies OAuth refresh
// preserves token_family_id as PrincipalID and manual rotation refuses OAuth-backed tokens.
func TestOAuthMCPPrincipalCarriedAcrossRefreshAndManualRotateRejected(t *testing.T) {
	f := newOAuthMCPFixture(t)
	var accountID uuid.UUID
	require.NoError(t, f.pool.QueryRow(f.ctx, `SELECT account_id FROM fused_app_families WHERE app_family_id = $1`, f.grant.AppFamilyID).Scan(&accountID))

	firstMeta, firstIssue, refresh := f.issue(t)
	firstProj, err := f.repository.AuthorizeApp(f.ctx, f.grant.AppID, firstIssue.AccessTokenHash)
	require.NoError(t, err)
	require.Equal(t, firstMeta.TokenFamilyID, firstProj.PrincipalID)

	// Manual rotation must reject OAuth-backed credentials without revoking them.
	_, err = f.repository.RotateAppToken(f.ctx, AppTokenRotateRequest{
		AccountID: accountID, AppFamilyID: f.grant.AppFamilyID,
		CurrentName: "OAuth " + firstMeta.ID.String(),
		NewID:       uuid.New(), NewTokenHash: "manual-oauth-hash",
	})
	require.ErrorIs(t, err, ErrAppTokenNotRotatable)

	nextIssue, _, _ := oauthTestTokenIssue(time.Now())
	refreshedMeta, err := f.repository.RotateOAuthRefreshToken(
		ContextWithOAuthMCP(f.ctx, f.grant.Resource, nil),
		OAuthRefreshExchange{ClientID: f.client.ID, RefreshTokenHash: accesscontrol.HashControlCredential(refresh), Issue: nextIssue},
		time.Now(),
	)
	require.NoError(t, err)
	require.Equal(t, firstMeta.TokenFamilyID, refreshedMeta.TokenFamilyID)

	refreshedProj, err := f.repository.AuthorizeApp(f.ctx, f.grant.AppID, nextIssue.AccessTokenHash)
	require.NoError(t, err)
	require.Equal(t, firstMeta.TokenFamilyID, refreshedProj.PrincipalID)
}
