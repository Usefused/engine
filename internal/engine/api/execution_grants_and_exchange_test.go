package api

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/apptokeninvalidation"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/oidcverify"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// executionGrantTestStore extends approvalTestStore with in-memory OIDCProviderStore and ExecutionGrantStore
// so full Grant lifecycle, staged widening, RFC 8693 exchange, actor_token isolation, and instant-kill tests run deterministically.
type executionGrantTestStore struct {
	*approvalTestStore
	gmu         sync.Mutex
	providers   map[uuid.UUID]*store.OIDCProvider
	grants      map[uuid.UUID]*store.ExecutionGrant
	revokedJTIs map[uuid.UUID]store.RevokedMintedToken
}

var (
	_ store.OIDCProviderStore   = (*executionGrantTestStore)(nil)
	_ store.ExecutionGrantStore = (*executionGrantTestStore)(nil)
)

// newExecutionGrantTestStore initializes a thread-safe in-memory store for Execution Grant and OIDC exchange tests.
func newExecutionGrantTestStore(defaultBucket store.Bucket) *executionGrantTestStore {
	return &executionGrantTestStore{
		approvalTestStore: newApprovalTestStore(defaultBucket),
		providers:         map[uuid.UUID]*store.OIDCProvider{},
		grants:            map[uuid.UUID]*store.ExecutionGrant{},
		revokedJTIs:       map[uuid.UUID]store.RevokedMintedToken{},
	}
}

// ExecutionTokens returns s itself so AuthorizeToken enforces live Grant status, revision fencing, and actor_mode invariants.
func (s *executionGrantTestStore) ExecutionTokens() store.ExecutionTokenRepository {
	return s
}

// AuthorizeToken mirrors PostgreSQL's single-JOIN lookup across child, parent, and backing Execution Grant rows.
func (s *executionGrantTestStore) AuthorizeToken(ctx context.Context, tokenHash string) (*store.AuthorizedExecutionToken, error) {
	authz, err := s.inMemoryExecutionTokenStore.AuthorizeToken(ctx, tokenHash)
	// Unknown, revoked, or expired tokens fail closed identically to Postgres.
	if err != nil {
		return nil, err
	}
	// Enforce live Grant approval status, revision fence, and verified-actor requirement when backed by a Grant.
	if authz.Token.GrantID != nil && *authz.Token.GrantID != uuid.Nil {
		s.gmu.Lock()
		grant, ok := s.grants[*authz.Token.GrantID]
		s.gmu.Unlock()
		if !ok || grant.ApprovalStatus != store.ExecutionGrantApproved || grant.RevokedAt != nil {
			return nil, store.ErrExecutionTokenNotFound
		}
		if grant.ActorMode == store.ExecutionGrantActorRequired && strings.TrimSpace(authz.Token.VerifiedActorFingerprint) == "" {
			return nil, store.ErrExecutionTokenNotFound
		}
		if authz.Token.GrantRev != nil && *authz.Token.GrantRev < grant.GrantRev {
			return nil, store.ErrExecutionTokenNotFound
		}
		authz.GrantRateLimitRPM = grant.RateLimitRPM
		authz.GrantConcurrencyLimit = grant.ConcurrencyLimit
	}
	return authz, nil
}

// CreateOIDCProvider stores a new OIDC provider enforcing unique name and issuer invariants.
func (s *executionGrantTestStore) CreateOIDCProvider(_ context.Context, p store.OIDCProvider) (*store.OIDCProvider, error) {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	for _, existing := range s.providers {
		if existing.Name == p.Name || existing.Issuer == p.Issuer {
			return nil, store.ErrOIDCProviderConflict
		}
	}
	if p.ID == uuid.Nil {
		p.ID = uuid.New()
	}
	now := time.Now().UTC()
	p.CreatedAt = now
	p.UpdatedAt = now
	copied := p
	s.providers[p.ID] = &copied
	ret := copied
	return &ret, nil
}

// GetOIDCProvider resolves one stored OIDC provider by UUID or exact name.
func (s *executionGrantTestStore) GetOIDCProvider(_ context.Context, ref string) (*store.OIDCProvider, error) {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	if id, err := uuid.Parse(ref); err == nil {
		if p, ok := s.providers[id]; ok {
			copied := *p
			return &copied, nil
		}
		return nil, store.ErrOIDCProviderNotFound
	}
	for _, p := range s.providers {
		if p.Name == ref {
			copied := *p
			return &copied, nil
		}
	}
	return nil, store.ErrOIDCProviderNotFound
}

// ListOIDCProviders returns all stored OIDC providers.
func (s *executionGrantTestStore) ListOIDCProviders(_ context.Context) ([]store.OIDCProvider, error) {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	out := make([]store.OIDCProvider, 0, len(s.providers))
	for _, p := range s.providers {
		out = append(out, *p)
	}
	return out, nil
}

// UpdateOIDCProvider updates an existing stored OIDC provider by UUID, mirroring trust-root lock and issuer revalidation checks.
func (s *executionGrantTestStore) UpdateOIDCProvider(_ context.Context, p store.OIDCProvider) (*store.OIDCProvider, error) {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	existing, ok := s.providers[p.ID]
	if !ok {
		return nil, store.ErrOIDCProviderNotFound
	}
	// Mirror postgresStore: forbid trust-root mutations when referenced by a Grant with active service approvals or pending approval.
	if store.OIDCProviderTrustRootChanged(*existing, p) {
		for _, g := range s.grants {
			if g.ApprovalStatus == store.ExecutionGrantRevoked || g.RevokedAt != nil {
				continue
			}
			referenced := false
			for _, b := range g.OIDCBindings {
				if b.OIDCProviderID == p.ID || (b.ActorProviderID != nil && *b.ActorProviderID == p.ID) {
					referenced = true
					break
				}
			}
			if !referenced {
				continue
			}
			if g.ApprovalStatus == store.ExecutionGrantPendingApproval {
				return nil, store.ErrOIDCProviderLockedByGrant
			}
			for _, a := range g.Approvals {
				if a.Status != store.GrantServiceApprovalRevoked {
					return nil, store.ErrOIDCProviderLockedByGrant
				}
			}
		}
	}
	// Mirror postgresStore: revalidate all attached bindings whenever issuer changes.
	if p.Issuer != existing.Issuer {
		for _, g := range s.grants {
			for _, b := range g.OIDCBindings {
				if b.OIDCProviderID != p.ID {
					continue
				}
				var rules []oidcverify.ClaimRule
				if err := json.Unmarshal(b.ClaimRules, &rules); err != nil {
					return nil, store.ErrOIDCProviderInvalid
				}
				if err := oidcverify.ValidateTrustBindingRules(p.Issuer, rules); err != nil {
					return nil, store.ErrOIDCProviderInvalid
				}
			}
		}
	}
	p.UpdatedAt = time.Now().UTC()
	copied := p
	s.providers[p.ID] = &copied
	ret := copied
	return &ret, nil
}

// DeleteOIDCProvider deletes an OIDC provider unless referenced by any Grant trust binding.
func (s *executionGrantTestStore) DeleteOIDCProvider(_ context.Context, providerID uuid.UUID) error {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	if _, ok := s.providers[providerID]; !ok {
		return store.ErrOIDCProviderNotFound
	}
	for _, g := range s.grants {
		for _, b := range g.OIDCBindings {
			if b.OIDCProviderID == providerID || (b.ActorProviderID != nil && *b.ActorProviderID == providerID) {
				return store.ErrOIDCProviderInUse
			}
		}
	}
	delete(s.providers, providerID)
	return nil
}

// CreateExecutionGrant persists an Execution Grant and its initial fixed bindings, OIDC bindings, and per-service/app approvals.
func (s *executionGrantTestStore) CreateExecutionGrant(_ context.Context, params store.CreateExecutionGrantParams) (*store.ExecutionGrant, error) {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	for _, existing := range s.grants {
		// Enforce unique Grant names per workspace.
		if existing.Name == params.Grant.Name {
			return nil, store.ErrExecutionGrantConflict
		}
	}
	g := params.Grant
	if g.ID == uuid.Nil {
		g.ID = uuid.New()
	}
	if g.PrincipalID == uuid.Nil {
		g.PrincipalID = uuid.New()
	}
	g.GrantRev = 1
	now := time.Now().UTC()
	g.CreatedAt = now
	g.UpdatedAt = now
	g.FixedBindings = append([]store.GrantFixedBinding(nil), params.FixedBindings...)
	g.OIDCBindings = make([]store.GrantOIDCBinding, 0, len(params.OIDCBindings))
	for _, b := range params.OIDCBindings {
		bID := b.ID
		// Assign an ID when omitted so declarative Grant creation yields valid binding records.
		if bID == uuid.Nil {
			bID = uuid.New()
		}
		g.OIDCBindings = append(g.OIDCBindings, store.GrantOIDCBinding{
			ID:                    bID,
			GrantID:               g.ID,
			OIDCProviderID:        b.OIDCProviderID,
			Name:                  b.Name,
			ClaimRules:            append(json.RawMessage(nil), b.ClaimRules...),
			ActorProviderID:       b.ActorProviderID,
			ActorExpectedAudience: b.ActorExpectedAudience,
			ActorClaimRules:       append(json.RawMessage(nil), b.ActorClaimRules...),
			ActorEndUserRefClaim:  b.ActorEndUserRefClaim,
			MaxTTLOverrideSec:     b.MaxTTLOverrideSec,
			Enabled:               b.Enabled,
			CreatedBySubject:      b.CreatedBySubject,
			CreatedAt:             now,
			UpdatedAt:             now,
		})
	}
	g.Approvals = make([]store.GrantServiceApproval, 0, len(params.Approvals))
	for _, a := range params.Approvals {
		g.Approvals = append(g.Approvals, store.GrantServiceApproval{
			ID:               uuid.New(),
			GrantID:          g.ID,
			ServiceID:        copyOptionalUUID(a.ServiceID),
			AppFamilyID:      copyOptionalUUID(a.AppFamilyID),
			ApprovingTeamID:  a.ApprovingTeamID,
			ScopeDigest:      a.ScopeDigest,
			Status:           a.Status,
			DecidedBySubject: a.DecidedBySubject,
			DecisionReason:   a.DecisionReason,
			DecidedAt:        a.DecidedAt,
			CreatedAt:        now,
		})
	}
	stored := cloneGrantCopy(g)
	s.grants[g.ID] = &stored
	ret := cloneGrantCopy(g)
	return &ret, nil
}

// GetExecutionGrant loads an Execution Grant by UUID or exact name.
func (s *executionGrantTestStore) GetExecutionGrant(_ context.Context, ref string) (*store.ExecutionGrant, error) {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	if id, err := uuid.Parse(ref); err == nil {
		if g, ok := s.grants[id]; ok {
			copied := cloneGrantCopy(*g)
			return &copied, nil
		}
		return nil, store.ErrExecutionGrantNotFound
	}
	for _, g := range s.grants {
		if g.Name == ref {
			copied := cloneGrantCopy(*g)
			return &copied, nil
		}
	}
	return nil, store.ErrExecutionGrantNotFound
}

// GetExecutionGrantByID loads an Execution Grant strictly by UUID.
func (s *executionGrantTestStore) GetExecutionGrantByID(ctx context.Context, grantID uuid.UUID) (*store.ExecutionGrant, error) {
	return s.GetExecutionGrant(ctx, grantID.String())
}

