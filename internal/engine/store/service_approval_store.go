package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

var (
	// ErrWorkspaceServiceRefAmbiguous indicates a bare service slug matches multiple provider-qualified services.
	ErrWorkspaceServiceRefAmbiguous = errors.New("workspace service reference is ambiguous")
)

// WorkspaceServiceOwner describes one workspace service and its optional owning team metadata.
type WorkspaceServiceOwner struct {
	ServiceID     uuid.UUID  `json:"service_id"`
	ServiceSlug   string     `json:"service_slug"`
	OwnerTeamID   *uuid.UUID `json:"owner_team_id"`
	OwnerTeamSlug string     `json:"owner_team_slug,omitempty"`
	OwnerTeamName string     `json:"owner_team_name,omitempty"`
}

// AppFamilyOwner describes one active Capability App family and its optional owning team metadata.
type AppFamilyOwner struct {
	AppFamilyID   uuid.UUID  `json:"app_family_id"`
	AppSlug       string     `json:"app_slug"`
	OwnerTeamID   *uuid.UUID `json:"owner_team_id"`
	OwnerTeamSlug string     `json:"owner_team_slug,omitempty"`
	OwnerTeamName string     `json:"owner_team_name,omitempty"`
}

// WorkspaceServiceOwnerStore manages team ownership locks on workspace services and active team membership checks.
type WorkspaceServiceOwnerStore interface {
	ResolveWorkspaceServiceByRef(ctx context.Context, ref string) (*WorkspaceService, error)
	GetWorkspaceServiceOwner(ctx context.Context, serviceID uuid.UUID) (*WorkspaceServiceOwner, error)
	SetWorkspaceServiceOwner(ctx context.Context, serviceID uuid.UUID, teamRef *string) (*WorkspaceServiceOwner, error)
	GetWorkspaceServiceOwners(ctx context.Context, serviceIDs []uuid.UUID) (map[uuid.UUID]WorkspaceServiceOwner, error)
	ListActiveTeamIDsForSubject(ctx context.Context, subjectID uuid.UUID) ([]uuid.UUID, error)
}

// AppFamilyOwnerStore resolves active Capability App families and their owning team metadata for Grant approval gates.
type AppFamilyOwnerStore interface {
	ResolveAppFamilyByRef(ctx context.Context, ref string) (*AppFamilyOwner, error)
	GetAppFamilyOwners(ctx context.Context, appFamilyIDs []uuid.UUID) (map[uuid.UUID]AppFamilyOwner, error)
}

var _ WorkspaceServiceOwnerStore = (*postgresStore)(nil)
var _ AppFamilyOwnerStore = (*postgresStore)(nil)

