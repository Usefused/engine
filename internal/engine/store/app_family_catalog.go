package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/google/uuid"
)

// AppFamilyCatalogItem describes one logical Capability App and its latest presentation metadata.
type AppFamilyCatalogItem struct {
	AppFamilyID     uuid.UUID
	Name            string
	Kind            AppKind
	TargetLanguage  string
	VersionCount    int
	LatestAppID     uuid.UUID
	LatestVersion   string
	LatestStatus    AppStatus
	LatestCreatedAt *time.Time
	UpdatedAt       time.Time
	ActiveAppID     uuid.UUID
	ActiveVersion   string
	ArchivedAt      *time.Time
}

// AppFamilyCatalogRepository keeps application grouping and authorized pagination in Engine persistence.
type AppFamilyCatalogRepository interface {
	ListAuthorizedAppFamilies(context.Context, uuid.UUID, accesscontrol.AuthorizedScope, string, string, bool, int, int) ([]AppFamilyCatalogItem, int, error)
}

const appFamilyCatalogWhere = `
 WHERE family.account_id = $1
 AND ($2 = '' OR family.kind = $2)
 AND ($3 = '' OR family.display_name ILIKE '%' || $3 || '%')
 AND (($4 AND family.archived_at IS NOT NULL) OR (NOT $4 AND family.archived_at IS NULL))
 AND ($5 OR family.app_family_id = ANY($6::uuid[]))`

// normalizeAppFamilyCatalogueView admits only empty or Capability App kind filters.
func normalizeAppFamilyCatalogueView(kind string) (string, bool) {
	// Clean-slate v1 persists only Capability App families.
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "":
		return "", true
	case string(AppKindUnifiedApp):
		return AppKindUnifiedApp.String(), true
	default:
		return "", false
	}
}

// ListAuthorizedAppFamilies applies account/RBAC filters and newest-activity ordering before pagination.
func (s *postgresStore) ListAuthorizedAppFamilies(ctx context.Context, accountID uuid.UUID, scope accesscontrol.AuthorizedScope, kind, search string, archived bool, limit, offset int) ([]AppFamilyCatalogItem, int, error) {
	kind, valid := normalizeAppFamilyCatalogueView(kind)
	// Invalid kinds must not silently broaden the catalogue to other adapters.
	if !valid {
		return nil, 0, ErrInvalidAppKind
	}
	// Empty grants cannot fall back to workspace-wide discovery or reveal totals.
	if !scope.All && len(scope.IDs) == 0 {
		return []AppFamilyCatalogItem{}, 0, nil
	}
	args := []any{accountID, kind, strings.TrimSpace(search), archived, scope.All, scope.IDs}
	// One account-scoped scan computes counts and latest publication; the later family/publication timestamp describes catalogue updates without per-row lookups.
	rows, err := s.db.Query(ctx, `
 WITH version_catalog AS (
   SELECT app.app_family_id, app.account_id, app.app_id, app.version, app.status, app.created_at,
          COUNT(*) OVER (PARTITION BY app.app_family_id) AS version_count,
          ROW_NUMBER() OVER (PARTITION BY app.app_family_id ORDER BY app.created_at DESC, app.app_id DESC) AS version_rank
   FROM fused_apps app
   WHERE app.account_id = $1
 )
 SELECT family.app_family_id, family.display_name, family.kind, COALESCE(family.target_language, ''),
 COALESCE(latest.version_count, 0),
 COALESCE(latest.app_id, '00000000-0000-0000-0000-000000000000'::uuid), COALESCE(latest.version, ''),
 COALESCE(latest.status, ''), latest.created_at,
 COALESCE(active.app_id, '00000000-0000-0000-0000-000000000000'::uuid), COALESCE(active.version, ''),
 family.archived_at, GREATEST(family.updated_at, latest.created_at)
 FROM fused_app_families family
 LEFT JOIN version_catalog latest ON latest.app_family_id = family.app_family_id
   AND latest.account_id = family.account_id AND latest.version_rank = 1
 LEFT JOIN fused_apps active ON active.app_id = family.unified_active_app_id
   AND active.app_family_id = family.app_family_id AND active.account_id = family.account_id
 `+appFamilyCatalogWhere+`
 -- Publication, family changes, and archival share one stable newest-first catalogue order.
 ORDER BY GREATEST(family.archived_at, family.updated_at, latest.created_at) DESC, family.app_family_id DESC
 LIMIT $7 OFFSET $8`, append(args, limit, offset)...)
	// Query failures must never be presented as an empty successful catalogue.
	if err != nil {
		return nil, 0, fmt.Errorf("list app families: %w", err)
	}
	defer rows.Close()
	items := make([]AppFamilyCatalogItem, 0)
	for rows.Next() {
		var item AppFamilyCatalogItem
		// The fixed projection contains only Capability App family metadata and its active promoted pointer.
		if err := rows.Scan(&item.AppFamilyID, &item.Name, &item.Kind, &item.TargetLanguage, &item.VersionCount,
			&item.LatestAppID, &item.LatestVersion, &item.LatestStatus, &item.LatestCreatedAt,
			&item.ActiveAppID, &item.ActiveVersion, &item.ArchivedAt, &item.UpdatedAt); err != nil {
			return nil, 0, fmt.Errorf("scan app family: %w", err)
		}
		items = append(items, item)
	}
	// Interrupted reads must not return partial version counts as authoritative results.
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	var total int
	err = s.db.QueryRow(ctx, `SELECT COUNT(*) FROM fused_app_families family`+appFamilyCatalogWhere, args...).Scan(&total)
	return items, total, err
}

// ListAuthorizedAppFamilies forwards actor-specific reads without caching or regrouping version rows.
func (s *cachedStore) ListAuthorizedAppFamilies(ctx context.Context, accountID uuid.UUID, scope accesscontrol.AuthorizedScope, kind, search string, archived bool, limit, offset int) ([]AppFamilyCatalogItem, int, error) {
	repository, ok := s.Store.(AppFamilyCatalogRepository)
	// Missing storage support must fail closed rather than paginate before authorization.
	if !ok {
		return nil, 0, errAppCatalogUnavailable
	}
	return repository.ListAuthorizedAppFamilies(ctx, accountID, scope, kind, search, archived, limit, offset)
}

var _ AppFamilyCatalogRepository = (*postgresStore)(nil)
var _ AppFamilyCatalogRepository = (*cachedStore)(nil)