// ListExecutionGrants lists Grants matching approval_status and actor visibility filters.
func (s *executionGrantTestStore) ListExecutionGrants(_ context.Context, filter store.ExecutionGrantListFilter) ([]store.ExecutionGrant, error) {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	activeTeams := make(map[uuid.UUID]struct{}, len(filter.ActorActiveTeamIDs))
	for _, teamID := range filter.ActorActiveTeamIDs {
		activeTeams[teamID] = struct{}{}
	}
	out := make([]store.ExecutionGrant, 0)
	for _, g := range s.grants {
		// Filter strictly by approval_status when supplied.
		if filter.ApprovalStatus != "" && g.ApprovalStatus != filter.ApprovalStatus {
			continue
		}
		// Mirror Postgres visibility filtering when the caller lacks workspace-wide token.read/access.manage.
		if !filter.IncludeAll && !grantVisibleToFilter(*g, filter.ActorSubjectID, activeTeams) {
			continue
		}
		out = append(out, cloneGrantCopy(*g))
	}
	return out, nil
}

// grantVisibleToFilter reports whether a non-admin caller owns the Grant or belongs to its owning/approving team.
func grantVisibleToFilter(g store.ExecutionGrant, actorSubject *uuid.UUID, activeTeams map[uuid.UUID]struct{}) bool {
	// Grant creator can always inspect their own Grant.
	if actorSubject != nil && g.OwnerSubjectID != nil && *actorSubject == *g.OwnerSubjectID {
		return true
	}
	// Members of the Grant's owning team can inspect the Grant.
	if g.OwnerTeamID != nil {
		if _, ok := activeTeams[*g.OwnerTeamID]; ok {
			return true
		}
	}
	// Members of any live approving team can inspect Grants awaiting their decision.
	for _, appr := range g.Approvals {
		if _, ok := activeTeams[appr.ApprovingTeamID]; ok {
			return true
		}
	}
	// Members of any staged change request approving team can inspect pending widening requests.
	if g.PendingChangeRequest != nil {
		for _, appr := range g.PendingChangeRequest.Approvals {
			if _, ok := activeTeams[appr.ApprovingTeamID]; ok {
				return true
			}
		}
	}
	return false
}

// ApplyExecutionGrantNarrowing updates a Grant in place, reconciles OIDC bindings & approvals, and increments grant_rev.
func (s *executionGrantTestStore) ApplyExecutionGrantNarrowing(_ context.Context, params store.ApplyExecutionGrantNarrowingParams) (*store.ExecutionGrant, error) {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	g, ok := s.grants[params.GrantID]
	// Reject unknown Grant UUIDs fail-closed.
	if !ok {
		return nil, store.ErrExecutionGrantNotFound
	}
	now := time.Now().UTC()
	applySpecToGrant(g, params.Spec, now)
	g.ScopeDigest = params.ScopeDigest
	g.GrantRev++
	g.UpdatedAt = now
	if params.ApprovalStatus != "" {
		g.ApprovalStatus = params.ApprovalStatus
	}
	if g.PendingChangeRequest != nil {
		g.PendingChangeRequest = nil
	}
	keepServices := make(map[uuid.UUID]struct{}, len(params.KeepServiceIDs))
	for _, id := range params.KeepServiceIDs {
		keepServices[id] = struct{}{}
	}
	keepApps := make(map[uuid.UUID]struct{}, len(params.KeepAppFamilyIDs))
	for _, id := range params.KeepAppFamilyIDs {
		keepApps[id] = struct{}{}
	}
	filtered := make([]store.GrantServiceApproval, 0, len(g.Approvals))
	for _, a := range g.Approvals {
		// Drop stale service/app approvals once the narrowed Grant no longer touches those targets.
		if a.ServiceID != nil && len(keepServices) > 0 {
			if _, keep := keepServices[*a.ServiceID]; !keep {
				continue
			}
		}
		if a.AppFamilyID != nil && len(keepApps) > 0 {
			if _, keep := keepApps[*a.AppFamilyID]; !keep {
				continue
			}
		}
		if a.Status == store.GrantServiceApprovalApproved {
			a.ScopeDigest = params.ScopeDigest
		}
		filtered = append(filtered, a)
	}
	g.Approvals = filtered
	ret := cloneGrantCopy(*g)
	return &ret, nil
}

// StageExecutionGrantChange stages a pending widening change request on an approved Grant.
func (s *executionGrantTestStore) StageExecutionGrantChange(_ context.Context, params store.StageExecutionGrantChangeParams) (*store.GrantChangeRequest, error) {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	g, ok := s.grants[params.GrantID]
	if !ok {
		return nil, store.ErrExecutionGrantNotFound
	}
	if g.PendingChangeRequest != nil && g.PendingChangeRequest.Status == store.GrantChangeRequestPending {
		return nil, store.ErrGrantChangeRequestConflict
	}
	specRaw, _ := json.Marshal(params.ProposedSpec)
	crID := uuid.New()
	now := time.Now().UTC()
	cr := &store.GrantChangeRequest{
		ID:                  crID,
		GrantID:             g.ID,
		BaseGrantRev:        g.GrantRev,
		ProposedSpec:        specRaw,
		ProposedScopeDigest: params.ProposedScopeDigest,
		Status:              store.GrantChangeRequestPending,
		RequestedBySubject:  params.RequestedBySubject,
		CreatedAt:           now,
		Approvals:           make([]store.GrantServiceApproval, 0, len(params.Approvals)),
	}
	for _, a := range params.Approvals {
		idCopy := crID
		cr.Approvals = append(cr.Approvals, store.GrantServiceApproval{
			ID:               uuid.New(),
			GrantID:          g.ID,
			ChangeRequestID:  &idCopy,
			ServiceID:        copyOptionalUUID(a.ServiceID),
			AppFamilyID:      copyOptionalUUID(a.AppFamilyID),
			ApprovingTeamID:  a.ApprovingTeamID,
			ScopeDigest:      a.ScopeDigest,
			Status:           a.Status,
			DecidedBySubject: a.DecidedBySubject,
			DecisionReason:   a.DecisionReason,
			DecidedAt:        a.DecidedAt,
			CreatedAt:        now,
		})
	}
	g.PendingChangeRequest = cr
	copied := *cr
	return &copied, nil
}

// DeleteExecutionGrant deletes one Grant and returns oldGrantRev+1.
func (s *executionGrantTestStore) DeleteExecutionGrant(_ context.Context, grantID uuid.UUID) (int64, error) {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	g, ok := s.grants[grantID]
	if !ok {
		return 0, store.ErrExecutionGrantNotFound
	}
	rev := g.GrantRev + 1
	delete(s.grants, grantID)
	return rev, nil
}

// RevokeExecutionGrant revokes one Grant and bumps grant_rev.
func (s *executionGrantTestStore) RevokeExecutionGrant(_ context.Context, grantID uuid.UUID, actorSubjectID *uuid.UUID) (*store.ExecutionGrant, error) {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	g, ok := s.grants[grantID]
	if !ok {
		return nil, store.ErrExecutionGrantNotFound
	}
	now := time.Now().UTC()
	g.ApprovalStatus = store.ExecutionGrantRevoked
	g.RevokedAt = &now
	g.RevokedBySubject = actorSubjectID
	g.GrantRev++
	g.PendingChangeRequest = nil
	ret := cloneGrantCopy(*g)
	return &ret, nil
}

// AddGrantOIDCBinding inserts an OIDC trust binding onto a Grant and bumps grant_rev.
func (s *executionGrantTestStore) AddGrantOIDCBinding(_ context.Context, grantID uuid.UUID, b store.CreateGrantOIDCBindingParams, newDigest string, resetPending bool) (*store.GrantOIDCBinding, *store.ExecutionGrant, error) {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	g, ok := s.grants[grantID]
	if !ok {
		return nil, nil, store.ErrExecutionGrantNotFound
	}
	now := time.Now().UTC()
	added := store.GrantOIDCBinding{
		ID:                    b.ID,
		GrantID:               g.ID,
		OIDCProviderID:        b.OIDCProviderID,
		Name:                  b.Name,
		ClaimRules:            b.ClaimRules,
		ActorProviderID:       b.ActorProviderID,
		ActorExpectedAudience: b.ActorExpectedAudience,
		ActorClaimRules:       b.ActorClaimRules,
		ActorEndUserRefClaim:  b.ActorEndUserRefClaim,
		MaxTTLOverrideSec:     b.MaxTTLOverrideSec,
		Enabled:               b.Enabled,
		CreatedBySubject:      b.CreatedBySubject,
		CreatedAt:             now,
		UpdatedAt:             now,
	}
	g.OIDCBindings = append(g.OIDCBindings, added)
	g.ScopeDigest = newDigest
	g.GrantRev++
	if resetPending {
		for i := range g.Approvals {
			g.Approvals[i].ScopeDigest = newDigest
			g.Approvals[i].Status = store.GrantServiceApprovalPending
		}
	}
	retG := cloneGrantCopy(*g)
	return &added, &retG, nil
}

// DeleteGrantOIDCBinding deletes one OIDC trust binding and bumps grant_rev.
func (s *executionGrantTestStore) DeleteGrantOIDCBinding(_ context.Context, grantID, bindingID uuid.UUID, newDigest string) (int64, error) {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	g, ok := s.grants[grantID]
	if !ok {
		return 0, store.ErrExecutionGrantNotFound
	}
	idx := -1
	for i, b := range g.OIDCBindings {
		if b.ID == bindingID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return 0, store.ErrGrantOIDCBindingNotFound
	}
	g.OIDCBindings = append(g.OIDCBindings[:idx], g.OIDCBindings[idx+1:]...)
	g.ScopeDigest = newDigest
	g.GrantRev++
	return g.GrantRev, nil
}

// ListGrantApprovals returns live approvals and pending change request for a Grant.
func (s *executionGrantTestStore) ListGrantApprovals(_ context.Context, grantID uuid.UUID) ([]store.GrantServiceApproval, *store.GrantChangeRequest, error) {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	g, ok := s.grants[grantID]
	if !ok {
		return nil, nil, store.ErrExecutionGrantNotFound
	}
	return append([]store.GrantServiceApproval(nil), g.Approvals...), g.PendingChangeRequest, nil
}

