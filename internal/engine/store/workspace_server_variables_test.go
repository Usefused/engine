package store

import "testing"

// TestDecodeWorkspaceExecutionPolicyServerVariables verifies server_variables
// JSONB decoding leaves unset default_headers nil.
func TestDecodeWorkspaceExecutionPolicyServerVariables(t *testing.T) {
	var override WorkspaceExecutionPolicyOverride
	if err := decodeWorkspaceExecutionPolicyJSON(&override, nil, nil, nil, nil, []byte(`{"region":"eu"}`), nil); err != nil {
		t.Fatalf("decodeWorkspaceExecutionPolicyJSON: %v", err)
	}
	if override.ServerVariables["region"] != "eu" {
		t.Fatalf("server variables = %#v", override.ServerVariables)
	}
	if override.DefaultHeaders != nil {
		t.Fatalf("expected nil default headers when column is NULL, got %#v", override.DefaultHeaders)
	}
}
