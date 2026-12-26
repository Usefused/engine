package api

import (
	"context"
	"encoding/json"
	goruntime "runtime"
	"testing"

	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

type unifiedAppBundleControlStore struct {
	store.Store
	app      store.App
	family   store.AppFamily
	endpoint fusedobject.Endpoint
}

// GetApp returns only the exact version owned by this control fixture.
func (fixture *unifiedAppBundleControlStore) GetApp(_ context.Context, appID uuid.UUID) (*store.App, error) {
	// A wrong app identity must never inherit fixture authorization.
	if appID != fixture.app.AppID {
		return nil, store.ErrAppNotFound
	}
	return &fixture.app, nil
}

// GetAppFamily returns the immutable delivery kind for this test version.
func (fixture *unifiedAppBundleControlStore) GetAppFamily(_ context.Context, familyID uuid.UUID) (*store.AppFamily, error) {
	// Only the version's own family can establish Unified App delivery.
	if familyID != fixture.family.AppFamilyID {
		return nil, store.ErrAppFamilyNotFound
	}
	return &fixture.family, nil
}

// requireCapabilityWorkerForDarwin skips process-dependent API tests only when macOS forbids nested isolation.
func requireCapabilityWorkerForDarwin(t *testing.T) {
	t.Helper()
	// Linux CI must prove the production namespace path works; macOS local sandboxes may forbid nesting.
	if goruntime.GOOS == "darwin" && !sandbox.IsCapabilityWorkerAvailable(context.Background()) {
		t.Skip("nested capability worker isolation is unavailable on this Darwin host")
	}
}

// newUnifiedAppBundleControlFixture builds one active Unified App version with a single exact selected service operation.
func newUnifiedAppBundleControlFixture(t *testing.T) (*unifiedAppBundleControlStore, chi.Router) {
	t.Helper()
	accountID, familyID, appID := uuid.New(), uuid.New(), uuid.New()
	serviceID, versionID, endpointID := uuid.New(), uuid.New(), uuid.New()
	selections, err := json.Marshal([]models.SDKSelection{{
		ServiceID: serviceID, ServiceVersionID: versionID, SchemaVersion: models.AppSelectionSchemaVersion,
		EndpointIDs: []uuid.UUID{endpointID},
	}})
	// The fixture must use the same versioned scope codec as production app rows.
	if err != nil {
		t.Fatal(err)
	}
	fixture := &unifiedAppBundleControlStore{
		app: store.App{AppID: appID, AppFamilyID: familyID, AccountID: accountID, SourceHash: "sha256:source", Status: store.AppStatusActive,
			ScopeSchemaVersion: models.AppScopeSchemaVersion, Selections: selections},
		family:   store.AppFamily{AppFamilyID: familyID, AccountID: accountID, Kind: store.AppKindUnifiedApp},
		endpoint: fusedobject.Endpoint{ID: endpointID, Name: "customers.create"},
	}
	return fixture, newControlTestRouter(accountID)
}
