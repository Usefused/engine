package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.opentelemetry.io/otel"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
)

type WorkspaceService struct {
	ID               uuid.UUID
	ServiceID        uuid.UUID
	ServiceSlug      string
	Version          string
	ServiceVersionID uuid.UUID
	ServiceName      string
	RegistrySource   string
	AddedBy          uuid.UUID
	CreatedAt        time.Time
}

// WorkspaceServiceRegistryStore tracks whether each activated workspace service originated from Local or Cloud Registry.
type WorkspaceServiceRegistryStore interface {
	SetWorkspaceServiceRegistrySource(ctx context.Context, serviceID uuid.UUID, source string) error
	GetWorkspaceServiceRegistrySources(ctx context.Context, serviceIDs []uuid.UUID) (map[uuid.UUID]string, error)
}

// SetWorkspaceServiceRegistrySource pins an activated service to either 'local' or 'cloud' Registry authority.
func (s *postgresStore) SetWorkspaceServiceRegistrySource(ctx context.Context, serviceID uuid.UUID, source string) error {
	normalized := normalizeWorkspaceRegistrySource(source)
	// Reject unrecognized source labels rather than writing invalid provenance metadata.
	if normalized == "" || serviceID == uuid.Nil {
		return errors.New("valid service_id and registry_source ('local' or 'cloud') are required")
	}
	_, err := s.db.Exec(ctx, `
		UPDATE fused_workspace_services
		SET registry_source = $2
		WHERE service_id = $1
	`, serviceID, normalized)
	return err
}

