package store

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// TestAppKindValid admits only the clean-slate v1 Capability App kind.
func TestAppKindValid(t *testing.T) {
	// Capability Apps remain the sole persisted app family kind.
	if !AppKindUnifiedApp.Valid() {
		t.Fatalf("%q should be a valid app kind", AppKindUnifiedApp)
	}
	// Legacy SDK, MCP, and artifact kinds must fail closed.
	for _, retired := range []AppKind{"sdk", "mcp", "artifact"} {
		if retired.Valid() {
			t.Fatalf("legacy kind %q must not be accepted", retired)
		}
	}
}

// TestAppStatusRunnable verifies active and deprecated Capability App statuses remain executable.
func TestAppStatusRunnable(t *testing.T) {
	if !AppStatusActive.Runnable() || !AppStatusDeprecated.Runnable() {
		t.Fatal("active and deprecated apps must remain runnable")
	}
	for _, invalid := range []AppStatus{"building", "deactivated"} {
		if invalid.Valid() {
			t.Fatalf("%q must not be a valid persisted app status", invalid)
		}
	}
}

// TestAppPersistenceRejectsInvalidDomainValuesBeforeSQL rejects invalid kinds and statuses before DB access.
func TestAppPersistenceRejectsInvalidDomainValuesBeforeSQL(t *testing.T) {
	repository := &postgresStore{}
	if _, _, err := repository.CreateOrGetAppFamily(context.Background(), AppFamily{Kind: AppKind("artifact")}); err != ErrAppKindInvalid {
		t.Fatalf("CreateOrGetAppFamily error = %v, want ErrAppKindInvalid", err)
	}
	if _, _, err := repository.PublishAppVersion(context.Background(), App{Status: AppStatus("deactivated")}); err != ErrAppStatusInvalid {
		t.Fatalf("PublishAppVersion error = %v, want ErrAppStatusInvalid", err)
	}
	if _, _, err := repository.PublishAppVersion(context.Background(), App{Status: AppStatusActive, ExpectedFamilyKind: AppKind("artifact")}); err != ErrAppKindInvalid {
		t.Fatalf("PublishAppVersion kind error = %v, want ErrAppKindInvalid", err)
	}
}

// TestAppFamilyBindingExcludesPresentationFields proves display-name updates do not conflict with family bindings.
func TestAppFamilyBindingExcludesPresentationFields(t *testing.T) {
	ownerID := uuid.New()
	existing := AppFamily{TargetLanguage: "typescript", OwnerSubjectID: ownerID, DisplayName: "Old name"}
	requested := AppFamily{TargetLanguage: "typescript", OwnerSubjectID: ownerID, DisplayName: "New name"}
	if !existing.HasSameBinding(requested) {
		t.Fatal("display-name changes must not alter immutable family binding")
	}
	requested.TargetLanguage = "python"
	if existing.HasSameBinding(requested) {
		t.Fatal("language changes must alter immutable family binding")
	}
}

// TestImmutableAppVersionComparesEntireRuntimeScope pins compiled code, selections, and capabilities.
func TestImmutableAppVersionComparesEntireRuntimeScope(t *testing.T) {
	existing := App{
		SourceHash: "source", ConfigKey: "unified_app:billing:1.0.0", CapabilityHash: "capability",
		ScopeSchemaVersion: 1, Selections: []byte(`[{"a":1,"b":2}]`),
	}
	requested := existing
	requested.Selections = []byte(`[{"b":2,"a":1}]`)
	if !sameImmutableAppVersion(existing, requested) {
		t.Fatal("JSON object ordering must not change immutable scope identity")
	}
	requested.CapabilityHash = "expanded"
	if sameImmutableAppVersion(existing, requested) {
		t.Fatal("changed capabilities must reject an immutable-version retry")
	}
	requested = existing
	requested.BundleDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if sameImmutableAppVersion(existing, requested) {
		t.Fatal("changed compiled code must reject an immutable-version retry")
	}
}
