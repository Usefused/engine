package models

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
)

// TestAppSDKArtifactLanguageNormalization verifies canonical language aliases match Registry CHECK values.
func TestAppSDKArtifactLanguageNormalization(t *testing.T) {
	cases := []struct {
		raw  string
		want string
		ok   bool
	}{
		{"ts", AppSDKArtifactLanguageTypeScript, true},
		{" TypeScript ", AppSDKArtifactLanguageTypeScript, true},
		{"py", AppSDKArtifactLanguagePython, true},
		{"python", AppSDKArtifactLanguagePython, true},
		{"go", AppSDKArtifactLanguageGo, true},
		{"rust", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		got, ok := NormalizeAppSDKArtifactLanguage(tc.raw)
		// Reject unexpected alias normalization or accepted unsupported targets.
		if got != tc.want || ok != tc.ok {
			t.Fatalf("NormalizeAppSDKArtifactLanguage(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.ok)
		}
		if ok && !ValidAppSDKArtifactLanguage(got) {
			t.Fatalf("normalized language %q failed ValidAppSDKArtifactLanguage", got)
		}
	}
	if ValidAppSDKArtifactLanguage("ts") {
		t.Fatal("shorthand alias 'ts' must not pass strict persistence validation")
	}
}

// TestAppSDKArtifactWireJSONParity verifies mirrored wire structs omit EntryID when empty and preserve exact JSON keys.
func TestAppSDKArtifactWireJSONParity(t *testing.T) {
	req := AppSDKArtifactGenerationRequest{
		Name:                 "billing",
		Version:              "1.0.0",
		AppFamilyID:          uuid.New(),
		AppID:                uuid.New(),
		PublicContractDigest: "sha256:0000000000000000000000000000000000000000000000000000000000000000",
		GeneratorVersion:     AppSDKArtifactGeneratorVersion,
		TargetLanguage:       AppSDKArtifactLanguagePython,
		IdempotencyKey:       "plan-1:python",
		Operations: []AppSDKArtifactOperation{{
			ExportPath:   "invoices.create",
			InputSchema:  json.RawMessage(`{"type":"object"}`),
			OutputSchema: json.RawMessage(`{"type":"object"}`),
		}},
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}
	ops := decoded["operations"].([]any)
	op := ops[0].(map[string]any)
	// Confirm internal entry_id is omitted from serialized public operations.
	if _, exists := op["entry_id"]; exists {
		t.Fatalf("expected entry_id to be omitted, got %v", op["entry_id"])
	}
	if op["export_path"] != "invoices.create" {
		t.Fatalf("export_path = %v, want invoices.create", op["export_path"])
	}
}