// ResolveWorkspaceServiceByRef resolves a workspace service by UUID, exact slug, or unambiguous "@provider/<slug>" suffix.
func (s *postgresStore) ResolveWorkspaceServiceByRef(ctx context.Context, ref string) (*WorkspaceService, error) {
	trimmed := strings.TrimSpace(ref)
	// Reject empty references before touching PostgreSQL.
	if trimmed == "" {
		return nil, ErrWorkspaceServiceNotFound
	}
	// Resolve UUID references strictly by canonical service_id.
	if parsed, err := uuid.Parse(trimmed); err == nil {
		// All-zero nil UUIDs can never identify an active workspace service.
		if parsed == uuid.Nil {
			return nil, ErrWorkspaceServiceNotFound
		}
		var svc WorkspaceService
		var addedBy *uuid.UUID
		queryErr := s.db.QueryRow(ctx, `
			SELECT id, service_id, COALESCE(service_slug, ''), COALESCE(service_name, ''),
			       registry_source, added_by, created_at
			FROM fused_workspace_services
			WHERE service_id = $1
		`, parsed).Scan(&svc.ID, &svc.ServiceID, &svc.ServiceSlug, &svc.ServiceName, &svc.RegistrySource, &addedBy, &svc.CreatedAt)
		// Absent UUID rows map cleanly to ErrWorkspaceServiceNotFound.
		if errors.Is(queryErr, pgx.ErrNoRows) {
			return nil, ErrWorkspaceServiceNotFound
		}
		// Surface database errors directly rather than masking them as not-found.
		if queryErr != nil {
			return nil, fmt.Errorf("resolve workspace service by UUID: %w", queryErr)
		}
		// Populate AddedBy when persisted.
		if addedBy != nil {
			svc.AddedBy = *addedBy
		}
		return &svc, nil
	}

	// Non-UUID references apply exact-over-suffix precedence while distinguishing ambiguity from absence.
	rows, err := s.db.Query(ctx, `
		SELECT id, service_id, COALESCE(service_slug, ''), COALESCE(service_name, ''),
		       registry_source, added_by, created_at,
		       CASE WHEN lower(service_slug) = lower($1) THEN 0 ELSE 1 END AS match_priority
		FROM fused_workspace_services
		WHERE lower(service_slug) = lower($1)
		   OR (
		       lower($1) NOT LIKE '@%'
		       AND lower(service_slug) LIKE '@%/%'
		       AND split_part(lower(service_slug), '/', 2) = lower($1)
		       AND split_part(lower(service_slug), '/', 3) = ''
		   )
		ORDER BY match_priority ASC, service_id ASC
	`, trimmed)
	// Propagate query failures directly rather than misreporting unknown services.
	if err != nil {
		return nil, fmt.Errorf("resolve workspace service by slug: %w", err)
	}
	defer rows.Close()

	var exactMatches []WorkspaceService
	var suffixMatches []WorkspaceService
	for rows.Next() {
		var svc WorkspaceService
		var addedBy *uuid.UUID
		var priority int
		// Abort immediately on corrupt rows instead of resolving partially.
		if err := rows.Scan(&svc.ID, &svc.ServiceID, &svc.ServiceSlug, &svc.ServiceName, &svc.RegistrySource, &addedBy, &svc.CreatedAt, &priority); err != nil {
			return nil, fmt.Errorf("scan workspace service ref: %w", err)
		}
		// Preserve optional attribution UUID when present.
		if addedBy != nil {
			svc.AddedBy = *addedBy
		}
		// Partition exact slug matches from bare suffix candidates so exact precedence holds deterministically.
		if priority == 0 {
			exactMatches = append(exactMatches, svc)
		} else {
			suffixMatches = append(suffixMatches, svc)
		}
	}
	// Propagate iteration errors fail-closed.
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate workspace service refs: %w", err)
	}
	// Exact lowercase slug match always takes precedence over suffix matches.
	if len(exactMatches) == 1 {
		return &exactMatches[0], nil
	}
	// Multiple services claiming the same exact slug fail closed as ambiguous.
	if len(exactMatches) > 1 {
		return nil, ErrWorkspaceServiceRefAmbiguous
	}
	// Bare suffix match is admitted only when uniquely unambiguous across active workspace services.
	if len(suffixMatches) == 1 {
		return &suffixMatches[0], nil
	}
	// Multiple "@provider/<slug>" services sharing a bare suffix fail closed as ambiguous.
	if len(suffixMatches) > 1 {
		return nil, ErrWorkspaceServiceRefAmbiguous
	}
	return nil, ErrWorkspaceServiceNotFound
}

// GetWorkspaceServiceOwner loads one workspace service and its optional owning team metadata.
func (s *postgresStore) GetWorkspaceServiceOwner(ctx context.Context, serviceID uuid.UUID) (*WorkspaceServiceOwner, error) {
	// Reject nil UUIDs before querying PostgreSQL.
	if serviceID == uuid.Nil {
		return nil, ErrWorkspaceServiceNotFound
	}
	var owner WorkspaceServiceOwner
	err := s.db.QueryRow(ctx, `
		SELECT ws.service_id,
		       COALESCE(ws.service_slug, ''),
		       ws.owner_team_id,
		       COALESCE(t.slug, ''),
		       COALESCE(t.name, '')
		FROM fused_workspace_services ws
		LEFT JOIN fused_teams t ON t.id = ws.owner_team_id
		WHERE ws.service_id = $1
	`, serviceID).Scan(&owner.ServiceID, &owner.ServiceSlug, &owner.OwnerTeamID, &owner.OwnerTeamSlug, &owner.OwnerTeamName)
	// Map absent service rows cleanly to ErrWorkspaceServiceNotFound.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrWorkspaceServiceNotFound
	}
	// Surface storage failures directly rather than misreporting ownership state.
	if err != nil {
		return nil, fmt.Errorf("get workspace service owner: %w", err)
	}
	return &owner, nil
}

