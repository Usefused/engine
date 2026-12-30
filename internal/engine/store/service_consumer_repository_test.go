package store

import (
	"strings"
	"testing"
)

// TestListServiceConsumersIncludesExecutableStatuses pins the removal guard to active and deprecated Capability Apps.
func TestListServiceConsumersIncludesExecutableStatuses(t *testing.T) {
	// Executable Capability App statuses must remain in the dependency projection.
	if !strings.Contains(listServiceConsumersSQL, "app.status IN ('active', 'deprecated')") {
		t.Fatalf("service consumer query does not retain executable dependencies: %s", listServiceConsumersSQL)
	}
}
