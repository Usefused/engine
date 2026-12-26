package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
)

// TestExecutionBundleDigestPlanAdmission enforces v1 inline rejection and v2 project envelope admission rules.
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
	}{
		{name: "inline TypeScript source", language: "typescript", source: validSource},
		{name: "missing source and digest", language: "typescript"},
		{name: "legacy digest without source", language: "typescript", digest: validDigest},
		{name: "source with caller digest", language: "typescript", source: validSource, digest: validDigest},
		{name: "uppercase digest without source", language: "typescript", digest: strings.ToUpper(validDigest)},
		{name: "other language", language: "python", source: validSource},
		{name: "omitted package fields", language: "typescript", source: validSource, defaultGenerate: true},
		{name: "explicit package", language: "typescript", source: validSource, enabledGenerate: true},
	} {
		// Every legacy v1 inline document must be rejected with migration guidance.
		t.Run(testCase.name, func(t *testing.T) {
			doc := base
			doc.Language = testCase.language
			doc.Source = testCase.source
			doc.BundleDigest = testCase.digest
			// Exercise both omitted and explicitly enabled generate flags under v1 rejection.
			if testCase.defaultGenerate {
				doc.Generate = nil
			}
			if testCase.enabledGenerate {
				enabled := true
				doc.Generate = &enabled
			}
			err := validateUnifiedAppConfigDocument(doc)
			// All v1 inline Unified App configs must fail loudly pointing to v2 project authoring.
			if err == nil || !strings.Contains(err.Error(), "export default app(...)") {
				t.Fatalf("validateUnifiedAppConfigDocument() error = %v, want v1 migration error", err)
			}
		})
	}
	// Verify v2 plan request decoding rejects caller-supplied bundle_digest fields strictly.
	t.Run("v2 envelope rejects bundle_digest", func(t *testing.T) {
		body := `{"project":{"entry_path":"app.ts","files":[{"path":"app.ts","content":"export default {};"}]},"bundle_digest":"` + validDigest + `"}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", strings.NewReader(body))
		if _, err := decodeUnifiedAppPlanRequest(rec, req); err == nil {
			t.Fatal("v2 plan request with caller-supplied bundle_digest was accepted")
		}
	})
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