// SetWorkspaceServiceOwner atomically assigns an active owning team (by UUID or slug) or clears ownership when teamRef is nil.
func (s *postgresStore) SetWorkspaceServiceOwner(ctx context.Context, serviceID uuid.UUID, teamRef *string) (*WorkspaceServiceOwner, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.workspace_service_owner.set")
	defer span.End()
	// Reject nil service IDs before opening a transaction.
	if serviceID == uuid.Nil {
		return nil, ErrWorkspaceServiceNotFound
	}
	tx, err := s.db.Begin(ctx)
	// Team lock verification and workspace service ownership mutation share one transaction.
	if err != nil {
		return nil, fmt.Errorf("begin set workspace service owner transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	var ownerTeamID *uuid.UUID
	var ownerTeamSlug, ownerTeamName string
	// When assigning an owner team, lock the team row FOR UPDATE to serialize against concurrent ArchiveTeam.
	if teamRef != nil {
		team, err := lockActiveTeamByRefTx(ctx, tx, *teamRef)
		// Reject missing, malformed, or archived teams fail-closed before updating the service.
		if err != nil {
			return nil, err
		}
		copiedID := team.ID
		ownerTeamID = &copiedID
		ownerTeamSlug = team.Slug
		ownerTeamName = team.Name
	}

	var serviceSlug string
	// Keep access_policy synchronized with owner_team_id ('team_approval_required' when locked, 'open' when unlocked).
	err = tx.QueryRow(ctx, `
		UPDATE fused_workspace_services
		SET owner_team_id = $2,
		    access_policy = CASE WHEN $2::uuid IS NULL THEN 'open' ELSE 'team_approval_required' END
		WHERE service_id = $1
		RETURNING COALESCE(service_slug, '')
	`, serviceID, nullableUUIDPtr(ownerTeamID)).Scan(&serviceSlug)
	// Absent services return ErrWorkspaceServiceNotFound without modifying any team row.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrWorkspaceServiceNotFound
	}
	// Surface unexpected write errors directly.
	if err != nil {
		return nil, fmt.Errorf("update workspace service owner: %w", err)
	}

	// Commit only after both active-team verification and ownership update succeed.
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit set workspace service owner: %w", err)
	}
	span.SetAttributes(attribute.Bool("service_owner.locked", ownerTeamID != nil))
	return &WorkspaceServiceOwner{
		ServiceID:     serviceID,
		ServiceSlug:   serviceSlug,
		OwnerTeamID:   ownerTeamID,
		OwnerTeamSlug: ownerTeamSlug,
		OwnerTeamName: ownerTeamName,
	}, nil
}

// lockActiveTeamByRefTx resolves a team by UUID or case-insensitive slug under FOR UPDATE and requires status == 'active'.
func lockActiveTeamByRefTx(ctx context.Context, tx pgx.Tx, rawRef string) (Team, error) {
	trimmed := strings.TrimSpace(rawRef)
	// Reject empty team references explicitly before querying PostgreSQL.
	if trimmed == "" {
		return Team{}, fmt.Errorf("%w: team reference is required", ErrInvalidTeam)
	}
	var team Team
	var err error
	// Prefer exact UUID primary-key lookup when the caller passed a valid UUID string.
	if parsed, parseErr := uuid.Parse(trimmed); parseErr == nil {
		// Reject all-zero nil UUIDs explicitly.
		if parsed == uuid.Nil {
			return Team{}, ErrTeamNotFound
		}
		err = tx.QueryRow(ctx, `
			SELECT id, name, slug, description, status, created_at, updated_at
			FROM fused_teams
			WHERE id = $1
			FOR UPDATE
		`, parsed).Scan(&team.ID, &team.Name, &team.Slug, &team.Description, &team.Status, &team.CreatedAt, &team.UpdatedAt)
	} else {
		// Slug references match case-insensitively against the canonical lower(slug) unique index.
		err = tx.QueryRow(ctx, `
			SELECT id, name, slug, description, status, created_at, updated_at
			FROM fused_teams
			WHERE lower(slug) = lower($1)
			FOR UPDATE
		`, trimmed).Scan(&team.ID, &team.Name, &team.Slug, &team.Description, &team.Status, &team.CreatedAt, &team.UpdatedAt)
	}
	// Absent team rows map to ErrTeamNotFound.
	if errors.Is(err, pgx.ErrNoRows) {
		return Team{}, ErrTeamNotFound
	}
	// Surface database errors directly.
	if err != nil {
		return Team{}, fmt.Errorf("lock team by reference: %w", err)
	}
	// Fail closed when assigning an archived or inactive team as an owner.
	if team.Status != TeamStatusActive {
		return Team{}, ErrTeamArchived
	}
	return team, nil
}

