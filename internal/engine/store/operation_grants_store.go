package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/shared/fusedobject"
)

const (
	GrantSourceServiceConsume = "service_consume"
	GrantSourceOperationGrant = "operation_grant"

	MissingGrantOnActor        = "actor"
	MissingGrantOnOwnerTeam    = "owner_team"
	MissingGrantOnOwnerSubject = "owner_subject"

	// OperationGrantImpactTargetExecutionGrant marks an active Execution Grant impacted by an operation grant.
	OperationGrantImpactTargetExecutionGrant = "execution_grant"
	// OperationGrantImpactTargetCapabilityApp marks a deployed Capability App entry impacted by an operation grant.
	OperationGrantImpactTargetCapabilityApp = "capability_app"

	// operationGrantColumns keeps every SELECT and RETURNING projection aligned with scanOperationGrant.
	operationGrantColumns = `grant_id, account_id, team_id, subject_id, service_id, stable_operation_key,
			service_version_id, created_revision, revoked_revision, created_by_subject_id,
			revoked_by_subject_id, created_at, revoked_at`
)

var (
	// ErrInvalidOperationGrantRequest indicates malformed grant, filter, check, or audit-entry input.
	ErrInvalidOperationGrantRequest = errors.New("invalid operation grant request")
	// ErrOperationGrantNotFound indicates the target grant ID does not exist.
	ErrOperationGrantNotFound = errors.New("operation grant not found")
	// ErrOperationGrantSubjectNotFound indicates the target subject does not exist or is not active.
	ErrOperationGrantSubjectNotFound = errors.New("operation grant subject not found or inactive")
)

// OperationGrant represents a durable per-operation authorization row on a service.
type OperationGrant struct {
	GrantID            uuid.UUID
	AccountID          uuid.UUID
	TeamID             *uuid.UUID
	SubjectID          *uuid.UUID
	ServiceID          uuid.UUID
	StableOperationKey string
	ServiceVersionID   *uuid.UUID
	CreatedRevision    int64
	RevokedRevision    *int64
	CreatedBySubjectID uuid.UUID
	RevokedBySubjectID *uuid.UUID
	CreatedAt          time.Time
	RevokedAt          *time.Time
}

// OperationGrantInput specifies the principal and exact operation tuple to grant.
type OperationGrantInput struct {
	AccountID          uuid.UUID
	TeamID             *uuid.UUID
	SubjectID          *uuid.UUID
	ServiceID          uuid.UUID
	StableOperationKey string
	ServiceVersionID   *uuid.UUID
}

// OperationGrantFilter narrows ListOperationGrants queries while keeping results deterministic.
type OperationGrantFilter struct {
	IncludeRevoked     bool
	TeamID             *uuid.UUID
	SubjectID          *uuid.UUID
	ServiceID          *uuid.UUID
	StableOperationKey string
}

// OperationGrantImpact describes one Execution Grant or Capability App entry
// referencing the service operation authorized by an operation grant.
type OperationGrantImpact struct {
	TargetKind         string
	TargetID           uuid.UUID
	AppFamilyID        *uuid.UUID
	CanonicalName      string
	DisplayName        string
	Kind               string
	Version            string
	Status             string
	Promoted           bool
	EntryID            string
	OperationID        string
	ServiceID          uuid.UUID
	StableOperationKey string
}

// OperationGrantRequirement describes one operation invoked by a caller or capability entry.
type OperationGrantRequirement struct {
	EntryID            string
	OperationID        string
	ServiceID          uuid.UUID
	ServiceVersionID   *uuid.UUID
	StableOperationKey string
	SourceSpan         string
}

// MissingOperationGrant identifies an unauthorized requirement and which side lacked access.
type MissingOperationGrant struct {
	EntryID            string
	OperationID        string
	ServiceID          uuid.UUID
	StableOperationKey string
	MissingOn          string
	SourceSpan         string
}

// GrantAuditEntry records the exact grant tier that authorized one operation requirement.
type GrantAuditEntry struct {
	EntryID            string
	OperationID        string
	ServiceID          uuid.UUID
	StableOperationKey string
	GrantSource        string
	GrantID            *uuid.UUID
}

// OperationGrantCheckResult summarizes authorization evaluation and immutable audit entries.
type OperationGrantCheckResult struct {
	Allowed          bool
	ApprovalRevision int64
	Missing          []MissingOperationGrant
	AuditEntries     []GrantAuditEntry
}

// OperationGrantQuerier abstracts pgx.Tx and *pgxpool.Pool for reusable transactional checks.
type OperationGrantQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// OperationGrantRepository defines persistence and impact-preview operations for operation grants.
type OperationGrantRepository interface {
	GrantOperationAccess(ctx context.Context, actor MutationActor, input OperationGrantInput) (*OperationGrant, bool, error)
	RevokeOperationAccess(ctx context.Context, actor MutationActor, grantID uuid.UUID) (*OperationGrant, bool, error)
	GetOperationGrant(ctx context.Context, accountID, grantID uuid.UUID) (*OperationGrant, error)
	ListOperationGrants(ctx context.Context, accountID uuid.UUID, filter OperationGrantFilter) ([]OperationGrant, error)
	PreviewOperationGrantImpact(ctx context.Context, accountID, grantID uuid.UUID) ([]OperationGrantImpact, error)
}

// OperationGrantChecker exposes non-transactional live evaluation of operation grants
// for plan and apply preflight callers outside the store package.
type OperationGrantChecker interface {
	CheckOperationGrants(
		ctx context.Context,
		accountID uuid.UUID,
		actorSubjectID uuid.UUID,
		ownerTeamID *uuid.UUID,
		ownerSubjectID *uuid.UUID,
		reqs []OperationGrantRequirement,
	) (*OperationGrantCheckResult, error)
}

type operationGrantReqPayload struct {
	Index              int        `json:"idx"`
	EntryID            string     `json:"entry_id"`
	OperationID        string     `json:"operation_id"`
	ServiceID          uuid.UUID  `json:"service_id"`
	ServiceVersionID   *uuid.UUID `json:"service_version_id,omitempty"`
	StableOperationKey string     `json:"stable_operation_key"`
}

