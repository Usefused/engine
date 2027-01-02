package applifecycle

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/Usefused/engine/internal/engine/store"
)

type recordingConfigPlanRepository struct {
	params store.ApplyAppConfigPlanParams
	result *store.ApplyAppConfigPlanResult
	err    error
}

type recordingLifecycleRepository struct {
	Repository
	family store.AppFamily
	app    store.App
}

// CreateOrGetAppFamily records the created Capability App family for telemetry assertions.
func (repository *recordingLifecycleRepository) CreateOrGetAppFamily(_ context.Context, family store.AppFamily) (*store.AppFamily, bool, error) {
	repository.family = family
	return &repository.family, true, nil
}

// PublishAppVersion records the published Capability App version for telemetry assertions.
func (repository *recordingLifecycleRepository) PublishAppVersion(_ context.Context, app store.App) (*store.App, bool, error) {
	repository.app = app
	return &repository.app, true, nil
}

// ApplyAppConfigPlan records the apply parameters and returns the configured stub result.
func (repository *recordingConfigPlanRepository) ApplyAppConfigPlan(_ context.Context, params store.ApplyAppConfigPlanParams) (*store.ApplyAppConfigPlanResult, error) {
	repository.params = params
	return repository.result, repository.err
}

// TestApplyConfigPlanRecordsSafeLifecycleTelemetry verifies apply spans emit safe metadata and never leak secrets.
func TestApplyConfigPlanRecordsSafeLifecycleTelemetry(t *testing.T) {
	recorder := recordLifecycleSpans(t)

	appID := uuid.New()
	repository := &recordingConfigPlanRepository{result: &store.ApplyAppConfigPlanResult{
		AppID: appID, VersionCreated: true,
	}}
	params := store.ApplyAppConfigPlanParams{Scope: store.AppRuntime{
		AppID: appID, Kind: store.AppKindUnifiedApp, Version: "1.0.0",
	}}
	result, err := New(nil).ApplyConfigPlan(context.Background(), repository, params)
	assertConfigPlanLifecycleResult(t, result, repository, appID, err)
	attributes := requireLifecycleSpanAttributes(t, recorder.Ended(), "engine.applifecycle.apply_config_plan")
	if attributes["app.id"] != appID.String() || attributes["app.kind"] != "unified_app" || attributes["app.version"] != "1.0.0" || attributes["outcome"] != "success" {
		t.Fatalf("unexpected safe lifecycle attributes: %#v", attributes)
	}
	assertNoAttributeFragments(t, attributes, "token", "hash", "selection", "source")
}

// assertConfigPlanLifecycleResult checks that ApplyConfigPlan returned and forwarded the expected result.
func assertConfigPlanLifecycleResult(t *testing.T, result *store.ApplyAppConfigPlanResult, repository *recordingConfigPlanRepository, appID uuid.UUID, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("ApplyConfigPlan: %v", err)
	}
	if result != repository.result || repository.params.Scope.AppID != appID {
		t.Fatal("atomic apply request or result was not preserved")
	}
}

// requireLifecycleSpanAttributes extracts string attributes from the single expected OTEL span.
func requireLifecycleSpanAttributes(t *testing.T, spans []sdktrace.ReadOnlySpan, name string) map[string]string {
	t.Helper()
	if len(spans) != 1 || spans[0].Name() != name {
		t.Fatalf("unexpected lifecycle spans: %#v", spans)
	}
	return spanAttributes(spans[0].Attributes())
}

// assertNoAttributeFragments rejects prohibited secret or payload fragments in OTEL span attributes.
func assertNoAttributeFragments(t *testing.T, attributes map[string]string, prohibited ...string) {
	t.Helper()
	for key := range attributes {
		for _, fragment := range prohibited {
			if strings.Contains(key, fragment) {
				t.Fatalf("secret or scope leaked into OTEL attribute %q", key)
			}
		}
	}
}

// TestLifecycleMutationsRecordSafeOutcomes verifies family creation and version publish telemetry for Capability Apps.
func TestLifecycleMutationsRecordSafeOutcomes(t *testing.T) {
	recorder := recordLifecycleSpans(t)
	repository := &recordingLifecycleRepository{}
	service := New(repository)
	family, created, err := service.CreateOrGetFamily(context.Background(), CreateFamilyParams{
		AccountID: uuid.New(), Kind: store.AppKindUnifiedApp, CanonicalName: "billing", TargetLanguage: "typescript", OwnerSubjectID: uuid.New(),
	})
	if err != nil || !created {
		t.Fatalf("CreateOrGetFamily() = (%v, %t, %v), want created family", family, created, err)
	}
	_, err = service.PublishVersion(context.Background(), PublishVersionParams{
		AppFamilyID: family.AppFamilyID, AccountID: family.AccountID, AppID: uuid.New(), Kind: store.AppKindUnifiedApp,
		Version: "1.0.0", SourceHash: "source", Selections: []byte(`[]`), ScopeSchemaVersion: 1,
	})
	if err != nil {
		t.Fatalf("PublishVersion: %v", err)
	}

	spans := recorder.Ended()
	if len(spans) != 2 {
		t.Fatalf("lifecycle span count = %d, want 2", len(spans))
	}
	createAttributes := spanAttributes(spans[0].Attributes())
	publishAttributes := spanAttributes(spans[1].Attributes())
	if createAttributes["outcome"] != "created" || createAttributes["app.kind"] != "unified_app" {
		t.Fatalf("unexpected create attributes: %#v", createAttributes)
	}
	if publishAttributes["outcome"] != "created" || publishAttributes["app.kind"] != "unified_app" {
		t.Fatalf("unexpected publish attributes: %#v", publishAttributes)
	}
}

// TestApplyConfigPlanRejectsInvalidKindBeforePersistence ensures retired and unknown kinds fail closed.
func TestApplyConfigPlanRejectsInvalidKindBeforePersistence(t *testing.T) {
	for _, invalidKind := range []store.AppKind{"artifact", "sdk", "mcp"} {
		repository := &recordingConfigPlanRepository{}
		_, err := New(nil).ApplyConfigPlan(context.Background(), repository, store.ApplyAppConfigPlanParams{
			Scope: store.AppRuntime{AppID: uuid.New(), Kind: invalidKind},
		})
		if err != store.ErrAppKindInvalid {
			t.Fatalf("ApplyConfigPlan(%q) error = %v, want ErrAppKindInvalid", invalidKind, err)
		}
		if repository.params.Scope.AppID != uuid.Nil {
			t.Fatalf("invalid app kind %q reached persistence", invalidKind)
		}
	}
}

// spanAttributes collects string-valued OTEL attributes into a flat lookup map.
func spanAttributes(values []attribute.KeyValue) map[string]string {
	result := make(map[string]string, len(values))
	for _, value := range values {
		if value.Value.Type() == attribute.STRING {
			result[string(value.Key)] = value.Value.AsString()
		}
	}
	return result
}

// recordLifecycleSpans installs a temporary in-memory OTEL span recorder for unit tests.
func recordLifecycleSpans(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		_ = provider.Shutdown(context.Background())
		otel.SetTracerProvider(previous)
	})
	return recorder
}
