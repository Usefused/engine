package engine

import (
	"context"

	"github.com/Usefused/engine/internal/shared/retrypolicy"
)

type idempotencyKeyPresentContextKey struct{}

// ContextWithIdempotencyKeyPresent records whether the caller supplied an
// idempotency key for this call. Only true is ever stored -- ctx simply has
// no value for this key when false, which IdempotencyKeyPresentInContext
// already treats as "not present".
func ContextWithIdempotencyKeyPresent(ctx context.Context, present bool) context.Context {
	if !present {
		return ctx
	}
	return context.WithValue(ctx, idempotencyKeyPresentContextKey{}, true)
}

// IdempotencyKeyPresentInContext reports whether the caller supplied an
// idempotency key for this call. Used by methodSafeToRetryWithoutKey to
// decide whether a non-idempotent method may be retried on a 5xx.
func IdempotencyKeyPresentInContext(ctx context.Context) bool {
	v, _ := ctx.Value(idempotencyKeyPresentContextKey{}).(bool)
	return v
}

// methodRequiresIdempotencyKeyForRetry delegates to retrypolicy so Engine
// replay guards and policy compilation share one HTTP idempotency table.
func methodRequiresIdempotencyKeyForRetry(method string) bool {
	return retrypolicy.MethodRequiresIdempotencyKey(method)
}