// GrantOperationAccess creates an active operation grant idempotently and bumps
// the authorization revision with an audit event in the same transaction.
func (s *postgresStore) GrantOperationAccess(ctx context.Context, actor MutationActor, input OperationGrantInput) (*OperationGrant, bool, error) {
	// Reject invalid inputs before opening a database transaction.
	if err := validateOperationGrantInput(input); err != nil {
		return nil, false, err
	}
	tx, err := s.beginAccessMutation(ctx, actor)
	// Abort if the actor credential or subject is invalid or inactive.
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Serialize grant mutations with role bindings, archives, and approvals.
	if _, err := lockAuthorizationState(ctx, tx); err != nil {
		return nil, false, err
	}
	// Verify the target principal exists and is active while holding a row lock.
	if err := lockActiveGrantPrincipal(ctx, tx, input); err != nil {
		return nil, false, err
	}
	existing, err := findActiveOperationGrant(ctx, tx, input)
	// Surface lookup failures instead of inserting a duplicate grant.
	if err != nil && !errors.Is(err, ErrOperationGrantNotFound) {
		return nil, false, err
	}
	// Re-granting an identical active tuple is idempotent and must not bump revision.
	if existing != nil {
		// Record the no-op attempt and commit without advancing authorization revision.
		if err := commitIdempotentOperationGrantAudit(ctx, tx, actor, "operation_grant.grant", existing, "commit idempotent operation grant"); err != nil {
			return nil, false, err
		}
		return existing, false, nil
	}
	revision, err := bumpAuthorizationRevision(ctx, tx, true)
	// Abort grant creation if revision advancement fails.
	if err != nil {
		return nil, false, err
	}
	grant, err := insertOperationGrantRow(ctx, tx, actor.SubjectID, revision, input)
	// Roll back the revision bump if the grant row cannot be inserted.
	if err != nil {
		return nil, false, err
	}
	// Audit emission must commit atomically with the new grant.
	if err := auditOperationGrantMutation(ctx, tx, actor, "operation_grant.grant", grant, revision, true); err != nil {
		return nil, false, err
	}
	// Surface commit errors so callers never assume an uncommitted grant is effective.
	if err := tx.Commit(ctx); err != nil {
		return nil, false, fmt.Errorf("commit operation grant: %w", err)
	}
	return grant, true, nil
}

// RevokeOperationAccess revokes an active operation grant idempotently and bumps
// the authorization revision with an audit event in the same transaction.
func (s *postgresStore) RevokeOperationAccess(ctx context.Context, actor MutationActor, grantID uuid.UUID) (*OperationGrant, bool, error) {
	// Reject nil grant identifiers before opening a transaction.
	if grantID == uuid.Nil {
		return nil, false, ErrInvalidOperationGrantRequest
	}
	tx, err := s.beginAccessMutation(ctx, actor)
	// Reject invalid or inactive actor credentials before locking state.
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Serialize revocation with grants, role updates, and publication checks.
	if _, err := lockAuthorizationState(ctx, tx); err != nil {
		return nil, false, err
	}
	grant, err := lockOperationGrantRow(ctx, tx, grantID)
	// Return ErrOperationGrantNotFound or lock failure before mutating state.
	if err != nil {
		return nil, false, err
	}
	// Revoking an already-revoked grant stays idempotent without bumping revision.
	if grant.RevokedAt != nil {
		// Audit the repeated revoke and commit without advancing authorization revision.
		if err := commitIdempotentOperationGrantAudit(ctx, tx, actor, "operation_grant.revoke", grant, "commit idempotent operation grant revoke"); err != nil {
			return nil, false, err
		}
		return grant, false, nil
	}
	revision, err := bumpAuthorizationRevision(ctx, tx, true)
	// Abort if the global authorization revision cannot advance.
	if err != nil {
		return nil, false, err
	}
	revoked, err := revokeOperationGrantRow(ctx, tx, grantID, revision, actor.SubjectID)
	// Roll back revision changes if updating the grant row fails.
	if err != nil {
		return nil, false, err
	}
	// Record revocation in the same transaction so audit history matches effective access.
	if err := auditOperationGrantMutation(ctx, tx, actor, "operation_grant.revoke", revoked, revision, true); err != nil {
		return nil, false, err
	}
	// Report commit failures so callers do not treat an uncommitted revocation as complete.
	if err := tx.Commit(ctx); err != nil {
		return nil, false, fmt.Errorf("commit operation grant revoke: %w", err)
	}
	return revoked, true, nil
}

// commitIdempotentOperationGrantAudit audits a no-op grant/revoke attempt at the current
// authorization revision without bumping it, and commits the transaction.
func commitIdempotentOperationGrantAudit(
	ctx context.Context,
	tx pgx.Tx,
	actor MutationActor,
	action string,
	grant *OperationGrant,
	commitErrLabel string,
) error {
	revision, err := bumpAuthorizationRevision(ctx, tx, false)
	// Abort if the current authorization revision cannot be read for the idempotent audit row.
	if err != nil {
		return err
	}
	// Record caller intent with changed=false so audit history matches effective state.
	if err := auditOperationGrantMutation(ctx, tx, actor, action, grant, revision, false); err != nil {
		return err
	}
	// Fail closed so callers know when the idempotent audit record did not commit.
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("%s: %w", commitErrLabel, err)
	}
	return nil
}

// GetOperationGrant fetches a single operation grant scoped to accountID, including revoked rows.
func (s *postgresStore) GetOperationGrant(ctx context.Context, accountID, grantID uuid.UUID) (*OperationGrant, error) {
	// Require both account and grant identifiers so lookups never cross tenant boundaries.
	if accountID == uuid.Nil || grantID == uuid.Nil {
		return nil, ErrInvalidOperationGrantRequest
	}
	row := s.db.QueryRow(ctx, `
		SELECT `+operationGrantColumns+`
		FROM fused_operation_grants
		WHERE account_id = $1 AND grant_id = $2
	`, accountID, grantID)
	grant, err := scanOperationGrant(row)
	// Translate missing rows into the typed sentinel so callers distinguish not-found from DB failures.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrOperationGrantNotFound
	}
	// Surface unexpected query or scan failures instead of masking them as not-found.
	if err != nil {
		return nil, fmt.Errorf("get operation grant: %w", err)
	}
	return grant, nil
}