// GetWorkspaceServiceOwners loads ownership metadata for a batch of workspace service IDs in one query.
func (s *postgresStore) GetWorkspaceServiceOwners(ctx context.Context, serviceIDs []uuid.UUID) (map[uuid.UUID]WorkspaceServiceOwner, error) {
	result := make(map[uuid.UUID]WorkspaceServiceOwner, len(serviceIDs))
	// Avoid unnecessary database round trips for empty batches.
	if len(serviceIDs) == 0 {
		return result, nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT ws.service_id,
		       COALESCE(ws.service_slug, ''),
		       ws.owner_team_id,
		       COALESCE(t.slug, ''),
		       COALESCE(t.name, '')
		FROM fused_workspace_services ws
		LEFT JOIN fused_teams t ON t.id = ws.owner_team_id
		WHERE ws.service_id = ANY($1::uuid[])
	`, serviceIDs)
	// Surface storage failures fail-closed rather than treating locked services as unlocked.
	if err != nil {
		return nil, fmt.Errorf("get workspace service owners: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var owner WorkspaceServiceOwner
		// Abort batch on any corrupt row rather than omitting a locked service.
		if err := rows.Scan(&owner.ServiceID, &owner.ServiceSlug, &owner.OwnerTeamID, &owner.OwnerTeamSlug, &owner.OwnerTeamName); err != nil {
			return nil, fmt.Errorf("scan workspace service owner: %w", err)
		}
		result[owner.ServiceID] = owner
	}
	return result, rows.Err()
}

// ResolveAppFamilyByRef resolves one active Capability App family by app_family_id UUID or canonical slug.
func (s *postgresStore) ResolveAppFamilyByRef(ctx context.Context, ref string) (*AppFamilyOwner, error) {
	trimmed := strings.TrimSpace(ref)
	// Reject empty references before touching PostgreSQL.
	if trimmed == "" {
		return nil, ErrAppNotFound
	}
	var row pgx.Row
	// Dispatch UUID references by primary key and slug references by case-insensitive canonical_name.
	if parsed, err := uuid.Parse(trimmed); err == nil {
		// Reject nil UUID placeholders cleanly as not found.
		if parsed == uuid.Nil {
			return nil, ErrAppNotFound
		}
		row = s.db.QueryRow(ctx, `
			SELECT af.app_family_id,
			       af.canonical_name,
			       af.owner_team_id,
			       COALESCE(t.slug, ''),
			       COALESCE(t.name, '')
			FROM fused_app_families af
			LEFT JOIN fused_teams t ON t.id = af.owner_team_id
			WHERE af.app_family_id = $1
			  AND af.kind = 'unified_app'
			  AND af.archived_at IS NULL
		`, parsed)
	} else {
		row = s.db.QueryRow(ctx, `
			SELECT af.app_family_id,
			       af.canonical_name,
			       af.owner_team_id,
			       COALESCE(t.slug, ''),
			       COALESCE(t.name, '')
			FROM fused_app_families af
			LEFT JOIN fused_teams t ON t.id = af.owner_team_id
			WHERE lower(af.canonical_name) = lower($1)
			  AND af.kind = 'unified_app'
			  AND af.archived_at IS NULL
			LIMIT 1
		`, trimmed)
	}
	var owner AppFamilyOwner
	err := row.Scan(&owner.AppFamilyID, &owner.AppSlug, &owner.OwnerTeamID, &owner.OwnerTeamSlug, &owner.OwnerTeamName)
	// Map absent or archived Capability App families cleanly to ErrAppNotFound.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrAppNotFound
	}
	// Propagate database query errors fail-closed.
	if err != nil {
		return nil, fmt.Errorf("resolve capability app family owner: %w", err)
	}
	return &owner, nil
}

// GetAppFamilyOwners loads owning team metadata for a batch of active Capability App family IDs in one query.
func (s *postgresStore) GetAppFamilyOwners(ctx context.Context, appFamilyIDs []uuid.UUID) (map[uuid.UUID]AppFamilyOwner, error) {
	result := make(map[uuid.UUID]AppFamilyOwner, len(appFamilyIDs))
	// Avoid unnecessary database round trips for empty batches.
	if len(appFamilyIDs) == 0 {
		return result, nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT af.app_family_id,
		       af.canonical_name,
		       af.owner_team_id,
		       COALESCE(t.slug, ''),
		       COALESCE(t.name, '')
		FROM fused_app_families af
		LEFT JOIN fused_teams t ON t.id = af.owner_team_id
		WHERE af.app_family_id = ANY($1::uuid[])
		  AND af.kind = 'unified_app'
		  AND af.archived_at IS NULL
	`, appFamilyIDs)
	// Surface storage failures fail-closed rather than treating team-owned apps as unlocked.
	if err != nil {
		return nil, fmt.Errorf("get capability app family owners: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var owner AppFamilyOwner
		// Abort batch on any corrupt row rather than omitting a team-owned Capability App.
		if err := rows.Scan(&owner.AppFamilyID, &owner.AppSlug, &owner.OwnerTeamID, &owner.OwnerTeamSlug, &owner.OwnerTeamName); err != nil {
			return nil, fmt.Errorf("scan capability app family owner: %w", err)
		}
		result[owner.AppFamilyID] = owner
	}
	return result, rows.Err()
}

// ListActiveTeamIDsForSubject returns sorted active team UUIDs for an active control-plane subject.
func (s *postgresStore) ListActiveTeamIDsForSubject(ctx context.Context, subjectID uuid.UUID) ([]uuid.UUID, error) {
	// Nil subject IDs belong to zero teams.
	if subjectID == uuid.Nil {
		return []uuid.UUID{}, nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT m.team_id
		FROM fused_team_memberships m
		JOIN fused_teams t ON t.id = m.team_id AND t.status = 'active'
		JOIN fused_subjects s ON s.id = m.member_subject_id AND s.status = 'active'
		WHERE m.member_subject_id = $1
		ORDER BY m.team_id ASC
	`, subjectID)
	// Surface database errors fail-closed instead of misreporting team memberships.
	if err != nil {
		return nil, fmt.Errorf("list active team memberships: %w", err)
	}
	defer rows.Close()
	teamIDs := make([]uuid.UUID, 0)
	for rows.Next() {
		var teamID uuid.UUID
		// Fail closed on corrupt membership scan errors.
		if err := rows.Scan(&teamID); err != nil {
			return nil, fmt.Errorf("scan active team membership: %w", err)
		}
		teamIDs = append(teamIDs, teamID)
	}
	return teamIDs, rows.Err()
}

// isActiveTeamMemberTx verifies inside a transaction that subjectID is an active member of an active team.
func isActiveTeamMemberTx(ctx context.Context, tx pgx.Tx, teamID, subjectID uuid.UUID) (bool, error) {
	// Nil subject or team IDs can never hold active team membership.
	if teamID == uuid.Nil || subjectID == uuid.Nil {
		return false, nil
	}
	var isMember bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM fused_team_memberships m
			JOIN fused_teams t ON t.id = m.team_id AND t.status = 'active'
			JOIN fused_subjects s ON s.id = m.member_subject_id AND s.status = 'active'
			WHERE m.team_id = $1 AND m.member_subject_id = $2
		)
	`, teamID, subjectID).Scan(&isMember)
	// Surface database failures directly instead of misreporting membership.
	if err != nil {
		return false, fmt.Errorf("verify active team membership: %w", err)
	}
	return isMember, nil
}
