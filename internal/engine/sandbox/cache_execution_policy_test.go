package sandbox

import (
	"testing"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
)

// TestMergeExecutionPolicyOverride_DefaultHeaders verifies case-insensitive
// key-by-key header merging while proving cached snapshot metadata and override
// maps are never mutated.
func TestMergeExecutionPolicyOverride_DefaultHeaders(t *testing.T) {
	snapshot := &fusedobject.ServiceMetadata{
		BaseURL: "https://provider.example.test",
		DefaultHeaders: fusedobject.DefaultHeaders{
			"X-Tenant": "snapshot-tenant",
			"X-Keep":   "keep-value",
		},
	}
	override := &store.WorkspaceExecutionPolicyOverride{
		DefaultHeaders: models.DefaultHeaders{
			"x-tenant": "override-tenant",
			"X-Added":  "added-value",
		},
	}

	merged := mergeExecutionPolicyOverride(snapshot, override)
	if merged == snapshot {
		t.Fatal("expected mergeExecutionPolicyOverride to return a copied ServiceMetadata")
	}
	// Verify case-insensitive override replaced the base key instead of duplicating it.
	if len(merged.DefaultHeaders) != 3 {
		t.Fatalf("merged DefaultHeaders len = %d, got %#v", len(merged.DefaultHeaders), merged.DefaultHeaders)
	}
	if _, legacyPresent := merged.DefaultHeaders["X-Tenant"]; legacyPresent {
		t.Fatalf("expected X-Tenant to be replaced by x-tenant, got %#v", merged.DefaultHeaders)
	}
	if merged.DefaultHeaders["x-tenant"] != "override-tenant" ||
		merged.DefaultHeaders["X-Keep"] != "keep-value" ||
		merged.DefaultHeaders["X-Added"] != "added-value" {
		t.Fatalf("unexpected merged DefaultHeaders: %#v", merged.DefaultHeaders)
	}

	// Mutating the merged result must leave both the snapshot and override maps intact.
	merged.DefaultHeaders["X-Mutated"] = "boom"
	if _, mutated := snapshot.DefaultHeaders["X-Mutated"]; mutated {
		t.Fatalf("cached snapshot DefaultHeaders was mutated: %#v", snapshot.DefaultHeaders)
	}
	if snapshot.DefaultHeaders["X-Tenant"] != "snapshot-tenant" || len(snapshot.DefaultHeaders) != 2 {
		t.Fatalf("cached snapshot DefaultHeaders changed unexpectedly: %#v", snapshot.DefaultHeaders)
	}
	if _, mutated := override.DefaultHeaders["X-Mutated"]; mutated {
		t.Fatalf("override DefaultHeaders was mutated: %#v", override.DefaultHeaders)
	}
	if len(override.DefaultHeaders) != 2 {
		t.Fatalf("override DefaultHeaders changed unexpectedly: %#v", override.DefaultHeaders)
	}

	// An explicit empty override map clones snapshot headers without mutating them.
	emptyMerged := mergeExecutionPolicyOverride(snapshot, &store.WorkspaceExecutionPolicyOverride{
		DefaultHeaders: models.DefaultHeaders{},
	})
	emptyMerged.DefaultHeaders["X-Other"] = "other"
	if _, mutated := snapshot.DefaultHeaders["X-Other"]; mutated {
		t.Fatalf("cached snapshot DefaultHeaders mutated via empty override clone: %#v", snapshot.DefaultHeaders)
	}

	// A nil override DefaultHeaders map leaves the snapshot headers untouched.
	nilMerged := mergeExecutionPolicyOverride(snapshot, &store.WorkspaceExecutionPolicyOverride{})
	if nilMerged.DefaultHeaders["X-Tenant"] != "snapshot-tenant" || len(nilMerged.DefaultHeaders) != 2 {
		t.Fatalf("expected nil override headers to inherit snapshot, got %#v", nilMerged.DefaultHeaders)
	}
}