// ListOperationGrants returns grants for an account filtered deterministically.
func (s *postgresStore) ListOperationGrants(ctx context.Context, accountID uuid.UUID, filter OperationGrantFilter) ([]OperationGrant, error) {
	// Require an explicit account scope so listings never cross tenant boundaries.
	if accountID == uuid.Nil {
		return nil, ErrInvalidOperationGrantRequest
	}
	// Reject nil UUID pointers in optional filters instead of silently ignoring them.
	if (filter.TeamID != nil && *filter.TeamID == uuid.Nil) ||
		(filter.SubjectID != nil && *filter.SubjectID == uuid.Nil) ||
		(filter.ServiceID != nil && *filter.ServiceID == uuid.Nil) {
		return nil, ErrInvalidOperationGrantRequest
	}
	rows, err := s.db.Query(ctx, `
		SELECT `+operationGrantColumns+`
		FROM fused_operation_grants
		WHERE account_id = $1
			AND ($2::boolean OR revoked_at IS NULL)
			AND ($3::uuid IS NULL OR team_id = $3)
			AND ($4::uuid IS NULL OR subject_id = $4)
			AND ($5::uuid IS NULL OR service_id = $5)
			AND ($6::text = '' OR stable_operation_key = $6)
		ORDER BY service_id, stable_operation_key, COALESCE(team_id, subject_id), created_revision, grant_id
	`, accountID, filter.IncludeRevoked, filter.TeamID, filter.SubjectID, filter.ServiceID, strings.TrimSpace(filter.StableOperationKey))
	// Surface query errors directly instead of returning an empty grant slice.
	if err != nil {
		return nil, fmt.Errorf("list operation grants: %w", err)
	}
	defer rows.Close()
	grants := make([]OperationGrant, 0)
	for rows.Next() {
		grant, err := scanOperationGrant(rows)
		// Abort on decode failure so callers never observe partial authorization state.
		if err != nil {
			return nil, fmt.Errorf("scan operation grant: %w", err)
		}
		grants = append(grants, *grant)
	}
	return grants, rows.Err()
}

// PreviewOperationGrantImpact reports every active Execution Grant and deployed Capability App
// entry whose catalog operation matches the service operation authorized by grantID.
func (s *postgresStore) PreviewOperationGrantImpact(ctx context.Context, accountID, grantID uuid.UUID) ([]OperationGrantImpact, error) {
	// Require both account and grant identity to scope impact previews cleanly.
	if accountID == uuid.Nil || grantID == uuid.Nil {
		return nil, ErrInvalidOperationGrantRequest
	}
	rows, err := s.db.Query(ctx, previewOperationGrantImpactSQL, accountID, grantID)
	// Return query failures so revocation previews never falsely show zero impact.
	if err != nil {
		return nil, fmt.Errorf("preview operation grant impact: %w", err)
	}
	defer rows.Close()
	impacts := make([]OperationGrantImpact, 0)
	for rows.Next() {
		var impact OperationGrantImpact
		// Fail closed if any impact row cannot be decoded completely.
		if err := rows.Scan(
			&impact.TargetKind, &impact.TargetID, &impact.AppFamilyID,
			&impact.CanonicalName, &impact.DisplayName, &impact.Kind,
			&impact.Version, &impact.Status, &impact.Promoted,
			&impact.EntryID, &impact.OperationID, &impact.ServiceID,
			&impact.StableOperationKey,
		); err != nil {
			return nil, fmt.Errorf("scan operation grant impact: %w", err)
		}
		impacts = append(impacts, impact)
	}
	return impacts, rows.Err()
}

// CheckOperationGrantsTx evaluates the two-tier authorization precedence rule independently
// for the actor and resource owner (team or subject) inside the caller's query context.
func CheckOperationGrantsTx(
	ctx context.Context,
	q OperationGrantQuerier,
	accountID uuid.UUID,
	actorSubjectID uuid.UUID,
	ownerTeamID *uuid.UUID,
	ownerSubjectID *uuid.UUID,
	reqs []OperationGrantRequirement,
) (*OperationGrantCheckResult, error) {
	// Validate actor, account, and exclusive owner identity before querying permissions.
	if err := validateCheckOperationGrantsInput(accountID, actorSubjectID, ownerTeamID, ownerSubjectID, reqs); err != nil {
		return nil, err
	}
	var approvalRevision int64
	// Capture the current authorization revision alongside the grant evaluation.
	if err := q.QueryRow(ctx, `SELECT revision FROM fused_authorization_state WHERE singleton_key = 1`).Scan(&approvalRevision); err != nil {
		return nil, fmt.Errorf("load authorization revision for operation grant check: %w", err)
	}
	// Empty requirement sets are authorized without issuing a permission evaluation query.
	if len(reqs) == 0 {
		return &OperationGrantCheckResult{
			Allowed:          true,
			ApprovalRevision: approvalRevision,
			Missing:          []MissingOperationGrant{},
			AuditEntries:     []GrantAuditEntry{},
		}, nil
	}
	payload, err := marshalOperationGrantRequirements(reqs)
	// Abort if requirements cannot be serialized for set-based evaluation.
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, checkOperationGrantsSQL, accountID, actorSubjectID, ownerTeamID, ownerSubjectID, payload)
	// Query failures must never be treated as allowed.
	if err != nil {
		return nil, fmt.Errorf("check operation grants: %w", err)
	}
	defer rows.Close()
	return collectOperationGrantCheckResult(rows, reqs, approvalRevision, ownerTeamID != nil)
}

// validateExclusivePrincipal enforces that exactly one principal (team or subject)
// is specified with a non-nil UUID, matching the database CHECK constraint.
func validateExclusivePrincipal(teamID, subjectID *uuid.UUID) error {
	// Reject rows with neither principal or both principals set.
	if (teamID != nil) == (subjectID != nil) {
		return ErrInvalidOperationGrantRequest
	}
	// Reject explicit nil UUID pointers on whichever principal field was set.
	if (teamID != nil && *teamID == uuid.Nil) || (subjectID != nil && *subjectID == uuid.Nil) {
		return ErrInvalidOperationGrantRequest
	}
	return nil
}