// GetWorkspaceServiceRegistrySources resolves the pinned Registry origin for a batch of workspace service IDs.
func (s *postgresStore) GetWorkspaceServiceRegistrySources(ctx context.Context, serviceIDs []uuid.UUID) (map[uuid.UUID]string, error) {
	result := make(map[uuid.UUID]string, len(serviceIDs))
	// Empty lookups avoid unnecessary PostgreSQL round trips.
	if len(serviceIDs) == 0 {
		return result, nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT service_id, registry_source
		FROM fused_workspace_services
		WHERE service_id = ANY($1::uuid[])
	`, serviceIDs)
	if err != nil {
		return nil, fmt.Errorf("load workspace service registry sources: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var source string
		if err := rows.Scan(&id, &source); err != nil {
			return nil, err
		}
		result[id] = normalizeWorkspaceRegistrySource(source)
	}
	return result, rows.Err()
}

// normalizeWorkspaceRegistrySource admits only canonical 'local' and 'cloud' provenance values.
func normalizeWorkspaceRegistrySource(source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "local":
		return "local"
	case "cloud":
		return "cloud"
	default:
		return ""
	}
}

type WorkspaceServiceVersion struct {
	ID               uuid.UUID
	ServiceID        uuid.UUID
	Version          string
	ServiceVersionID uuid.UUID
	Status           string
	EnabledBy        uuid.UUID
	CreatedAt        time.Time
	EnabledAt        time.Time
}

type workspaceServiceWriter interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

func (s *postgresStore) AddWorkspaceServiceVersion(
	ctx context.Context,
	serviceID uuid.UUID,
	serviceSlug string,
	version string,
	serviceVersionID uuid.UUID,
	serviceName string,
	enabledBy uuid.UUID,
) error {
	version = strings.TrimSpace(version)
	if version == "" {
		return ErrWorkspaceServiceVersionRequired
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("AddWorkspaceServiceVersion: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := upsertWorkspaceService(ctx, tx, serviceID, serviceSlug, serviceName, enabledBy); err != nil {
		return err
	}
	if err := enableWorkspaceServiceVersion(ctx, tx, serviceID, version, serviceVersionID, enabledBy); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("AddWorkspaceServiceVersion: commit: %w", err)
	}
	return nil
}

func (s *postgresStore) EnableWorkspaceServiceVersion(
	ctx context.Context,
	serviceID uuid.UUID,
	version string,
	serviceVersionID uuid.UUID,
	enabledBy uuid.UUID,
) error {
	return enableWorkspaceServiceVersion(ctx, s.db, serviceID, version, serviceVersionID, enabledBy)
}

func (s *postgresStore) DisableWorkspaceServiceVersion(
	ctx context.Context,
	serviceID uuid.UUID,
	version string,
) error {
	version = strings.TrimSpace(version)
	if version == "" {
		return ErrWorkspaceServiceVersionRequired
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("DisableWorkspaceServiceVersion: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := deleteWorkspaceServiceVersion(ctx, tx, serviceID, version); err != nil {
		return err
	}
	if err := deleteWorkspaceServiceIfNoVersions(ctx, tx, serviceID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("DisableWorkspaceServiceVersion: commit: %w", err)
	}
	return nil
}

// CountActiveServices returns the number of rows in fused_workspace_services.
// A workspace service with no enabled versions is auto-deleted, so every row
// in that table represents an active (routable) service.
func (s *postgresStore) CountActiveServices(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRow(ctx, `SELECT COUNT(*) FROM fused_workspace_services`).Scan(&n)
	return n, err
}

// CountProjectedActiveServices keeps membership checks in PostgreSQL. The
// caller supplies bounded desired/removable IDs from the validated plan; no
// workspace rows are loaded into Go merely to filter them.
func (s *postgresStore) CountProjectedActiveServices(ctx context.Context, desiredIDs, removableIDs []uuid.UUID) (int, int, error) {
	var current, desiredActive, removableActive int
	err := s.db.QueryRow(ctx, `
		SELECT COUNT(*),
			COUNT(*) FILTER (WHERE service_id = ANY($1::uuid[])),
			COUNT(*) FILTER (WHERE service_id = ANY($2::uuid[]))
		FROM fused_workspace_services
	`, desiredIDs, removableIDs).Scan(&current, &desiredActive, &removableActive)
	if err != nil {
		return 0, 0, fmt.Errorf("count projected active services: %w", err)
	}
	projected := current - removableActive + len(desiredIDs) - desiredActive
	return current, projected, nil
}

func (s *postgresStore) ListWorkspaceServiceVersions(
	ctx context.Context,
	serviceID uuid.UUID,
) ([]WorkspaceServiceVersion, error) {
	grouped, err := s.ListWorkspaceServiceVersionsForServices(ctx, []uuid.UUID{serviceID})
	if err != nil {
		return nil, err
	}
	return grouped[serviceID], nil
}

func (s *postgresStore) ListWorkspaceServiceVersionsForServices(
	ctx context.Context,
	serviceIDs []uuid.UUID,
) (map[uuid.UUID][]WorkspaceServiceVersion, error) {
	out := map[uuid.UUID][]WorkspaceServiceVersion{}
	if len(serviceIDs) == 0 {
		return out, nil
	}
	rows, err := s.db.Query(ctx, listWorkspaceServiceVersionsSQL, serviceIDs)
	if err != nil {
		return nil, fmt.Errorf("ListWorkspaceServiceVersionsForServices: query: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		version, err := scanWorkspaceServiceVersion(rows)
		if err != nil {
			return nil, err
		}
		out[version.ServiceID] = append(out[version.ServiceID], version)
	}
	return out, rows.Err()
}

func (s *postgresStore) ListWorkspaceServices(
	ctx context.Context,
	names []string,
) ([]WorkspaceService, error) {
	query, args := listWorkspaceServicesQuery(names)
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("ListWorkspaceServices: query: %w", err)
	}
	defer rows.Close()
	var services []WorkspaceService
	for rows.Next() {
		service, err := scanWorkspaceService(rows)
		if err != nil {
			return nil, err
		}
		services = append(services, service)
	}
	return services, rows.Err()
}

func (s *postgresStore) ListAuthorizedWorkspaceServices(ctx context.Context, scope accesscontrol.AuthorizedScope, names []string) ([]WorkspaceService, error) {
	if !scope.All && len(scope.IDs) == 0 {
		return nil, nil
	}
	query := listWorkspaceServicesSQL + `
		` + authorizedWorkspaceServicesWhereSQL + `
		ORDER BY s.created_at DESC`
	rows, err := s.db.Query(ctx, query, scope.All, scope.IDs, names)
	if err != nil {
		return nil, fmt.Errorf("ListAuthorizedWorkspaceServices: query: %w", err)
	}
	defer rows.Close()
	var services []WorkspaceService
	for rows.Next() {
		service, err := scanWorkspaceService(rows)
		if err != nil {
			return nil, err
		}
		services = append(services, service)
	}
	return services, rows.Err()
}

// workspaceServiceSlugReferenceMatchSQL is the Engine's canonical matcher for
// public service slugs. Qualified references match only that provider; bare
// aliases may match a canonical suffix only when the ranked resolver finds one identity.
const workspaceServiceSlugReferenceMatchSQL = `(
	service.service_slug = input.key
	OR (input.key NOT LIKE '@%' AND service.service_slug LIKE '@%/%'
	    AND split_part(service.service_slug, '/', 2) = input.key)
)`

const workspaceServiceSlugReferencePrioritySQL = `CASE
	WHEN service.service_slug = input.key THEN 0
	ELSE 1
END`

// workspaceServiceResolutionSQL centralizes matching, exact-slug priority, and
// fail-closed ambiguity handling. Token issuance disables legacy display names
// because its public field is explicitly service_slug; workspace lookup keeps
// them for interactive compatibility without allowing a name to shadow a slug.
func workspaceServiceResolutionSQL(inputRelation string, includeDisplayNames bool) string {
	return workspaceServiceResolutionWithMatchSQL(inputRelation, includeDisplayNames, workspaceServiceSlugReferenceMatchSQL)
}

// workspaceServiceResolutionWithMatchSQL shares ambiguity handling while generation separately admits legacy candidates for provider-proof validation.
func workspaceServiceResolutionWithMatchSQL(inputRelation string, includeDisplayNames bool, matchSQL string) string {
	slugMatchSQL := matchSQL
	prioritySQL := workspaceServiceSlugReferencePrioritySQL
	// Display names remain interactive aliases but cannot impersonate a provider-qualified reference.
	if includeDisplayNames {
		matchSQL = `(` + matchSQL + ` OR (input.key NOT LIKE '@%' AND service.service_name = input.key))`
		prioritySQL = `CASE
			WHEN service.service_slug = input.key THEN 0
			WHEN ` + slugMatchSQL + ` THEN 1
			ELSE 2
		END`
	}
	return `
	WITH service_reference_input AS (
		SELECT DISTINCT key FROM ` + inputRelation + `
	), candidates AS (
		SELECT input.key, service.service_id, ` + prioritySQL + ` AS match_priority
		FROM service_reference_input input
		JOIN fused_workspace_services service ON ` + matchSQL + `
	), ranked AS (
		SELECT candidates.*,
		       MIN(match_priority) OVER (PARTITION BY key) AS best_priority,
		       COUNT(*) OVER (PARTITION BY key, match_priority) AS priority_matches
		FROM candidates
	)
	SELECT key, service_id FROM ranked
	WHERE match_priority = best_priority AND priority_matches = 1`
}

var resolveWorkspaceServiceIDsByKeysSQL = workspaceServiceResolutionSQL(`unnest($1::text[]) AS input(key)`, true)

func (s *postgresStore) ResolveWorkspaceServiceIDsByKeys(ctx context.Context, keys []string) (map[string]uuid.UUID, error) {
	if len(keys) == 0 {
		return map[string]uuid.UUID{}, nil
	}
	rows, err := s.db.Query(ctx, resolveWorkspaceServiceIDsByKeysSQL, keys)
	if err != nil {
		return nil, fmt.Errorf("ResolveWorkspaceServiceIDsByKeys: query: %w", err)
	}
	defer rows.Close()
	resolved := make(map[string]uuid.UUID, len(keys))
	for rows.Next() {
		var key string
		var serviceID uuid.UUID
		if err := rows.Scan(&key, &serviceID); err != nil {
			return nil, fmt.Errorf("ResolveWorkspaceServiceIDsByKeys: scan: %w", err)
		}
		resolved[key] = serviceID
	}
	return resolved, rows.Err()
}

// ListWorkspaceServicesPage pushes pagination to the DB to avoid pulling all services into memory.
// It uses two queries (COUNT and SELECT) to satisfy the total items and the data for the given page.
// The same WHERE clause logic is shared between the two queries via listWorkspaceServicesQuery.
func (s *postgresStore) ListWorkspaceServicesPage(ctx context.Context, names []string, limit, offset int) ([]WorkspaceService, int, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.workspace_services.list_page")
	defer span.End()

	// 1. Get total count matching the names filter.
	countSQL := "SELECT COUNT(*) FROM fused_workspace_services s"
	var countArgs []any
	if len(names) > 0 {
		countSQL += " WHERE COALESCE(s.service_name, '') = ANY($1)"
		countArgs = append(countArgs, names)
	}
	var total int
	if err := s.db.QueryRow(ctx, countSQL, countArgs...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("ListWorkspaceServicesPage count: %w", err)
	}
	if total == 0 {
		return nil, 0, nil
	}

	// 2. Fetch the paginated data using a CTE to ensure LATERAL JOIN is only run for the current page.
	query := `
		WITH paged_services AS (
			SELECT id, service_id, service_slug, service_name, added_by, created_at
			FROM fused_workspace_services s`
	var args []any
	if len(names) > 0 {
		query += "\n\t\t\tWHERE COALESCE(s.service_name, '') = ANY($1)"
		args = append(args, names)
	}
	query += fmt.Sprintf(`
			ORDER BY created_at DESC
			LIMIT $%d OFFSET $%d
		)
		SELECT s.id, s.service_id, COALESCE(s.service_slug, ''),
		       COALESCE(latest.version, ''),
		       COALESCE(latest.service_version_id, '00000000-0000-0000-0000-000000000000'::uuid),
		       COALESCE(s.service_name, ''),
		       COALESCE(s.added_by, '00000000-0000-0000-0000-000000000000'::uuid),
		       s.created_at
		FROM paged_services s
		JOIN LATERAL (
			SELECT version, service_version_id
			FROM fused_workspace_service_versions
			WHERE service_id = s.service_id
			  AND status <> 'deprecated'
			ORDER BY enabled_at DESC, id DESC
			LIMIT 1
		) latest ON true
		ORDER BY s.created_at DESC`, len(args)+1, len(args)+2)
	args = append(args, limit, offset)

	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("ListWorkspaceServicesPage query: %w", err)
	}
	defer rows.Close()

	var services []WorkspaceService
	for rows.Next() {
		service, err := scanWorkspaceService(rows)
		if err != nil {
			return nil, 0, err
		}
		services = append(services, service)
	}
	return services, total, rows.Err()
}

// WorkspaceServiceWebhookFilterStore extends workspace service paging with server-side webhook-event filtering.
type WorkspaceServiceWebhookFilterStore interface {
	ListAuthorizedWorkspaceServicesPageWithFilter(ctx context.Context, scope accesscontrol.AuthorizedScope, names []string, search string, hasWebhooks bool, limit, offset int) ([]WorkspaceService, int, error)
}

// ListAuthorizedWorkspaceServicesPage preserves exact reference filters for existing API and CLI callers.
func (s *postgresStore) ListAuthorizedWorkspaceServicesPage(ctx context.Context, scope accesscontrol.AuthorizedScope, names []string, limit, offset int) ([]WorkspaceService, int, error) {
	return s.searchAuthorizedWorkspaceServicesPage(ctx, scope, names, "", false, limit, offset)
}

// SearchAuthorizedWorkspaceServicesPage applies free-text search before counting and paging authorized rows.
func (s *postgresStore) SearchAuthorizedWorkspaceServicesPage(ctx context.Context, scope accesscontrol.AuthorizedScope, names []string, search string, limit, offset int) ([]WorkspaceService, int, error) {
	return s.searchAuthorizedWorkspaceServicesPage(ctx, scope, names, search, false, limit, offset)
}

// ListAuthorizedWorkspaceServicesPageWithFilter applies authorization, search, and optional webhook availability before counting and paging.
func (s *postgresStore) ListAuthorizedWorkspaceServicesPageWithFilter(ctx context.Context, scope accesscontrol.AuthorizedScope, names []string, search string, hasWebhooks bool, limit, offset int) ([]WorkspaceService, int, error) {
	return s.searchAuthorizedWorkspaceServicesPage(ctx, scope, names, search, hasWebhooks, limit, offset)
}

// ListAuthorizedWorkspaceServicesPageWithFilter delegates webhook-filtered workspace service paging to the backing store.
func (s *cachedStore) ListAuthorizedWorkspaceServicesPageWithFilter(ctx context.Context, scope accesscontrol.AuthorizedScope, names []string, search string, hasWebhooks bool, limit, offset int) ([]WorkspaceService, int, error) {
	filterStore, ok := s.Store.(WorkspaceServiceWebhookFilterStore)
	// Fall back to unfiltered search only when webhook filtering was not requested.
	if !ok {
		if hasWebhooks {
			return nil, 0, fmt.Errorf("webhook service filtering is unavailable")
		}
		return s.Store.SearchAuthorizedWorkspaceServicesPage(ctx, scope, names, search, limit, offset)
	}
	return filterStore.ListAuthorizedWorkspaceServicesPageWithFilter(ctx, scope, names, search, hasWebhooks, limit, offset)
}

// Literal substring matching treats percent and underscore as user text, not SQL wildcard operators.
const workspaceServiceSearchSQL = ` AND ($4 = ''
	OR strpos(lower(COALESCE(s.service_name, '')), lower($4)) > 0
	OR strpos(lower(COALESCE(s.service_slug, '')), lower($4)) > 0)`

// Restrict to workspace services whose active (non-deprecated) contract snapshot declares at least one webhook event.
const workspaceServiceHasWebhooksSQL = ` AND (
	NOT $5::boolean
	OR EXISTS (
		SELECT 1
		FROM fused_workspace_service_versions active_version
		JOIN fused_service_contract_snapshots snapshot
		  ON snapshot.service_id = active_version.service_id
		 AND snapshot.service_version_id = active_version.service_version_id
		JOIN fused_service_contract_webhooks webhook
		  ON webhook.snapshot_id = snapshot.id
		WHERE active_version.service_id = s.service_id
		  AND active_version.status <> 'deprecated'
	)
)`

// searchAuthorizedWorkspaceServicesPage shares authorization, search, and webhook availability predicates between count and page queries.
func (s *postgresStore) searchAuthorizedWorkspaceServicesPage(ctx context.Context, scope accesscontrol.AuthorizedScope, names []string, search string, hasWebhooks bool, limit, offset int) ([]WorkspaceService, int, error) {
	// An empty grant scope must never reveal matching names or counts.
	if !scope.All && len(scope.IDs) == 0 {
		return nil, 0, nil
	}
	search = strings.TrimSpace(search)
	where := authorizedWorkspaceServicesWhereSQL + workspaceServiceSearchSQL + workspaceServiceHasWebhooksSQL
	var total int
	// Database failures must not become an authoritative empty search result.
	if err := s.db.QueryRow(ctx, `SELECT COUNT(*) FROM fused_workspace_services s `+where, scope.All, scope.IDs, names, search, hasWebhooks).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("ListAuthorizedWorkspaceServicesPage count: %w", err)
	}
	// Skip projection work when no authorized services match.
	if total == 0 {
		return nil, 0, nil
	}
	query := `WITH paged_services AS (
		SELECT id, service_id, service_slug, service_name, added_by, created_at
		FROM fused_workspace_services s ` + where + `
		ORDER BY created_at DESC LIMIT $6 OFFSET $7
	)
	SELECT s.id, s.service_id, COALESCE(s.service_slug, ''),
	       COALESCE(latest.version, ''),
	       COALESCE(latest.service_version_id, '00000000-0000-0000-0000-000000000000'::uuid),
	       COALESCE(s.service_name, ''),
	       COALESCE(s.added_by, '00000000-0000-0000-0000-000000000000'::uuid), s.created_at
	FROM paged_services s
	JOIN LATERAL (
		SELECT version, service_version_id FROM fused_workspace_service_versions
		WHERE service_id = s.service_id AND status <> 'deprecated'
		ORDER BY enabled_at DESC, id DESC LIMIT 1
	) latest ON true
	ORDER BY s.created_at DESC`
	rows, err := s.db.Query(ctx, query, scope.All, scope.IDs, names, search, hasWebhooks, limit, offset)
	// Preserve query failures for the caller.
	if err != nil {
		return nil, 0, fmt.Errorf("ListAuthorizedWorkspaceServicesPage query: %w", err)
	}
	defer rows.Close()
	var services []WorkspaceService
	for rows.Next() {
		service, err := scanWorkspaceService(rows)
		// A malformed row invalidates the page rather than silently omitting a match.
		if err != nil {
			return nil, 0, err
		}
		services = append(services, service)
	}
	return services, total, rows.Err()
}

// Why: CLI commands address services by Registry slug, while the Admin UI can
// filter using the display name. Keeping both exact matches in SQL avoids a
// false "not enabled" result without loading the workspace into Go memory.
// Explicit namespaces constrain the listing; only unqualified inputs can match names or canonical suffixes.
const authorizedWorkspaceServicesWhereSQL = `WHERE ($1 OR s.service_id = ANY($2::uuid[]))
	AND (
		COALESCE(cardinality($3::text[]), 0) = 0
		OR EXISTS (
			SELECT 1 FROM unnest($3::text[]) AS requested(name)
			WHERE s.service_slug = requested.name
			   OR (requested.name NOT LIKE '@%' AND (
			       s.service_name = requested.name
			       OR (s.service_slug LIKE '@%/%' AND split_part(s.service_slug, '/', 2) = requested.name)))
		)
	)`

func (s *postgresStore) ListBucketServiceSummaries(ctx context.Context, bucketID uuid.UUID, search string, limit, offset int) ([]BucketServiceSummary, int, error) {
	return s.ListAuthorizedBucketServiceSummaries(ctx, bucketID, accesscontrol.AuthorizedScope{All: true}, search, limit, offset)
}

func (s *postgresStore) ListAuthorizedBucketServiceSummaries(ctx context.Context, bucketID uuid.UUID, scope accesscontrol.AuthorizedScope, search string, limit, offset int) ([]BucketServiceSummary, int, error) {
	if !scope.All && len(scope.IDs) == 0 {
		return nil, 0, nil
	}
	search = strings.TrimSpace(search)
	var total int
	if err := s.db.QueryRow(ctx, bucketServiceSummaryCountSQL, bucketID, scope.All, scope.IDs, search).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("ListBucketServiceSummaries: count: %w", err)
	}
	rows, err := s.db.Query(ctx, bucketServiceSummaryPageSQL, bucketID, scope.All, scope.IDs, search, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("ListBucketServiceSummaries: query: %w", err)
	}
	defer rows.Close()
	items, err := collectBucketServiceSummaries(rows)
	return items, total, err
}

// RemoveWorkspaceService deletes one exact enabled service identity.
func (s *postgresStore) RemoveWorkspaceService(ctx context.Context, serviceID uuid.UUID) error {
	res, err := s.db.Exec(ctx, `DELETE FROM fused_workspace_services WHERE service_id = $1`, serviceID)
	// Store failures remain diagnostic because app credential refs do not own workspace membership.
	if err != nil {
		return fmt.Errorf("RemoveWorkspaceService: %w", err)
	}
	// Zero affected rows remains authoritative absence rather than success.
	if res.RowsAffected() == 0 {
		return fmt.Errorf("RemoveWorkspaceService: %w", ErrWorkspaceServiceNotFound)
	}
	return nil
}

// RemoveWorkspaceServices deletes one composite desired set in a single statement.
func (s *postgresStore) RemoveWorkspaceServices(ctx context.Context, serviceIDs []uuid.UUID) error {
	// Empty reconciliation sets should not issue a broad DELETE statement.
	if len(serviceIDs) == 0 {
		return nil
	}
	_, err := s.db.Exec(ctx, `DELETE FROM fused_workspace_services WHERE service_id = ANY($1)`, serviceIDs)
	// App selections retain immutable source identity but do not block workspace membership changes.
	if err != nil {
		return fmt.Errorf("RemoveWorkspaceServices: %w", err)
	}
	return nil
}

func collectBucketServiceSummaries(rows pgx.Rows) ([]BucketServiceSummary, error) {
	var items []BucketServiceSummary
	for rows.Next() {
		var item BucketServiceSummary
		if err := rows.Scan(
			&item.ServiceID, &item.ServiceName, &item.SecretCount, &item.ValueCount,
			&item.ApplicationCredentialCount, &item.ConnectedUserCount,
		); err != nil {
			return nil, fmt.Errorf("ListBucketServiceSummaries: scan: %w", err)
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *postgresStore) IsWorkspaceServiceEnabled(ctx context.Context, serviceID uuid.UUID) (bool, error) {
	var exists bool
	err := s.db.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM fused_workspace_services
			WHERE service_id = $1
		)
	`, serviceID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("IsWorkspaceServiceEnabled: %w", err)
	}
	return exists, nil
}

