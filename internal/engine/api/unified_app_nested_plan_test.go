package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
)

type nestedPlanStore struct {
	*executionHTTPTestStore
	bindings []models.UnifiedAppBinding
}

// ResolveUnifiedAppBindings supplies the current exact child identity for plan/apply revalidation.
func (fixture *nestedPlanStore) ResolveUnifiedAppBindings(context.Context, uuid.UUID, map[string]models.UnifiedAppReference) ([]models.UnifiedAppBinding, error) {
	return fixture.bindings, nil
}

// ReadUnifiedAppBindings is unused by control-plane tests and cannot grant runtime authority here.
func (*nestedPlanStore) ReadUnifiedAppBindings(context.Context, uuid.UUID, uuid.UUID) ([]models.UnifiedAppBinding, error) {
	return nil, store.ErrAppNotFound
}

// TestUnifiedAppNestedPlanRejectsLegacyV1Source verifies removed v1 inline nested config plans
// return a 400 migration error pointing to v2 fused/apps/*.ts authoring.
func TestUnifiedAppNestedPlanRejectsLegacyV1Source(t *testing.T) {
	child := models.UnifiedAppBinding{Alias: "child", Name: "Child", Version: "1.0.0", AppID: uuid.New(), AppFamilyID: uuid.New(), SourceHash: "sha256:child", BundleDigest: store.UnifiedAppBundleDigest([]byte("child"))}
	workspace := &nestedPlanStore{executionHTTPTestStore: &executionHTTPTestStore{&workspaceTestStore{accountID: uuid.New(), workspaceID: uuid.New()}}, bindings: []models.UnifiedAppBinding{child}}
	configs := &mockConfigStore{}
	router := newControlTestRouter(workspace.accountID)
	router.Post("/unified-app-config/plan", UnifiedAppConfigPlanHandler(configs, workspace, &mockRegistryClient{}))
	router.Post("/unified-app-config/apply", UnifiedAppConfigApplyHandler(configs, workspace, nil, &mockRegistryClient{}))
	body, _ := json.Marshal(map[string]any{"source_hash": "sha256:parent", "config_key": "unified_app:Parent:1.0.0", "owner_team": "platform", "config": map[string]any{
		"apiVersion": "fused/v1", "kind": "unified_app", "name": "Parent", "version": "1.0.0", "bucket": "default", "source": "export default {};",
		"unified_apps": map[string]any{"child": map[string]any{"name": "Child", "version": "1.0.0"}},
	}})
	request := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", bytes.NewReader(body))
	request.Header.Set("X-API-Key", "fsk_test")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	// Legacy inline v1 config plan must fail with 400 migration guidance and zero created plan.
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "export default app(...)") || configs.createdPlan != nil {
		t.Fatalf("plan=%d %s", response.Code, response.Body.String())
	}
}
