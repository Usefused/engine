package api

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

// unifiedAppTrafficReader keeps public resolution on the persisted promotion pointer.
type unifiedAppTrafficReader interface {
	UnifiedAppTrafficTarget(context.Context, uuid.UUID) (uuid.UUID, error)
}

// authenticateRESTEndpoint accepts only family IDs for Unified Apps and exact version IDs for SDKs.
func (s *EngineGRPCServer) authenticateRESTEndpoint(request *http.Request, endpointID uuid.UUID) (*store.AppRuntime, auth.RuntimeIdentity, *restExecutionError) {
	appID, familyRoute, requestErr := s.resolveRESTEndpoint(request.Context(), endpointID)
	// Failed resolution never guesses a version from creation order.
	if requestErr != nil {
		return nil, auth.RuntimeIdentity{}, requestErr
	}
	scope, identity, requestErr := s.authenticateRESTApp(request, appID)
	// The ordinary validator still owns token scope, expiry and revocation.
	if requestErr != nil {
		return nil, auth.RuntimeIdentity{}, requestErr
	}
	// Exact Unified App IDs are deliberately not an alternative public execution route.
	if scope.Kind == store.AppKindUnifiedApp && !familyRoute {
		return nil, auth.RuntimeIdentity{}, newRESTExecutionError(http.StatusBadRequest, "app_family_id_required", "use the Unified App family ID in the execution URL")
	}
	// A corrupted family pointer must never route into another adapter or family.
	if familyRoute && (scope.Kind != store.AppKindUnifiedApp || identity.AppFamilyID != endpointID || scope.AppFamilyID != endpointID) {
		return nil, auth.RuntimeIdentity{}, newRESTExecutionError(http.StatusForbidden, "app_scope_unavailable", "app scope is unavailable")
	}
	return scope, identity, nil
}

// resolveRESTEndpoint reads deployment state on every call, outside the exact-version authorization cache.
func (s *EngineGRPCServer) resolveRESTEndpoint(ctx context.Context, endpointID uuid.UUID) (uuid.UUID, bool, *restExecutionError) {
	targets, ok := s.store.(unifiedAppTrafficReader)
	// Stores without Unified App support can still serve exact SDK requests.
	if !ok {
		return endpointID, false, nil
	}
	target, err := targets.UnifiedAppTrafficTarget(ctx, endpointID)
	// Only authoritative absence allows the ordinary SDK version lookup.
	if errors.Is(err, store.ErrAppFamilyNotFound) {
		return endpointID, false, nil
	}
	// Database failures and cleared deployments cannot revive an older sibling.
	if err != nil || target == uuid.Nil {
		return uuid.Nil, true, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "Unified App has no available traffic target")
	}
	return target, true, nil
}

// authorizedEndpointExecutionResult preserves historical reads under the same family URL after promotion
// while enforcing live caller principal, handle expiration, and operation allowlist checks.
func (s *EngineGRPCServer) authorizedEndpointExecutionResult(ctx context.Context, request *http.Request, scope *store.AppRuntime, identity auth.RuntimeIdentity, endpointID, executionID uuid.UUID) (*store.ExecutionResult, *restExecutionError) {
	// SDK result authorization retains its exact-version boundary.
	if scope.Kind != store.AppKindUnifiedApp {
		return s.authorizedExecutionResult(ctx, request, identity, scope.AccountID, scope.AppID, executionID)
	}
	hash, valid := executionReadHandleDigest(request)
	// A handle remains mandatory even when the caller holds the family execution token.
	if !valid {
		return nil, newRESTExecutionError(http.StatusNotFound, "execution_not_found", "execution not found")
	}
	results, ok := s.store.(store.FamilyExecutionResultStore)
	// Missing family-aware storage cannot fall back to a weaker unscoped lookup.
	if !ok {
		return nil, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "execution results are unavailable")
	}
	record, err := results.GetFamilyExecutionResult(ctx, scope.AccountID, endpointID, executionID)
	// Wrong families and missing records disclose the same bounded error.
	if errors.Is(err, store.ErrExecutionResultNotFound) || (err == nil && record == nil) {
		return nil, newRESTExecutionError(http.StatusNotFound, "execution_not_found", "execution not found")
	}
	// Persistence failures cannot be mistaken for an authorized empty result.
	if err != nil {
		return nil, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "execution results are unavailable")
	}
	return s.authorizeLoadedExecutionResult(ctx, identity, endpointID, record, hash)
}

// authorizeLoadedExecutionResult verifies either (a) the original handle bound to the same
// caller principal (or legacy nil-principal rows) or (b) a live non-expired row in
// fused_execution_read_handles, and always re-checks live identity.AllowsOperation.
func (s *EngineGRPCServer) authorizeLoadedExecutionResult(ctx context.Context, identity auth.RuntimeIdentity, familyID uuid.UUID, record *store.ExecutionResult, handleHash string) (*store.ExecutionResult, *restExecutionError) {
	handleMatched := false
	// Branch (a): original read handle minted when the execution was created.
	if subtle.ConstantTimeCompare([]byte(handleHash), []byte(record.ReadHandleHash)) == 1 {
		// Legacy rows with nil principal remain readable by their family token;
		// principal-bound rows deny any different caller principal.
		if record.PrincipalID != uuid.Nil && identity.PrincipalID != record.PrincipalID {
			return nil, newRESTExecutionError(http.StatusForbidden, "access_denied", "execution belongs to a different principal")
		}
		handleMatched = true
	}
	// Branch (b): short-lived principal-bound handle issued by bounded waiter / async dedupe.
	if !handleMatched {
		reqStore, ok := s.store.(store.AppRequestStore)
		// Missing secondary handle storage must not admit unmatched handles.
		if !ok {
			return nil, newRESTExecutionError(http.StatusNotFound, "execution_not_found", "execution not found")
		}
		handle, err := reqStore.LookupExecutionReadHandle(ctx, record.AccountID, familyID, record.ID, identity.PrincipalID, handleHash)
		// Missing, expired, or wrong-principal handles fail closed without leaking existence.
		if errors.Is(err, store.ErrExecutionReadHandleNotFound) {
			return nil, newRESTExecutionError(http.StatusNotFound, "execution_not_found", "execution not found")
		}
		// Storage outages surface 503 instead of masquerading as a missing execution.
		if err != nil {
			return nil, newRESTExecutionError(http.StatusServiceUnavailable, "runtime_unavailable", "execution results are unavailable")
		}
		// Guard against non-standard stubs returning nil without ErrExecutionReadHandleNotFound.
		if handle == nil {
			return nil, newRESTExecutionError(http.StatusNotFound, "execution_not_found", "execution not found")
		}
	}
	// Re-check live token operation allowlist on every poll and final return so narrowed
	// or revoked operation grants immediately stop further reads.
	if record.PublicOperation != "" && !identity.AllowsOperation(record.PublicOperation) {
		return nil, newRESTExecutionError(http.StatusForbidden, "operation_not_allowed", "token does not allow this operation")
	}
	return record, nil
}
