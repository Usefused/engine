package sandbox

import (
	"context"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// InternalEntryInvocation carries Engine-verified entry authority across Go
// call frames. It cannot be constructed from HTTP headers or JSON payloads.
type InternalEntryInvocation struct {
	EntryID              string
	PublicPath           string
	CallerAttribution    string
	AllowedOperationPins map[string]ExactOperationBinding
}

type internalEntryInvocationContextKey struct{}

// WithInternalEntryInvocation attaches a defensive copy of verified entry
// authority to ctx so callers cannot mutate the allowlist after admission.
func WithInternalEntryInvocation(ctx context.Context, invocation InternalEntryInvocation) context.Context {
	// Defensive copy ensures later caller mutations cannot widen entry authority.
	invocation.AllowedOperationPins = CloneExactOperationBindings(invocation.AllowedOperationPins)
	return context.WithValue(ctx, internalEntryInvocationContextKey{}, invocation)
}

// InternalEntryInvocationFromContext returns a cloned Engine-verified entry
// invocation if one was attached by an internal Engine execution path.
func InternalEntryInvocationFromContext(ctx context.Context) (InternalEntryInvocation, bool) {
	// Guard nil contexts defensively for callers invoking sandbox helpers directly.
	if ctx == nil {
		return InternalEntryInvocation{}, false
	}
	invocation, ok := ctx.Value(internalEntryInvocationContextKey{}).(InternalEntryInvocation)
	// Return zero value when no verified Go-only invocation is attached.
	if !ok {
		return InternalEntryInvocation{}, false
	}
	invocation.AllowedOperationPins = CloneExactOperationBindings(invocation.AllowedOperationPins)
	return invocation, true
}

// AllowsBinding reports whether candidate matches one exact pinned operation
// authorized for this entry invocation.
func (invocation InternalEntryInvocation) AllowsBinding(candidate ExactOperationBinding) bool {
	// Reject zeroed candidates so incomplete bindings never satisfy an entry check.
	if candidate.ServiceID == uuid.Nil || candidate.ServiceVersionID == uuid.Nil || candidate.EndpointID == uuid.Nil {
		return false
	}
	for _, pin := range invocation.AllowedOperationPins {
		// All three immutable UUIDs and the endpoint name must agree.
		if pin.ServiceID == candidate.ServiceID &&
			pin.ServiceVersionID == candidate.ServiceVersionID &&
			pin.EndpointID == candidate.EndpointID &&
			pin.EndpointName == candidate.EndpointName {
			// When the pin carries a stable key and the candidate specifies one, enforce equality.
			if pin.StableKey != "" && candidate.StableKey != "" && pin.StableKey != candidate.StableKey {
				continue
			}
			return true
		}
	}
	return false
}

// denyOperation records consistent denial telemetry and returns the canonical
// authorization error for Unified App and physical execution boundaries.
func denyOperation(span trace.Span) error {
	span.SetAttributes(attribute.String("authorization.outcome", "denied"))
	err := ErrPhysicalOperationNotAllowed
	span.SetStatus(codes.Error, err.Error())
	return err
}

// authorizeUnifiedAppInvocation verifies that a Unified App execution carries an
// Engine-issued entry invocation whose public export (or non-exported trigger entry ID)
// is allowed by the caller token.
func authorizeUnifiedAppInvocation(ctx context.Context, identity auth.RuntimeIdentity, span trace.Span) (InternalEntryInvocation, error) {
	invocation, ok := InternalEntryInvocationFromContext(ctx)
	// Reject direct calls or missing context before inspecting provider operations.
	if !ok {
		return InternalEntryInvocation{}, denyOperation(span)
	}
	// External callers authorize against PublicPath; Engine-owned non-exported triggers
	// (webhooks, schedules, replays) leave PublicPath empty and authorize against EntryID.
	target := invocation.PublicPath
	if target == "" {
		target = invocation.EntryID
	}
	// Deny any invocation lacking an authorized target operation on the identity policy.
	if target == "" || !identity.AllowsOperation(target) {
		return InternalEntryInvocation{}, denyOperation(span)
	}
	return invocation, nil
}

// authorizeUnifiedAppBinding verifies that the resolved physical endpoint matches
// one of the exact operation pins authorized for this entry invocation.
func authorizeUnifiedAppBinding(invocation InternalEntryInvocation, match *scopedEndpoint, span trace.Span) error {
	candidate := ExactOperationBinding{
		ServiceID:        match.service.ID,
		ServiceVersionID: match.service.ServiceVersionID,
		EndpointID:       match.endpoint.ID,
		EndpointName:     match.endpoint.Name,
	}
	// Reject any endpoint outside the single entry's immutable pin allowlist.
	if !invocation.AllowsBinding(candidate) {
		return denyOperation(span)
	}
	return nil
}

// CloneExactOperationBindings duplicates a binding map so callers and context
// values cannot mutate each other's approved pin sets.
func CloneExactOperationBindings(pins map[string]ExactOperationBinding) map[string]ExactOperationBinding {
	// Preserve nil maps so callers can distinguish absent pins from empty maps.
	if pins == nil {
		return nil
	}
	cloned := make(map[string]ExactOperationBinding, len(pins))
	for key, binding := range pins {
		cloned[key] = binding
	}
	return cloned
}
