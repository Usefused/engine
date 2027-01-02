package store

import "testing"

// TestDecodeWorkspaceExecutionPolicyServerVariables verifies workspace-local server_variables decode without requiring after_hooks.
func TestDecodeWorkspaceExecutionPolicyServerVariables(t *testing.T) {
	var override WorkspaceExecutionPolicyOverride
	// Passing nil afterHooks verifies NULL after_hooks does not disturb server_variables decoding.
	if err := decodeWorkspaceExecutionPolicyJSON(&override, nil, nil, nil, nil, []byte(`{"region":"eu"}`), nil); err != nil {
		t.Fatalf("decodeWorkspaceExecutionPolicyJSON: %v", err)
	}
	if override.ServerVariables["region"] != "eu" {
		t.Fatalf("server variables = %#v", override.ServerVariables)
	}
}
