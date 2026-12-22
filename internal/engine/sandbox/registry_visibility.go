package sandbox

import (
	"context"

	"github.com/google/uuid"
)

// MutationVisibility preserves absent flags so a partial response cannot confirm a private target.
type MutationVisibility struct {
	Services []struct {
		ID       uuid.UUID `json:"id"`
		IsOwner  bool      `json:"is_owner"`
		IsPublic *bool     `json:"is_public"`
	} `json:"servicesByIds"`
	Versions []struct {
		ID        uuid.UUID `json:"id"`
		ServiceID uuid.UUID `json:"service_id"`
		Name      string    `json:"name"`
		IsPublic  *bool     `json:"is_public"`
	} `json:"serviceVersions"`
}

// FetchMutationVisibility reads the exact write destination without a catalog fallback to a different Registry.
func (c *HTTPRegistryClient) FetchMutationVisibility(ctx context.Context, serviceID uuid.UUID, includeVersions bool, apiKey string) (MutationVisibility, error) {
	target := c
	// Hybrid catalog searches can cross Registries on a miss. A mutation receipt must never use that fallback.
	if c.HasLocalRegistry() {
		var err error
		target, err = c.clientForServiceMutation(ctx, serviceID)
		// A denied or unavailable route cannot establish the outcome of a prior dispatch.
		if err != nil {
			return MutationVisibility{}, err
		}
	}
	// Use the uncached ownership lookup and the summary projection, omitting version history for service-only changes.
	return doAPIKeyGraphQL[MutationVisibility](ctx, target, "FetchMutationVisibility", graphqlQuery{
		Query: `query MutationVisibility($ids: [String!]!, $id: String!, $versions: Boolean!) {
			servicesByIds(serviceIds: $ids) { id is_owner is_public }
			serviceVersions(serviceId: $id) @include(if: $versions) { id service_id name is_public }
		}`,
		Variables: map[string]any{"ids": []string{serviceID.String()}, "id": serviceID.String(), "versions": includeVersions},
	}, apiKey, true)
}
