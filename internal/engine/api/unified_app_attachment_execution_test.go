package api

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
)

type attachedExecutionFixture struct {
	*capabilityRouteStore
	target  store.AppRuntime
	binding models.UnifiedAppBinding
}

// GetAppRuntime exposes only the selected target to catch accidental consumer-scope execution.
func (f *attachedExecutionFixture) GetAppRuntime(_ context.Context, id uuid.UUID) (*store.AppRuntime, error) {
	// Arbitrary aliases must never widen the target lookup.
	if id != f.target.AppID {
		return nil, store.ErrAppNotFound
	}
	return &f.target, nil
}

// ResolveUnifiedAppBindings is unused by execution but satisfies the same storage contract as planning.
func (f *attachedExecutionFixture) ResolveUnifiedAppBindings(context.Context, uuid.UUID, map[string]models.UnifiedAppReference) ([]models.UnifiedAppBinding, error) {
	return []models.UnifiedAppBinding{f.binding}, nil
}

// ReadUnifiedAppBindings supplies the immutable consumer's reviewed delegation.
func (f *attachedExecutionFixture) ReadUnifiedAppBindings(context.Context, uuid.UUID, uuid.UUID) ([]models.UnifiedAppBinding, error) {
	return []models.UnifiedAppBinding{f.binding}, nil
}

// newAttachedExecutionFixture constructs a REST server, pinned target unified-app fixture,
// and consumer runtime identity shared by attached-app execution tests.
func newAttachedExecutionFixture(t *testing.T) (*EngineGRPCServer, *attachedExecutionFixture, auth.RuntimeIdentity) {
	t.Helper()
	server, targetID := newRESTPhysicalServer(&restRuntimeTestDouble{})
	base := server.store.(*grpcRuntimeStore)
	familyID := uuid.New()
	manifest := makeTestManifestV2(t, testManifestV2Options{
		Name:       "attached-app",
		Version:    "1.0.0",
		ExportPath: "lookup.run",
		EntryID:    "entry_lookup",
		Operations: []ManifestV2OperationPin{{
			ID:               "op_create_issue",
			ServiceLocalID:   "svc_crm",
			Service:          "crm",
			Operation:        "createIssue",
			ServiceID:        "11111111-1111-4111-8111-111111111111",
			ServiceVersionID: "22222222-2222-4222-8222-222222222222",
			EndpointID:       "33333333-3333-4333-8333-333333333333",
		}},
	})
	bundleJS := makeTestBundleV2(manifest, "attached-app", "1.0.0", "lookup.run", "entry_lookup", `return {value:args.input.value};`)
	bundle := store.UnifiedAppBundle{AppID: targetID, SourceHash: "sha256:test", BundleJS: bundleJS, Manifest: manifest}
	digest := store.UnifiedAppBundleDigest([]byte(bundle.BundleJS))
	fixture := &attachedExecutionFixture{
		capabilityRouteStore: &capabilityRouteStore{Store: base, bundle: bundle, activeAppID: targetID},
		target:               store.AppRuntime{AppID: targetID, AccountID: base.accountID, AppFamilyID: familyID, Kind: store.AppKindUnifiedApp, Status: store.AppStatusActive, Version: "1.0.0", BundleDigest: digest},
		binding:              models.UnifiedAppBinding{Alias: "lookup", AppID: targetID, AppFamilyID: familyID, SourceHash: bundle.SourceHash, BundleDigest: digest},
	}
	server.store = fixture
	consumer := auth.RuntimeIdentity{
		AccountID:   base.accountID,
		AppID:       uuid.New(),
		AppFamilyID: uuid.New(),
		TokenID:     uuid.New(),
		PrincipalID: uuid.New(),
		Kind:        store.AppKindSDK,
		TokenPolicy: store.AppTokenPolicy{AllowAll: true},
	}
	return server, fixture, consumer
}

