package store

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

// operationGrantRepository unwraps the underlying OperationGrantRepository from cachedStore.
func (s *cachedStore) operationGrantRepository() (OperationGrantRepository, error) {
	repository, ok := s.Store.(OperationGrantRepository)
	// Fail explicitly when a delegate store does not implement operation grants.
	if !ok {
		return nil, errors.New("operation grant repository is unavailable")
	}
	return repository, nil
}

// GrantOperationAccess delegates operation grant creation to the underlying store.
func (s *cachedStore) GrantOperationAccess(ctx context.Context, actor MutationActor, input OperationGrantInput) (*OperationGrant, bool, error) {
	repository, err := s.operationGrantRepository()
	// Abort before mutating if the backing store lacks operation-grant support.
	if err != nil {
		return nil, false, err
	}
	return repository.GrantOperationAccess(ctx, actor, input)
}

// RevokeOperationAccess delegates operation grant revocation to the underlying store.
func (s *cachedStore) RevokeOperationAccess(ctx context.Context, actor MutationActor, grantID uuid.UUID) (*OperationGrant, bool, error) {
	repository, err := s.operationGrantRepository()
	// Abort before revoking if the backing store lacks operation-grant support.
	if err != nil {
		return nil, false, err
	}
	return repository.RevokeOperationAccess(ctx, actor, grantID)
}

// GetOperationGrant delegates single-grant lookup to the underlying store.
func (s *cachedStore) GetOperationGrant(ctx context.Context, accountID, grantID uuid.UUID) (*OperationGrant, error) {
	repository, err := s.operationGrantRepository()
	// Fail explicitly when a delegate store lacks operation-grant lookup support.
	if err != nil {
		return nil, err
	}
	return repository.GetOperationGrant(ctx, accountID, grantID)
}

// ListOperationGrants delegates operation grant listing to the underlying store.
func (s *cachedStore) ListOperationGrants(ctx context.Context, accountID uuid.UUID, filter OperationGrantFilter) ([]OperationGrant, error) {
	repository, err := s.operationGrantRepository()
	// Fail explicitly instead of returning an empty slice for unsupported delegates.
	if err != nil {
		return nil, err
	}
	return repository.ListOperationGrants(ctx, accountID, filter)
}

// PreviewOperationGrantImpact delegates grant impact previews to the underlying store.
func (s *cachedStore) PreviewOperationGrantImpact(ctx context.Context, accountID, grantID uuid.UUID) ([]OperationGrantImpact, error) {
	repository, err := s.operationGrantRepository()
	// Fail explicitly so revocation previews never hide dependent Execution Grants or Capability Apps.
	if err != nil {
		return nil, err
	}
	return repository.PreviewOperationGrantImpact(ctx, accountID, grantID)
}

// CheckOperationGrants delegates live operation-grant checks to the underlying store.
func (s *cachedStore) CheckOperationGrants(
	ctx context.Context,
	accountID uuid.UUID,
	actorSubjectID uuid.UUID,
	ownerTeamID *uuid.UUID,
	ownerSubjectID *uuid.UUID,
	reqs []OperationGrantRequirement,
) (*OperationGrantCheckResult, error) {
	checker, ok := s.Store.(OperationGrantChecker)
	// Fail explicitly when a delegate store cannot evaluate live operation grants.
	if !ok {
		return nil, errors.New("operation grant checker is unavailable")
	}
	return checker.CheckOperationGrants(ctx, accountID, actorSubjectID, ownerTeamID, ownerSubjectID, reqs)
}

var _ OperationGrantRepository = (*cachedStore)(nil)
var _ OperationGrantChecker = (*cachedStore)(nil)
