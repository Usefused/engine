package store

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/Usefused/engine/internal/shared/models"
)

// usageIndexMockConfigStore/usageIndexMockStore are narrow test doubles for
// WorkspaceSDKServiceImpacts/WorkspaceSDKSelectionsByServiceVersion --
// intentionally separate from config_repository_test.go's fixtures since
// this file is a regression pin for the api->store extraction (task #38),
// not a general ConfigRepository/Store test suite.
type usageIndexMockConfigStore struct {
	ConfigRepository
	states  []ConfigState
	listErr error
}

// ListConfigStates mirrors the repository kind filter for bounded impact scans.
func (m *usageIndexMockConfigStore) ListConfigStates(ctx context.Context, configType ConfigType) ([]ConfigState, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	// The fixture mirrors the repository's kind filter so bounded multi-kind scans do not duplicate rows.
	out := make([]ConfigState, 0)
	for _, state := range m.states {
		if state.ConfigType == configType {
			out = append(out, state)
		}
	}
	return out, nil
}

type usageIndexMockBatchStore struct {
	Store
	scopes    map[uuid.UUID]*AppRuntime
	batchErr  error
	batchedAt [][]uuid.UUID
}

func (m *usageIndexMockBatchStore) ListAppRuntimes(ctx context.Context, appIDs []uuid.UUID) (map[uuid.UUID]*AppRuntime, error) {
	m.batchedAt = append(m.batchedAt, appIDs)
	if m.batchErr != nil {
		return nil, m.batchErr
	}
	out := make(map[uuid.UUID]*AppRuntime)
	for _, id := range appIDs {
		if scope, ok := m.scopes[id]; ok {
			out[id] = scope
		}
	}
	return out, nil
}

func selectionsJSON(t *testing.T, selections []models.SDKSelection) []byte {
	t.Helper()
	data, err := json.Marshal(selections)
	if err != nil {
		t.Fatalf("marshal selections: %v", err)
	}
	return data
}

// TestWorkspaceSDKServiceImpacts_BatchPath_SortedDedupedConfigKeys is a
// regression pin for the pre-extraction behavior (originally tested only
// indirectly through internal/engine/api's plan-impact handler tests):
// WorkspaceSDKServiceImpacts must still return one sorted config-key list per
// (service, version), using the batched ListAppRuntimes path when the
// concrete Store supports it.
func TestWorkspaceSDKServiceImpacts_BatchPath_SortedDedupedConfigKeys(t *testing.T) {
	serviceID, versionID := uuid.New(), uuid.New()
	artifactA, artifactB := uuid.New(), uuid.New()

	batchStore := &usageIndexMockBatchStore{scopes: map[uuid.UUID]*AppRuntime{
		artifactA: {AppID: artifactA, Selections: selectionsJSON(t, []models.SDKSelection{{ServiceID: serviceID, ServiceVersionID: versionID}})},
		artifactB: {AppID: artifactB, Selections: selectionsJSON(t, []models.SDKSelection{{ServiceID: serviceID, ServiceVersionID: versionID}})},
	}}
	configStore := &usageIndexMockConfigStore{states: []ConfigState{
		{ConfigKey: "unified_app:zebra", ConfigType: ConfigTypeUnifiedApp, LatestResourceID: &artifactA},
		{ConfigKey: "unified_app:apple", ConfigType: ConfigTypeUnifiedApp, LatestResourceID: &artifactB},
	}}

	impacts, err := WorkspaceSDKServiceImpacts(context.Background(), configStore, batchStore)
	if err != nil {
		t.Fatalf("WorkspaceSDKServiceImpacts: %v", err)
	}
	keys := impacts[serviceID][versionID]
	if len(keys) != 2 || keys[0] != "unified_app:apple" || keys[1] != "unified_app:zebra" {
		t.Fatalf("expected sorted [unified_app:apple unified_app:zebra], got %#v", keys)
	}
	if len(batchStore.batchedAt) != 1 || len(batchStore.batchedAt[0]) != 2 {
		t.Fatalf("expected exactly one batched lookup covering both artifacts, got %#v", batchStore.batchedAt)
	}
}

