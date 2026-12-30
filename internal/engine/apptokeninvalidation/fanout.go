package apptokeninvalidation

import "github.com/google/uuid"

// GrantInvalidator advances a Grant revision fence and immediately evicts cached minted tokens
// and live runtime sessions (/mcp, /v1/events/stream) bound to grantID.
type GrantInvalidator interface {
	InvalidateGrant(grantID uuid.UUID, minGrantRev int64) int
}

// FanoutInvalidator keeps cache eviction and volatile-session teardown behind
// the existing opaque-token and Execution Grant contracts. Revocation callers
// therefore have one ordering guarantee without learning which runtime consumers hold the token.
type FanoutInvalidator struct {
	targets []Invalidator
}

// NewFanoutInvalidator constructs a fanout invalidator across all non-nil targets in registration order.
func NewFanoutInvalidator(targets ...Invalidator) *FanoutInvalidator {
	filtered := make([]Invalidator, 0, len(targets))
	for _, target := range targets {
		// Skip nil targets so optional runtime surfaces never cause panics during fanout.
		if target != nil {
			filtered = append(filtered, target)
		}
	}
	return &FanoutInvalidator{targets: filtered}
}

// InvalidateToken fans out single-token and parent-lineage eviction across every registered target.
func (invalidator *FanoutInvalidator) InvalidateToken(tokenID uuid.UUID) int {
	// Ignore nil invalidators safely.
	if invalidator == nil {
		return 0
	}
	total := 0
	for _, target := range invalidator.targets {
		total += target.InvalidateToken(tokenID)
	}
	return total
}

// InvalidateGrant fans out Grant revision fencing and live session teardown across every target implementing GrantInvalidator.
func (invalidator *FanoutInvalidator) InvalidateGrant(grantID uuid.UUID, minGrantRev int64) int {
	// Ignore nil invalidators or nil Grant IDs defensively.
	if invalidator == nil || grantID == uuid.Nil {
		return 0
	}
	total := 0
	for _, target := range invalidator.targets {
		// Only targets that track Grant-backed credentials or sessions participate in Grant invalidation.
		if grantTarget, ok := target.(GrantInvalidator); ok {
			total += grantTarget.InvalidateGrant(grantID, minGrantRev)
		}
	}
	return total
}
