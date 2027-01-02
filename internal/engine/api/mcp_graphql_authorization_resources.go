package api

import (
	"context"
	"fmt"
	"sort"

	"github.com/google/uuid"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
)

type graphQLAuthorizationResources struct {
	store        store.Store
	revisionSink authorizationRevisionSink
}

// resolveApps maps exact app version UUIDs onto their owning app family resource boundaries.
func (r graphQLAuthorizationResources) resolveApps(ctx context.Context, accountID uuid.UUID, requests []graphQLAppRequirement) ([]accesscontrol.Requirement, error) {
	// Skip store lookups when no app-argument fields were selected.
	if len(requests) == 0 {
		return nil, nil
	}
	resolver, ok := r.store.(store.AppFamilyAccessResolver)
	// Fail closed when the store cannot resolve app versions to their authoritative families.
	if !ok {
		return nil, fmt.Errorf("%w: app access resolver unavailable", errGraphQLPolicyMissing)
	}
	appIDs := uniqueAppRequirementIDs(requests)
	families, err := resolver.ResolveAppFamilyAccess(ctx, accountID, appIDs)
	// Propagate store failures so authorization cannot silently degrade.
	if err != nil {
		return nil, fmt.Errorf("%w: resolve app access: %v", errGraphQLPolicyMissing, err)
	}
	requirements := make(map[accesscontrol.Requirement]struct{}, len(requests))
	for _, request := range requests {
		familyID := families[request.appID]
		// Deny unknown or cross-account app IDs without disclosing whether they exist elsewhere.
		if familyID == uuid.Nil {
			return nil, accesscontrol.ErrPolicyDenied
		}
		requirements[accesscontrol.Requirement{
			Permission: request.permission,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: familyID},
		}] = struct{}{}
	}
	return sortedRequirements(requirements), nil
}

// uniqueAppRequirementIDs returns sorted deduplicated app IDs for batch family lookup.
func uniqueAppRequirementIDs(requests []graphQLAppRequirement) []uuid.UUID {
	unique := make(map[uuid.UUID]struct{}, len(requests))
	for _, request := range requests {
		unique[request.appID] = struct{}{}
	}
	ids := make([]uuid.UUID, 0, len(unique))
	for id := range unique {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
	return ids
}

// resolveConnections resolves opaque connection IDs to their owning bucket authorization boundaries.
func (r graphQLAuthorizationResources) resolveConnections(ctx context.Context, requests []graphQLConnectionRequirement) ([]accesscontrol.Requirement, map[uuid.UUID]store.AuthConnection, error) {
	// Skip store lookups when no connection-scoped fields were selected.
	if len(requests) == 0 {
		return nil, nil, nil
	}
	// Fail closed when connection lookup storage is unconfigured.
	if r.store == nil {
		return nil, nil, fmt.Errorf("%w: connection resource store unavailable", errGraphQLPolicyMissing)
	}
	connections, err := r.store.GetAuthConnectionsByIDs(ctx, connectionRequestIDs(requests))
	// Propagate storage errors instead of allowing unverified connection IDs.
	if err != nil {
		return nil, nil, fmt.Errorf("%w: resolve connections: %v", errGraphQLPolicyMissing, err)
	}
	requirements, err := resolvedConnectionRequirements(requests, connections)
	return requirements, connections, err
}

// connectionRequestIDs returns sorted deduplicated connection IDs for batch lookup.
func connectionRequestIDs(requests []graphQLConnectionRequirement) []uuid.UUID {
	unique := make(map[uuid.UUID]struct{}, len(requests))
	for _, request := range requests {
		unique[request.connectionID] = struct{}{}
	}
	ids := make([]uuid.UUID, 0, len(unique))
	for id := range unique {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
	return ids
}

// resolvedConnectionRequirements translates loaded auth connections into bucket-scoped requirements.
func resolvedConnectionRequirements(requests []graphQLConnectionRequirement, connections map[uuid.UUID]store.AuthConnection) ([]accesscontrol.Requirement, error) {
	requirements := make(map[accesscontrol.Requirement]struct{}, len(requests))
	for _, request := range requests {
		connection, ok := connections[request.connectionID]
		// Opaque IDs fail as a generic denial so callers cannot use this lookup
		// to discover whether a connection exists outside their authorized scope.
		if !ok || connection.BucketID == uuid.Nil {
			return nil, accesscontrol.ErrPolicyDenied
		}
		requirements[accesscontrol.Requirement{
			Permission: request.permission,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: connection.BucketID},
		}] = struct{}{}
	}
	return sortedRequirements(requirements), nil
}

// sortedRequirements returns a deterministic slice of deduplicated authorization requirements.
func sortedRequirements(values map[accesscontrol.Requirement]struct{}) []accesscontrol.Requirement {
	requirements := make([]accesscontrol.Requirement, 0, len(values))
	for requirement := range values {
		requirements = append(requirements, requirement)
	}
	sort.Slice(requirements, func(i, j int) bool { return requirementSortKey(requirements[i]) < requirementSortKey(requirements[j]) })
	return requirements
}
