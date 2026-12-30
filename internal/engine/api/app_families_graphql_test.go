package api

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

type appFamilyGraphQLTestStore struct {
	*artifactReferenceGraphQLTestStore
	family        store.AppFamilyCatalogItem
	limit, offset int
	kind          string
	archived      bool
}

// ListAuthorizedAppFamilies records the paginated family query and returns one storage-owned aggregate.
func (s *appFamilyGraphQLTestStore) ListAuthorizedAppFamilies(_ context.Context, accountID uuid.UUID, scope accesscontrol.AuthorizedScope, kind, _ string, archived bool, limit, offset int) ([]store.AppFamilyCatalogItem, int, error) {
	// Family discovery must retain the authenticated actor's account and app.read scope.
	if accountID != s.accountID || !scope.All {
		return nil, 0, fmt.Errorf("unexpected catalogue authorization scope")
	}
	s.kind, s.archived, s.limit, s.offset = kind, archived, limit, offset
	return []store.AppFamilyCatalogItem{s.family}, 1, nil
}

// ListAuthorizedAppsByFamily retains immutable sibling rows for the UI version selector.
func (s *appFamilyGraphQLTestStore) ListAuthorizedAppsByFamily(_ context.Context, accountID, familyID uuid.UUID, _ accesscontrol.AuthorizedScope) ([]store.AppCatalogItem, error) {
	items := []store.AppCatalogItem{}
	for _, scope := range s.mockScopes {
		// The selector must remain confined to its exact account and logical family.
		if scope.AccountID == accountID && scope.AppFamilyID == familyID {
			items = append(items, appCatalogItemFromTestScope(scope))
		}
	}
	return items, nil
}

// TestAppFamiliesPreserveUIVersionQueries exercises grouped Capability App discovery beside version detail queries.
func TestAppFamiliesPreserveUIVersionQueries(t *testing.T) {
	kind := store.AppKindUnifiedApp
	account, family, oldID, newID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	latestCreatedAt := time.Now().UTC()
	updatedAt := latestCreatedAt.Add(time.Hour)
	fixture := &workspaceTestStore{accountID: account, mockScopes: map[uuid.UUID]*store.AppRuntime{
		oldID: {AccountID: account, AppFamilyID: family, AppID: oldID, Kind: kind, Name: "Support:Tools", Version: "1", CreatedAt: latestCreatedAt.Add(-time.Minute)},
		newID: {AccountID: account, AppFamilyID: family, AppID: newID, Kind: kind, Name: "Support:Tools", Version: "2", CreatedAt: latestCreatedAt},
	}}
	s := &appFamilyGraphQLTestStore{
		artifactReferenceGraphQLTestStore: &artifactReferenceGraphQLTestStore{workspaceTestStore: fixture},
		family: store.AppFamilyCatalogItem{
			AppFamilyID: family, Name: "Support:Tools", Kind: kind, TargetLanguage: "typescript", VersionCount: 2,
			LatestAppID: newID, LatestVersion: "2", LatestStatus: store.AppStatusActive, LatestCreatedAt: &latestCreatedAt, UpdatedAt: updatedAt,
		},
	}
	h := mountMCPGraphQLTestHandler(t, s)
	data := doMCPGraphQLRequest(t, h, fmt.Sprintf(`query {
    appFamilies(kind:%q,limit:1,offset:0) { total items { app_family_id name kind target_language version_count latest_version latest_version_id latest_status latest_created_at updated_at } }
    apps(kind:%q,limit:20,offset:0) { total items { app_id app_family_id version } }
    app(app_id:%q) { app_id version }
    appVersions(app_family_id:%q) { app_id version }
   }`, kind, kind, oldID.String(), family.String()))
	grouped := data["appFamilies"].(map[string]any)
	items := grouped["items"].([]any)
	// The GraphQL layer must forward the requested family page without changing its grouped total.
	if grouped["total"] != float64(1) || len(items) != 1 || s.kind != string(kind) || s.archived || s.limit != 1 || s.offset != 0 {
		t.Fatalf("grouped page: %#v", grouped)
	}
	item := items[0].(map[string]any)
	// Grouping preserves logical identity and deterministic latest-version presentation.
	if item["app_family_id"] != family.String() || item["version_count"] != float64(2) || item["latest_version_id"] != newID.String() || item["latest_version"] != "2" {
		t.Fatalf("family: %#v", item)
	}
	// App updates must remain distinct from immutable version publication timestamps.
	if item["updated_at"] != updatedAt.Format(mcpGraphQLTimeFormat) || item["latest_created_at"] != latestCreatedAt.Format(mcpGraphQLTimeFormat) {
		t.Fatalf("family timestamps: %#v", item)
	}
	if item["kind"] != string(kind) {
		t.Fatalf("family kind: %#v", item)
	}
	versions := data["apps"].(map[string]any)
	// Version lists and sibling selectors must retain both immutable versions.
	if versions["total"] != float64(2) || len(versions["items"].([]any)) != 2 || len(data["appVersions"].([]any)) != 2 {
		t.Fatalf("UI version queries changed: %#v", data)
	}
	exact := data["app"].(map[string]any)
	// Detail navigation must remain bound to the exact version ID requested.
	if exact["app_id"] != oldID.String() || exact["version"] != "1" {
		t.Fatalf("UI detail changed: %#v", exact)
	}
}

// TestArchivedAppFamilyProjectsDeletionTime keeps archive identity separate from executable version metadata.
func TestArchivedAppFamilyProjectsDeletionTime(t *testing.T) {
	archivedAt := time.Now().UTC()
	result := appFamilySummaryFields(store.AppFamilyCatalogItem{
		AppFamilyID: uuid.New(), Name: "retired", Kind: store.AppKindUnifiedApp, ArchivedAt: &archivedAt,
	})
	// Archive rows expose the deletion timestamp without any active latest version ID.
	if result["archived_at"] == nil || result["latest_version_id"] != nil {
		t.Fatalf("archived family projection: %#v", result)
	}
}

// TestCapabilityAppFamilyProjectsLatestVersion verifies family navigation remains bound to one exact version.
func TestCapabilityAppFamilyProjectsLatestVersion(t *testing.T) {
	appID := uuid.New()
	createdAt := time.Now().UTC()
	result := appFamilySummaryFields(store.AppFamilyCatalogItem{
		AppFamilyID: uuid.New(), Name: "billing-ops", Kind: store.AppKindUnifiedApp, TargetLanguage: "typescript", VersionCount: 2,
		LatestAppID: appID, LatestVersion: "2.0.0", LatestStatus: store.AppStatusActive, LatestCreatedAt: &createdAt,
	})
	// Latest metadata must expose exact version identity and creation timestamp.
	if result["latest_version_id"] != appID.String() || result["latest_version"] != "2.0.0" || result["latest_created_at"] == "" {
		t.Fatalf("latest capability app projection: %#v", result)
	}
}