// validateOperationGrantInput enforces principal XOR, non-nil IDs, and canonical key syntax.
func validateOperationGrantInput(input OperationGrantInput) error {
	// Account and service identity are mandatory for tenant-scoped grants.
	if input.AccountID == uuid.Nil || input.ServiceID == uuid.Nil {
		return ErrInvalidOperationGrantRequest
	}
	// Enforce exactly one non-nil principal (team or subject) matching the schema check constraint.
	if err := validateExclusivePrincipal(input.TeamID, input.SubjectID); err != nil {
		return err
	}
	// When pinning a specific service version, the UUID must be non-nil.
	if input.ServiceVersionID != nil && *input.ServiceVersionID == uuid.Nil {
		return ErrInvalidOperationGrantRequest
	}
	// Require canonical stable operation key syntax before persisting a grant row.
	if err := fusedobject.ValidateStableOperationKey(input.StableOperationKey); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidOperationGrantRequest, err)
	}
	return nil
}

// validateCheckOperationGrantsInput verifies account, actor, exclusive owner, and requirement fields.
func validateCheckOperationGrantsInput(
	accountID uuid.UUID,
	actorSubjectID uuid.UUID,
	ownerTeamID *uuid.UUID,
	ownerSubjectID *uuid.UUID,
	reqs []OperationGrantRequirement,
) error {
	// Actor and account must be known before evaluating authorization.
	if accountID == uuid.Nil || actorSubjectID == uuid.Nil {
		return ErrInvalidOperationGrantRequest
	}
	// Require exactly one non-nil owner principal (team or subject).
	if err := validateExclusivePrincipal(ownerTeamID, ownerSubjectID); err != nil {
		return err
	}
	for _, req := range reqs {
		// Reuse the shared typed requirement validator so store and API enforce identical invariants.
		if err := accesscontrol.ValidateOperationRequirement(accesscontrol.OperationRequirement{
			ServiceID:          req.ServiceID,
			ServiceVersionID:   req.ServiceVersionID,
			StableOperationKey: req.StableOperationKey,
			EntryID:            req.EntryID,
			OperationID:        req.OperationID,
			SourceSpan:         req.SourceSpan,
		}); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidOperationGrantRequest, err)
		}
	}
	return nil
}

// marshalOperationGrantRequirements serializes requirements with their original slice index.
func marshalOperationGrantRequirements(reqs []OperationGrantRequirement) ([]byte, error) {
	payload := make([]operationGrantReqPayload, len(reqs))
	for i, req := range reqs {
		payload[i] = operationGrantReqPayload{
			Index:              i,
			EntryID:            req.EntryID,
			OperationID:        req.OperationID,
			ServiceID:          req.ServiceID,
			ServiceVersionID:   req.ServiceVersionID,
			StableOperationKey: req.StableOperationKey,
		}
	}
	encoded, err := json.Marshal(payload)
	// Abort if the requirements slice cannot be serialized for set-based SQL evaluation.
	if err != nil {
		return nil, fmt.Errorf("marshal operation grant requirements: %w", err)
	}
	return encoded, nil
}

// lockActiveGrantPrincipal verifies the grant target team or subject exists and is active.
func lockActiveGrantPrincipal(ctx context.Context, tx pgx.Tx, input OperationGrantInput) error {
	// Team grants lock fused_teams; subject grants fall through to lock fused_subjects.
	if input.TeamID != nil {
		var status TeamStatus
		// Locking the team row prevents concurrent archive from completing before this grant commits.
		err := tx.QueryRow(ctx, `SELECT status FROM fused_teams WHERE id = $1 FOR UPDATE`, *input.TeamID).Scan(&status)
		// Map missing team rows to the shared ErrTeamNotFound sentinel.
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTeamNotFound
		}
		// Surface unexpected database failures instead of masking them as missing teams.
		if err != nil {
			return fmt.Errorf("lock team for operation grant: %w", err)
		}
		// Archived teams must not acquire new effective operation grants.
		if status == TeamStatusArchived {
			return ErrTeamArchived
		}
		return nil
	}
	var status string
	// Locking the subject row ensures grants cannot target deleted or inactive subjects.
	err := tx.QueryRow(ctx, `SELECT status FROM fused_subjects WHERE id = $1 FOR UPDATE`, *input.SubjectID).Scan(&status)
	// Map missing subjects to ErrOperationGrantSubjectNotFound before inspecting status.
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrOperationGrantSubjectNotFound
	}
	// Surface unexpected lock/query errors rather than reporting the subject as missing.
	if err != nil {
		return fmt.Errorf("lock subject for operation grant: %w", err)
	}
	// Only active subjects may acquire new operation grants.
	if status != "active" {
		return ErrOperationGrantSubjectNotFound
	}
	return nil
}

// findActiveOperationGrant looks up an existing active grant matching the exact tuple.
func findActiveOperationGrant(ctx context.Context, tx pgx.Tx, input OperationGrantInput) (*OperationGrant, error) {
	row := tx.QueryRow(ctx, `
		SELECT `+operationGrantColumns+`
		FROM fused_operation_grants
		WHERE account_id = $1
			AND team_id IS NOT DISTINCT FROM $2::uuid
			AND subject_id IS NOT DISTINCT FROM $3::uuid
			AND service_id = $4
			AND stable_operation_key = $5
			AND service_version_id IS NOT DISTINCT FROM $6::uuid
			AND revoked_at IS NULL
		LIMIT 1
	`, input.AccountID, input.TeamID, input.SubjectID, input.ServiceID, input.StableOperationKey, input.ServiceVersionID)
	grant, err := scanOperationGrant(row)
	// Translate no-row lookup to the typed sentinel so callers insert a new active grant.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrOperationGrantNotFound
	}
	// Propagate unexpected scan/query errors so callers never create duplicate grants blindly.
	if err != nil {
		return nil, fmt.Errorf("find active operation grant: %w", err)
	}
	return grant, nil
}

// insertOperationGrantRow inserts a new active operation grant row inside the caller's transaction.
func insertOperationGrantRow(ctx context.Context, tx pgx.Tx, createdBy uuid.UUID, revision int64, input OperationGrantInput) (*OperationGrant, error) {
	grantID := uuid.New()
	row := tx.QueryRow(ctx, `
		INSERT INTO fused_operation_grants (
			grant_id, account_id, team_id, subject_id, service_id, stable_operation_key,
			service_version_id, created_revision, created_by_subject_id
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING `+operationGrantColumns, grantID, input.AccountID, input.TeamID, input.SubjectID, input.ServiceID, input.StableOperationKey, input.ServiceVersionID, revision, createdBy)
	grant, err := scanOperationGrant(row)
	// Wrap insert/decode failures so the caller rolls back the revision bump.
	if err != nil {
		return nil, fmt.Errorf("insert operation grant: %w", err)
	}
	return grant, nil
}