// IsWorkspaceServiceVersionActive checks the exact routing tuple in SQL so a
// profile mutation never loads every enabled version merely to find one row.
func (s *postgresStore) IsWorkspaceServiceVersionActive(ctx context.Context, serviceID, serviceVersionID uuid.UUID) (bool, error) {
	var active bool
	err := s.db.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1
			FROM fused_workspace_service_versions
			WHERE service_id = $1
			  AND service_version_id = $2
			  AND status <> 'deprecated'
		)`, serviceID, serviceVersionID).Scan(&active)
	if err != nil {
		return false, fmt.Errorf("IsWorkspaceServiceVersionActive: %w", err)
	}
	return active, nil
}

func (s *postgresStore) GetWorkspaceServiceVersion(ctx context.Context, serviceID, serviceVersionID uuid.UUID) (*WorkspaceServiceVersion, error) {
	version, err := scanWorkspaceServiceVersionRow(s.db.QueryRow(ctx, workspaceServiceVersionByIDSQL, serviceID, serviceVersionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("workspace service version not found for service %s version %s: %w", serviceID, serviceVersionID, ErrWorkspaceServiceVersionNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("GetWorkspaceServiceVersion: %w", err)
	}
	return &version, nil
}

// ListWorkspaceServiceVersionsMissingContractSnapshots selects bounded legacy versions whose local snapshot cannot yet support every app type.
func (s *postgresStore) ListWorkspaceServiceVersionsMissingContractSnapshots(ctx context.Context, limit int) ([]WorkspaceServiceVersion, error) {
	// A non-positive migration bound intentionally performs no database work.
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.db.Query(ctx, workspaceServiceVersionsMissingContractSnapshotsSQL, limit)
	// Query failures cannot be interpreted as an empty backfill set.
	if err != nil {
		return nil, fmt.Errorf("ListWorkspaceServiceVersionsMissingContractSnapshots: %w", err)
	}
	defer rows.Close()
	return collectWorkspaceServiceVersions(rows)
}

func (s *postgresStore) GetLatestWorkspaceServiceVersionByWorkspace(
	ctx context.Context,
	serviceID uuid.UUID,
) (string, error) {
	var version string
	err := s.db.QueryRow(ctx, latestWorkspaceServiceVersionSQL, serviceID).Scan(&version)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("workspace service version not found for service %s: %w", serviceID, ErrWorkspaceServiceNotFound)
	}
	if err != nil {
		return "", fmt.Errorf("GetLatestWorkspaceServiceVersionByWorkspace: %w", err)
	}
	return version, nil
}

// GetLatestWorkspaceServiceVersionIDByWorkspace is
// GetLatestWorkspaceServiceVersionByWorkspace's sibling returning the
// service_version_id UUID -- the key a snapshot/execution-policy lookup
// needs, as opposed to the human-readable version name.
func (s *postgresStore) GetLatestWorkspaceServiceVersionIDByWorkspace(
	ctx context.Context,
	serviceID uuid.UUID,
) (uuid.UUID, error) {
	var versionID uuid.UUID
	err := s.db.QueryRow(ctx, latestWorkspaceServiceVersionIDSQL, serviceID).Scan(&versionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, fmt.Errorf("workspace service version not found for service %s: %w", serviceID, ErrWorkspaceServiceNotFound)
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("GetLatestWorkspaceServiceVersionIDByWorkspace: %w", err)
	}
	return versionID, nil
}

// upsertWorkspaceService preserves exact service identity and classifies only the known slug collision for recovery.
func upsertWorkspaceService(
	ctx context.Context,
	db workspaceServiceWriter,
	serviceID uuid.UUID,
	serviceSlug string,
	serviceName string,
	addedBy uuid.UUID,
) error {
	_, err := db.Exec(ctx, upsertWorkspaceServiceSQL, serviceID, serviceSlug, serviceName, addedBy)
	var postgresError *pgconn.PgError
	// A competing service slug is recoverable at startup; unrelated constraints and database failures are not.
	if errors.As(err, &postgresError) && postgresError.Code == "23505" && postgresError.ConstraintName == "uq_fused_workspace_services_slug_ci" {
		return fmt.Errorf("%w: %w", ErrWorkspaceServiceSlugConflict, err)
	}
	return err
}

const upsertWorkspaceServiceSQL = `
		INSERT INTO fused_workspace_services (service_id, service_slug, service_name, added_by)
		VALUES ($1, NULLIF($2, ''), NULLIF($3, ''), $4)
		ON CONFLICT (service_id) DO UPDATE SET
			-- Some activation callers only know the version tuple. Preserve the
			-- existing display metadata so those refresh/activation paths cannot
			-- make bucket-linked services fall back to raw UUIDs.
			service_slug = COALESCE(EXCLUDED.service_slug, fused_workspace_services.service_slug),
			service_name = COALESCE(EXCLUDED.service_name, fused_workspace_services.service_name),
			added_by = EXCLUDED.added_by
	`

func enableWorkspaceServiceVersion(
	ctx context.Context,
	db workspaceServiceWriter,
	serviceID uuid.UUID,
	version string,
	serviceVersionID uuid.UUID,
	enabledBy uuid.UUID,
) error {
	version = strings.TrimSpace(version)
	if version == "" {
		return ErrWorkspaceServiceVersionRequired
	}
	_, err := db.Exec(ctx, `
		INSERT INTO fused_workspace_service_versions (service_id, version, service_version_id, enabled_by)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (service_id, service_version_id) DO UPDATE SET
			version = EXCLUDED.version,
			enabled_by = EXCLUDED.enabled_by
	`, serviceID, version, serviceVersionID, enabledBy)
	if err != nil {
		return fmt.Errorf("EnableWorkspaceServiceVersion: %w", err)
	}
	return nil
}

func deleteWorkspaceServiceVersion(
	ctx context.Context,
	db workspaceServiceWriter,
	serviceID uuid.UUID,
	version string,
) error {
	res, err := db.Exec(ctx, `
		DELETE FROM fused_workspace_service_versions
		WHERE service_id = $1 AND version = $2
	`, serviceID, version)
	if err != nil {
		return fmt.Errorf("DisableWorkspaceServiceVersion: %w", err)
	}
	if res.RowsAffected() == 0 {
		return fmt.Errorf("DisableWorkspaceServiceVersion: %w", ErrWorkspaceServiceVersionNotFound)
	}
	return nil
}

func deleteWorkspaceServiceIfNoVersions(
	ctx context.Context,
	db workspaceServiceWriter,
	serviceID uuid.UUID,
) error {
	_, err := db.Exec(ctx, `
		DELETE FROM fused_workspace_services s
		WHERE s.service_id = $1
		  AND NOT EXISTS (
			SELECT 1 FROM fused_workspace_service_versions v
			WHERE v.service_id = s.service_id
		  )
	`, serviceID)
	return err
}

// listWorkspaceServicesQuery lists bare aliases across providers but never strips an explicitly selected namespace.
func listWorkspaceServicesQuery(names []string) (string, []any) {
	query := listWorkspaceServicesSQL
	var args []any
	// Unfiltered listing keeps all services; explicit references constrain identity within SQL.
	if len(names) > 0 {
		query += ` WHERE EXISTS (
			SELECT 1 FROM unnest($1::text[]) AS input(key)
			WHERE s.service_slug = input.key
			   OR (input.key NOT LIKE '@%' AND (
			       s.service_name = input.key
			       OR (s.service_slug LIKE '@%/%' AND split_part(s.service_slug, '/', 2) = input.key)))
		)`
		args = append(args, names)
	}
	return query + " ORDER BY s.created_at DESC", args
}

func scanWorkspaceService(rows pgx.Rows) (WorkspaceService, error) {
	var service WorkspaceService
	err := rows.Scan(
		&service.ID, &service.ServiceID, &service.ServiceSlug,
		&service.Version, &service.ServiceVersionID, &service.ServiceName,
		&service.AddedBy, &service.CreatedAt,
	)
	if err != nil {
		return service, fmt.Errorf("ListWorkspaceServices: scan: %w", err)
	}
	return service, nil
}

func scanWorkspaceServiceVersion(rows pgx.Rows) (WorkspaceServiceVersion, error) {
	return scanWorkspaceServiceVersionRow(rows)
}

func collectWorkspaceServiceVersions(rows pgx.Rows) ([]WorkspaceServiceVersion, error) {
	var versions []WorkspaceServiceVersion
	for rows.Next() {
		version, err := scanWorkspaceServiceVersion(rows)
		if err != nil {
			return nil, err
		}
		versions = append(versions, version)
	}
	return versions, rows.Err()
}

type workspaceServiceVersionScanner interface {
	Scan(dest ...any) error
}

func scanWorkspaceServiceVersionRow(row workspaceServiceVersionScanner) (WorkspaceServiceVersion, error) {
	var version WorkspaceServiceVersion
	err := row.Scan(
		&version.ID, &version.ServiceID,
		&version.Version, &version.ServiceVersionID, &version.Status,
		&version.EnabledBy, &version.CreatedAt, &version.EnabledAt,
	)
	if err != nil {
		return version, fmt.Errorf("ListWorkspaceServiceVersionsForServices: scan: %w", err)
	}
	return version, nil
}

const listWorkspaceServicesSQL = `
	SELECT s.id, s.service_id, COALESCE(s.service_slug, ''),
	       COALESCE(latest.version, ''),
	       COALESCE(latest.service_version_id, '00000000-0000-0000-0000-000000000000'::uuid),
	       COALESCE(s.service_name, ''),
	       COALESCE(s.added_by, '00000000-0000-0000-0000-000000000000'::uuid),
	       s.created_at
	FROM fused_workspace_services s
	JOIN LATERAL (
		SELECT version, service_version_id
		FROM fused_workspace_service_versions
		WHERE service_id = s.service_id
		  AND status <> 'deprecated'
		ORDER BY enabled_at DESC, id DESC
		LIMIT 1
	) latest ON true`

// Bucket service summaries aggregate context across all resources linked to a bucket.
const bucketServiceIDsSQL = `
	WITH bucket_service_ids AS (
		-- Bucket-level secrets (kind "bucket_secret") are stored with a nil
		-- service_id because they aren't tied to any service; exclude that
		-- placeholder from the "services using this set" aggregation so it
		-- doesn't render as a fake service with no name.
		SELECT service_id FROM fused_workspace_secrets WHERE bucket_id = $1 AND service_id <> '00000000-0000-0000-0000-000000000000'::uuid AND ($2 OR service_id = ANY($3::uuid[]))
		UNION
		SELECT service_id FROM fused_auth_connections WHERE bucket_id = $1 AND service_id <> '00000000-0000-0000-0000-000000000000'::uuid AND ($2 OR service_id = ANY($3::uuid[]))
		UNION
		SELECT service_id FROM fused_bucket_values WHERE bucket_id = $1 AND service_id <> '00000000-0000-0000-0000-000000000000'::uuid AND ($2 OR service_id = ANY($3::uuid[]))
	)`

const bucketServiceSummaryCountSQL = bucketServiceIDsSQL + `
	SELECT COUNT(*)
	FROM bucket_service_ids ids
	LEFT JOIN fused_workspace_services ws
	  ON ws.service_id = ids.service_id
	WHERE $4 = ''
	   OR COALESCE(ws.service_name, '') ILIKE '%' || $4 || '%'
	   OR ids.service_id::text ILIKE '%' || $4 || '%'`

const bucketServiceSummaryPageSQL = bucketServiceIDsSQL + `,
	secret_counts AS (
		SELECT service_id, COUNT(*) AS secret_count
		FROM fused_workspace_secrets
		WHERE bucket_id = $1
		GROUP BY service_id
	),
	value_counts AS (
		SELECT service_id, COUNT(*) AS value_count
		FROM fused_bucket_values
		WHERE bucket_id = $1
		GROUP BY service_id
	),
	application_credential_counts AS (
		SELECT service_id, COUNT(*) AS application_credential_count FROM (
			SELECT service_id, credential_type,
			       REGEXP_REPLACE(key_name, '_(client_id|client_secret)$', '') AS auth_name
			FROM fused_workspace_secrets
			WHERE bucket_id = $1 AND credential_type IN ('oauth', 'oidc')
			GROUP BY service_id, credential_type, REGEXP_REPLACE(key_name, '_(client_id|client_secret)$', '')
			HAVING COUNT(DISTINCT key_name) = 2
		) application_credentials
		GROUP BY service_id
	),
	connected_user_counts AS (
		SELECT service_id, COUNT(DISTINCT end_user_ref) AS connected_user_count
		FROM fused_auth_connections
		WHERE bucket_id = $1
		GROUP BY service_id
	)
	SELECT ids.service_id,
	       COALESCE(ws.service_name, ''),
	       COALESCE(secret_counts.secret_count, 0),
	       COALESCE(value_counts.value_count, 0),
	       COALESCE(application_credential_counts.application_credential_count, 0),
	       COALESCE(connected_user_counts.connected_user_count, 0)
	FROM bucket_service_ids ids
	LEFT JOIN fused_workspace_services ws
	  ON ws.service_id = ids.service_id
	LEFT JOIN secret_counts ON secret_counts.service_id = ids.service_id
	LEFT JOIN value_counts ON value_counts.service_id = ids.service_id
	LEFT JOIN application_credential_counts ON application_credential_counts.service_id = ids.service_id
	LEFT JOIN connected_user_counts ON connected_user_counts.service_id = ids.service_id
	WHERE $4 = ''
	   OR COALESCE(ws.service_name, '') ILIKE '%' || $4 || '%'
	   OR ids.service_id::text ILIKE '%' || $4 || '%'
	ORDER BY COALESCE(ws.service_name, ''), ids.service_id
	LIMIT $5 OFFSET $6`

const listWorkspaceServiceVersionsSQL = `
	SELECT id, service_id, version, service_version_id, status,
	       COALESCE(enabled_by, '00000000-0000-0000-0000-000000000000'::uuid),
	       created_at, enabled_at
	FROM fused_workspace_service_versions
	WHERE service_id = ANY($1::uuid[])
	ORDER BY enabled_at DESC, id DESC`

const latestWorkspaceServiceVersionSQL = `
	SELECT version
	FROM fused_workspace_service_versions
	WHERE service_id = $1
	  AND status <> 'deprecated'
	ORDER BY enabled_at DESC, id DESC
	LIMIT 1`

const latestWorkspaceServiceVersionIDSQL = `
	SELECT service_version_id
	FROM fused_workspace_service_versions
	WHERE service_id = $1
	  AND status <> 'deprecated'
	ORDER BY enabled_at DESC, id DESC
	LIMIT 1`

const workspaceServiceVersionByIDSQL = `
	SELECT id, service_id, version, service_version_id, status,
	       COALESCE(enabled_by, '00000000-0000-0000-0000-000000000000'::uuid),
	       created_at, enabled_at
	FROM fused_workspace_service_versions
	WHERE service_id = $1
	  AND service_version_id = $2
	  AND status <> 'deprecated'`

// workspaceServiceVersionsMissingContractSnapshotsSQL selects versions with no snapshot or a pinless one.
// A pinless snapshot that is active and carries zero endpoints and zero webhooks (standalone MCP/A2A
// surfaces) is already complete: Registry deliberately skips SDK generation pins for it, so
// re-selecting it would only repeat a no-op refresh on every run. Failed or non-active snapshots and
// any snapshot with operations stay eligible so real gaps are still repaired.
const workspaceServiceVersionsMissingContractSnapshotsSQL = `
	SELECT versions.id, versions.service_id, versions.version,
	       versions.service_version_id, versions.status,
	       COALESCE(versions.enabled_by, '00000000-0000-0000-0000-000000000000'::uuid),
	       versions.created_at, versions.enabled_at
	FROM fused_workspace_service_versions versions
	LEFT JOIN fused_service_contract_snapshots snapshots
	  ON snapshots.service_version_id = versions.service_version_id
	WHERE versions.status <> 'deprecated'
	  AND (snapshots.id IS NULL
	       OR (snapshots.generation_contract_hash !~ '^sha256:[0-9a-f]{64}$'
	           AND NOT (snapshots.generation_contract_hash = ''
	                    AND snapshots.contract_status = 'active'
	                    AND NOT EXISTS (SELECT 1 FROM fused_service_contract_endpoints endpoints WHERE endpoints.snapshot_id = snapshots.id)
	                    AND NOT EXISTS (SELECT 1 FROM fused_service_contract_webhooks webhooks WHERE webhooks.snapshot_id = snapshots.id))))
	ORDER BY versions.enabled_at ASC, versions.id ASC
	LIMIT $1`

var ErrWorkspaceServiceNotFound = errors.New("workspace service not found")

// ErrWorkspaceServiceSlugConflict leaves the existing slug owner authoritative until an explicit repair.
var ErrWorkspaceServiceSlugConflict = errors.New("workspace service slug is already assigned to another service")

var ErrWorkspaceServiceVersionNotFound = errors.New("workspace service version not found")

// ErrWorkspaceServiceVersionRequired prevents runtime dispatch from floating to
// whichever Registry version happens to be latest at execution time.
var ErrWorkspaceServiceVersionRequired = errors.New("workspace service version is required")