// TestWorkspaceServiceImpactsIncludesExecution keeps service removal aware of hosted execute provider scope.
func TestWorkspaceServiceImpactsIncludesExecution(t *testing.T) {
	serviceID, versionID, appID := uuid.New(), uuid.New(), uuid.New()
	configStore := &usageIndexMockConfigStore{states: []ConfigState{{ConfigKey: "unified_app:greeting:1.0.0", ConfigType: ConfigTypeUnifiedApp, LatestResourceID: &appID}}}
	batchStore := &usageIndexMockBatchStore{scopes: map[uuid.UUID]*AppRuntime{appID: {
		AppID: appID, Selections: selectionsJSON(t, []models.SDKSelection{{ServiceID: serviceID, ServiceVersionID: versionID}}),
	}}}
	impacts, err := WorkspaceSDKServiceImpacts(context.Background(), configStore, batchStore)
	// Deactivating a provider must include the exact hosted App config that still selects it.
	if err != nil || len(impacts[serviceID][versionID]) != 1 || impacts[serviceID][versionID][0] != "unified_app:greeting:1.0.0" {
		t.Fatalf("Unified App impact = %#v, error = %v", impacts, err)
	}
}

// TestWorkspaceSDKSelectionsByServiceVersion_PreservesEndpointDetail is the
// endpoint-narrowing for changelog notifications depends on: unlike
// WorkspaceSDKServiceImpacts, the detailed base must keep each config's full
// SDKSelection (SelectAll / EndpointIDs), not just its key.
func TestWorkspaceSDKSelectionsByServiceVersion_PreservesEndpointDetail(t *testing.T) {
	serviceID, versionID := uuid.New(), uuid.New()
	appID := uuid.New()
	endpointID := uuid.New()

	batchStore := &usageIndexMockBatchStore{scopes: map[uuid.UUID]*AppRuntime{
		appID: {AppID: appID, Selections: selectionsJSON(t, []models.SDKSelection{
			{ServiceID: serviceID, ServiceVersionID: versionID, EndpointIDs: []uuid.UUID{endpointID}},
		})},
	}}
	configStore := &usageIndexMockConfigStore{states: []ConfigState{
		{ConfigKey: "unified_app:restricted", ConfigType: ConfigTypeUnifiedApp, LatestResourceID: &appID},
	}}

	detailed, err := WorkspaceSDKSelectionsByServiceVersion(context.Background(), configStore, batchStore)
	if err != nil {
		t.Fatalf("WorkspaceSDKSelectionsByServiceVersion: %v", err)
	}
	matches := detailed[serviceID][versionID]
	if len(matches) != 1 || matches[0].ConfigKey != "unified_app:restricted" {
		t.Fatalf("expected one match for unified_app:restricted, got %#v", matches)
	}
	if len(matches[0].Selection.EndpointIDs) != 1 || matches[0].Selection.EndpointIDs[0] != endpointID {
		t.Fatalf("expected the raw EndpointIDs selection preserved, got %#v", matches[0].Selection)
	}

	// collapseToConfigKeys (WorkspaceSDKServiceImpacts' own implementation)
	// must still reduce this down to just the config key.
	collapsed := collapseToConfigKeys(detailed)
	if keys := collapsed[serviceID][versionID]; len(keys) != 1 || keys[0] != "unified_app:restricted" {
		t.Fatalf("expected collapseToConfigKeys to project down to [unified_app:restricted], got %#v", keys)
	}
}

func TestWorkspaceSDKServiceImpacts_NoConfigStates_EmptyResult(t *testing.T) {
	batchStore := &usageIndexMockBatchStore{}
	configStore := &usageIndexMockConfigStore{}

	impacts, err := WorkspaceSDKServiceImpacts(context.Background(), configStore, batchStore)
	if err != nil {
		t.Fatalf("WorkspaceSDKServiceImpacts: %v", err)
	}
	if len(impacts) != 0 {
		t.Fatalf("expected empty result for no config states, got %#v", impacts)
	}
}

func TestWorkspaceSDKServiceImpacts_ConfigStateWithoutLatestResourceID_Skipped(t *testing.T) {
	batchStore := &usageIndexMockBatchStore{}
	configStore := &usageIndexMockConfigStore{states: []ConfigState{
		{ConfigKey: "unified_app:no-resource", ConfigType: ConfigTypeUnifiedApp, LatestResourceID: nil},
	}}

	impacts, err := WorkspaceSDKServiceImpacts(context.Background(), configStore, batchStore)
	if err != nil {
		t.Fatalf("WorkspaceSDKServiceImpacts: %v", err)
	}
	if len(impacts) != 0 {
		t.Fatalf("expected a config state with no LatestResourceID to be skipped, got %#v", impacts)
	}
}