// TestUnifiedAppAttachmentExecution records real authored execution under the target with consumer-token attribution.
func TestUnifiedAppAttachmentExecution(t *testing.T) {
	requireCapabilityWorkerForDarwin(t)
	server, fixture, consumer := newAttachedExecutionFixture(t)
	targetID := fixture.target.AppID
	result, err := server.ExecuteAttachedUnifiedApp(context.Background(), consumer, "lookup", json.RawMessage(`{"value":"works"}`))
	// A successful call must use the durable executor, including its terminal output and trace identity.
	if err != nil {
		t.Fatal(err)
	}
	var envelope capabilityExecutionEnvelope
	// Returned execution payloads must conform to the capability execution envelope contract.
	if err := json.Unmarshal(result, &envelope); err != nil {
		t.Fatal(err)
	}
	// Delegated execution must retain both the caller's token attribution and durable principal identity.
	if envelope.Status != "succeeded" || string(envelope.Output) != `{"value":"works"}` || fixture.record.AppID != targetID || fixture.record.AppTokenID != consumer.TokenID || fixture.record.PrincipalID != consumer.PrincipalID {
		t.Fatalf("result=%s record=%+v", result, fixture.record)
	}
	fixture.activeAppID = uuid.New()
	// Promotion revokes new traffic to the old pinned target without replaying the call.
	if _, err := server.ExecuteAttachedUnifiedApp(context.Background(), consumer, "lookup", json.RawMessage(`{}`)); err == nil {
		t.Fatal("promoted-away target executed")
	}
}

// principalCapturingAttachmentStore intercepts reservation before any sandbox worker starts
// so delegated principal propagation can be verified without host isolation requirements.
type principalCapturingAttachmentStore struct {
	*attachedExecutionFixture
	captured store.ExecutionResult
	called   bool
	err      error
}

// CreateExecutionResult captures the delegated reservation record and stops execution before worker spawn.
func (s *principalCapturingAttachmentStore) CreateExecutionResult(_ context.Context, record store.ExecutionResult) error {
	s.captured = record
	s.called = true
	return s.err
}

// TestExecuteAttachedUnifiedAppPropagatesPrincipalID verifies delegated cross-app runs carry
// the caller's durable PrincipalID into the child execution reservation without skipping on macOS.
func TestExecuteAttachedUnifiedAppPropagatesPrincipalID(t *testing.T) {
	server, fixture, consumer := newAttachedExecutionFixture(t)
	targetID := fixture.target.AppID
	familyID := fixture.target.AppFamilyID
	stopErr := errors.New("stop after reservation capture")
	captureStore := &principalCapturingAttachmentStore{attachedExecutionFixture: fixture, err: stopErr}
	server.store = captureStore

	_, err := server.ExecuteAttachedUnifiedApp(context.Background(), consumer, "lookup", json.RawMessage(`{"value":"hello"}`))
	// Returning the sentinel reservation error must cause delegated execution to fail closed.
	if err == nil {
		t.Fatal("expected ExecuteAttachedUnifiedApp to fail when reservation returns sentinel error")
	}
	// Ensure execution reached durable reservation before aborting.
	if !captureStore.called {
		t.Fatal("expected CreateExecutionResult to be called for delegated execution")
	}
	// Delegated cross-app reservation must target the pinned child app and family.
	if captureStore.captured.AppID != targetID || captureStore.captured.AppFamilyID != familyID {
		t.Fatalf("delegated target mismatch: app=%v family=%v, want app=%v family=%v", captureStore.captured.AppID, captureStore.captured.AppFamilyID, targetID, familyID)
	}
	// Delegated reservation must retain the caller's token ID for audit attribution.
	if captureStore.captured.AppTokenID != consumer.TokenID {
		t.Fatalf("delegated AppTokenID = %v, want %v", captureStore.captured.AppTokenID, consumer.TokenID)
	}
	// Delegated reservation must retain the caller's durable principal for checkpointing and token rotation.
	if captureStore.captured.PrincipalID != consumer.PrincipalID {
		t.Fatalf("delegated PrincipalID = %v, want %v", captureStore.captured.PrincipalID, consumer.PrincipalID)
	}
}
