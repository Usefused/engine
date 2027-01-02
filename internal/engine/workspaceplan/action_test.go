package workspaceplan

import "testing"

// TestEveryWorkspaceActionHasAuthorizationClass verifies every registered workspace plan action maps to a valid authorization class.
func TestEveryWorkspaceActionHasAuthorizationClass(t *testing.T) {
	// Keep the exact registered action count synchronized with actionAuthorization.
	if len(actionAuthorization) != 22 {
		t.Fatalf("registered action count = %d, want 22", len(actionAuthorization))
	}
	for action, class := range actionAuthorization {
		if action == "" || class == AuthorizationUnknown || !action.Valid() {
			t.Fatalf("invalid workspace action registration: action=%q class=%d", action, class)
		}
	}
	if ActionType("unknown_action").Valid() {
		t.Fatal("unknown workspace action must fail closed")
	}
}