// DecideGrantServiceApproval enforces active team membership, service/app/team targeting, rejected-Grant guards, owner-drift checks, and promotion.
func (s *executionGrantTestStore) DecideGrantServiceApproval(ctx context.Context, params store.DecideGrantServiceApprovalParams) (*store.ExecutionGrant, *store.GrantChangeRequest, bool, error) {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	g, ok := s.grants[params.GrantID]
	if !ok {
		return nil, nil, false, store.ErrExecutionGrantNotFound
	}
	// Mirror postgresStore: revoked and rejected Grants cannot accept approval decisions.
	if g.ApprovalStatus == store.ExecutionGrantRevoked || g.RevokedAt != nil || g.ApprovalStatus == store.ExecutionGrantRejected {
		return nil, nil, false, store.ErrExecutionGrantConflict
	}
	var targetCR *store.GrantChangeRequest
	var approvals *[]store.GrantServiceApproval
	if params.ChangeRequestID != nil || g.ApprovalStatus == store.ExecutionGrantApproved {
		if g.PendingChangeRequest == nil {
			return nil, nil, false, store.ErrGrantServiceApprovalNotFound
		}
		targetCR = g.PendingChangeRequest
		approvals = &targetCR.Approvals
	} else {
		approvals = &g.Approvals
	}

	// Collect all matching approval row indices for the requested service, Capability App, or team batch.
	matched := make([]int, 0, len(*approvals))
	for i, a := range *approvals {
		if params.ServiceID != nil && a.ServiceID != nil && *a.ServiceID == *params.ServiceID {
			matched = append(matched, i)
		} else if params.AppFamilyID != nil && a.AppFamilyID != nil && *a.AppFamilyID == *params.AppFamilyID {
			matched = append(matched, i)
		} else if params.TeamID != nil && a.ApprovingTeamID == *params.TeamID && a.Status == store.GrantServiceApprovalPending {
			matched = append(matched, i)
		}
	}
	if len(matched) == 0 {
		// Distinguish "team has rows, none pending" (409) from completely absent target (404).
		if params.TeamID != nil {
			for _, a := range *approvals {
				if a.ApprovingTeamID == *params.TeamID {
					return nil, nil, false, store.ErrExecutionGrantConflict
				}
			}
		}
		return nil, nil, false, store.ErrGrantServiceApprovalNotFound
	}

	now := time.Now().UTC()
	sub := params.ActorSubjectID
	for _, idx := range matched {
		row := &(*approvals)[idx]
		// Mirror postgresStore M1: verify the service's or Capability App's live owner_team_id still matches approving_team_id.
		s.approvalTestStore.mu.Lock()
		isMember := s.approvalTestStore.memberships[params.ActorSubjectID][row.ApprovingTeamID]
		ownerMatches := false
		if row.ServiceID != nil {
			ownerTeamID, hasOwner := s.approvalTestStore.serviceOwners[*row.ServiceID]
			ownerMatches = hasOwner && ownerTeamID != nil && *ownerTeamID == row.ApprovingTeamID
		} else if row.AppFamilyID != nil {
			owner, hasOwner := s.approvalTestStore.appFamilies[*row.AppFamilyID]
			ownerMatches = hasOwner && owner.OwnerTeamID != nil && *owner.OwnerTeamID == row.ApprovingTeamID
		}
		s.approvalTestStore.mu.Unlock()
		if !ownerMatches {
			return nil, nil, false, store.ErrExecutionGrantConflict
		}
		if !isMember {
			return nil, nil, false, store.ErrExecutionGrantForbidden
		}
		if row.Status != store.GrantServiceApprovalPending {
			return nil, nil, false, store.ErrExecutionGrantConflict
		}
		row.DecidedBySubject = &sub
		row.DecisionReason = params.Reason
		row.DecidedAt = &now
		if !params.Approve {
			row.Status = store.GrantServiceApprovalRejected
		} else {
			row.Status = store.GrantServiceApprovalApproved
		}
	}

	if !params.Approve {
		if targetCR != nil {
			targetCR.Status = store.GrantChangeRequestRejected
			targetCR.ResolvedAt = &now
			g.PendingChangeRequest = nil
		} else {
			g.ApprovalStatus = store.ExecutionGrantRejected
		}
		retG := cloneGrantCopy(*g)
		return &retG, targetCR, false, nil
	}

	pending := 0
	for _, a := range *approvals {
		if a.Status != store.GrantServiceApprovalApproved {
			pending++
		}
	}
	revBumped := false
	if pending == 0 {
		// Mirror postgresStore M1: check every resolved service AND Capability App for owner drift before flipping Grant/CR state.
		ops, events, pins := g.AllowedOperations, g.AllowedEvents, g.VersionPins
		var stagedSpec store.ProposedGrantSpec
		if targetCR != nil {
			_ = json.Unmarshal(targetCR.ProposedSpec, &stagedSpec)
			ops, events, pins = stagedSpec.AllowedOperations, stagedSpec.AllowedEvents, stagedSpec.VersionPins
		}
		if params.ResolveDependencies != nil {
			resolvedServiceIDs, resolvedAppIDs, depErr := params.ResolveDependencies(ctx, ops, events, pins)
			if depErr != nil {
				return nil, nil, false, store.ErrExecutionGrantConflict
			}
			approvedServiceTeams := make(map[uuid.UUID]uuid.UUID, len(*approvals))
			approvedAppTeams := make(map[uuid.UUID]uuid.UUID, len(*approvals))
			for _, a := range *approvals {
				if a.Status != store.GrantServiceApprovalApproved {
					continue
				}
				if a.ServiceID != nil {
					approvedServiceTeams[*a.ServiceID] = a.ApprovingTeamID
				}
				if a.AppFamilyID != nil {
					approvedAppTeams[*a.AppFamilyID] = a.ApprovingTeamID
				}
			}
			s.approvalTestStore.mu.Lock()
			for _, svcID := range resolvedServiceIDs {
				liveOwnerTeamID, exists := s.approvalTestStore.serviceOwners[svcID]
				if !exists {
					s.approvalTestStore.mu.Unlock()
					return nil, nil, false, store.ErrExecutionGrantConflict
				}
				if liveOwnerTeamID != nil && *liveOwnerTeamID != uuid.Nil && approvedServiceTeams[svcID] != *liveOwnerTeamID {
					s.approvalTestStore.mu.Unlock()
					return nil, nil, false, store.ErrExecutionGrantConflict
				}
			}
			for _, appID := range resolvedAppIDs {
				owner, exists := s.approvalTestStore.appFamilies[appID]
				if !exists {
					s.approvalTestStore.mu.Unlock()
					return nil, nil, false, store.ErrExecutionGrantConflict
				}
				if owner.OwnerTeamID != nil && *owner.OwnerTeamID != uuid.Nil && approvedAppTeams[appID] != *owner.OwnerTeamID {
					s.approvalTestStore.mu.Unlock()
					return nil, nil, false, store.ErrExecutionGrantConflict
				}
			}
			s.approvalTestStore.mu.Unlock()
		}
		if targetCR != nil {
			applySpecToGrant(g, stagedSpec, now)
			if stagedSpec.AddOIDCBinding != nil {
				b := *stagedSpec.AddOIDCBinding
				g.OIDCBindings = append(g.OIDCBindings, store.GrantOIDCBinding{
					ID:                    b.ID,
					GrantID:               g.ID,
					OIDCProviderID:        b.OIDCProviderID,
					Name:                  b.Name,
					ClaimRules:            b.ClaimRules,
					ActorProviderID:       b.ActorProviderID,
					ActorExpectedAudience: b.ActorExpectedAudience,
					ActorClaimRules:       b.ActorClaimRules,
					ActorEndUserRefClaim:  b.ActorEndUserRefClaim,
					MaxTTLOverrideSec:     b.MaxTTLOverrideSec,
					Enabled:               b.Enabled,
					CreatedAt:             now,
					UpdatedAt:             now,
				})
			}
			g.ScopeDigest = targetCR.ProposedScopeDigest
			g.GrantRev++
			g.Approvals = append([]store.GrantServiceApproval(nil), targetCR.Approvals...)
			for i := range g.Approvals {
				g.Approvals[i].ChangeRequestID = nil
			}
			targetCR.Status = store.GrantChangeRequestApplied
			targetCR.ResolvedAt = &now
			g.PendingChangeRequest = nil
			revBumped = true
		} else {
			g.ApprovalStatus = store.ExecutionGrantApproved
		}
	}
	retG := cloneGrantCopy(*g)
	return &retG, targetCR, revBumped, nil
}

// RevokeGrantServiceApproval checks service/app/team target membership + active team membership, revokes the Grant, and bumps grant_rev.
func (s *executionGrantTestStore) RevokeGrantServiceApproval(ctx context.Context, params store.RevokeGrantApprovalParams) (*store.ExecutionGrant, error) {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	g, ok := s.grants[params.GrantID]
	if !ok {
		return nil, store.ErrExecutionGrantNotFound
	}
	matched := make([]int, 0, len(g.Approvals))
	for i, a := range g.Approvals {
		if params.ServiceID != nil && a.ServiceID != nil && *a.ServiceID == *params.ServiceID {
			matched = append(matched, i)
		} else if params.AppFamilyID != nil && a.AppFamilyID != nil && *a.AppFamilyID == *params.AppFamilyID {
			matched = append(matched, i)
		} else if params.TeamID != nil && a.ApprovingTeamID == *params.TeamID {
			matched = append(matched, i)
		}
	}
	if len(matched) == 0 {
		// Mirror postgresStore B1: fail closed unless ResolveDependencies proves the target is an active dependency.
		if params.ResolveDependencies == nil {
			return nil, store.ErrGrantServiceApprovalNotFound
		}
		lockedCopy := cloneGrantCopy(*g)
		s.gmu.Unlock()
		resolvedServices, resolvedApps, depErr := params.ResolveDependencies(ctx, lockedCopy)
		s.gmu.Lock()
		if depErr != nil {
			return nil, depErr
		}
		inGrant := false
		if params.ServiceID != nil {
			for _, id := range resolvedServices {
				if id == *params.ServiceID {
					inGrant = true
					break
				}
			}
		} else if params.AppFamilyID != nil {
			for _, id := range resolvedApps {
				if id == *params.AppFamilyID {
					inGrant = true
					break
				}
			}
		} else if params.TeamID != nil {
			s.approvalTestStore.mu.Lock()
			for _, id := range resolvedServices {
				if owner := s.approvalTestStore.serviceOwners[id]; owner != nil && *owner == *params.TeamID {
					inGrant = true
					break
				}
			}
			for _, id := range resolvedApps {
				if owner, ok := s.approvalTestStore.appFamilies[id]; ok && owner.OwnerTeamID != nil && *owner.OwnerTeamID == *params.TeamID {
					inGrant = true
					break
				}
			}
			s.approvalTestStore.mu.Unlock()
		}
		if !inGrant {
			return nil, store.ErrGrantServiceApprovalNotFound
		}
		s.approvalTestStore.mu.Lock()
		var ownerTeamID *uuid.UUID
		if params.ServiceID != nil {
			ownerTeamID = s.approvalTestStore.serviceOwners[*params.ServiceID]
		} else if params.AppFamilyID != nil {
			if owner, exists := s.approvalTestStore.appFamilies[*params.AppFamilyID]; exists {
				ownerTeamID = owner.OwnerTeamID
			}
		} else if params.TeamID != nil {
			ownerTeamID = params.TeamID
		}
		isMember := ownerTeamID != nil && s.approvalTestStore.memberships[params.ActorSubjectID][*ownerTeamID]
		s.approvalTestStore.mu.Unlock()
		if ownerTeamID == nil {
			return nil, store.ErrGrantServiceApprovalNotFound
		}
		if !isMember {
			return nil, store.ErrExecutionGrantForbidden
		}
		now := time.Now().UTC()
		if params.ServiceID != nil || params.AppFamilyID != nil {
			g.Approvals = append(g.Approvals, store.GrantServiceApproval{
				ID:              uuid.New(),
				GrantID:         g.ID,
				ServiceID:       copyOptionalUUID(params.ServiceID),
				AppFamilyID:     copyOptionalUUID(params.AppFamilyID),
				ApprovingTeamID: *ownerTeamID,
				ScopeDigest:     g.ScopeDigest,
				Status:          store.GrantServiceApprovalRevoked,
				DecisionReason:  params.Reason,
				DecidedAt:       &now,
			})
		}
		g.ApprovalStatus = store.ExecutionGrantRevoked
		g.RevokedAt = &now
		g.GrantRev++
		ret := cloneGrantCopy(*g)
		return &ret, nil
	}
	now := time.Now().UTC()
	for _, idx := range matched {
		s.approvalTestStore.mu.Lock()
		isMember := s.approvalTestStore.memberships[params.ActorSubjectID][g.Approvals[idx].ApprovingTeamID]
		s.approvalTestStore.mu.Unlock()
		// Every targeted approval row must belong to an active team of the actor.
		if !isMember {
			return nil, store.ErrExecutionGrantForbidden
		}
		g.Approvals[idx].Status = store.GrantServiceApprovalRevoked
		g.Approvals[idx].DecisionReason = params.Reason
		g.Approvals[idx].DecidedAt = &now
	}
	g.ApprovalStatus = store.ExecutionGrantRevoked
	g.RevokedAt = &now
	g.GrantRev++
	ret := cloneGrantCopy(*g)
	return &ret, nil
}