// lockOperationGrantRow locks one operation grant row by ID before revocation.
func lockOperationGrantRow(ctx context.Context, tx pgx.Tx, grantID uuid.UUID) (*OperationGrant, error) {
	row := tx.QueryRow(ctx, `
		SELECT `+operationGrantColumns+`
		FROM fused_operation_grants
		WHERE grant_id = $1
		FOR UPDATE
	`, grantID)
	grant, err := scanOperationGrant(row)
	// Missing grant IDs return ErrOperationGrantNotFound for clean caller mapping.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrOperationGrantNotFound
	}
	// Surface unexpected lock failures instead of reporting not-found.
	if err != nil {
		return nil, fmt.Errorf("lock operation grant: %w", err)
	}
	return grant, nil
}

// revokeOperationGrantRow marks an active grant revoked with the new authorization revision.
func revokeOperationGrantRow(ctx context.Context, tx pgx.Tx, grantID uuid.UUID, revision int64, revokedBy uuid.UUID) (*OperationGrant, error) {
	row := tx.QueryRow(ctx, `
		UPDATE fused_operation_grants
		SET revoked_at = NOW(), revoked_revision = $2, revoked_by_subject_id = $3
		WHERE grant_id = $1
		RETURNING `+operationGrantColumns, grantID, revision, revokedBy)
	grant, err := scanOperationGrant(row)
	// Wrap update/decode errors so the transaction rolls back without partial state.
	if err != nil {
		return nil, fmt.Errorf("revoke operation grant: %w", err)
	}
	return grant, nil
}

// scanOperationGrant decodes a single row into an OperationGrant struct.
func scanOperationGrant(row pgx.Row) (*OperationGrant, error) {
	var grant OperationGrant
	// Preserve pgx.ErrNoRows unwrapped so callers can distinguish absent grants from decode errors.
	if err := row.Scan(
		&grant.GrantID, &grant.AccountID, &grant.TeamID, &grant.SubjectID,
		&grant.ServiceID, &grant.StableOperationKey, &grant.ServiceVersionID,
		&grant.CreatedRevision, &grant.RevokedRevision, &grant.CreatedBySubjectID,
		&grant.RevokedBySubjectID, &grant.CreatedAt, &grant.RevokedAt,
	); err != nil {
		return nil, err
	}
	return &grant, nil
}

