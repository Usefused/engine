package store

import "testing"

// TestNormalizeAppKind admits only empty or unified_app kinds and rejects retired legacy kinds.
func TestNormalizeAppKind(t *testing.T) {
	for input, want := range map[string]string{"": "", " UNIFIED_APP ": "unified_app", "unified_app": "unified_app"} {
		got, ok := normalizeAppKind(input)
		if !ok || got != want {
			t.Fatalf("normalizeAppKind(%q) = %q, %t; want %q, true", input, got, ok, want)
		}
	}
	for _, retired := range []string{"sdk", "mcp", "webhook"} {
		if _, ok := normalizeAppKind(retired); ok {
			t.Fatalf("%q must not be accepted as a v1 Capability App kind", retired)
		}
	}
}
