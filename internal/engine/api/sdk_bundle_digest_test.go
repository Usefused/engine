package api

import (
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
)

// TestExecutionBundleDigestPlanAdmission enforces inline-source admission and rejects legacy caller-supplied digests.
func TestExecutionBundleDigestPlanAdmission(t *testing.T) {
	generate := false
	base := sdkConfigDocument{
		APIVersion: "fused/v1", Kind: "unified_app", Name: "capability-app", Version: "1.0.0",
		Language: "typescript", Generate: &generate, Bucket: "default", Services: map[string]sdkConfigServiceDoc{
			"crm": {Version: "v1", Operations: []string{"customers.create"}},
		},
	}
	validDigest := store.UnifiedAppBundleDigest([]byte("compiled capability"))
	const validSource = "export default {};"
	for _, testCase := range []struct {
		name, language, source, digest          string
		defaultGenerate, enabledGenerate bool
		wantErr                                 bool
	}{
		{name: "inline TypeScript source", language: "typescript", source: validSource},
		{name: "missing source and digest", language: "typescript", wantErr: true},
		{name: "legacy digest without source", language: "typescript", digest: validDigest, wantErr: true},
		{name: "source with caller digest", language: "typescript", source: validSource, digest: validDigest, wantErr: true},
		{name: "uppercase digest without source", language: "typescript", digest: strings.ToUpper(validDigest), wantErr: true},
		{name: "other language", language: "python", source: validSource, wantErr: true},
		{name: "omitted package fields", language: "typescript", source: validSource, defaultGenerate: true},
		{name: "explicit package", language: "typescript", source: validSource, enabledGenerate: true, wantErr: true},
	} {
		// Each independent input proves the plan boundary requires inline source and rejects caller-pinned digests.
		t.Run(testCase.name, func(t *testing.T) {
			doc := base
			doc.Language = testCase.language
			doc.Source = testCase.source
			doc.BundleDigest = testCase.digest
			// Unified Apps infer their TypeScript runtime and never generate an SDK package.
			if testCase.defaultGenerate {
				doc.Generate = nil
			}
			if testCase.enabledGenerate {
				enabled := true
				doc.Generate = &enabled
			}
			err := validateUnifiedAppConfigDocument(doc)
			// Only valid inline-source Unified Apps may proceed to Engine compilation.
			if (err != nil) != testCase.wantErr {
				t.Fatalf("validateUnifiedAppConfigDocument() error = %v, want error %t", err, testCase.wantErr)
			}
		})
	}
}

// TestExecutionBundleDigestRequiresServiceScope keeps authored code within reviewed provider authority.
func TestExecutionBundleDigestRequiresServiceScope(t *testing.T) {
	generate := false
	doc := sdkConfigDocument{
		APIVersion: "fused/v1", Kind: "unified_app", Name: "greeting", Version: "1.0.0",
		Language: "typescript", Generate: &generate, Bucket: "default",
		Source: "export default {};",
	}
	// Authored source alone cannot authorize unselected provider operations.
	if err := validateUnifiedAppConfigDocument(doc); err == nil {
		t.Fatal("service-free Unified App accepted")
	}
	doc.Kind = "sdk"
	// SDKs also retain their ordinary service-selection rule.
	if err := validateSDKConfigDocument(doc); err == nil {
		t.Fatal("raw SDK without services was accepted")
	}
}

// TestUnifiedAppRuntimeRejectsEmptyScope prevents a compiler digest from widening provider authority.
func TestUnifiedAppRuntimeRejectsEmptyScope(t *testing.T) {
	scope, err := appRuntimeForApply(persistAppRuntimeParams{
		bucketID: uuid.New(), bucketName: "default", kind: store.AppKindUnifiedApp,
		scopeSchemaVersion: models.AppScopeSchemaVersion,
		bundleDigest:       store.UnifiedAppBundleDigest([]byte("greeting")),
	})
	// Runtime publication requires at least one exact selected provider operation.
	if err == nil {
		t.Fatalf("empty Unified App scope accepted: %#v", scope)
	}
}