// VerifyGrantDirectBinding validates a non-actor direct connection binding against the test store's mock connections.
func (s *executionGrantTestStore) VerifyGrantDirectBinding(
	_ context.Context,
	_ *uuid.UUID,
	_ map[string]uuid.UUID,
	binding store.ExecutionTokenBinding,
) (*store.ExecutionTokenBinding, error) {
	// Reject invalid or nil binding identifiers; concrete tests override or verify bucket membership via postgres/unit helpers.
	if binding.ServiceID == uuid.Nil || binding.AuthConnectionID == uuid.Nil {
		return nil, store.ErrExecutionTokenBindingInvalid
	}
	return nil, store.ErrExecutionTokenBindingInvalid
}

// ResolveActorFixedBindingsForTargets returns any test-seeded verified actor OAuth bindings (none by default for API-key test services).
func (s *executionGrantTestStore) ResolveActorFixedBindingsForTargets(
	_ context.Context,
	_ *uuid.UUID,
	_ map[string]uuid.UUID,
	_ []string,
	_ string,
) ([]store.ExecutionTokenBinding, error) {
	return nil, nil
}

// RevokeMintedJTI records a revoked minted JTI in memory.
func (s *executionGrantTestStore) RevokeMintedJTI(_ context.Context, jti, grantID uuid.UUID, parentTokenID, actorSubjectID *uuid.UUID, expiresAt time.Time) error {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	s.revokedJTIs[jti] = store.RevokedMintedToken{
		JTI:              jti,
		GrantID:          grantID,
		ParentTokenID:    parentTokenID,
		RevokedBySubject: actorSubjectID,
		RevokedAt:        time.Now().UTC(),
		ExpiresAt:        expiresAt,
	}
	return nil
}

// IsMintedJTIRevoked checks whether jti is in the in-memory denylist.
func (s *executionGrantTestStore) IsMintedJTIRevoked(_ context.Context, jti uuid.UUID) (bool, error) {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	row, ok := s.revokedJTIs[jti]
	return ok && time.Now().UTC().Before(row.ExpiresAt), nil
}

// LoadActiveRevokedJTIs returns all unexpired in-memory revoked JTIs.
func (s *executionGrantTestStore) LoadActiveRevokedJTIs(_ context.Context) ([]store.RevokedMintedToken, error) {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	out := make([]store.RevokedMintedToken, 0, len(s.revokedJTIs))
	for _, r := range s.revokedJTIs {
		out = append(out, r)
	}
	return out, nil
}

// applySpecToGrant copies ProposedGrantSpec fields, including optional owner_team and declarative OIDC bindings, onto a stored test Grant.
func applySpecToGrant(g *store.ExecutionGrant, spec store.ProposedGrantSpec, now time.Time) {
	if spec.UpdateOwnerTeam {
		g.OwnerTeamID = copyOptionalUUID(spec.OwnerTeamID)
	}
	g.DefaultBucketID = spec.DefaultBucketID
	g.ServiceBuckets = spec.ServiceBuckets
	g.WebhookBuckets = spec.WebhookBuckets
	g.AllowedOperations = append([]string(nil), spec.AllowedOperations...)
	g.VersionPins = spec.VersionPins
	g.AllowedEvents = append([]string(nil), spec.AllowedEvents...)
	g.AllowedTransports = append([]string(nil), spec.AllowedTransports...)
	g.BindingMode = spec.BindingMode
	g.ActorMode = spec.ActorMode
	g.DefaultTTLSec = spec.DefaultTTLSec
	g.MaxTTLSec = spec.MaxTTLSec
	g.CapTTLToSubjectExp = spec.CapTTLToSubjectExp
	g.AllowStaticTokens = spec.AllowStaticTokens
	g.AllowDeveloperMint = spec.AllowDeveloperMint
	g.CanDelegate = spec.CanDelegate
	g.MaxChildTTLSec = spec.MaxChildTTLSec
	g.RateLimitRPM = spec.RateLimitRPM
	g.ConcurrencyLimit = spec.ConcurrencyLimit
	if spec.ReplaceFixed {
		g.FixedBindings = append([]store.GrantFixedBinding(nil), spec.FixedBindings...)
	}
	// Declarative apply/promotion replaces OIDC bindings atomically when ReplaceOIDCBindings is set.
	if spec.ReplaceOIDCBindings {
		g.OIDCBindings = make([]store.GrantOIDCBinding, 0, len(spec.OIDCBindings))
		for _, b := range spec.OIDCBindings {
			bID := b.ID
			if bID == uuid.Nil {
				bID = uuid.New()
			}
			g.OIDCBindings = append(g.OIDCBindings, store.GrantOIDCBinding{
				ID:                    bID,
				GrantID:               g.ID,
				OIDCProviderID:        b.OIDCProviderID,
				Name:                  b.Name,
				ClaimRules:            append(json.RawMessage(nil), b.ClaimRules...),
				ActorProviderID:       b.ActorProviderID,
				ActorExpectedAudience: b.ActorExpectedAudience,
				ActorClaimRules:       append(json.RawMessage(nil), b.ActorClaimRules...),
				ActorEndUserRefClaim:  b.ActorEndUserRefClaim,
				MaxTTLOverrideSec:     b.MaxTTLOverrideSec,
				Enabled:               b.Enabled,
				CreatedBySubject:      b.CreatedBySubject,
				CreatedAt:             now,
				UpdatedAt:             now,
			})
		}
	}
}

// copyOptionalUUID safely clones a nullable UUID pointer to avoid aliasing shared test state.
func copyOptionalUUID(id *uuid.UUID) *uuid.UUID {
	// Return nil directly when no UUID is present.
	if id == nil {
		return nil
	}
	copied := *id
	return &copied
}

// cloneGrantCopy deep-copies slices on store.ExecutionGrant for race-safe test isolation.
func cloneGrantCopy(g store.ExecutionGrant) store.ExecutionGrant {
	g.AllowedOperations = append([]string(nil), g.AllowedOperations...)
	g.AllowedEvents = append([]string(nil), g.AllowedEvents...)
	g.AllowedTransports = append([]string(nil), g.AllowedTransports...)
	g.FixedBindings = append([]store.GrantFixedBinding(nil), g.FixedBindings...)
	g.OIDCBindings = append([]store.GrantOIDCBinding(nil), g.OIDCBindings...)
	g.Approvals = append([]store.GrantServiceApproval(nil), g.Approvals...)
	return g
}

// fakeOIDCIdP spins up a loopback RS256 OIDC Discovery + JWKS server and signs test assertions.
type fakeOIDCIdP struct {
	server *httptest.Server
	priv   *rsa.PrivateKey
	kid    string
}

// startFakeOIDCIdP creates a local RS256 OIDC issuer serving /.well-known/openid-configuration and /jwks.
func startFakeOIDCIdP(t *testing.T) *fakeOIDCIdP {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	idp := &fakeOIDCIdP{priv: priv, kid: "test-idp-kid-1"}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":   idp.server.URL,
			"jwks_uri": idp.server.URL + "/jwks",
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		nB64 := base64.RawURLEncoding.EncodeToString(priv.PublicKey.N.Bytes())
		eB64 := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(priv.PublicKey.E)).Bytes())
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{{
				"kty": "RSA",
				"use": "sig",
				"alg": "RS256",
				"kid": idp.kid,
				"n":   nB64,
				"e":   eB64,
			}},
		})
	})
	idp.server = httptest.NewServer(mux)
	t.Cleanup(idp.server.Close)
	return idp
}

// signJWT signs an RS256 compact JWS with the fake IdP's private key.
func (f *fakeOIDCIdP) signJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	hdrRaw, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": f.kid})
	payRaw, _ := json.Marshal(claims)
	input := base64.RawURLEncoding.EncodeToString(hdrRaw) + "." + base64.RawURLEncoding.EncodeToString(payRaw)
	digest := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, f.priv, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("rsa.SignPKCS1v15: %v", err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// makeControlActorWithBuckets creates an authenticated test actor with optional workspace permissions and explicit bucket grants.
func makeControlActorWithBuckets(accountID, workspaceID, subjectID uuid.UUID, bucketGrants []accesscontrol.Grant, perms ...accesscontrol.Permission) accesscontrol.Actor {
	grants := make([]accesscontrol.Grant, 0, len(perms)+len(bucketGrants))
	for _, p := range perms {
		grants = append(grants, accesscontrol.Grant{
			Permission: p,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID},
		})
	}
	grants = append(grants, bucketGrants...)
	snap, _ := accesscontrol.NewAuthorizationSnapshot(1, grants...)
	return accesscontrol.Actor{
		Kind:          accesscontrol.SubjectUser,
		SubjectID:     subjectID,
		AccountID:     accountID,
		WorkspaceID:   workspaceID,
		DisplayName:   "test-user",
		Authorization: snap,
	}
}

// makeControlActor creates an authenticated test actor with optional workspace permissions.
func makeControlActor(accountID, workspaceID, subjectID uuid.UUID, perms ...accesscontrol.Permission) accesscontrol.Actor {
	return makeControlActorWithBuckets(accountID, workspaceID, subjectID, nil, perms...)
}

