package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/bridgehost"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type bridgeHostFailureFixture struct {
	*bridgeSnapshotFixture
	failure error
}

// Invoke injects a classified Bridge failure at the real capability host boundary.
func (f *bridgeHostFailureFixture) Invoke(context.Context, string, bridgehost.Pin, []byte) ([]byte, error) {
	return nil, f.failure
}

// TestBridgeSnapshotFailureClassification proves known rejection stays failed while uncertain effects still cancel the attempt.
func TestBridgeSnapshotFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		name         string
		failure      error
		wantCanceled bool
	}{
		{"offline", &bridgehost.InvocationError{Outcome: "not_started", Code: "unavailable"}, false},
		{"wrapped_rejection", fmt.Errorf("dispatch: %w", &bridgehost.InvocationError{Outcome: "not_started", Code: "rejected"}), false},
		{"unknown_effect", &bridgehost.InvocationError{Outcome: "unknown", Code: "connection_lost"}, true},
		{"unconfirmed_commit", errors.New("snapshot commit failed"), true},
	} {
		// Each classification gets fresh context and snapshot storage to prevent cross-case cancellation or cache reuse.
		t.Run(tc.name, func(t *testing.T) {
			fixture, server, identity := newBridgeSnapshotFixture()
			server.bridgeHost = &bridgeHostFailureFixture{fixture, tc.failure}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = withInternalEntryInvocation(ctx, newInternalEntryInvocation("entry_run", "main.run", identity.TokenID.String(), nil))
			host := &executionCapabilityHost{apps: server, identity: identity, automaticSnapshot: true, snapshotRunID: uuid.New(), cancelAttempt: cancel, called: true}
			_, err := host.callBridge(ctx, json.RawMessage(`{"bridge":"volume","input":20}`))
			require.Error(t, err)
			require.Equal(t, tc.wantCanceled, ctx.Err() != nil)
			// Earlier provider work must not make a definite not-started result uncertain merely because snapshots are enabled.
			status, code := capabilityCompletion(err, ctx.Err(), true)
			expectedStatus, expectedCode := "failed", "execution_failed"
			// Only genuinely uncertain effects retain the conservative interrupted classification.
			if tc.wantCanceled {
				expectedStatus, expectedCode = "indeterminate", "execution_interrupted"
			}
			require.Equal(t, expectedStatus, status)
			require.Equal(t, expectedCode, code)
			require.Empty(t, fixture.rows)
		})
	}
}

// TestCallBridgeSecurityEnforcement proves callBridge fails closed without a trusted entry invocation
// context AND denies restricted tokens omitting bridge:<alias> even for Unified App identities.
func TestCallBridgeSecurityEnforcement(t *testing.T) {
	fixture, server, identity := newBridgeSnapshotFixture()
	runID := uuid.New()
	invCtx := withInternalEntryInvocation(t.Context(), newInternalEntryInvocation("entry_run", "main.run", identity.TokenID.String(), nil))

	// Missing Engine-issued entry invocation context must fail closed before mutating host state or dispatching any Bridge call.
	noInvHost := &executionCapabilityHost{apps: server, identity: identity, automaticSnapshot: true, snapshotRunID: runID}
	_, err := noInvHost.callBridge(t.Context(), json.RawMessage(`{"bridge":"volume","input":20}`))
	require.ErrorContains(t, err, "missing trusted entry invocation context")
	require.Zero(t, noInvHost.callCount)
	require.False(t, noInvHost.called)
	require.Zero(t, fixture.calls)

	// External restricted token omitting bridge:volume must be denied even on Unified App identities.
	restrictedExternal := auth.RuntimeIdentity{
		Kind: store.AppKindUnifiedApp, AppID: identity.AppID, AccountID: identity.AccountID,
		TokenID:     uuid.New(),
		TokenPolicy: store.AppTokenPolicy{AllowAll: false, AllowedOperations: []string{"main.run"}},
	}
	restrictedHost := &executionCapabilityHost{apps: server, identity: restrictedExternal, automaticSnapshot: true, snapshotRunID: runID}
	_, err = restrictedHost.callBridge(invCtx, json.RawMessage(`{"bridge":"volume","input":20}`))
	require.Error(t, err)
	require.Zero(t, fixture.calls)

	// Zero-token identity omitting bridge:volume must also be denied (no implicit Kind bypass).
	restrictedZeroToken := auth.RuntimeIdentity{
		Kind: store.AppKindUnifiedApp, AppID: identity.AppID, AccountID: identity.AccountID,
		TokenPolicy: store.AppTokenPolicy{AllowAll: false, AllowedOperations: []string{"main.run"}},
	}
	zeroHost := &executionCapabilityHost{apps: server, identity: restrictedZeroToken, automaticSnapshot: true, snapshotRunID: runID}
	_, err = zeroHost.callBridge(invCtx, json.RawMessage(`{"bridge":"volume","input":20}`))
	require.Error(t, err)
	require.Zero(t, fixture.calls)

	// Explicit bridge:volume authorization combined with a trusted entry invocation context succeeds.
	authorizedHost := &executionCapabilityHost{apps: server, identity: identity, automaticSnapshot: true, snapshotRunID: runID}
	result, err := authorizedHost.callBridge(invCtx, json.RawMessage(`{"bridge":"volume","input":20}`))
	require.NoError(t, err)
	require.JSONEq(t, `20`, string(result))
	require.Equal(t, 1, fixture.calls)
}