// auditOperationGrantMutation records grant/revoke actions in fused_audit_events using the caller's tx.
func auditOperationGrantMutation(ctx context.Context, tx pgx.Tx, actor MutationActor, action string, grant *OperationGrant, revision int64, changed bool) error {
	var teamID, subjectID, versionID any
	// Populate only non-nil optional identifiers so audit metadata stays clean JSON.
	if grant.TeamID != nil {
		teamID = grant.TeamID.String()
	}
	// Include subject_id only when the grant targets an individual subject.
	if grant.SubjectID != nil {
		subjectID = grant.SubjectID.String()
	}
	// Include service_version_id only when the grant is version-pinned.
	if grant.ServiceVersionID != nil {
		versionID = grant.ServiceVersionID.String()
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO fused_audit_events (
			actor_subject_id, actor_credential_id, action, permission, resource_type,
			resource_id, request_id, trace_id, outcome, metadata
		) VALUES ($1, $2, $3, 'access.manage', 'service', $4, $5, $6, 'succeeded',
			jsonb_build_object(
				'grant_id', $7::text,
				'team_id', $8::text,
				'subject_id', $9::text,
				'stable_operation_key', $10::text,
				'service_version_id', $11::text,
				'authorization_revision', $12::bigint,
				'changed', $13::boolean
			))
	`, actor.SubjectID, actor.CredentialID, action, grant.ServiceID, actor.RequestID, actor.TraceID,
		grant.GrantID.String(), teamID, subjectID, grant.StableOperationKey, versionID, revision, changed)
	// Audit failures must abort the mutation transaction so state changes are never unaudited.
	if err != nil {
		return fmt.Errorf("audit operation grant mutation: %w", err)
	}
	return nil
}

type auditEntryKey struct {
	entryID     string
	operationID string
}

// collectOperationGrantCheckResult folds per-requirement SQL results into missing diagnostics
// and deduplicated audit entries ordered deterministically.
func collectOperationGrantCheckResult(
	rows pgx.Rows,
	reqs []OperationGrantRequirement,
	approvalRevision int64,
	ownerIsTeam bool,
) (*OperationGrantCheckResult, error) {
	ownerMissingOn := MissingGrantOnOwnerSubject
	// Report team vs. subject ownership accurately in missing-grant diagnostics.
	if ownerIsTeam {
		ownerMissingOn = MissingGrantOnOwnerTeam
	}
	missing := make([]MissingOperationGrant, 0)
	auditByKey := make(map[auditEntryKey]GrantAuditEntry, len(reqs))

	for rows.Next() {
		var idx int
		var actorConsume, ownerConsume bool
		var actorGrantID, ownerGrantID *uuid.UUID
		// Fail closed on decode errors so partial checks never appear authorized.
		if err := rows.Scan(&idx, &actorConsume, &actorGrantID, &ownerConsume, &ownerGrantID); err != nil {
			return nil, fmt.Errorf("scan operation grant check row: %w", err)
		}
		req := reqs[idx]
		actorAllowed := actorConsume || actorGrantID != nil
		ownerAllowed := ownerConsume || ownerGrantID != nil
		// Record actor and owner gaps independently so diagnostics expose every missing grant.
		if !actorAllowed {
			missing = append(missing, MissingOperationGrant{
				EntryID:            req.EntryID,
				OperationID:        req.OperationID,
				ServiceID:          req.ServiceID,
				StableOperationKey: req.StableOperationKey,
				MissingOn:          MissingGrantOnActor,
				SourceSpan:         req.SourceSpan,
			})
		}
		// Report owner shortfalls separately even when the actor also lacks access.
		if !ownerAllowed {
			missing = append(missing, MissingOperationGrant{
				EntryID:            req.EntryID,
				OperationID:        req.OperationID,
				ServiceID:          req.ServiceID,
				StableOperationKey: req.StableOperationKey,
				MissingOn:          ownerMissingOn,
				SourceSpan:         req.SourceSpan,
			})
		}
		// Only record an audit entry when both actor and owner satisfy the requirement.
		if !actorAllowed || !ownerAllowed {
			continue
		}
		candidate := resolveAuditEntry(req, actorConsume, actorGrantID, ownerConsume, ownerGrantID)
		key := auditEntryKey{entryID: req.EntryID, operationID: req.OperationID}
		// Merge duplicate (entry_id, operation_id) references deterministically rather than overwriting.
		if existing, exists := auditByKey[key]; exists {
			auditByKey[key] = mergeAuditEntries(existing, candidate)
		} else {
			auditByKey[key] = candidate
		}
	}
	// Surface cursor iteration errors so truncated result sets never pass authorization.
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate operation grant check rows: %w", err)
	}
	auditEntries := make([]GrantAuditEntry, 0, len(auditByKey))
	for _, entry := range auditByKey {
		auditEntries = append(auditEntries, entry)
	}
	// Deterministic ordering keeps audit diffs and tests reproducible.
	sort.Slice(auditEntries, func(i, j int) bool {
		// Primary sort by entry ID, breaking ties by operation ID.
		if auditEntries[i].EntryID != auditEntries[j].EntryID {
			return auditEntries[i].EntryID < auditEntries[j].EntryID
		}
		return auditEntries[i].OperationID < auditEntries[j].OperationID
	})
	return &OperationGrantCheckResult{
		Allowed:          len(missing) == 0,
		ApprovalRevision: approvalRevision,
		Missing:          missing,
		AuditEntries:     auditEntries,
	}, nil
}

// resolveAuditEntry chooses the authoritative grant tier for one requirement, preferring
// service_consume on each side and retaining an operation_grant ID whenever either side relied on one.
func resolveAuditEntry(
	req OperationGrantRequirement,
	actorConsume bool,
	actorGrantID *uuid.UUID,
	ownerConsume bool,
	ownerGrantID *uuid.UUID,
) GrantAuditEntry {
	entry := GrantAuditEntry{
		EntryID:            req.EntryID,
		OperationID:        req.OperationID,
		ServiceID:          req.ServiceID,
		StableOperationKey: req.StableOperationKey,
		GrantSource:        GrantSourceServiceConsume,
	}
	// Both sides holding wildcard service.consume requires no operation_grant dependency.
	if actorConsume && ownerConsume {
		return entry
	}
	// When only the owner relies on an operation_grant, retain its ID so impact previews catch it.
	if actorConsume && !ownerConsume {
		id := *ownerGrantID
		entry.GrantSource = GrantSourceOperationGrant
		entry.GrantID = &id
		return entry
	}
	// When only the actor relies on an operation_grant, retain its ID.
	if !actorConsume && ownerConsume {
		id := *actorGrantID
		entry.GrantSource = GrantSourceOperationGrant
		entry.GrantID = &id
		return entry
	}
	// When both sides rely on operation grants, pick the smaller UUID string deterministically.
	chosen := *actorGrantID
	if ownerGrantID.String() < chosen.String() {
		chosen = *ownerGrantID
	}
	entry.GrantSource = GrantSourceOperationGrant
	entry.GrantID = &chosen
	return entry
}

// mergeAuditEntries deduplicates repeated (entry_id, operation_id) audit entries deterministically.
func mergeAuditEntries(existing, candidate GrantAuditEntry) GrantAuditEntry {
	// Prefer service_consume over operation_grant when merging equivalent audit rows.
	if existing.GrantSource == GrantSourceServiceConsume {
		return existing
	}
	if candidate.GrantSource == GrantSourceServiceConsume {
		return candidate
	}
	// When both are operation grants, pick the lexicographically smallest grant UUID.
	if candidate.GrantID.String() < existing.GrantID.String() {
		return candidate
	}
	return existing
}

// previewOperationGrantImpactSQL resolves the granted service operation's catalog slug(s) and endpoint
// name(s) and returns every matching non-revoked Execution Grant and deployed Capability App entry.
const previewOperationGrantImpactSQL = `
WITH target_grant AS (
	SELECT grant_id, account_id, team_id, subject_id, service_id, stable_operation_key, service_version_id
	FROM fused_operation_grants
	WHERE account_id = $1 AND grant_id = $2
), grant_slugs AS (
	SELECT tg.grant_id, tg.account_id, tg.team_id, tg.subject_id, tg.service_id,
		tg.stable_operation_key, tg.service_version_id,
		lower(btrim(ws.service_slug)) AS slug_candidate
	FROM target_grant tg
	JOIN fused_workspace_services ws ON ws.service_id = tg.service_id
	WHERE ws.service_slug IS NOT NULL AND btrim(ws.service_slug) <> ''
	UNION
	SELECT tg.grant_id, tg.account_id, tg.team_id, tg.subject_id, tg.service_id,
		tg.stable_operation_key, tg.service_version_id,
		lower(split_part(btrim(ws.service_slug), '/', 2)) AS slug_candidate
	FROM target_grant tg
	JOIN fused_workspace_services ws ON ws.service_id = tg.service_id
	WHERE ws.service_slug IS NOT NULL AND strpos(btrim(ws.service_slug), '/') > 0
		AND btrim(split_part(btrim(ws.service_slug), '/', 2)) <> ''
), matched_ops AS (
	SELECT DISTINCT gs.account_id, gs.team_id, gs.subject_id, gs.service_id,
		gs.stable_operation_key, gs.service_version_id, gs.slug_candidate,
		snap.version AS service_version,
		ep.name AS endpoint_name,
		CASE
			WHEN lower(COALESCE(ep.operation_json->>'provider_protocol', '')) IN ('mcp', 'a2a')
				THEN lower(ep.operation_json->>'provider_protocol')
			ELSE ''
		END AS endpoint_surface
	FROM grant_slugs gs
	JOIN fused_service_contract_snapshots snap ON snap.service_id = gs.service_id
	JOIN fused_service_contract_endpoints ep ON ep.snapshot_id = snap.id
	WHERE COALESCE(NULLIF(ep.stable_key, ''), ep.operation_json->>'stable_key') = gs.stable_operation_key
		AND (gs.service_version_id IS NULL OR snap.service_version_id = gs.service_version_id)
), team_members AS (
	SELECT membership.member_subject_id
	FROM target_grant tg
	JOIN fused_team_memberships membership ON membership.team_id = tg.team_id
	JOIN fused_subjects subj ON subj.id = membership.member_subject_id AND subj.status = 'active'
	WHERE tg.team_id IS NOT NULL
), grant_impacts AS (
	SELECT DISTINCT
		'execution_grant'::text AS target_kind,
		eg.id AS target_id,
		NULL::uuid AS app_family_id,
		eg.name AS canonical_name,
		eg.name AS display_name,
		'execution_grant'::text AS kind,
		'rev:' || eg.grant_rev::text AS version,
		eg.approval_status AS status,
		(eg.approval_status = 'approved') AS promoted,
		''::text AS entry_id,
		op_ref AS operation_id,
		mo.service_id,
		mo.stable_operation_key
	FROM matched_ops mo
	JOIN fused_execution_grants eg ON eg.revoked_at IS NULL AND eg.approval_status <> 'revoked'
	CROSS JOIN LATERAL unnest(eg.allowed_operations) AS op_ref
	WHERE (
		(mo.team_id IS NOT NULL AND (
			eg.owner_team_id = mo.team_id
			OR eg.owner_subject_id IN (SELECT member_subject_id FROM team_members)
			OR (eg.owner_team_id IS NULL AND eg.owner_subject_id IS NULL)
		))
		OR (mo.subject_id IS NOT NULL AND (
			eg.owner_subject_id = mo.subject_id
			OR (eg.owner_team_id IS NULL AND eg.owner_subject_id IS NULL)
		))
	)
	AND (
		(
			split_part(op_ref, ':', 2) = '*'
			AND (
				lower(regexp_replace(split_part(op_ref, ':', 1), '^(.+)@[^@/]+$', '\1')) = mo.slug_candidate
				OR (
					mo.endpoint_surface <> ''
					AND lower(regexp_replace(split_part(op_ref, ':', 1), '^(.+)@[^@/]+$', '\1')) = mo.slug_candidate || '/' || mo.endpoint_surface
				)
			)
		)
		OR (
			split_part(op_ref, ':', 2) = mo.endpoint_name
			AND lower(regexp_replace(split_part(op_ref, ':', 1), '^(.+)@[^@/]+$', '\1')) = CASE
				WHEN mo.endpoint_surface = '' THEN mo.slug_candidate
				ELSE mo.slug_candidate || '/' || mo.endpoint_surface
			END
		)
	)
	AND (
		mo.service_version_id IS NULL
		OR NOT (split_part(op_ref, ':', 1) ~ '^.+@[^@/]+$')
		OR mo.service_version = regexp_replace(split_part(op_ref, ':', 1), '^.+@([^@/]+)$', '\1')
		OR mo.service_version LIKE regexp_replace(split_part(op_ref, ':', 1), '^.+@([^@/]+)$', '\1') || '.%'
	)
), capability_app_impacts AS (
	SELECT DISTINCT
		'capability_app'::text AS target_kind,
		app.app_id AS target_id,
		family.app_family_id AS app_family_id,
		family.canonical_name AS canonical_name,
		family.display_name AS display_name,
		family.kind AS kind,
		app.version AS version,
		app.status AS status,
		COALESCE(family.archived_at IS NULL AND family.kind = 'unified_app' AND family.unified_active_app_id = app.app_id, false) AS promoted,
		entry.key AS entry_id,
		op_ref AS operation_id,
		mo.service_id,
		mo.stable_operation_key
	FROM matched_ops mo
	JOIN fused_app_families family ON family.account_id = mo.account_id
		AND family.kind = 'unified_app'
		AND family.archived_at IS NULL
	JOIN fused_apps app ON app.app_family_id = family.app_family_id
		AND app.account_id = family.account_id
		AND app.status IN ('active', 'deprecated')
	JOIN fused_unified_app_bundles bundle ON bundle.app_id = app.app_id
	CROSS JOIN LATERAL jsonb_each(COALESCE(bundle.manifest->'entries', '{}'::jsonb)) AS entry(key, val)
	CROSS JOIN LATERAL jsonb_array_elements_text(COALESCE(entry.val->'operations', '[]'::jsonb)) AS op_ref
	WHERE (
		(mo.team_id IS NOT NULL AND (
			family.owner_team_id = mo.team_id
			OR family.owner_subject_id IN (SELECT member_subject_id FROM team_members)
			OR (family.owner_team_id IS NULL AND family.owner_subject_id IS NULL)
		))
		OR (mo.subject_id IS NOT NULL AND (
			family.owner_subject_id = mo.subject_id
			OR (family.owner_team_id IS NULL AND family.owner_subject_id IS NULL)
		))
	)
	AND (
		(
			split_part(op_ref, ':', 2) = '*'
			AND (
				lower(regexp_replace(split_part(op_ref, ':', 1), '^(.+)@[^@/]+$', '\1')) = mo.slug_candidate
				OR (
					mo.endpoint_surface <> ''
					AND lower(regexp_replace(split_part(op_ref, ':', 1), '^(.+)@[^@/]+$', '\1')) = mo.slug_candidate || '/' || mo.endpoint_surface
				)
			)
		)
		OR (
			split_part(op_ref, ':', 2) = mo.endpoint_name
			AND lower(regexp_replace(split_part(op_ref, ':', 1), '^(.+)@[^@/]+$', '\1')) = CASE
				WHEN mo.endpoint_surface = '' THEN mo.slug_candidate
				ELSE mo.slug_candidate || '/' || mo.endpoint_surface
			END
		)
	)
	AND (
		mo.service_version_id IS NULL
		OR NOT (split_part(op_ref, ':', 1) ~ '^.+@[^@/]+$')
		OR mo.service_version = regexp_replace(split_part(op_ref, ':', 1), '^.+@([^@/]+)$', '\1')
		OR mo.service_version LIKE regexp_replace(split_part(op_ref, ':', 1), '^.+@([^@/]+)$', '\1') || '.%'
	)
)
SELECT target_kind, target_id, app_family_id, canonical_name, display_name, kind,
	version, status, promoted, entry_id, operation_id, service_id, stable_operation_key
FROM (
	SELECT * FROM grant_impacts
	UNION ALL
	SELECT * FROM capability_app_impacts
) combined
ORDER BY target_kind, canonical_name, version, entry_id, operation_id, target_id`

const checkOperationGrantsSQL = `
WITH requested AS (
	SELECT (item->>'idx')::integer AS idx,
		item->>'entry_id' AS entry_id,
		item->>'operation_id' AS operation_id,
		(item->>'service_id')::uuid AS service_id,
		NULLIF(item->>'service_version_id', '')::uuid AS service_version_id,
		item->>'stable_operation_key' AS stable_operation_key
	FROM jsonb_array_elements($5::jsonb) AS item
), workspace AS (
	SELECT id FROM fused_workspaces WHERE singleton_key = 1
), actor AS (
	SELECT id FROM fused_subjects WHERE id = $2 AND status = 'active'
), actor_teams AS (
	SELECT membership.team_id
	FROM actor
	JOIN fused_team_memberships membership ON membership.member_subject_id = actor.id
	JOIN fused_teams team ON team.id = membership.team_id AND team.status = 'active'
), actor_principals(subject_type, subject_id) AS (
	SELECT 'subject'::text, actor.id FROM actor
	UNION ALL
	SELECT 'team'::text, actor_teams.team_id FROM actor_teams
	UNION ALL
	SELECT 'workspace'::text, workspace.id FROM workspace JOIN actor ON true
), actor_consume_services AS (
	SELECT binding.resource_type, binding.resource_id
	FROM actor_principals principal
	JOIN fused_role_bindings binding ON binding.subject_type = principal.subject_type AND binding.subject_id = principal.subject_id
	JOIN fused_roles role ON role.id = binding.role_id AND role.scope_type = binding.resource_type
	JOIN fused_role_permissions permission ON permission.role_id = binding.role_id AND permission.permission = 'service.consume'
	WHERE binding.resource_type IN ('workspace', 'service')
), owner_team AS (
	SELECT team.id
	FROM fused_teams team
	WHERE $3::uuid IS NOT NULL AND team.id = $3::uuid AND team.status = 'active'
), owner_subject AS (
	SELECT subject.id
	FROM fused_subjects subject
	WHERE $3::uuid IS NULL AND $4::uuid IS NOT NULL AND subject.id = $4::uuid AND subject.status = 'active'
), owner_teams AS (
	SELECT owner_team.id AS team_id FROM owner_team
	UNION ALL
	SELECT membership.team_id
	FROM owner_subject
	JOIN fused_team_memberships membership ON membership.member_subject_id = owner_subject.id
	JOIN fused_teams team ON team.id = membership.team_id AND team.status = 'active'
), owner_principals(subject_type, subject_id) AS (
	SELECT 'team'::text, owner_teams.team_id FROM owner_teams
	UNION ALL
	SELECT 'subject'::text, owner_subject.id FROM owner_subject
	UNION ALL
	SELECT 'workspace'::text, workspace.id
	FROM workspace
	WHERE EXISTS (SELECT 1 FROM owner_team) OR EXISTS (SELECT 1 FROM owner_subject)
), owner_consume_services AS (
	SELECT binding.resource_type, binding.resource_id
	FROM owner_principals principal
	JOIN fused_role_bindings binding ON binding.subject_type = principal.subject_type AND binding.subject_id = principal.subject_id
	JOIN fused_roles role ON role.id = binding.role_id AND role.scope_type = binding.resource_type
	JOIN fused_role_permissions permission ON permission.role_id = binding.role_id AND permission.permission = 'service.consume'
	WHERE binding.resource_type IN ('workspace', 'service')
)
SELECT requested.idx,
	EXISTS (
		SELECT 1 FROM actor_consume_services ac
		WHERE ac.resource_type = 'workspace' OR (ac.resource_type = 'service' AND ac.resource_id = requested.service_id)
	) AS actor_consume,
	(
		SELECT MIN(g.grant_id::text)::uuid
		FROM fused_operation_grants g
		WHERE g.account_id = $1
			AND g.revoked_at IS NULL
			AND g.service_id = requested.service_id
			AND g.stable_operation_key = requested.stable_operation_key
			AND (g.service_version_id IS NULL OR g.service_version_id = requested.service_version_id)
			AND (
				g.subject_id IN (SELECT id FROM actor)
				OR g.team_id IN (SELECT team_id FROM actor_teams)
			)
	) AS actor_grant_id,
	EXISTS (
		SELECT 1 FROM owner_consume_services oc
		WHERE oc.resource_type = 'workspace' OR (oc.resource_type = 'service' AND oc.resource_id = requested.service_id)
	) AS owner_consume,
	(
		SELECT MIN(g.grant_id::text)::uuid
		FROM fused_operation_grants g
		WHERE g.account_id = $1
			AND g.revoked_at IS NULL
			AND g.service_id = requested.service_id
			AND g.stable_operation_key = requested.stable_operation_key
			AND (g.service_version_id IS NULL OR g.service_version_id = requested.service_version_id)
			AND (
				g.subject_id IN (SELECT id FROM owner_subject)
				OR g.team_id IN (SELECT team_id FROM owner_teams)
			)
	) AS owner_grant_id
FROM requested
ORDER BY requested.idx`

// CheckOperationGrants evaluates live operation grants against the store pool using
// the exact same SQL precedence rules enforced inside transactional authorization checks.
func (s *postgresStore) CheckOperationGrants(
	ctx context.Context,
	accountID uuid.UUID,
	actorSubjectID uuid.UUID,
	ownerTeamID *uuid.UUID,
	ownerSubjectID *uuid.UUID,
	reqs []OperationGrantRequirement,
) (*OperationGrantCheckResult, error) {
	return CheckOperationGrantsTx(ctx, s.db, accountID, actorSubjectID, ownerTeamID, ownerSubjectID, reqs)
}

var _ OperationGrantRepository = (*postgresStore)(nil)
var _ OperationGrantChecker = (*postgresStore)(nil)