// doJSONRequest executes one HTTP request against router with an optional control actor and JSON body.
func doJSONRequest(t *testing.T, r http.Handler, method, path string, actor *accesscontrol.Actor, body any, bearer string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if actor != nil {
		req = req.WithContext(accesscontrol.ContextWithActor(req.Context(), *actor))
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// TestExecutionGrantsOIDCExchangeTeamApprovalsAndInstantKill exercises the entire M1–M4 lifecycle end-to-end:
// public JWKS/OIDC discovery, locked-service team approval, staged widening on OIDC binding add,
// RFC 8693 + JSON token exchange, actor_token cryptographic isolation, depth-1 minted JWT delegation + depth-2 block,
// self-revoke, developer mint, and synchronous instant-kill on owning-team approval revocation across MCP & SSE!
func TestExecutionGrantsOIDCExchangeTeamApprovalsAndInstantKill(t *testing.T) {
	t.Setenv("FUSED_ALLOW_LOOPBACK_OIDC", "true")
	const engineOrigin = "https://engine.acme.internal"

	accountID := uuid.New()
	workspaceID := uuid.New()
	bucket := store.Bucket{ID: uuid.New(), Name: "prod-billing"}
	testStore := newExecutionGrantTestStore(bucket)

	billingTeamID := uuid.New()
	devTeamID := uuid.New()
	testStore.seedTeam(store.Team{ID: billingTeamID, Name: "Billing", Slug: "billing", Status: store.TeamStatusActive})
	testStore.seedTeam(store.Team{ID: devTeamID, Name: "Checkout Devs", Slug: "checkout-devs", Status: store.TeamStatusActive})

	billingSvcID := uuid.New()
	testStore.seedService(billingSvcID, "acme-billing", &billingTeamID)

	adminSubjectID := uuid.New()
	approverSubjectID := uuid.New()
	devSubjectID := uuid.New()
	testStore.seedMembership(approverSubjectID, billingTeamID)
	testStore.seedMembership(devSubjectID, devTeamID)

	bucketUseGrant := []accesscontrol.Grant{{
		Permission: accesscontrol.PermissionBucketUse,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucket.ID},
	}}
	adminActor := makeControlActorWithBuckets(accountID, workspaceID, adminSubjectID, bucketUseGrant, accesscontrol.PermissionTokenManage, accesscontrol.PermissionTokenRead, accesscontrol.PermissionAccessManage, accesscontrol.PermissionAccessRead)
	approverActor := makeControlActor(accountID, workspaceID, approverSubjectID)
	devActor := makeControlActorWithBuckets(accountID, workspaceID, devSubjectID, bucketUseGrant)
	bootstrapActor := accesscontrol.Actor{Kind: accesscontrol.SubjectBootstrap, AccountID: accountID, WorkspaceID: workspaceID}

	// Set up Engine Ed25519 signing key ring, validator, MCP handler, SSE hub, and fanout invalidator.
	genKey, err := oidcverify.GenerateEd25519SigningKey()
	if err != nil {
		t.Fatalf("GenerateEd25519SigningKey: %v", err)
	}
	keyRing := auth.NewStaticSigningKeyRing(
		genKey.KID,
		genKey.PrivateKey,
		map[string]ed25519.PublicKey{genKey.KID: genKey.PublicKey},
		[]json.RawMessage{genKey.PublicKeyJWK},
	)
	jwksCache := oidcverify.NewJWKSCache(oidcverify.JWKSCacheOptions{})
	opaqueValidator := auth.NewExecutionTokenValidator(testStore.ExecutionTokens())

	mcpHandler := sandbox.NewTokenMCPHandler(opaqueValidator, nil)
	sseHub := NewEventStreamHub()
	sseHandler := &EventStreamHandler{hub: sseHub}
	fanout := apptokeninvalidation.NewFanoutInvalidator(opaqueValidator, mcpHandler, sseHandler)
	broadcaster := apptokeninvalidation.NewExecutionGrantBroadcaster(fanout, nil)

	router := chi.NewRouter()
	router.Use(EnginePublicURLMiddleware(engineOrigin))
	MountPublicDiscoveryJWKSRoutes(router, keyRing)
	router.Get("/.well-known/oauth-authorization-server", oauthMetadataHandler(engineOrigin))
	MountOIDCProviderControlRoutes(router, OIDCProviderControlDeps{Store: testStore, JWKSCache: jwksCache, PublicURL: engineOrigin})
	MountExecutionGrantControlRoutes(router, ExecutionGrantControlDeps{Store: testStore, KeyRing: keyRing, Broadcaster: broadcaster, PublicURL: engineOrigin})
	MountTokenExchangeRoutes(router, TokenExchangeDeps{
		Store:       testStore,
		KeyRing:     keyRing,
		Validator:   opaqueValidator,
		Invalidator: fanout,
		JWKSCache:   jwksCache,
		PublicURL:   engineOrigin,
	})
	MountExecutionTokenRuntimeRoutesWithSigner(router, testStore, opaqueValidator, keyRing, engineOrigin)

	// 1. Public discovery advertises JWKS and RFC 8693 token_exchange_endpoint.
	jwksRec := doJSONRequest(t, router, http.MethodGet, "/.well-known/jwks.json", nil, nil, "")
	if jwksRec.Code != http.StatusOK || !strings.Contains(jwksRec.Body.String(), genKey.KID) {
		t.Fatalf("GET /.well-known/jwks.json = %d %s", jwksRec.Code, jwksRec.Body.String())
	}
	metaRec := doJSONRequest(t, router, http.MethodGet, "/.well-known/oauth-authorization-server", nil, nil, "")
	if metaRec.Code != http.StatusOK || !strings.Contains(metaRec.Body.String(), "token_exchange_endpoint") || !strings.Contains(metaRec.Body.String(), rfc8693GrantType) {
		t.Fatalf("GET /.well-known/oauth-authorization-server = %d %s", metaRec.Code, metaRec.Body.String())
	}

	// 2. Register workload IdP (auto-discovering jwks_uri) + actor IdP; reject HS256 & Entra /common fail-closed!
	workloadIdP := startFakeOIDCIdP(t)
	actorIdP := startFakeOIDCIdP(t)

	badAlgRec := doJSONRequest(t, router, http.MethodPost, "/v1/oidc-providers", &adminActor, map[string]any{
		"name": "bad-hmac", "issuer": workloadIdP.server.URL, "allowed_algs": []string{"HS256"},
	}, "")
	if badAlgRec.Code != http.StatusBadRequest {
		t.Fatalf("HS256 provider status = %d, want 400", badAlgRec.Code)
	}
	badEntraRec := doJSONRequest(t, router, http.MethodPost, "/v1/oidc-providers", &adminActor, map[string]any{
		"name": "bad-entra", "issuer": "https://login.microsoftonline.com/common/v2.0", "jwks_uri": "https://login.microsoftonline.com/common/discovery/v2.0/keys",
	}, "")
	if badEntraRec.Code != http.StatusBadRequest {
		t.Fatalf("Entra /common provider status = %d, want 400", badEntraRec.Code)
	}

	wpRec := doJSONRequest(t, router, http.MethodPost, "/v1/oidc-providers", &adminActor, map[string]any{
		"name": "k8s-prod", "issuer": workloadIdP.server.URL, "usage": "workload",
	}, "")
	if wpRec.Code != http.StatusCreated {
		t.Fatalf("create workload OIDC provider = %d %s", wpRec.Code, wpRec.Body.String())
	}
	apRec := doJSONRequest(t, router, http.MethodPost, "/v1/oidc-providers", &adminActor, map[string]any{
		"name": "end-users", "issuer": actorIdP.server.URL, "usage": "actor",
	}, "")
	if apRec.Code != http.StatusCreated {
		t.Fatalf("create actor OIDC provider = %d %s", apRec.Code, apRec.Body.String())
	}

	// 3. Create Execution Grant targeting team-locked acme-billing -> starts pending_approval!
	createGrantRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants", &adminActor, map[string]any{
		"name":                 "checkout-agent",
		"owner_team_id":        "checkout-devs",
		"default_bucket":       "prod-billing",
		"allow":                []string{"acme-billing:getInvoice", "acme-billing:refundInvoice"},
		"transports":           []string{"runtime", "mcp", "webhooks"},
		"actor_mode":           "optional",
		"can_delegate":         true,
		"allow_developer_mint": true,
		"default_ttl_sec":      300,
		"max_ttl_sec":          900,
	}, "")
	if createGrantRec.Code != http.StatusCreated {
		t.Fatalf("create Grant = %d %s", createGrantRec.Code, createGrantRec.Body.String())
	}
	var createGrantResp struct {
		Grant store.ExecutionGrant `json:"grant"`
	}
	_ = json.Unmarshal(createGrantRec.Body.Bytes(), &createGrantResp)
	grant := createGrantResp.Grant
	if grant.ApprovalStatus != store.ExecutionGrantPendingApproval {
		t.Fatalf("initial locked Grant approval_status = %q, want pending_approval", grant.ApprovalStatus)
	}

	// Confused-deputy OIDC binding (only exists, no strong identity pin) MUST be rejected 400!
	badBindRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/checkout-agent/oidc-bindings", &adminActor, map[string]any{
		"name":             "too-broad",
		"oidc_provider_id": "k8s-prod",
		"claim_rules":      []map[string]any{{"claim": "sub", "op": "exists"}},
	}, "")
	if badBindRec.Code != http.StatusBadRequest {
		t.Fatalf("confused-deputy binding status = %d, want 400 (%s)", badBindRec.Code, badBindRec.Body.String())
	}

	// Attach valid K8s projected SA binding while Grant is still pending_approval.
	bindRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/checkout-agent/oidc-bindings", &adminActor, map[string]any{
		"name":              "prod-checkout-sa",
		"oidc_provider_id":  "k8s-prod",
		"actor_provider_id": "end-users",
		"claim_rules": []map[string]any{
			{"path": []string{"kubernetes.io", "namespace"}, "op": "eq", "value": "payments"},
			{"path": []string{"kubernetes.io", "serviceaccount", "name"}, "op": "eq", "value": "checkout-worker"},
		},
	}, "")
	if bindRec.Code != http.StatusCreated {
		t.Fatalf("add OIDC binding to pending Grant = %d %s", bindRec.Code, bindRec.Body.String())
	}

	// Non-member and bootstrap admin MUST fail 403 trying to approve acme-billing; owning team member approves -> approved!
	if rec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/checkout-agent/approvals/acme-billing/approve", &adminActor, nil, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("non-member approve = %d, want 403", rec.Code)
	}
	if rec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/checkout-agent/approvals/acme-billing/approve", &bootstrapActor, nil, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("bootstrap approve = %d, want 403", rec.Code)
	}
	approveRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/checkout-agent/approvals/acme-billing/approve", &approverActor, map[string]any{"reason": "reviewed"}, "")
	if approveRec.Code != http.StatusOK {
		t.Fatalf("owning team approve = %d %s", approveRec.Code, approveRec.Body.String())
	}

	// 4. Adding ANOTHER OIDC binding on an ALREADY-APPROVED locked-service Grant MUST stage 202 Accepted!
	stagedBindRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/checkout-agent/oidc-bindings", &adminActor, map[string]any{
		"name":             "second-sa",
		"oidc_provider_id": "k8s-prod",
		"claim_rules": []map[string]any{
			{"path": []string{"kubernetes.io", "namespace"}, "op": "eq", "value": "payments"},
			{"path": []string{"kubernetes.io", "serviceaccount", "name"}, "op": "eq", "value": "canary-worker"},
		},
	}, "")
	if stagedBindRec.Code != http.StatusAccepted {
		t.Fatalf("adding OIDC binding to approved locked Grant = %d, want 202 (%s)", stagedBindRec.Code, stagedBindRec.Body.String())
	}
	// Approve staged widening -> promotes atomically and bumps grant_rev!
	promoteRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/checkout-agent/approvals/acme-billing/approve", &approverActor, nil, "")
	if promoteRec.Code != http.StatusOK {
		t.Fatalf("promote staged OIDC binding = %d %s", promoteRec.Code, promoteRec.Body.String())
	}

	// 5. RFC 8693 Form Exchange (Mode A) + JSON Exchange (Mode B) + narrowing & actor_token isolation!
	now := time.Now().UTC()
	workloadJWT := workloadIdP.signJWT(t, map[string]any{
		"iss": workloadIdP.server.URL,
		"aud": engineOrigin,
		"sub": "system:serviceaccount:payments:checkout-worker",
		"iat": now.Unix(),
		"exp": now.Add(30 * time.Minute).Unix(),
		"kubernetes.io": map[string]any{
			"namespace":      "payments",
			"serviceaccount": map[string]any{"name": "checkout-worker"},
		},
	})

	form := url.Values{
		"grant_type":           {rfc8693GrantType},
		"resource":             {"fused:grant:checkout-agent"},
		"subject_token":        {workloadJWT},
		"subject_token_type":   {rfc8693TokenTypeJWT},
		"requested_token_type": {issuedExecutionTokenType},
		"scope":                {"op:acme-billing:getInvoice transport:runtime"},
	}
	formReq := httptest.NewRequest(http.MethodPost, "/v1/tokens/exchange", strings.NewReader(form.Encode()))
	formReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	formRec := httptest.NewRecorder()
	router.ServeHTTP(formRec, formReq)
	if formRec.Code != http.StatusOK || formRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("RFC 8693 form exchange = %d cc=%q body=%s", formRec.Code, formRec.Header().Get("Cache-Control"), formRec.Body.String())
	}
	var formResp TokenExchangeResponse
	_ = json.Unmarshal(formRec.Body.Bytes(), &formResp)
	if !strings.HasPrefix(formResp.AccessToken, "fused-tok-") {
		t.Fatalf("expected opaque fused-tok- credential from RFC 8693 exchange, got %q", formResp.AccessToken)
	}
	formID, err := opaqueValidator.ValidateExecutionToken(context.Background(), formResp.AccessToken)
	if err != nil || !formID.AllowsOperation("acme-billing:getInvoice") || formID.AllowsOperation("acme-billing:refundInvoice") {
		t.Fatalf("RFC 8693 exchanged token validation failed: err=%v ops=%v", err, formID.AllowedOperations)
	}

	// Mode B JSON exchange rejecting widening allow -> 403 narrowing_violation!
	widenRec := doJSONRequest(t, router, http.MethodPost, "/v1/tokens/exchange", nil, map[string]any{
		"grant":         "checkout-agent",
		"subject_token": workloadJWT,
		"allow":         []string{"acme-billing:deleteCustomer"},
	}, "")
	if widenRec.Code != http.StatusForbidden {
		t.Fatalf("widening JSON exchange = %d, want 403 (%s)", widenRec.Code, widenRec.Body.String())
	}

	// Actor token verification: Alice vs Bob produce distinct VerifiedActorFingerprint & distinct computeRuntimeScopeFingerprint!
	aliceActorJWT := actorIdP.signJWT(t, map[string]any{
		"iss": actorIdP.server.URL, "aud": engineOrigin, "sub": "user_alice",
		"iat": now.Unix(), "exp": now.Add(15 * time.Minute).Unix(),
	})
	bobActorJWT := actorIdP.signJWT(t, map[string]any{
		"iss": actorIdP.server.URL, "aud": engineOrigin, "sub": "user_bob",
		"iat": now.Unix(), "exp": now.Add(15 * time.Minute).Unix(),
	})

	// Self-asserted end_user_ref with actor_token MUST fail 403 actor_binding_mismatch!
	forgedRec := doJSONRequest(t, router, http.MethodPost, "/v1/tokens/exchange", nil, map[string]any{
		"grant":         "checkout-agent",
		"subject_token": workloadJWT,
		"actor_token":   aliceActorJWT,
		"bindings":      []map[string]any{{"service": "acme-billing", "end_user_ref": "user_bob"}},
	}, "")
	if forgedRec.Code != http.StatusForbidden {
		t.Fatalf("forged end_user_ref with actor_token = %d, want 403 (%s)", forgedRec.Code, forgedRec.Body.String())
	}

	aliceExRec := doJSONRequest(t, router, http.MethodPost, "/v1/tokens/exchange", nil, map[string]any{
		"grant": "checkout-agent", "subject_token": workloadJWT, "actor_token": aliceActorJWT,
	}, "")
	bobExRec := doJSONRequest(t, router, http.MethodPost, "/v1/tokens/exchange", nil, map[string]any{
		"grant": "checkout-agent", "subject_token": workloadJWT, "actor_token": bobActorJWT,
	}, "")
	if aliceExRec.Code != http.StatusOK || bobExRec.Code != http.StatusOK {
		t.Fatalf("actor exchanges failed: alice=%d bob=%d", aliceExRec.Code, bobExRec.Code)
	}
	var aliceResp, bobResp TokenExchangeResponse
	_ = json.Unmarshal(aliceExRec.Body.Bytes(), &aliceResp)
	_ = json.Unmarshal(bobExRec.Body.Bytes(), &bobResp)
	aliceID, err := opaqueValidator.ValidateExecutionToken(context.Background(), aliceResp.AccessToken)
	if err != nil {
		t.Fatalf("validate Alice token: %v", err)
	}
	bobID, err := opaqueValidator.ValidateExecutionToken(context.Background(), bobResp.AccessToken)
	if err != nil {
		t.Fatalf("validate Bob token: %v", err)
	}
	if aliceID.VerifiedActorFingerprint == "" || aliceID.VerifiedActorFingerprint == bobID.VerifiedActorFingerprint {
		t.Fatalf("expected distinct non-empty actor fingerprints: alice=%q bob=%q", aliceID.VerifiedActorFingerprint, bobID.VerifiedActorFingerprint)
	}
	aliceFP, _ := computeRuntimeScopeFingerprint(aliceID, sandbox.FlatCatalogKindService, "acme-billing", billingSvcID)
	bobFP, _ := computeRuntimeScopeFingerprint(bobID, sandbox.FlatCatalogKindService, "acme-billing", billingSvcID)
	if aliceFP == bobFP {
		t.Fatal("Alice and Bob actor_tokens collided on runtime scope_fingerprint")
	}

	// 6. Depth-1 opaque substitution via POST /v1/tokens/substitute + depth-2 blocked (403)!
	subRec := doJSONRequest(t, router, http.MethodPost, "/v1/tokens/substitute", nil, map[string]any{
		"name":       "sub-agent",
		"allow":      []string{"acme-billing:getInvoice"},
		"transports": []string{"runtime"},
		"expires_in": 120,
	}, aliceResp.AccessToken)
	if subRec.Code != http.StatusCreated {
		t.Fatalf("depth-1 substitute = %d %s", subRec.Code, subRec.Body.String())
	}
	var subResp ExecutionTokenResponse
	_ = json.Unmarshal(subRec.Body.Bytes(), &subResp)
	if !strings.HasPrefix(subResp.Token, "fused-sub-") {
		t.Fatalf("expected depth-1 opaque fused-sub- token from minted parent, got %q", subResp.Token)
	}
	// Presenting depth-1 substitute token to /v1/tokens/substitute MUST fail 403!
	depth2Rec := doJSONRequest(t, router, http.MethodPost, "/v1/tokens/substitute", nil, map[string]any{
		"name": "grandchild", "allow": []string{"acme-billing:getInvoice"},
	}, subResp.Token)
	if depth2Rec.Code != http.StatusForbidden {
		t.Fatalf("depth-2 substitute = %d, want 403", depth2Rec.Code)
	}

	// 7. Graceful workload self-revoke via POST /v1/tokens/revoke kills the token immediately!
	selfRevokeRec := doJSONRequest(t, router, http.MethodPost, "/v1/tokens/revoke", nil, nil, bobResp.AccessToken)
	if selfRevokeRec.Code != http.StatusOK {
		t.Fatalf("POST /v1/tokens/revoke = %d %s", selfRevokeRec.Code, selfRevokeRec.Body.String())
	}
	if _, err := opaqueValidator.ValidateExecutionToken(context.Background(), bobResp.AccessToken); !errors.Is(err, auth.ErrExecutionTokenUnauthorized) {
		t.Fatalf("self-revoked token unexpectedly succeeded: %v", err)
	}

	// 8. Local developer mint (POST /v1/grants/{id}/mint) mints a regular opaque fused-tok-... for owner_team_id member!
	devMintRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/checkout-agent/mint", &devActor, map[string]any{
		"allow":      []string{"acme-billing:getInvoice"},
		"expires_in": 180,
	}, "")
	if devMintRec.Code != http.StatusOK || devMintRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("developer mint = %d cc=%q body=%s", devMintRec.Code, devMintRec.Header().Get("Cache-Control"), devMintRec.Body.String())
	}
	var devMintResp TokenExchangeResponse
	_ = json.Unmarshal(devMintRec.Body.Bytes(), &devMintResp)
	if !strings.HasPrefix(devMintResp.AccessToken, "fused-tok-") {
		t.Fatalf("expected opaque fused-tok- credential from developer mint, got %q", devMintResp.AccessToken)
	}

	// 9. Register a live SSE stream under Alice's token, then tighten & withdraw owning-team approval -> SYNCHRONOUS INSTANT KILL!
	_, sseCtx, unregisterSSE := sseHub.RegisterWithGrant(context.Background(), aliceID.TokenID, aliceID.ParentTokenID, aliceID.GrantID)
	defer unregisterSSE()

	// Also test pure tightening PUT /v1/grants/checkout-agent applies immediately (200 OK) without staging!
	tightenRec := doJSONRequest(t, router, http.MethodPut, "/v1/grants/checkout-agent", &adminActor, map[string]any{
		"allow":      []string{"acme-billing:getInvoice"},
		"actor_mode": "required",
	}, "")
	if tightenRec.Code != http.StatusOK {
		t.Fatalf("pure tightening PUT /v1/grants = %d %s", tightenRec.Code, tightenRec.Body.String())
	}
	// Pure tightening bumped grant_rev AND synchronously killed the old SSE stream & old token!
	if sseCtx.Err() == nil {
		t.Fatal("expected pure Grant tightening to synchronously cancel live SSE stream on older grant_rev")
	}
	if _, err := opaqueValidator.ValidateExecutionToken(context.Background(), aliceResp.AccessToken); !errors.Is(err, auth.ErrExecutionTokenUnauthorized) {
		t.Fatal("expected old-rev Alice token to fail immediately after Grant tightening")
	}

	// Now actor_mode is 'required': exchange omitting actor_token MUST return 400 actor_token_required!
	missingActorRec := doJSONRequest(t, router, http.MethodPost, "/v1/tokens/exchange", nil, map[string]any{
		"grant": "checkout-agent", "subject_token": workloadJWT,
	}, "")
	if missingActorRec.Code != http.StatusBadRequest {
		t.Fatalf("exchange omitting actor_token under actor_mode=required = %d, want 400 (%s)", missingActorRec.Code, missingActorRec.Body.String())
	}

	// Mint a fresh token at the tightened rev with actor_token, open a fresh SSE stream, and trigger team approval REVOKE -> INSTANT KILL!
	freshExRec := doJSONRequest(t, router, http.MethodPost, "/v1/tokens/exchange", nil, map[string]any{
		"grant": "checkout-agent", "subject_token": workloadJWT, "actor_token": aliceActorJWT,
	}, "")
	if freshExRec.Code != http.StatusOK {
		t.Fatalf("fresh exchange after tightening = %d %s", freshExRec.Code, freshExRec.Body.String())
	}
	var freshResp TokenExchangeResponse
	_ = json.Unmarshal(freshExRec.Body.Bytes(), &freshResp)
	freshID, err := opaqueValidator.ValidateExecutionToken(context.Background(), freshResp.AccessToken)
	if err != nil {
		t.Fatalf("validate fresh token: %v", err)
	}
	_, liveSSE2, unregisterSSE2 := sseHub.RegisterWithGrant(context.Background(), freshID.TokenID, freshID.ParentTokenID, freshID.GrantID)
	defer unregisterSSE2()

	teamRevokeRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/checkout-agent/approvals/acme-billing/revoke", &approverActor, map[string]any{
		"reason": "emergency security cut-off",
	}, "")
	if teamRevokeRec.Code != http.StatusOK {
		t.Fatalf("team approval revoke = %d %s", teamRevokeRec.Code, teamRevokeRec.Body.String())
	}
	// BEFORE returning 200, team approval revocation MUST have killed live SSE streams AND invalidated the token!
	if liveSSE2.Err() == nil {
		t.Fatal("expected team approval revocation to synchronously cancel live SSE stream before HTTP 200")
	}
	if _, err := opaqueValidator.ValidateExecutionToken(context.Background(), freshResp.AccessToken); !errors.Is(err, auth.ErrExecutionTokenUnauthorized) {
		t.Fatal("expected fresh minted JWT to be rejected immediately after team approval revocation")
	}
}

// recordingOIDCPublisher captures cross-replica OIDC provider JWKS invalidation broadcasts in tests.
type recordingOIDCPublisher struct {
	published []uuid.UUID
}

// Publish appends providerID to the recorded invalidation list.
func (r *recordingOIDCPublisher) Publish(_ context.Context, providerID uuid.UUID) error {
	r.published = append(r.published, providerID)
	return nil
}

// TestExecutionGrantsSecurityAuditRegressions verifies every security audit finding end-to-end:
// B1 (cross-team unrelated Grant revoke denied 404), B2 Vector A (auth_connection_id rejected with actor_token and
// actor-bound minted substitutes), B3 (bucket RBAC denied on Grant PUT, oidc-bindings, and mint),
// B4 (locked-Grant OIDC provider trust-root mutation blocked 409, issuer change revalidates bindings, peer JWKS publish),
// B5a (unlocked Capability App version pin sealed), B6 (pin/fixed-binding stripping rejected as widening),
// M1 (owner drift aborts approval 409), M4 (bucket override on minted substitute returns 400),
// and Minor (approving a rejected Grant returns 409).
func TestExecutionGrantsSecurityAuditRegressions(t *testing.T) {
	t.Setenv("FUSED_ALLOW_LOOPBACK_OIDC", "true")
	const engineOrigin = "https://engine.acme.internal"

	accountID := uuid.New()
	workspaceID := uuid.New()
	bucketA := store.Bucket{ID: uuid.New(), Name: "bucket-a"}
	testStore := newExecutionGrantTestStore(bucketA)

	teamA := uuid.New()
	teamB := uuid.New()
	testStore.seedTeam(store.Team{ID: teamA, Name: "Team A", Slug: "team-a", Status: store.TeamStatusActive})
	testStore.seedTeam(store.Team{ID: teamB, Name: "Team B", Slug: "team-b", Status: store.TeamStatusActive})

	svcA := uuid.New()
	svcB := uuid.New()
	svcOpen := uuid.New()
	testStore.seedService(svcA, "svc-a", &teamA)
	testStore.seedService(svcB, "svc-b", &teamB)
	testStore.seedService(svcOpen, "svc-open", nil)

	// Seed an UNLOCKED Capability App targeting svc-open to verify B5a pins its version even with zero locked services.
	openAppID := uuid.New()
	testStore.capabilityApps = append(testStore.capabilityApps, sandbox.CapabilityAppSnapshot{
		AppFamilyID: uuid.New(),
		Slug:        "open-cap-app",
		Versions: []sandbox.CapabilityAppVersionSnapshot{{
			AppID:   openAppID,
			Version: "1.4.2",
			Status:  store.AppStatusActive,
			Bundle: &store.UnifiedAppBundle{
				AppID: openAppID,
				Manifest: json.RawMessage(`{
					"schemaVersion": 1,
					"kind": "capability_app",
					"app": {"name": "open-cap-app", "version": "1.4.2"},
					"entries": {
						"run": {
							"idempotency": "on",
							"inputSchema": {"type": "object"},
							"outputSchema": {"type": "object"},
							"operations": ["svc-open:read"]
						}
					}
				}`),
			},
		}},
	})

	adminID := uuid.New()
	memberA := uuid.New()
	memberB := uuid.New()
	noBucketAdminID := uuid.New()
	testStore.seedMembership(memberA, teamA)
	testStore.seedMembership(memberB, teamB)

	bucketAGrant := []accesscontrol.Grant{{
		Permission: accesscontrol.PermissionBucketUse,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucketA.ID},
	}}
	adminActor := makeControlActorWithBuckets(accountID, workspaceID, adminID, bucketAGrant,
		accesscontrol.PermissionTokenManage, accesscontrol.PermissionTokenRead,
		accesscontrol.PermissionAccessManage, accesscontrol.PermissionAccessRead)
	// Actor holds token.manage + access.manage but deliberately lacks bucket.use on bucketA (B3).
	noBucketAdmin := makeControlActor(accountID, workspaceID, noBucketAdminID,
		accesscontrol.PermissionTokenManage, accesscontrol.PermissionTokenRead)
	actorTeamA := makeControlActor(accountID, workspaceID, memberA)
	actorTeamB := makeControlActor(accountID, workspaceID, memberB)

	genKey, err := oidcverify.GenerateEd25519SigningKey()
	if err != nil {
		t.Fatalf("GenerateEd25519SigningKey: %v", err)
	}
	keyRing := auth.NewStaticSigningKeyRing(genKey.KID, genKey.PrivateKey, map[string]ed25519.PublicKey{genKey.KID: genKey.PublicKey}, []json.RawMessage{genKey.PublicKeyJWK})
	jwksCache := oidcverify.NewJWKSCache(oidcverify.JWKSCacheOptions{})
	opaqueValidator := auth.NewExecutionTokenValidator(testStore.ExecutionTokens())
	broadcaster := apptokeninvalidation.NewExecutionGrantBroadcaster(apptokeninvalidation.NewFanoutInvalidator(opaqueValidator), nil)
	oidcPub := &recordingOIDCPublisher{}

	router := chi.NewRouter()
	MountOIDCProviderControlRoutes(router, OIDCProviderControlDeps{Store: testStore, JWKSCache: jwksCache, Publisher: oidcPub, PublicURL: engineOrigin})
	MountExecutionGrantControlRoutes(router, ExecutionGrantControlDeps{Store: testStore, KeyRing: keyRing, Broadcaster: broadcaster, PublicURL: engineOrigin})
	MountTokenExchangeRoutes(router, TokenExchangeDeps{Store: testStore, KeyRing: keyRing, Validator: opaqueValidator, Invalidator: opaqueValidator, JWKSCache: jwksCache, PublicURL: engineOrigin})
	MountExecutionTokenRuntimeRoutesWithSigner(router, testStore, opaqueValidator, keyRing, engineOrigin)

	workloadIdP := startFakeOIDCIdP(t)
	actorIdP := startFakeOIDCIdP(t)
	provRec := doJSONRequest(t, router, http.MethodPost, "/v1/oidc-providers", &adminActor, map[string]any{
		"name": "wl-idp", "issuer": workloadIdP.server.URL, "jwks_uri": workloadIdP.server.URL + "/jwks", "usage": "workload",
	}, "")
	if provRec.Code != http.StatusCreated {
		t.Fatalf("create workload provider = %d %s", provRec.Code, provRec.Body.String())
	}
	var provCreated struct {
		Provider store.OIDCProvider `json:"provider"`
	}
	_ = json.Unmarshal(provRec.Body.Bytes(), &provCreated)

	actorProvRec := doJSONRequest(t, router, http.MethodPost, "/v1/oidc-providers", &adminActor, map[string]any{
		"name": "act-idp", "issuer": actorIdP.server.URL, "jwks_uri": actorIdP.server.URL + "/jwks", "usage": "actor",
	}, "")
	if actorProvRec.Code != http.StatusCreated {
		t.Fatalf("create actor provider = %d %s", actorProvRec.Code, actorProvRec.Body.String())
	}

	// B5a: Grant referencing an UNLOCKED Capability App still seals its exact release version pin!
	openAppGrantRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants", &adminActor, map[string]any{
		"name":              "open-app-grant",
		"default_bucket_id": bucketA.ID.String(),
		"allow":             []string{"open-cap-app:run"},
	}, "")
	if openAppGrantRec.Code != http.StatusCreated {
		t.Fatalf("create open-app-grant = %d %s", openAppGrantRec.Code, openAppGrantRec.Body.String())
	}
	var openAppGrantResp struct {
		Grant store.ExecutionGrant `json:"grant"`
	}
	_ = json.Unmarshal(openAppGrantRec.Body.Bytes(), &openAppGrantResp)
	if openAppGrantResp.Grant.VersionPins["open-cap-app"] != "1.4.2" {
		t.Fatalf("B5a failed: expected open-cap-app pinned to 1.4.2, got %v", openAppGrantResp.Grant.VersionPins)
	}

	// Create Grant touching locked svc-a (Team A) with actor_mode=optional, can_delegate=true, allow_developer_mint=true.
	grantARec := doJSONRequest(t, router, http.MethodPost, "/v1/grants", &adminActor, map[string]any{
		"name":                 "grant-a",
		"default_bucket_id":    bucketA.ID.String(),
		"allow":                []string{"svc-a:read", "svc-a:write"},
		"actor_mode":           "optional",
		"can_delegate":         true,
		"allow_developer_mint": true,
	}, "")
	if grantARec.Code != http.StatusCreated {
		t.Fatalf("create grant-a = %d %s", grantARec.Code, grantARec.Body.String())
	}
	// Approve grant-a as Team A.
	if rec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/grant-a/approvals/svc-a/approve", &actorTeamA, nil, ""); rec.Code != http.StatusOK {
		t.Fatalf("approve grant-a = %d %s", rec.Code, rec.Body.String())
	}

	// B1: Team B owning UNRELATED svc-b MUST get 404 (not revoke grant-a!).
	crossRevokeRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/grant-a/approvals/svc-b/revoke", &actorTeamB, map[string]any{
		"reason": "unauthorized cross-team attempt",
	}, "")
	if crossRevokeRec.Code != http.StatusNotFound {
		t.Fatalf("B1 failed: cross-team unrelated service revoke = %d, want 404 (%s)", crossRevokeRec.Code, crossRevokeRec.Body.String())
	}
	// Verify grant-a is still approved and untouched.
	checkGrantA, _ := testStore.GetExecutionGrant(context.Background(), "grant-a")
	if checkGrantA.ApprovalStatus != store.ExecutionGrantApproved {
		t.Fatalf("B1 failed: grant-a approval_status mutated to %q", checkGrantA.ApprovalStatus)
	}

	// B3: Caller with token.manage but WITHOUT bucket.use on bucketA MUST be denied 403 on PUT, oidc-bindings, and mint!
	if rec := doJSONRequest(t, router, http.MethodPut, "/v1/grants/grant-a", &noBucketAdmin, map[string]any{
		"allow": []string{"svc-a:read"},
	}, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("B3 failed: PUT /v1/grants without bucket.use = %d, want 403 (%s)", rec.Code, rec.Body.String())
	}
	if rec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/grant-a/oidc-bindings", &noBucketAdmin, map[string]any{
		"name": "unauth-bind", "oidc_provider_id": "wl-idp",
		"claim_rules": []map[string]any{{"claim": "sub", "op": "eq", "value": "worker-1"}},
	}, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("B3 failed: POST oidc-bindings without bucket.use = %d, want 403 (%s)", rec.Code, rec.Body.String())
	}
	if rec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/grant-a/mint", &noBucketAdmin, nil, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("B3 failed: POST /v1/grants/{id}/mint without bucket.use = %d, want 403 (%s)", rec.Code, rec.Body.String())
	}

	// Attach OIDC binding + actor provider onto grant-a (stages for Team A approval) and approve it.
	if rec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/grant-a/oidc-bindings", &adminActor, map[string]any{
		"name": "wl-bind", "oidc_provider_id": "wl-idp", "actor_provider_id": "act-idp",
		"claim_rules": []map[string]any{{"claim": "sub", "op": "eq", "value": "worker-1"}},
	}, ""); rec.Code != http.StatusAccepted {
		t.Fatalf("stage oidc binding on grant-a = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/grant-a/approvals/svc-a/approve", &actorTeamA, nil, ""); rec.Code != http.StatusOK {
		t.Fatalf("approve staged oidc binding = %d %s", rec.Code, rec.Body.String())
	}

	// B4 (part 1): Mutating trust-root fields on wl-idp while referenced by locked-service grant-a MUST fail 409!
	lockedMutRec := doJSONRequest(t, router, http.MethodPut, "/v1/oidc-providers/wl-idp", &adminActor, map[string]any{
		"name": "wl-idp", "issuer": workloadIdP.server.URL, "jwks_uri": workloadIdP.server.URL + "/jwks",
		"expected_audience": "https://evil.example",
	}, "")
	if lockedMutRec.Code != http.StatusConflict {
		t.Fatalf("B4 failed: trust-root mutation on locked-Grant provider = %d, want 409 (%s)", lockedMutRec.Code, lockedMutRec.Body.String())
	}

	// B4 (part 2 & 3): Unlocked provider issuer change to GitHub Actions rejects weak existing binding (400),
	// while valid metadata update publishes cross-replica JWKS invalidation!
	openIdP := startFakeOIDCIdP(t)
	if rec := doJSONRequest(t, router, http.MethodPost, "/v1/oidc-providers", &adminActor, map[string]any{
		"name": "open-idp", "issuer": openIdP.server.URL, "jwks_uri": openIdP.server.URL + "/jwks", "usage": "workload",
	}, ""); rec.Code != http.StatusCreated {
		t.Fatalf("create open-idp = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/open-app-grant/oidc-bindings", &adminActor, map[string]any{
		"name": "open-bind", "oidc_provider_id": "open-idp",
		"claim_rules": []map[string]any{{"claim": "sub", "op": "eq", "value": "generic-worker"}},
	}, ""); rec.Code != http.StatusCreated {
		t.Fatalf("bind open-idp to open-app-grant = %d %s", rec.Code, rec.Body.String())
	}
	badIssuerRec := doJSONRequest(t, router, http.MethodPut, "/v1/oidc-providers/open-idp", &adminActor, map[string]any{
		"name": "open-idp", "issuer": "https://token.actions.githubusercontent.com",
		"jwks_uri": openIdP.server.URL + "/jwks",
	}, "")
	if badIssuerRec.Code != http.StatusBadRequest {
		t.Fatalf("B4 failed: changing issuer to GitHub Actions with weak binding = %d, want 400 (%s)", badIssuerRec.Code, badIssuerRec.Body.String())
	}
	okUpdateRec := doJSONRequest(t, router, http.MethodPut, "/v1/oidc-providers/open-idp", &adminActor, map[string]any{
		"name": "open-idp", "issuer": openIdP.server.URL, "jwks_uri": openIdP.server.URL + "/jwks",
		"max_clock_skew_sec": 45,
	}, "")
	if okUpdateRec.Code != http.StatusOK || len(oidcPub.published) == 0 {
		t.Fatalf("B4 failed: unlocked provider update = %d published=%d (%s)", okUpdateRec.Code, len(oidcPub.published), okUpdateRec.Body.String())
	}

	// B2 Vector A & M4: Exchange with actor_token rejects caller auth_connection_id (403);
	// depth-1 substitute from actor-bound minted JWT rejects auth_connection_id (403) AND bucket overrides (400)!
	now := time.Now().UTC()
	wlJWT := workloadIdP.signJWT(t, map[string]any{"iss": workloadIdP.server.URL, "aud": engineOrigin, "sub": "worker-1", "iat": now.Unix(), "exp": now.Add(10 * time.Minute).Unix()})
	actJWT := actorIdP.signJWT(t, map[string]any{"iss": actorIdP.server.URL, "aud": engineOrigin, "sub": "alice", "iat": now.Unix(), "exp": now.Add(10 * time.Minute).Unix()})

	// B2 Vector A (exchange): caller-supplied auth_connection_id with actor_token MUST fail 403!
	forgedConnEx := doJSONRequest(t, router, http.MethodPost, "/v1/tokens/exchange", nil, map[string]any{
		"grant": "grant-a", "subject_token": wlJWT, "actor_token": actJWT,
		"bindings": []map[string]any{{"service_id": svcA.String(), "auth_connection_id": uuid.NewString()}},
	}, "")
	if forgedConnEx.Code != http.StatusForbidden {
		t.Fatalf("B2 Vector A failed: auth_connection_id with actor_token = %d, want 403 (%s)", forgedConnEx.Code, forgedConnEx.Body.String())
	}

	// Mint valid actor-bound JWT for Alice, then test substitute rejections.
	validActEx := doJSONRequest(t, router, http.MethodPost, "/v1/tokens/exchange", nil, map[string]any{
		"grant": "grant-a", "subject_token": wlJWT, "actor_token": actJWT,
	}, "")
	if validActEx.Code != http.StatusOK {
		t.Fatalf("valid actor exchange = %d %s", validActEx.Code, validActEx.Body.String())
	}
	var validActResp TokenExchangeResponse
	_ = json.Unmarshal(validActEx.Body.Bytes(), &validActResp)

	// B2 Vector A (substitute): caller-supplied auth_connection_id on actor-bound minted JWT MUST fail 403!
	forgedConnSub := doJSONRequest(t, router, http.MethodPost, "/v1/tokens/substitute", nil, map[string]any{
		"name": "evil-sub", "allow": []string{"svc-a:read"},
		"bindings": []map[string]any{{"service_id": svcA.String(), "auth_connection_id": uuid.NewString()}},
	}, validActResp.AccessToken)
	if forgedConnSub.Code != http.StatusForbidden {
		t.Fatalf("B2 Vector A failed: auth_connection_id on actor-bound minted substitute = %d, want 403 (%s)", forgedConnSub.Code, forgedConnSub.Body.String())
	}

	// M4: Bucket widening to a foreign bucket on a depth-1 substitute MUST fail closed with 403!
	bucketOverrideSub := doJSONRequest(t, router, http.MethodPost, "/v1/tokens/substitute", nil, map[string]any{
		"name": "bkt-sub", "allow": []string{"svc-a:read"},
		"default_bucket_id": uuid.NewString(),
	}, validActResp.AccessToken)
	if bucketOverrideSub.Code != http.StatusForbidden {
		t.Fatalf("M4 failed: foreign bucket override on substitute = %d, want 403 (%s)", bucketOverrideSub.Code, bucketOverrideSub.Body.String())
	}

	// B6: isPureExecutionGrantNarrowing MUST reject stripping version pins or fixed bindings!
	connID := uuid.New()
	resID := uuid.New()
	pinnedGrant := store.ExecutionGrant{
		Name:              "pinned-grant",
		DefaultBucketID:   &bucketA.ID,
		AllowedOperations: []string{"svc-a:read"},
		VersionPins:       map[string]string{"svc-a": "1.2.3"},
		AllowedTransports: []string{"runtime"},
		BindingMode:       store.ExecutionTokenBindingFixed,
		ActorMode:         store.ExecutionGrantActorNone,
		DefaultTTLSec:     300,
		MaxTTLSec:         600,
		FixedBindings: []store.GrantFixedBinding{{
			ServiceID: svcA, AuthName: "oauth2", AuthConnectionID: connID, ResourceID: &resID,
		}},
	}
	dropPinSpec := grantToProposedSpec(pinnedGrant)
	dropPinSpec.VersionPins = map[string]string{}
	if isPureExecutionGrantNarrowing(pinnedGrant, dropPinSpec, now) {
		t.Fatal("B6 failed: stripping version_pins was misclassified as pure narrowing")
	}
	dropBindingSpec := grantToProposedSpec(pinnedGrant)
	dropBindingSpec.ReplaceFixed = true
	dropBindingSpec.FixedBindings = nil
	if isPureExecutionGrantNarrowing(pinnedGrant, dropBindingSpec, now) {
		t.Fatal("B6 failed: stripping fixed bindings was misclassified as pure narrowing")
	}
	downgradeModeSpec := grantToProposedSpec(pinnedGrant)
	downgradeModeSpec.BindingMode = store.ExecutionTokenBindingDynamic
	if isPureExecutionGrantNarrowing(pinnedGrant, downgradeModeSpec, now) {
		t.Fatal("B6 failed: downgrading fixed->dynamic was misclassified as pure narrowing")
	}

	// M1: Service-owner drift after pending Grant creation MUST abort approval with 409!
	driftGrantRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants", &adminActor, map[string]any{
		"name": "drift-grant", "default_bucket_id": bucketA.ID.String(), "allow": []string{"svc-a:read"},
	}, "")
	if driftGrantRec.Code != http.StatusCreated {
		t.Fatalf("create drift-grant = %d %s", driftGrantRec.Code, driftGrantRec.Body.String())
	}
	// Transfer svc-a ownership from teamA -> teamB before teamA approves!
	testStore.seedService(svcA, "svc-a", &teamB)
	driftApproveRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/drift-grant/approvals/svc-a/approve", &actorTeamA, nil, "")
	if driftApproveRec.Code != http.StatusConflict {
		t.Fatalf("M1 failed: approval after service-owner drift = %d, want 409 (%s)", driftApproveRec.Code, driftApproveRec.Body.String())
	}

	// Minor: Approving an already-rejected Grant MUST fail with 409!
	testStore.seedService(svcA, "svc-a", &teamA)
	rejGrantRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants", &adminActor, map[string]any{
		"name": "rej-grant", "default_bucket_id": bucketA.ID.String(), "allow": []string{"svc-a:read", "svc-b:read"},
	}, "")
	if rejGrantRec.Code != http.StatusCreated {
		t.Fatalf("create rej-grant = %d %s", rejGrantRec.Code, rejGrantRec.Body.String())
	}
	if rec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/rej-grant/approvals/svc-a/reject", &actorTeamA, nil, ""); rec.Code != http.StatusOK {
		t.Fatalf("reject rej-grant = %d %s", rec.Code, rec.Body.String())
	}
	approveAfterReject := doJSONRequest(t, router, http.MethodPost, "/v1/grants/rej-grant/approvals/svc-b/approve", &actorTeamB, nil, "")
	if approveAfterReject.Code != http.StatusConflict {
		t.Fatalf("Minor failed: approving rejected Grant = %d, want 409 (%s)", approveAfterReject.Code, approveAfterReject.Body.String())
	}
}
