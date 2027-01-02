package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

const (
	executionGrantDefaultListLimit = 200
	executionGrantMaxListLimit     = 1000
)

var (
	// ErrExecutionGrantNotFound indicates no Execution Grant matches the requested UUID or name.
	ErrExecutionGrantNotFound = errors.New("execution grant not found")
	// ErrExecutionGrantConflict indicates a duplicate Grant name or invalid lifecycle transition.
	ErrExecutionGrantConflict = errors.New("execution grant conflict")
	// ErrExecutionGrantInUse indicates an Execution Grant is still referenced by static tokens or triggers.
	ErrExecutionGrantInUse = errors.New("execution grant is still referenced by tokens or triggers")
	// ErrExecutionGrantInvalid indicates an Execution Grant payload failed structural or policy validation.
	ErrExecutionGrantInvalid = errors.New("execution grant is invalid")
	// ErrExecutionGrantForbidden indicates the caller is not an active member of the required approving team.
	ErrExecutionGrantForbidden = errors.New("execution grant approval action is forbidden")
	// ErrGrantOIDCBindingNotFound indicates no OIDC trust binding matches the requested ID on the Grant.
	ErrGrantOIDCBindingNotFound = errors.New("grant OIDC binding not found")
	// ErrGrantOIDCBindingConflict indicates a duplicate binding name on the same Execution Grant.
	ErrGrantOIDCBindingConflict = errors.New("grant OIDC binding name already exists")
	// ErrGrantChangeRequestConflict indicates a pending staged widening change request already exists for this Grant.
	ErrGrantChangeRequestConflict = errors.New("a pending change request already exists for this execution grant")
	// ErrGrantServiceApprovalNotFound indicates no matching service approval row exists for the Grant and service.
	ErrGrantServiceApprovalNotFound = errors.New("grant service approval not found")
)

// ExecutionGrantActorMode controls whether runtime token exchange forbids, accepts, or requires a verified end-user actor_token.
type ExecutionGrantActorMode string

const (
	ExecutionGrantActorNone     ExecutionGrantActorMode = "none"
	ExecutionGrantActorOptional ExecutionGrantActorMode = "optional"
	ExecutionGrantActorRequired ExecutionGrantActorMode = "required"
)

// Valid reports whether m is one of the schema-admitted actor modes.
func (m ExecutionGrantActorMode) Valid() bool {
	// Restrict actor_mode to the closed three-value set enforced by fused_execution_grants.
	switch m {
	case ExecutionGrantActorNone, ExecutionGrantActorOptional, ExecutionGrantActorRequired:
		return true
	default:
		return false
	}
}

// ExecutionGrantApprovalStatus tracks the live approval lifecycle of an Execution Grant.
type ExecutionGrantApprovalStatus string

const (
	ExecutionGrantPendingApproval ExecutionGrantApprovalStatus = "pending_approval"
	ExecutionGrantApproved        ExecutionGrantApprovalStatus = "approved"
	ExecutionGrantRejected        ExecutionGrantApprovalStatus = "rejected"
	ExecutionGrantRevoked         ExecutionGrantApprovalStatus = "revoked"
)

// Valid reports whether s matches one of the four Grant approval lifecycle states.
func (s ExecutionGrantApprovalStatus) Valid() bool {
	// Restrict approval_status strictly to schema-checked values.
	switch s {
	case ExecutionGrantPendingApproval, ExecutionGrantApproved, ExecutionGrantRejected, ExecutionGrantRevoked:
		return true
	default:
		return false
	}
}

// GrantServiceApprovalStatus tracks one owning team's decision on a per-service Grant approval row.
type GrantServiceApprovalStatus string

const (
	GrantServiceApprovalPending  GrantServiceApprovalStatus = "pending"
	GrantServiceApprovalApproved GrantServiceApprovalStatus = "approved"
	GrantServiceApprovalRejected GrantServiceApprovalStatus = "rejected"
	GrantServiceApprovalRevoked  GrantServiceApprovalStatus = "revoked"
)

// GrantChangeRequestStatus tracks the lifecycle of a zero-downtime staged Grant widening request.
type GrantChangeRequestStatus string

const (
	GrantChangeRequestPending    GrantChangeRequestStatus = "pending"
	GrantChangeRequestApplied    GrantChangeRequestStatus = "applied"
	GrantChangeRequestRejected   GrantChangeRequestStatus = "rejected"
	GrantChangeRequestSuperseded GrantChangeRequestStatus = "superseded"
)

// GrantFixedBinding pins one outbound OAuth connection (and optional active resource) on a fixed-mode Grant.
type GrantFixedBinding struct {
	GrantID          uuid.UUID  `json:"grant_id,omitempty"`
	ServiceID        uuid.UUID  `json:"service_id"`
	AuthName         string     `json:"auth_name"`
	AuthConnectionID uuid.UUID  `json:"auth_connection_id"`
	ResourceID       *uuid.UUID `json:"resource_id,omitempty"`
	CreatedAt        time.Time  `json:"created_at,omitempty"`
}

// ToExecutionTokenBinding projects a GrantFixedBinding into the shared ExecutionTokenBinding runtime shape.
func (b GrantFixedBinding) ToExecutionTokenBinding() ExecutionTokenBinding {
	var resID *uuid.UUID
	// Copy optional resource UUID defensively to avoid shared pointer aliasing.
	if b.ResourceID != nil {
		copied := *b.ResourceID
		resID = &copied
	}
	return ExecutionTokenBinding{
		ServiceID:        b.ServiceID,
		AuthName:         b.AuthName,
		AuthConnectionID: b.AuthConnectionID,
		ResourceID:       resID,
		CreatedAt:        b.CreatedAt,
	}
}

// GrantOIDCBinding maps an Execution Grant to one OIDC workload provider, claim predicates, and optional actor IdP rules.
type GrantOIDCBinding struct {
	ID                    uuid.UUID       `json:"id"`
	GrantID               uuid.UUID       `json:"grant_id"`
	OIDCProviderID        uuid.UUID       `json:"oidc_provider_id"`
	ProviderName          string          `json:"provider_name,omitempty"`
	ProviderIssuer        string          `json:"provider_issuer,omitempty"`
	Name                  string          `json:"name"`
	ClaimRules            json.RawMessage `json:"claim_rules"`
	ActorProviderID       *uuid.UUID      `json:"actor_provider_id,omitempty"`
	ActorProviderName     string          `json:"actor_provider_name,omitempty"`
	ActorExpectedAudience string          `json:"actor_expected_audience,omitempty"`
	ActorClaimRules       json.RawMessage `json:"actor_claim_rules,omitempty"`
	ActorEndUserRefClaim  string          `json:"actor_end_user_ref_claim"`
	MaxTTLOverrideSec     *int            `json:"max_ttl_override_sec,omitempty"`
	Enabled               bool            `json:"enabled"`
	CreatedBySubject      *uuid.UUID      `json:"created_by_subject,omitempty"`
	CreatedAt             time.Time       `json:"created_at"`
	UpdatedAt             time.Time       `json:"updated_at"`
}

// GrantServiceApproval records one owning team's approval gate for a locked workspace service or Capability App on a Grant or staged change.
type GrantServiceApproval struct {
	ID                uuid.UUID                  `json:"id"`
	GrantID           uuid.UUID                  `json:"grant_id"`
	ChangeRequestID   *uuid.UUID                 `json:"change_request_id,omitempty"`
	ServiceID         *uuid.UUID                 `json:"service_id,omitempty"`
	ServiceSlug       string                     `json:"service_slug,omitempty"`
	AppFamilyID       *uuid.UUID                 `json:"app_family_id,omitempty"`
	AppSlug           string                     `json:"app_slug,omitempty"`
	ApprovingTeamID   uuid.UUID                  `json:"approving_team_id"`
	ApprovingTeamSlug string                     `json:"approving_team_slug,omitempty"`
	ApprovingTeamName string                     `json:"approving_team_name,omitempty"`
	ScopeDigest       string                     `json:"scope_digest"`
	Status            GrantServiceApprovalStatus `json:"status"`
	DecidedBySubject  *uuid.UUID                 `json:"decided_by_subject,omitempty"`
	DecisionReason    string                     `json:"decision_reason,omitempty"`
	DecidedAt         *time.Time                 `json:"decided_at,omitempty"`
	CreatedAt         time.Time                  `json:"created_at"`
}

// GrantChangeRequest represents one staged widening diff awaiting owning-team approvals without interrupting live workloads.
type GrantChangeRequest struct {
	ID                  uuid.UUID                `json:"id"`
	GrantID             uuid.UUID                `json:"grant_id"`
	BaseGrantRev        int64                    `json:"base_grant_rev"`
	ProposedSpec        json.RawMessage          `json:"proposed_spec"`
	ProposedScopeDigest string                   `json:"proposed_scope_digest"`
	Status              GrantChangeRequestStatus `json:"status"`
	RequestedBySubject  *uuid.UUID               `json:"requested_by_subject,omitempty"`
	CreatedAt           time.Time                `json:"created_at"`
	ResolvedAt          *time.Time               `json:"resolved_at,omitempty"`
	Approvals           []GrantServiceApproval   `json:"approvals"`
}

// ExecutionGrant is the durable, secret-free, team-approved runtime authority object backing minted Ed25519 JWTs.
type ExecutionGrant struct {
	ID                   uuid.UUID                    `json:"id"`
	Name                 string                       `json:"name"`
	PrincipalID          uuid.UUID                    `json:"principal_id"`
	GrantRev             int64                        `json:"grant_rev"`
	OwnerSubjectID       *uuid.UUID                   `json:"owner_subject_id,omitempty"`
	OwnerTeamID          *uuid.UUID                   `json:"owner_team_id,omitempty"`
	DefaultBucketID      *uuid.UUID                   `json:"default_bucket_id,omitempty"`
	ServiceBuckets       map[string]uuid.UUID         `json:"service_buckets"`
	WebhookBuckets       map[string]uuid.UUID         `json:"webhook_buckets"`
	AllowedOperations    []string                     `json:"allowed_operations"`
	VersionPins          map[string]string            `json:"version_pins"`
	AllowedEvents        []string                     `json:"allowed_events"`
	AllowedTransports    []string                     `json:"allowed_transports"`
	BindingMode          ExecutionTokenBindingMode    `json:"binding_mode"`
	ActorMode            ExecutionGrantActorMode      `json:"actor_mode"`
	DefaultTTLSec        int                          `json:"default_ttl_sec"`
	MaxTTLSec            int                          `json:"max_ttl_sec"`
	CapTTLToSubjectExp   bool                         `json:"cap_ttl_to_subject_exp"`
	AllowStaticTokens    bool                         `json:"allow_static_tokens"`
	AllowDeveloperMint   bool                         `json:"allow_developer_mint"`
	CanDelegate          bool                         `json:"can_delegate"`
	MaxChildTTLSec       *int                         `json:"max_child_ttl_sec,omitempty"`
	RateLimitRPM         *int                         `json:"rate_limit_rpm,omitempty"`
	ConcurrencyLimit     *int                         `json:"concurrency_limit,omitempty"`
	ApprovalStatus       ExecutionGrantApprovalStatus `json:"approval_status"`
	ScopeDigest          string                       `json:"scope_digest"`
	RevokedAt            *time.Time                   `json:"revoked_at,omitempty"`
	RevokedBySubject     *uuid.UUID                   `json:"revoked_by_subject,omitempty"`
	CreatedAt            time.Time                    `json:"created_at"`
	UpdatedAt            time.Time                    `json:"updated_at"`
	FixedBindings        []GrantFixedBinding          `json:"fixed_bindings,omitempty"`
	OIDCBindings         []GrantOIDCBinding           `json:"oidc_bindings"`
	Approvals            []GrantServiceApproval       `json:"approvals"`
	PendingChangeRequest *GrantChangeRequest          `json:"pending_change_request,omitempty"`
}

// CreateGrantServiceApprovalParams defines one per-service or per-app team approval row persisted atomically with a Grant or change request.
type CreateGrantServiceApprovalParams struct {
	ServiceID        *uuid.UUID
	AppFamilyID      *uuid.UUID
	ApprovingTeamID  uuid.UUID
	ScopeDigest      string
	Status           GrantServiceApprovalStatus
	DecidedBySubject *uuid.UUID
	DecisionReason   string
	DecidedAt        *time.Time
}

// CreateExecutionGrantParams bundles the Grant definition, optional fixed bindings, OIDC trust bindings, and initial team approvals.
type CreateExecutionGrantParams struct {
	Grant         ExecutionGrant
	FixedBindings []GrantFixedBinding
	OIDCBindings  []CreateGrantOIDCBindingParams
	Approvals     []CreateGrantServiceApprovalParams
}

// ExecutionGrantListFilter scopes list queries over Execution Grants by visibility and approval status.
type ExecutionGrantListFilter struct {
	ApprovalStatus     ExecutionGrantApprovalStatus
	IncludeAll         bool
	ActorSubjectID     *uuid.UUID
	ActorActiveTeamIDs []uuid.UUID
	Limit              int
}

// CreateGrantOIDCBindingParams defines the inputs for adding an OIDC trust binding onto a Grant (directly or via staged change).
type CreateGrantOIDCBindingParams struct {
	ID                    uuid.UUID       `json:"id,omitempty"`
	OIDCProviderID        uuid.UUID       `json:"oidc_provider_id"`
	Name                  string          `json:"name"`
	ClaimRules            json.RawMessage `json:"claim_rules"`
	ActorProviderID       *uuid.UUID      `json:"actor_provider_id,omitempty"`
	ActorExpectedAudience string          `json:"actor_expected_audience,omitempty"`
	ActorClaimRules       json.RawMessage `json:"actor_claim_rules,omitempty"`
	ActorEndUserRefClaim  string          `json:"actor_end_user_ref_claim"`
	MaxTTLOverrideSec     *int            `json:"max_ttl_override_sec,omitempty"`
	Enabled               bool            `json:"enabled"`
	CreatedBySubject      *uuid.UUID      `json:"created_by_subject,omitempty"`
}

// ProposedGrantSpec captures the full mutable Grant specification staged inside fused_grant_change_requests.proposed_spec.
type ProposedGrantSpec struct {
	OwnerTeamID         *uuid.UUID                     `json:"owner_team_id,omitempty"`
	UpdateOwnerTeam     bool                           `json:"update_owner_team,omitempty"`
	DefaultBucketID     *uuid.UUID                     `json:"default_bucket_id,omitempty"`
	ServiceBuckets      map[string]uuid.UUID           `json:"service_buckets"`
	WebhookBuckets      map[string]uuid.UUID           `json:"webhook_buckets"`
	AllowedOperations   []string                       `json:"allowed_operations"`
	VersionPins         map[string]string              `json:"version_pins"`
	AllowedEvents       []string                       `json:"allowed_events"`
	AllowedTransports   []string                       `json:"allowed_transports"`
	BindingMode         ExecutionTokenBindingMode      `json:"binding_mode"`
	ActorMode           ExecutionGrantActorMode        `json:"actor_mode"`
	DefaultTTLSec       int                            `json:"default_ttl_sec"`
	MaxTTLSec           int                            `json:"max_ttl_sec"`
	CapTTLToSubjectExp  bool                           `json:"cap_ttl_to_subject_exp"`
	AllowStaticTokens   bool                           `json:"allow_static_tokens"`
	AllowDeveloperMint  bool                           `json:"allow_developer_mint"`
	CanDelegate         bool                           `json:"can_delegate"`
	MaxChildTTLSec      *int                           `json:"max_child_ttl_sec,omitempty"`
	RateLimitRPM        *int                           `json:"rate_limit_rpm,omitempty"`
	ConcurrencyLimit    *int                           `json:"concurrency_limit,omitempty"`
	FixedBindings       []GrantFixedBinding            `json:"fixed_bindings,omitempty"`
	ReplaceFixed        bool                           `json:"replace_fixed,omitempty"`
	AddOIDCBinding      *CreateGrantOIDCBindingParams  `json:"add_oidc_binding,omitempty"`
	ReplaceOIDCBindings bool                           `json:"replace_oidc_bindings,omitempty"`
	OIDCBindings        []CreateGrantOIDCBindingParams `json:"oidc_bindings,omitempty"`
}

// ApplyExecutionGrantNarrowingParams carries the fields applied immediately onto an active or pending Grant.
type ApplyExecutionGrantNarrowingParams struct {
	GrantID          uuid.UUID
	Spec             ProposedGrantSpec
	ScopeDigest      string
	ReplaceApprovals bool
	Approvals        []CreateGrantServiceApprovalParams
	KeepServiceIDs   []uuid.UUID
	KeepAppFamilyIDs []uuid.UUID
	ApprovalStatus   ExecutionGrantApprovalStatus
}

// StageExecutionGrantChangeParams carries a zero-downtime staged widening request and its required team approvals.
type StageExecutionGrantChangeParams struct {
	GrantID             uuid.UUID
	BaseGrantRev        int64
	ProposedSpec        ProposedGrantSpec
	ProposedScopeDigest string
	RequestedBySubject  *uuid.UUID
	Approvals           []CreateGrantServiceApprovalParams
}

// DecideGrantServiceApprovalParams carries one active team member's approve or reject action for a locked service, Capability App, or owning team.
type DecideGrantServiceApprovalParams struct {
	GrantID         uuid.UUID
	ServiceID       *uuid.UUID
	AppFamilyID     *uuid.UUID
	TeamID          *uuid.UUID
	ChangeRequestID *uuid.UUID
	ActorSubjectID  uuid.UUID
	Approve         bool
	Reason          string
	// ResolveDependencies resolves all direct and transitive workspace service and Capability App family UUIDs
	// for a Grant or staged spec inside the locked decision transaction to detect ownership drift before promotion.
	ResolveDependencies func(ctx context.Context, allowedOps, allowedEvents []string, versionPins map[string]string) (serviceIDs []uuid.UUID, appFamilyIDs []uuid.UUID, err error)
}

// RevokeGrantApprovalParams carries one active team member's withdrawal of approval for a locked service, Capability App, or owning team.
type RevokeGrantApprovalParams struct {
	GrantID        uuid.UUID
	ServiceID      *uuid.UUID
	AppFamilyID    *uuid.UUID
	TeamID         *uuid.UUID
	ActorSubjectID uuid.UUID
	Reason         string
	// ResolveDependencies proves whether post-creation locked services or Capability Apps are active dependencies of the locked Grant.
	ResolveDependencies func(ctx context.Context, lockedGrant ExecutionGrant) (serviceIDs []uuid.UUID, appFamilyIDs []uuid.UUID, err error)
}

// RevokedMintedToken records one short-lived minted JWT (jti) entry in fused_revoked_tokens.
type RevokedMintedToken struct {
	JTI              uuid.UUID
	GrantID          uuid.UUID
	ParentTokenID    *uuid.UUID
	RevokedBySubject *uuid.UUID
	RevokedAt        time.Time
	ExpiresAt        time.Time
}

// ExecutionGrantStore persists Execution Grants, OIDC trust bindings, team approvals, staged widening requests, and revoked JTIs.
type ExecutionGrantStore interface {
	CreateExecutionGrant(ctx context.Context, params CreateExecutionGrantParams) (*ExecutionGrant, error)
	GetExecutionGrant(ctx context.Context, ref string) (*ExecutionGrant, error)
	GetExecutionGrantByID(ctx context.Context, grantID uuid.UUID) (*ExecutionGrant, error)
	ListExecutionGrants(ctx context.Context, filter ExecutionGrantListFilter) ([]ExecutionGrant, error)
	ApplyExecutionGrantNarrowing(ctx context.Context, params ApplyExecutionGrantNarrowingParams) (*ExecutionGrant, error)
	StageExecutionGrantChange(ctx context.Context, params StageExecutionGrantChangeParams) (*GrantChangeRequest, error)
	DeleteExecutionGrant(ctx context.Context, grantID uuid.UUID) (int64, error)
	RevokeExecutionGrant(ctx context.Context, grantID uuid.UUID, actorSubjectID *uuid.UUID) (*ExecutionGrant, error)
	AddGrantOIDCBinding(ctx context.Context, grantID uuid.UUID, binding CreateGrantOIDCBindingParams, newScopeDigest string, resetPendingApprovals bool) (*GrantOIDCBinding, *ExecutionGrant, error)
	DeleteGrantOIDCBinding(ctx context.Context, grantID, bindingID uuid.UUID, newScopeDigest string) (int64, error)
	ListGrantApprovals(ctx context.Context, grantID uuid.UUID) ([]GrantServiceApproval, *GrantChangeRequest, error)
	DecideGrantServiceApproval(ctx context.Context, params DecideGrantServiceApprovalParams) (*ExecutionGrant, *GrantChangeRequest, bool, error)
	RevokeGrantServiceApproval(ctx context.Context, params RevokeGrantApprovalParams) (*ExecutionGrant, error)
	VerifyGrantDirectBinding(ctx context.Context, defaultBucketID *uuid.UUID, serviceBuckets map[string]uuid.UUID, binding ExecutionTokenBinding) (*ExecutionTokenBinding, error)
	ResolveActorFixedBindingsForTargets(ctx context.Context, defaultBucketID *uuid.UUID, serviceBuckets map[string]uuid.UUID, targetRefs []string, verifiedEndUserRef string) ([]ExecutionTokenBinding, error)
	RevokeMintedJTI(ctx context.Context, jti, grantID uuid.UUID, parentTokenID, actorSubjectID *uuid.UUID, expiresAt time.Time) error
	IsMintedJTIRevoked(ctx context.Context, jti uuid.UUID) (bool, error)
	LoadActiveRevokedJTIs(ctx context.Context) ([]RevokedMintedToken, error)
}

var _ ExecutionGrantStore = (*postgresStore)(nil)

// CreateExecutionGrant atomically persists a new Execution Grant, optional fixed bindings, and required service approvals.
func (s *postgresStore) CreateExecutionGrant(ctx context.Context, params CreateExecutionGrantParams) (*ExecutionGrant, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.execution_grant.create")
	defer span.End()

	grant := params.Grant
	// Validate core Grant fields, TTL bounds, scope digest, and fixed bindings before opening a transaction.
	if err := validateExecutionGrantForCreate(grant, params.FixedBindings); err != nil {
		return nil, err
	}
	// Allocate durable Grant and principal UUIDs when callers did not preassign them.
	if grant.ID == uuid.Nil {
		grant.ID = uuid.New()
	}
	if grant.PrincipalID == uuid.Nil {
		grant.PrincipalID = uuid.New()
	}

	serviceBucketsJSON, webhookBucketsJSON, versionPinsJSON, err := marshalTokenJSONFields(grant.ServiceBuckets, grant.WebhookBuckets, grant.VersionPins)
	// Abort before opening a transaction if JSONB fields fail marshaling.
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrExecutionGrantInvalid, err)
	}

	tx, err := s.db.Begin(ctx)
	// Grant row, fixed bindings, and service approvals share one atomic transaction.
	if err != nil {
		return nil, fmt.Errorf("begin create execution grant transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	// Verify every bucket UUID referenced in JSONB maps exists because JSONB cannot hold SQL FKs.
	if err := verifyBucketsExistTx(ctx, tx, collectBoundBucketIDs(grant.DefaultBucketID, grant.ServiceBuckets, grant.WebhookBuckets)); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrExecutionGrantInvalid, err)
	}
	// If the Grant is owned by a team, lock that team FOR UPDATE to prevent concurrent archival.
	if grant.OwnerTeamID != nil && *grant.OwnerTeamID != uuid.Nil {
		if err := ensureActiveTeamLockedTx(ctx, tx, *grant.OwnerTeamID); err != nil {
			return nil, err
		}
	}

	row := tx.QueryRow(ctx, `
		INSERT INTO fused_execution_grants (
			id, name, principal_id, grant_rev, owner_subject_id, owner_team_id,
			default_bucket_id, service_buckets, webhook_buckets,
			allowed_operations, version_pins, allowed_events, allowed_transports,
			binding_mode, actor_mode, default_ttl_sec, max_ttl_sec, cap_ttl_to_subject_exp,
			allow_static_tokens, allow_developer_mint, can_delegate,
			max_child_ttl_sec, rate_limit_rpm, concurrency_limit,
			approval_status, scope_digest
		) VALUES (
			$1, $2, $3, 1, $4, $5,
			$6, $7, $8,
			$9, $10, $11, $12,
			$13, $14, $15, $16, $17,
			$18, $19, $20,
			$21, $22, $23,
			$24, $25
		)
		RETURNING `+executionGrantColumnsSQL,
		grant.ID, strings.TrimSpace(grant.Name), grant.PrincipalID,
		nullableUUIDPtr(grant.OwnerSubjectID), nullableUUIDPtr(grant.OwnerTeamID),
		nullableUUIDPtr(grant.DefaultBucketID), serviceBucketsJSON, webhookBucketsJSON,
		nonNilStrings(grant.AllowedOperations), versionPinsJSON, nonNilStrings(grant.AllowedEvents), nonNilStrings(grant.AllowedTransports),
		string(grant.BindingMode), string(grant.ActorMode), grant.DefaultTTLSec, grant.MaxTTLSec, grant.CapTTLToSubjectExp,
		grant.AllowStaticTokens, grant.AllowDeveloperMint, grant.CanDelegate,
		grant.MaxChildTTLSec, grant.RateLimitRPM, grant.ConcurrencyLimit,
		string(grant.ApprovalStatus), grant.ScopeDigest,
	)
	stored, err := scanExecutionGrant(row)
	// Map unique name, FK, and check-constraint errors into Execution Grant sentinels.
	if err != nil {
		return nil, mapExecutionGrantPGError(err)
	}

	// Persist fixed bindings when the Grant operates in fixed connection-binding mode, verifying each connection belongs to its exact service bucket.
	if len(params.FixedBindings) > 0 {
		if err := replaceGrantFixedBindingsTx(ctx, tx, stored.ID, stored.DefaultBucketID, stored.ServiceBuckets, params.FixedBindings); err != nil {
			return nil, err
		}
	}
	// Persist initial declarative OIDC trust bindings atomically alongside Grant creation.
	for _, b := range params.OIDCBindings {
		if _, err := insertGrantOIDCBindingTx(ctx, tx, stored.ID, b); err != nil {
			return nil, err
		}
	}
	// Persist per-service and per-app team approval rows when the Grant touches one or more team-locked targets.
	if err := insertGrantServiceApprovalsTx(ctx, tx, stored.ID, nil, params.Approvals); err != nil {
		return nil, err
	}

	hydrated, err := hydrateExecutionGrantTx(ctx, tx, stored)
	// Fail closed if hydration fails inside the creating transaction.
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit create execution grant: %w", err)
	}
	span.SetAttributes(attribute.String("outcome", "created"), attribute.String("approval_status", string(hydrated.ApprovalStatus)))
	return hydrated, nil
}

// GetExecutionGrant loads and hydrates one Execution Grant by UUID or exact unique name.
func (s *postgresStore) GetExecutionGrant(ctx context.Context, ref string) (*ExecutionGrant, error) {
	trimmed := strings.TrimSpace(ref)
	// Reject empty references without querying PostgreSQL.
	if trimmed == "" {
		return nil, ErrExecutionGrantNotFound
	}
	var row pgx.Row
	// Dispatch UUID selectors to the primary key index and name selectors to the unique name index.
	if parsed, err := uuid.Parse(trimmed); err == nil {
		// Reject all-zero nil UUIDs cleanly as not found.
		if parsed == uuid.Nil {
			return nil, ErrExecutionGrantNotFound
		}
		row = s.db.QueryRow(ctx, `SELECT `+executionGrantColumnsSQL+` FROM fused_execution_grants WHERE id = $1`, parsed)
	} else {
		row = s.db.QueryRow(ctx, `SELECT `+executionGrantColumnsSQL+` FROM fused_execution_grants WHERE name = $1`, trimmed)
	}
	grant, err := scanExecutionGrant(row)
	// Map absent rows cleanly to ErrExecutionGrantNotFound.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrExecutionGrantNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get execution grant: %w", err)
	}
	return hydrateExecutionGrantQuerier(ctx, s.db, grant)
}

// GetExecutionGrantByID loads and hydrates one Execution Grant strictly by its immutable UUID (used by GrantStateCache).
func (s *postgresStore) GetExecutionGrantByID(ctx context.Context, grantID uuid.UUID) (*ExecutionGrant, error) {
	// Reject nil UUIDs immediately without querying PostgreSQL.
	if grantID == uuid.Nil {
		return nil, ErrExecutionGrantNotFound
	}
	row := s.db.QueryRow(ctx, `SELECT `+executionGrantColumnsSQL+` FROM fused_execution_grants WHERE id = $1`, grantID)
	grant, err := scanExecutionGrant(row)
	// Absent Grants map cleanly to ErrExecutionGrantNotFound.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrExecutionGrantNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get execution grant by id: %w", err)
	}
	return hydrateExecutionGrantQuerier(ctx, s.db, grant)
}

// ListExecutionGrants returns hydrated Execution Grants scoped by caller visibility and optional status filter.
func (s *postgresStore) ListExecutionGrants(ctx context.Context, filter ExecutionGrantListFilter) ([]ExecutionGrant, error) {
	limit := filter.Limit
	// Apply bounded pagination defaults so list queries remain predictable.
	if limit <= 0 {
		limit = executionGrantDefaultListLimit
	}
	if limit > executionGrantMaxListLimit {
		limit = executionGrantMaxListLimit
	}

	var conditions []string
	var args []any
	argPos := 1

	// Filter by explicit approval_status when supplied.
	if filter.ApprovalStatus != "" {
		if !filter.ApprovalStatus.Valid() {
			return nil, fmt.Errorf("%w: invalid approval_status filter", ErrExecutionGrantInvalid)
		}
		conditions = append(conditions, fmt.Sprintf("g.approval_status = $%d", argPos))
		args = append(args, string(filter.ApprovalStatus))
		argPos++
	}

	// Non-admin callers see only Grants they own, Grants owned by their active teams, or Grants with approval rows for their active teams.
	if !filter.IncludeAll {
		var visClauses []string
		if filter.ActorSubjectID != nil && *filter.ActorSubjectID != uuid.Nil {
			visClauses = append(visClauses, fmt.Sprintf("g.owner_subject_id = $%d", argPos))
			args = append(args, *filter.ActorSubjectID)
			argPos++
		}
		if len(filter.ActorActiveTeamIDs) > 0 {
			visClauses = append(visClauses, fmt.Sprintf("g.owner_team_id = ANY($%d)", argPos))
			visClauses = append(visClauses, fmt.Sprintf("EXISTS (SELECT 1 FROM fused_grant_service_approvals a WHERE a.grant_id = g.id AND a.approving_team_id = ANY($%d))", argPos))
			args = append(args, filter.ActorActiveTeamIDs)
			argPos++
		}
		// Actors without subject or team visibility match zero Grants fail-closed.
		if len(visClauses) == 0 {
			return []ExecutionGrant{}, nil
		}
		conditions = append(conditions, "("+strings.Join(visClauses, " OR ")+")")
	}

	query := `SELECT ` + executionGrantColumnsAliasedSQL + ` FROM fused_execution_grants g`
	if len(conditions) > 0 {
		query += ` WHERE ` + strings.Join(conditions, " AND ")
	}
	query += fmt.Sprintf(` ORDER BY g.created_at DESC, g.id ASC LIMIT $%d`, argPos)
	args = append(args, limit)

	rows, err := s.db.Query(ctx, query, args...)
	// Propagate query failures directly rather than returning an empty list.
	if err != nil {
		return nil, fmt.Errorf("list execution grants: %w", err)
	}
	defer rows.Close()

	base := make([]*ExecutionGrant, 0)
	for rows.Next() {
		g, err := scanExecutionGrant(rows)
		if err != nil {
			return nil, fmt.Errorf("scan execution grant: %w", err)
		}
		base = append(base, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate execution grants: %w", err)
	}

	result := make([]ExecutionGrant, 0, len(base))
	for _, g := range base {
		hydrated, err := hydrateExecutionGrantQuerier(ctx, s.db, g)
		// Abort listing if any Grant's dependent bindings or approvals fail to load.
		if err != nil {
			return nil, err
		}
		result = append(result, *hydrated)
	}
	return result, nil
}

// ApplyExecutionGrantNarrowing updates an active or pending Execution Grant immediately in one transaction,
// bumping grant_rev = grant_rev + 1 and superseding any pending change request so stale diffs cannot regress the narrowing.
func (s *postgresStore) ApplyExecutionGrantNarrowing(ctx context.Context, params ApplyExecutionGrantNarrowingParams) (*ExecutionGrant, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.execution_grant.apply_narrowing")
	defer span.End()

	// Reject nil Grant IDs or malformed scope digests before opening a transaction.
	if params.GrantID == uuid.Nil {
		return nil, ErrExecutionGrantNotFound
	}
	if !isValidScopeDigestHex(params.ScopeDigest) {
		return nil, fmt.Errorf("%w: invalid scope_digest", ErrExecutionGrantInvalid)
	}
	if err := validateProposedGrantSpec(params.Spec); err != nil {
		return nil, err
	}

	serviceBucketsJSON, webhookBucketsJSON, versionPinsJSON, err := marshalTokenJSONFields(params.Spec.ServiceBuckets, params.Spec.WebhookBuckets, params.Spec.VersionPins)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrExecutionGrantInvalid, err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin apply grant narrowing transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	current, err := lockExecutionGrantTx(ctx, tx, params.GrantID)
	// Missing or concurrently deleted Grants return ErrExecutionGrantNotFound.
	if err != nil {
		return nil, err
	}
	// Revoked Grants are terminal and cannot be reactivated via PUT updates.
	if current.ApprovalStatus == ExecutionGrantRevoked || current.RevokedAt != nil {
		return nil, fmt.Errorf("%w: revoked execution grants cannot be updated", ErrExecutionGrantConflict)
	}
	// Verify every bucket UUID referenced in the narrowed spec exists.
	if err := verifyBucketsExistTx(ctx, tx, collectBoundBucketIDs(params.Spec.DefaultBucketID, params.Spec.ServiceBuckets, params.Spec.WebhookBuckets)); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrExecutionGrantInvalid, err)
	}

	nextStatus := current.ApprovalStatus
	// Allow callers updating a pending or newly unlocked Grant to pass an explicit target status.
	if params.ApprovalStatus != "" {
		nextStatus = params.ApprovalStatus
	}
	nextOwnerTeamID := current.OwnerTeamID
	// When declarative config updates owner_team, lock any target team FOR UPDATE to prevent concurrent archival.
	if params.Spec.UpdateOwnerTeam {
		if params.Spec.OwnerTeamID != nil && *params.Spec.OwnerTeamID != uuid.Nil {
			if err := ensureActiveTeamLockedTx(ctx, tx, *params.Spec.OwnerTeamID); err != nil {
				return nil, err
			}
			copied := *params.Spec.OwnerTeamID
			nextOwnerTeamID = &copied
		} else {
			nextOwnerTeamID = nil
		}
	}

	row := tx.QueryRow(ctx, `
		UPDATE fused_execution_grants
		SET owner_team_id = $2,
		    default_bucket_id = $3,
		    service_buckets = $4,
		    webhook_buckets = $5,
		    allowed_operations = $6,
		    version_pins = $7,
		    allowed_events = $8,
		    allowed_transports = $9,
		    binding_mode = $10,
		    actor_mode = $11,
		    default_ttl_sec = $12,
		    max_ttl_sec = $13,
		    cap_ttl_to_subject_exp = $14,
		    allow_static_tokens = $15,
		    allow_developer_mint = $16,
		    can_delegate = $17,
		    max_child_ttl_sec = $18,
		    rate_limit_rpm = $19,
		    concurrency_limit = $20,
		    approval_status = $21,
		    scope_digest = $22,
		    grant_rev = grant_rev + 1,
		    updated_at = NOW()
		WHERE id = $1
		RETURNING `+executionGrantColumnsSQL,
		params.GrantID,
		nullableUUIDPtr(nextOwnerTeamID),
		nullableUUIDPtr(params.Spec.DefaultBucketID), serviceBucketsJSON, webhookBucketsJSON,
		nonNilStrings(params.Spec.AllowedOperations), versionPinsJSON, nonNilStrings(params.Spec.AllowedEvents), nonNilStrings(params.Spec.AllowedTransports),
		string(params.Spec.BindingMode), string(params.Spec.ActorMode),
		params.Spec.DefaultTTLSec, params.Spec.MaxTTLSec, params.Spec.CapTTLToSubjectExp,
		params.Spec.AllowStaticTokens, params.Spec.AllowDeveloperMint, params.Spec.CanDelegate,
		params.Spec.MaxChildTTLSec, params.Spec.RateLimitRPM, params.Spec.ConcurrencyLimit,
		string(nextStatus), params.ScopeDigest,
	)
	updated, err := scanExecutionGrant(row)
	if err != nil {
		return nil, mapExecutionGrantPGError(err)
	}

	// Replace fixed bindings when the update modified connection locks or switched to dynamic mode, validating each connection against its exact service bucket.
	if params.Spec.ReplaceFixed || params.Spec.BindingMode == ExecutionTokenBindingDynamic {
		if err := replaceGrantFixedBindingsTx(ctx, tx, updated.ID, updated.DefaultBucketID, updated.ServiceBuckets, params.Spec.FixedBindings); err != nil {
			return nil, err
		}
	}
	// Reconcile OIDC trust bindings atomically when applying a full declarative Grant configuration.
	if params.Spec.ReplaceOIDCBindings {
		if err := replaceGrantOIDCBindingsTx(ctx, tx, updated.ID, params.Spec.OIDCBindings); err != nil {
			return nil, err
		}
	}

	// Supersede any pending change request so an older base_grant_rev diff cannot overwrite this narrowing later.
	if _, err := tx.Exec(ctx, `
		UPDATE fused_grant_change_requests
		SET status = 'superseded', resolved_at = NOW()
		WHERE grant_id = $1 AND status = 'pending'
	`, updated.ID); err != nil {
		return nil, fmt.Errorf("supersede pending change requests: %w", err)
	}

	// Either replace live approvals (e.g. pending Grant edit) or advance existing approved digests on pure narrowing.
	if params.ReplaceApprovals {
		if _, err := tx.Exec(ctx, `DELETE FROM fused_grant_service_approvals WHERE grant_id = $1 AND change_request_id IS NULL`, updated.ID); err != nil {
			return nil, fmt.Errorf("clear live grant approvals: %w", err)
		}
		if err := insertGrantServiceApprovalsTx(ctx, tx, updated.ID, nil, params.Approvals); err != nil {
			return nil, err
		}
	} else {
		keepServices := params.KeepServiceIDs
		// Normalize nil slice to empty slice so PostgreSQL ANY($2::uuid[]) prunes removed service rows cleanly.
		if keepServices == nil {
			keepServices = []uuid.UUID{}
		}
		keepApps := params.KeepAppFamilyIDs
		// Normalize nil slice to empty slice so PostgreSQL ANY($3::uuid[]) prunes removed app rows cleanly.
		if keepApps == nil {
			keepApps = []uuid.UUID{}
		}
		// Remove live approval rows for locked services or Capability Apps that were narrowed out of the Grant.
		if _, err := tx.Exec(ctx, `
			DELETE FROM fused_grant_service_approvals
			WHERE grant_id = $1 AND change_request_id IS NULL
			  AND (
			      (service_id IS NOT NULL AND NOT (service_id = ANY($2::uuid[])))
			      OR (app_family_id IS NOT NULL AND NOT (app_family_id = ANY($3::uuid[])))
			  )
		`, updated.ID, keepServices, keepApps); err != nil {
			return nil, fmt.Errorf("prune narrowed grant approvals: %w", err)
		}
		// Keep remaining approved live approval rows aligned with the narrowed scope_digest.
		if _, err := tx.Exec(ctx, `
			UPDATE fused_grant_service_approvals
			SET scope_digest = $2
			WHERE grant_id = $1 AND change_request_id IS NULL AND status = 'approved'
		`, updated.ID, params.ScopeDigest); err != nil {
			return nil, fmt.Errorf("advance narrowed grant approval scope digest: %w", err)
		}
	}

	hydrated, err := hydrateExecutionGrantTx(ctx, tx, updated)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit grant narrowing: %w", err)
	}
	span.SetAttributes(attribute.Int64("grant.rev", hydrated.GrantRev))
	return hydrated, nil
}

// StageExecutionGrantChange atomically inserts one pending staged change request and its per-service team approval rows.
func (s *postgresStore) StageExecutionGrantChange(ctx context.Context, params StageExecutionGrantChangeParams) (*GrantChangeRequest, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.execution_grant.stage_change")
	defer span.End()

	// Validate Grant identity, proposed digest, spec, and at least one approval row before opening a transaction.
	if params.GrantID == uuid.Nil {
		return nil, ErrExecutionGrantNotFound
	}
	if !isValidScopeDigestHex(params.ProposedScopeDigest) || len(params.Approvals) == 0 {
		return nil, fmt.Errorf("%w: staged change requires valid scope digest and approvals", ErrExecutionGrantInvalid)
	}
	if err := validateProposedGrantSpec(params.ProposedSpec); err != nil {
		return nil, err
	}
	specRaw, err := json.Marshal(params.ProposedSpec)
	if err != nil {
		return nil, fmt.Errorf("%w: marshal proposed_spec: %v", ErrExecutionGrantInvalid, err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin stage grant change transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	current, err := lockExecutionGrantTx(ctx, tx, params.GrantID)
	if err != nil {
		return nil, err
	}
	// Only approved, active Grants can stage zero-downtime widening change requests.
	if current.ApprovalStatus != ExecutionGrantApproved || current.RevokedAt != nil {
		return nil, fmt.Errorf("%w: only approved active grants can stage widening changes", ErrExecutionGrantConflict)
	}
	// Enforce deterministic 409 conflict when a pending change request already exists for this Grant.
	var hasPending bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM fused_grant_change_requests WHERE grant_id = $1 AND status = 'pending')
	`, params.GrantID).Scan(&hasPending); err != nil {
		return nil, fmt.Errorf("check pending grant change request: %w", err)
	}
	if hasPending {
		return nil, ErrGrantChangeRequestConflict
	}

	// Verify referenced buckets exist before persisting the staged widening spec.
	if err := verifyBucketsExistTx(ctx, tx, collectBoundBucketIDs(params.ProposedSpec.DefaultBucketID, params.ProposedSpec.ServiceBuckets, params.ProposedSpec.WebhookBuckets)); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrExecutionGrantInvalid, err)
	}

	baseRev := params.BaseGrantRev
	// Default base_grant_rev to the locked Grant's live revision.
	if baseRev <= 0 {
		baseRev = current.GrantRev
	}

	changeID := uuid.New()
	var cr GrantChangeRequest
	var statusStr string
	var proposedRaw []byte
	err = tx.QueryRow(ctx, `
		INSERT INTO fused_grant_change_requests (
			id, grant_id, base_grant_rev, proposed_spec, proposed_scope_digest, status, requested_by_subject
		) VALUES ($1, $2, $3, $4, $5, 'pending', $6)
		RETURNING id, grant_id, base_grant_rev, proposed_spec, proposed_scope_digest, status, requested_by_subject, created_at, resolved_at
	`, changeID, params.GrantID, baseRev, specRaw, params.ProposedScopeDigest, nullableUUIDPtr(params.RequestedBySubject)).Scan(
		&cr.ID, &cr.GrantID, &cr.BaseGrantRev, &proposedRaw, &cr.ProposedScopeDigest,
		&statusStr, &cr.RequestedBySubject, &cr.CreatedAt, &cr.ResolvedAt,
	)
	if err != nil {
		return nil, mapExecutionGrantPGError(err)
	}
	cr.Status = GrantChangeRequestStatus(statusStr)
	cr.ProposedSpec = json.RawMessage(append([]byte(nil), proposedRaw...))

	// Insert per-service team approval rows bound to this staged change request.
	if err := insertGrantServiceApprovalsTx(ctx, tx, params.GrantID, &cr.ID, params.Approvals); err != nil {
		return nil, err
	}

	approvals, err := loadGrantServiceApprovalsQuerier(ctx, tx, params.GrantID, &cr.ID)
	if err != nil {
		return nil, err
	}
	cr.Approvals = approvals

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit stage grant change: %w", err)
	}
	span.SetAttributes(attribute.String("outcome", "staged"))
	return &cr, nil
}

// DeleteExecutionGrant deletes an Execution Grant by UUID and returns oldGrantRev+1 for synchronous cache invalidation.
func (s *postgresStore) DeleteExecutionGrant(ctx context.Context, grantID uuid.UUID) (int64, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.execution_grant.delete")
	defer span.End()

	// Reject nil Grant IDs immediately.
	if grantID == uuid.Nil {
		return 0, ErrExecutionGrantNotFound
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin delete execution grant transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	current, err := lockExecutionGrantTx(ctx, tx, grantID)
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM fused_execution_grants WHERE id = $1`, grantID); err != nil {
		return 0, mapExecutionGrantPGError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit delete execution grant: %w", err)
	}
	span.SetAttributes(attribute.String("outcome", "deleted"))
	return current.GrantRev + 1, nil
}

// RevokeExecutionGrant transitions an Execution Grant into terminal revoked status and increments grant_rev atomically.
func (s *postgresStore) RevokeExecutionGrant(ctx context.Context, grantID uuid.UUID, actorSubjectID *uuid.UUID) (*ExecutionGrant, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.execution_grant.revoke")
	defer span.End()

	// Reject nil Grant IDs before opening a transaction.
	if grantID == uuid.Nil {
		return nil, ErrExecutionGrantNotFound
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin revoke execution grant transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	if _, err := lockExecutionGrantTx(ctx, tx, grantID); err != nil {
		return nil, err
	}
	row := tx.QueryRow(ctx, `
		UPDATE fused_execution_grants
		SET approval_status = 'revoked',
		    revoked_at = COALESCE(revoked_at, NOW()),
		    revoked_by_subject = COALESCE(revoked_by_subject, $2),
		    grant_rev = grant_rev + 1,
		    updated_at = NOW()
		WHERE id = $1
		RETURNING `+executionGrantColumnsSQL, grantID, nullableUUIDPtr(actorSubjectID))
	revoked, err := scanExecutionGrant(row)
	if err != nil {
		return nil, mapExecutionGrantPGError(err)
	}
	// Supersede any pending change requests when the parent Grant is revoked.
	if _, err := tx.Exec(ctx, `
		UPDATE fused_grant_change_requests
		SET status = 'superseded', resolved_at = NOW()
		WHERE grant_id = $1 AND status = 'pending'
	`, grantID); err != nil {
		return nil, fmt.Errorf("supersede pending change requests on grant revoke: %w", err)
	}
	hydrated, err := hydrateExecutionGrantTx(ctx, tx, revoked)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit revoke execution grant: %w", err)
	}
	span.SetAttributes(attribute.Int64("grant.rev", hydrated.GrantRev))
	return hydrated, nil
}

// AddGrantOIDCBinding inserts one OIDC trust binding on a Grant, updates scope_digest, and bumps grant_rev atomically.
func (s *postgresStore) AddGrantOIDCBinding(
	ctx context.Context,
	grantID uuid.UUID,
	binding CreateGrantOIDCBindingParams,
	newScopeDigest string,
	resetPendingApprovals bool,
) (*GrantOIDCBinding, *ExecutionGrant, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.grant_oidc_binding.add")
	defer span.End()

	// Reject invalid identifiers or malformed scope digests before touching Postgres.
	if grantID == uuid.Nil {
		return nil, nil, ErrExecutionGrantNotFound
	}
	if !isValidScopeDigestHex(newScopeDigest) {
		return nil, nil, fmt.Errorf("%w: invalid scope_digest", ErrExecutionGrantInvalid)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("begin add grant OIDC binding transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	current, err := lockExecutionGrantTx(ctx, tx, grantID)
	if err != nil {
		return nil, nil, err
	}
	// Revoked Grants cannot accept new OIDC trust bindings.
	if current.ApprovalStatus == ExecutionGrantRevoked || current.RevokedAt != nil {
		return nil, nil, fmt.Errorf("%w: revoked grant cannot accept OIDC bindings", ErrExecutionGrantConflict)
	}

	inserted, err := insertGrantOIDCBindingTx(ctx, tx, grantID, binding)
	if err != nil {
		return nil, nil, err
	}

	row := tx.QueryRow(ctx, `
		UPDATE fused_execution_grants
		SET scope_digest = $2,
		    grant_rev = grant_rev + 1,
		    updated_at = NOW()
		WHERE id = $1
		RETURNING `+executionGrantColumnsSQL, grantID, newScopeDigest)
	updated, err := scanExecutionGrant(row)
	if err != nil {
		return nil, nil, mapExecutionGrantPGError(err)
	}

	// When modifying a pending Grant's trust bindings, synchronize approval scope_digest and reset external approvals to pending.
	if resetPendingApprovals {
		if _, err := tx.Exec(ctx, `
			UPDATE fused_grant_service_approvals
			SET scope_digest = $2,
			    status = 'pending',
			    decided_by_subject = NULL,
			    decision_reason = '',
			    decided_at = NULL
			WHERE grant_id = $1 AND change_request_id IS NULL
		`, grantID, newScopeDigest); err != nil {
			return nil, nil, fmt.Errorf("reset pending grant service approvals after binding add: %w", err)
		}
	} else {
		// Keep live approved approval rows synchronized with the updated scope_digest (e.g. unlocked or self-owned services).
		if _, err := tx.Exec(ctx, `
			UPDATE fused_grant_service_approvals
			SET scope_digest = $2
			WHERE grant_id = $1 AND change_request_id IS NULL AND status = 'approved'
		`, grantID, newScopeDigest); err != nil {
			return nil, nil, fmt.Errorf("update grant approval scope digest after binding add: %w", err)
		}
	}

	hydrated, err := hydrateExecutionGrantTx(ctx, tx, updated)
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("commit add grant OIDC binding: %w", err)
	}
	span.SetAttributes(attribute.Int64("grant.rev", hydrated.GrantRev))
	return inserted, hydrated, nil
}

// DeleteGrantOIDCBinding removes one OIDC trust binding from a Grant, updates scope_digest, and bumps grant_rev atomically.
func (s *postgresStore) DeleteGrantOIDCBinding(ctx context.Context, grantID, bindingID uuid.UUID, newScopeDigest string) (int64, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.grant_oidc_binding.delete")
	defer span.End()

	// Reject nil IDs or invalid scope digests before opening a transaction.
	if grantID == uuid.Nil {
		return 0, ErrExecutionGrantNotFound
	}
	if bindingID == uuid.Nil {
		return 0, ErrGrantOIDCBindingNotFound
	}
	if !isValidScopeDigestHex(newScopeDigest) {
		return 0, fmt.Errorf("%w: invalid scope_digest", ErrExecutionGrantInvalid)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin delete grant OIDC binding transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	if _, err := lockExecutionGrantTx(ctx, tx, grantID); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM fused_grant_oidc_bindings WHERE id = $1 AND grant_id = $2`, bindingID, grantID)
	if err != nil {
		return 0, fmt.Errorf("delete grant OIDC binding: %w", err)
	}
	// Map missing bindings cleanly to ErrGrantOIDCBindingNotFound without bumping grant_rev.
	if tag.RowsAffected() == 0 {
		return 0, ErrGrantOIDCBindingNotFound
	}

	var newRev int64
	if err := tx.QueryRow(ctx, `
		UPDATE fused_execution_grants
		SET scope_digest = $2,
		    grant_rev = grant_rev + 1,
		    updated_at = NOW()
		WHERE id = $1
		RETURNING grant_rev
	`, grantID, newScopeDigest).Scan(&newRev); err != nil {
		return 0, fmt.Errorf("bump grant_rev on OIDC binding delete: %w", err)
	}

	// Keep live approval rows synchronized with the tightened scope_digest.
	if _, err := tx.Exec(ctx, `
		UPDATE fused_grant_service_approvals
		SET scope_digest = $2
		WHERE grant_id = $1 AND change_request_id IS NULL
	`, grantID, newScopeDigest); err != nil {
		return 0, fmt.Errorf("sync grant approval scope_digest on binding delete: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit delete grant OIDC binding: %w", err)
	}
	span.SetAttributes(attribute.Int64("grant.rev", newRev))
	return newRev, nil
}

// ListGrantApprovals loads the live per-service approvals and any pending staged change request for a Grant.
func (s *postgresStore) ListGrantApprovals(ctx context.Context, grantID uuid.UUID) ([]GrantServiceApproval, *GrantChangeRequest, error) {
	// Reject nil Grant IDs cleanly.
	if grantID == uuid.Nil {
		return nil, nil, ErrExecutionGrantNotFound
	}
	var exists bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM fused_execution_grants WHERE id = $1)`, grantID).Scan(&exists); err != nil {
		return nil, nil, fmt.Errorf("check execution grant exists: %w", err)
	}
	if !exists {
		return nil, nil, ErrExecutionGrantNotFound
	}
	liveApprovals, err := loadGrantServiceApprovalsQuerier(ctx, s.db, grantID, nil)
	if err != nil {
		return nil, nil, err
	}
	pendingCR, err := loadPendingGrantChangeRequestQuerier(ctx, s.db, grantID)
	if err != nil {
		return nil, nil, err
	}
	return liveApprovals, pendingCR, nil
}

// DecideGrantServiceApproval atomically records one active team member's approve or reject decision for a locked service,
// Capability App, or owning team batch on either an initial pending Grant or a staged widening change request,
// promoting the Grant or change request atomically once every gate approves with zero ownership drift.
func (s *postgresStore) DecideGrantServiceApproval(
	ctx context.Context,
	params DecideGrantServiceApprovalParams,
) (*ExecutionGrant, *GrantChangeRequest, bool, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.grant_service_approval.decide")
	defer span.End()

	// Reject missing Grant identity, malformed target selection, or missing actor subject before opening a transaction.
	if params.GrantID == uuid.Nil {
		return nil, nil, false, ErrExecutionGrantNotFound
	}
	if !hasExactlyOneApprovalTarget(params.ServiceID, params.AppFamilyID, params.TeamID) {
		return nil, nil, false, ErrGrantServiceApprovalNotFound
	}
	if params.ActorSubjectID == uuid.Nil {
		return nil, nil, false, ErrExecutionGrantForbidden
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, nil, false, fmt.Errorf("begin decide grant approval transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	grant, err := lockExecutionGrantTx(ctx, tx, params.GrantID)
	if err != nil {
		return nil, nil, false, err
	}
	// Revoked and rejected Grants are terminal for approval decisions until reset via update.
	if grant.ApprovalStatus == ExecutionGrantRevoked || grant.RevokedAt != nil || grant.ApprovalStatus == ExecutionGrantRejected {
		return nil, nil, false, fmt.Errorf("%w: execution grant is %s", ErrExecutionGrantConflict, grant.ApprovalStatus)
	}

	// Resolve whether this decision targets a staged change request or the initial live Grant.
	changeReq, err := resolveApprovalTargetChangeRequestTx(ctx, tx, grant, params.ChangeRequestID)
	if err != nil {
		return nil, nil, false, err
	}

	var targetChangeID *uuid.UUID
	expectedDigest := grant.ScopeDigest
	if changeReq != nil {
		id := changeReq.ID
		targetChangeID = &id
		expectedDigest = changeReq.ProposedScopeDigest
	}

	lockedRows, err := lockGrantApprovalRowsForDecisionTx(ctx, tx, grant.ID, targetChangeID, params.ServiceID, params.AppFamilyID, params.TeamID)
	if err != nil {
		return nil, nil, false, err
	}

	// Enforce active team membership and verify live ownership under FOR SHARE across every affected pending approval row.
	rowsToDecide, err := validateDecisionRowsAndOwnershipTx(ctx, tx, lockedRows, params.ActorSubjectID, expectedDigest, params.TeamID != nil)
	if err != nil {
		return nil, nil, false, err
	}

	nextApprovalStatus := GrantServiceApprovalRejected
	// Map boolean decision cleanly to the schema-admitted approval status string.
	if params.Approve {
		nextApprovalStatus = GrantServiceApprovalApproved
	}
	trimmedReason := strings.TrimSpace(params.Reason)
	for _, row := range rowsToDecide {
		if _, err := tx.Exec(ctx, `
			UPDATE fused_grant_service_approvals
			SET status = $2,
			    decided_by_subject = $3,
			    decision_reason = $4,
			    decided_at = NOW()
			WHERE id = $1
		`, row.ID, string(nextApprovalStatus), params.ActorSubjectID, trimmedReason); err != nil {
			return nil, nil, false, fmt.Errorf("update grant approval decision: %w", err)
		}
	}

	grantRevBumped := false
	// Handle rejection transitions immediately on either the staged change request or the initial Grant.
	if !params.Approve {
		if changeReq != nil {
			if _, err := tx.Exec(ctx, `
				UPDATE fused_grant_change_requests
				SET status = 'rejected', resolved_at = NOW()
				WHERE id = $1
			`, changeReq.ID); err != nil {
				return nil, nil, false, fmt.Errorf("reject grant change request: %w", err)
			}
			changeReq.Status = GrantChangeRequestRejected
		} else {
			if _, err := tx.Exec(ctx, `
				UPDATE fused_execution_grants
				SET approval_status = 'rejected', updated_at = NOW()
				WHERE id = $1
			`, grant.ID); err != nil {
				return nil, nil, false, fmt.Errorf("reject execution grant: %w", err)
			}
			grant.ApprovalStatus = ExecutionGrantRejected
		}
	} else {
		// Check whether any non-approved service or app approval rows remain for the exact target scope_digest.
		remaining, err := countNonApprovedGrantServicesTx(ctx, tx, grant.ID, targetChangeID, expectedDigest)
		if err != nil {
			return nil, nil, false, err
		}
		// Promote atomically once every required locked team has approved the exact scope_digest and zero owner drift occurred.
		if remaining == 0 {
			if changeReq != nil {
				grant, err = promoteGrantChangeRequestTx(ctx, tx, grant, changeReq, params.ResolveDependencies)
				if err != nil {
					return nil, nil, false, err
				}
				changeReq.Status = GrantChangeRequestApplied
				grantRevBumped = true
			} else {
				var resolvedServiceIDs, resolvedAppFamilyIDs []uuid.UUID
				// Resolve the locked Grant's full direct and transitive service and Capability App dependencies before flipping approval_status.
				if params.ResolveDependencies != nil {
					resolvedServiceIDs, resolvedAppFamilyIDs, err = params.ResolveDependencies(ctx, grant.AllowedOperations, grant.AllowedEvents, grant.VersionPins)
					if err != nil {
						return nil, nil, false, fmt.Errorf("%w: failed to verify grant dependencies: %v", ErrExecutionGrantConflict, err)
					}
				}
				// Verify every resolved service and Capability App still exists and matches an approved row under FOR SHARE.
				if err := verifyGrantOwnerDriftTx(ctx, tx, grant.ID, nil, expectedDigest, resolvedServiceIDs, resolvedAppFamilyIDs); err != nil {
					return nil, nil, false, err
				}
				row := tx.QueryRow(ctx, `
					UPDATE fused_execution_grants
					SET approval_status = 'approved', updated_at = NOW()
					WHERE id = $1
					RETURNING `+executionGrantColumnsSQL, grant.ID)
				grant, err = scanExecutionGrant(row)
				if err != nil {
					return nil, nil, false, mapExecutionGrantPGError(err)
				}
			}
		}
	}

	hydratedGrant, err := hydrateExecutionGrantTx(ctx, tx, grant)
	if err != nil {
		return nil, nil, false, err
	}
	var hydratedCR *GrantChangeRequest
	// Reload the affected change request with updated approval decisions when deciding on a staged change.
	if changeReq != nil {
		hydratedCR, err = loadGrantChangeRequestByIDTx(ctx, tx, changeReq.ID)
		if err != nil {
			return nil, nil, false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, false, fmt.Errorf("commit grant approval decision: %w", err)
	}
	span.SetAttributes(attribute.Bool("grant.rev_bumped", grantRevBumped), attribute.String("approval_status", string(hydratedGrant.ApprovalStatus)))
	return hydratedGrant, hydratedCR, grantRevBumped, nil
}

// RevokeGrantServiceApproval lets an active member of a locked service's or Capability App's owning team withdraw approval,
// atomically revoking the Grant, bumping grant_rev = grant_rev + 1, and returning the updated Grant for instant kill.
// Post-creation ownership locks require ResolveDependencies to prove the target belongs to the locked Grant fail-closed.
func (s *postgresStore) RevokeGrantServiceApproval(
	ctx context.Context,
	params RevokeGrantApprovalParams,
) (*ExecutionGrant, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.grant_service_approval.revoke")
	defer span.End()

	// Reject missing identifiers or ambiguous target selectors before opening a database transaction.
	if params.GrantID == uuid.Nil {
		return nil, ErrExecutionGrantNotFound
	}
	if !hasExactlyOneApprovalTarget(params.ServiceID, params.AppFamilyID, params.TeamID) {
		return nil, ErrGrantServiceApprovalNotFound
	}
	if params.ActorSubjectID == uuid.Nil {
		return nil, ErrExecutionGrantForbidden
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin revoke grant approval transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	grant, err := lockExecutionGrantTx(ctx, tx, params.GrantID)
	if err != nil {
		return nil, err
	}

	trimmedReason := strings.TrimSpace(params.Reason)
	// Dispatch single-target (service or app) vs team-wide atomic revocation inside the same Grant lock.
	if params.TeamID != nil {
		if err := revokeGrantApprovalsByTeamTx(ctx, tx, grant, *params.TeamID, params.ActorSubjectID, trimmedReason, params.ResolveDependencies); err != nil {
			return nil, err
		}
	} else {
		if err := revokeSingleGrantTargetApprovalTx(ctx, tx, grant, params.ServiceID, params.AppFamilyID, params.ActorSubjectID, trimmedReason, params.ResolveDependencies); err != nil {
			return nil, err
		}
	}

	// Atomically revoke the Grant and bump grant_rev so all live minted JWTs, static tokens, and sessions fail the revision fence immediately.
	row := tx.QueryRow(ctx, `
		UPDATE fused_execution_grants
		SET approval_status = 'revoked',
		    revoked_at = COALESCE(revoked_at, NOW()),
		    revoked_by_subject = COALESCE(revoked_by_subject, $2),
		    grant_rev = grant_rev + 1,
		    updated_at = NOW()
		WHERE id = $1
		RETURNING `+executionGrantColumnsSQL, params.GrantID, params.ActorSubjectID)
	revokedGrant, err := scanExecutionGrant(row)
	if err != nil {
		return nil, mapExecutionGrantPGError(err)
	}
	// Supersede any pending change request when a team revokes approval on the Grant.
	if _, err := tx.Exec(ctx, `
		UPDATE fused_grant_change_requests
		SET status = 'superseded', resolved_at = NOW()
		WHERE grant_id = $1 AND status = 'pending'
	`, params.GrantID); err != nil {
		return nil, fmt.Errorf("supersede pending change requests on approval revoke: %w", err)
	}

	hydrated, err := hydrateExecutionGrantTx(ctx, tx, revokedGrant)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit revoke grant approval: %w", err)
	}
	span.SetAttributes(attribute.Int64("grant.rev", hydrated.GrantRev))
	return hydrated, nil
}

// VerifyGrantDirectBinding verifies that a direct (service_id, auth_connection_id, resource_id) binding
// belongs to the Grant's SINGLE exact outbound bucket for that service, matches auth_name (when provided),
// and references an active resource on that connection (when provided) before sealing into a minted JWT.
func (s *postgresStore) VerifyGrantDirectBinding(
	ctx context.Context,
	defaultBucketID *uuid.UUID,
	serviceBuckets map[string]uuid.UUID,
	binding ExecutionTokenBinding,
) (*ExecutionTokenBinding, error) {
	// Reject nil UUID placeholders before touching PostgreSQL.
	if binding.ServiceID == uuid.Nil || binding.AuthConnectionID == uuid.Nil || (binding.ResourceID != nil && *binding.ResourceID == uuid.Nil) {
		return nil, ErrExecutionTokenBindingInvalid
	}
	serviceID, serviceSlug, err := resolveCanonicalServiceIdentity(ctx, s.db, binding.ServiceID.String())
	// Fail closed if the binding's canonical service identity cannot be verified.
	if err != nil {
		return nil, err
	}
	exactBucketID, err := resolveExactServiceOutboundBucket(defaultBucketID, serviceBuckets, serviceID, serviceSlug)
	// Fail closed if the service has no unambiguous bound outbound bucket.
	if err != nil {
		return nil, err
	}
	var resolved ExecutionTokenBinding
	authName := strings.TrimSpace(binding.AuthName)
	queryErr := s.db.QueryRow(ctx, `
		SELECT c.service_id, c.auth_name, c.id, res.id
		FROM fused_auth_connections c
		LEFT JOIN fused_connection_resources res
		  ON res.id = $4
		 AND res.connection_id = c.id
		 AND res.is_active
		WHERE c.id = $1
		  AND c.bucket_id = $5
		  AND c.service_id = $2
		  AND ($3 = '' OR c.auth_name = $3)
		  AND ($4::uuid IS NULL OR res.id IS NOT NULL)
	`, binding.AuthConnectionID, serviceID, authName, nullableUUIDPtr(binding.ResourceID), exactBucketID).Scan(
		&resolved.ServiceID, &resolved.AuthName, &resolved.AuthConnectionID, &resolved.ResourceID,
	)
	// Absent rows mean the connection is missing, in another bucket, mismatched auth_name, or references an inactive/foreign resource.
	if errors.Is(queryErr, pgx.ErrNoRows) {
		return nil, ErrExecutionTokenBindingInvalid
	}
	if queryErr != nil {
		return nil, fmt.Errorf("verify grant direct binding: %w", queryErr)
	}
	return &resolved, nil
}

// ResolveActorFixedBindingsForTargets resolves verified end-user OAuth connections for each workspace service
// in targetRefs strictly within each service's SINGLE exact outbound bucket so actor-bound exchanges without
// explicit JSON bindings[] (such as RFC 8693 form exchanges) automatically seal verified connections into fbd.
func (s *postgresStore) ResolveActorFixedBindingsForTargets(
	ctx context.Context,
	defaultBucketID *uuid.UUID,
	serviceBuckets map[string]uuid.UUID,
	targetRefs []string,
	verifiedEndUserRef string,
) ([]ExecutionTokenBinding, error) {
	ref := strings.TrimSpace(verifiedEndUserRef)
	// Skip lookup when no verified end-user identity or targets were supplied.
	if ref == "" || len(targetRefs) == 0 {
		return nil, nil
	}

	seenServices := make(map[uuid.UUID]struct{}, len(targetRefs))
	var bindings []ExecutionTokenBinding
	for _, rawTarget := range targetRefs {
		target := strings.TrimSpace(rawTarget)
		if target == "" {
			continue
		}
		serviceID, serviceSlug, err := resolveCanonicalServiceIdentity(ctx, s.db, target)
		// Skip non-service targets (e.g. Capability App slugs) without failing actor exchange.
		if errors.Is(err, ErrExecutionTokenBindingInvalid) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if _, dup := seenServices[serviceID]; dup {
			continue
		}
		seenServices[serviceID] = struct{}{}

		exactBucketID, bErr := resolveExactServiceOutboundBucket(defaultBucketID, serviceBuckets, serviceID, serviceSlug)
		// Skip services without an unambiguous outbound bucket; runtime fails closed if invoked without a sealed connection.
		if bErr != nil {
			continue
		}
		rows, qErr := s.db.Query(ctx, `
			SELECT c.service_id, c.auth_name, c.id,
			       (SELECT r.id FROM fused_connection_resources r WHERE r.connection_id = c.id AND r.is_active ORDER BY r.created_at ASC LIMIT 1) AS single_resource_id,
			       (SELECT COUNT(*) FROM fused_connection_resources r WHERE r.connection_id = c.id AND r.is_active) AS resource_count
			FROM fused_auth_connections c
			WHERE c.bucket_id = $1
			  AND c.service_id = $2
			  AND c.end_user_ref = $3
			ORDER BY c.auth_name ASC, c.id ASC
		`, exactBucketID, serviceID, ref)
		if qErr != nil {
			return nil, fmt.Errorf("resolve actor fixed bindings for service: %w", qErr)
		}
		type connRow struct {
			binding       ExecutionTokenBinding
			resourceCount int
		}
		byAuthName := make(map[string][]connRow)
		for rows.Next() {
			var b ExecutionTokenBinding
			var singleResID *uuid.UUID
			var resCount int
			if scanErr := rows.Scan(&b.ServiceID, &b.AuthName, &b.AuthConnectionID, &singleResID, &resCount); scanErr != nil {
				rows.Close()
				return nil, fmt.Errorf("scan actor fixed binding: %w", scanErr)
			}
			// Only pin an active resource automatically when the connection has exactly one active resource.
			if resCount == 1 && singleResID != nil && *singleResID != uuid.Nil {
				b.ResourceID = singleResID
			}
			byAuthName[b.AuthName] = append(byAuthName[b.AuthName], connRow{binding: b, resourceCount: resCount})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate actor fixed bindings: %w", err)
		}
		// Seal only unambiguous single-connection matches per (service_id, auth_name).
		for _, matches := range byAuthName {
			if len(matches) == 1 {
				bindings = append(bindings, matches[0].binding)
			}
		}
	}
	return bindings, nil
}

// RevokeMintedJTI records one short-lived minted JWT (jti) in fused_revoked_tokens idempotently.
func (s *postgresStore) RevokeMintedJTI(
	ctx context.Context,
	jti, grantID uuid.UUID,
	parentTokenID, actorSubjectID *uuid.UUID,
	expiresAt time.Time,
) error {
	// Require non-nil JTI and Grant UUIDs plus a non-zero expiry bound for bounded denylist retention.
	if jti == uuid.Nil || grantID == uuid.Nil || expiresAt.IsZero() {
		return fmt.Errorf("%w: jti, grant_id, and expires_at are required", ErrExecutionGrantInvalid)
	}
	_, err := s.db.Exec(ctx, `
		INSERT INTO fused_revoked_tokens (jti, grant_id, parent_token_id, revoked_by_subject, expires_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (jti) DO NOTHING
	`, jti, grantID, nullableUUIDPtr(parentTokenID), nullableUUIDPtr(actorSubjectID), expiresAt.UTC())
	if err != nil {
		return mapExecutionGrantPGError(err)
	}
	return nil
}

// IsMintedJTIRevoked checks whether jti exists in fused_revoked_tokens.
func (s *postgresStore) IsMintedJTIRevoked(ctx context.Context, jti uuid.UUID) (bool, error) {
	// Nil JTIs are never valid tokens.
	if jti == uuid.Nil {
		return false, nil
	}
	var exists bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM fused_revoked_tokens WHERE jti = $1 AND expires_at > NOW())`, jti).Scan(&exists); err != nil {
		return false, fmt.Errorf("check minted jti revoked: %w", err)
	}
	return exists, nil
}

// LoadActiveRevokedJTIs prunes expired rows from fused_revoked_tokens and returns all currently active revoked JTIs.
func (s *postgresStore) LoadActiveRevokedJTIs(ctx context.Context) ([]RevokedMintedToken, error) {
	// Reclaim already-expired JTI tombstones opportunistically so the denylist stays tiny and bounded.
	_, _ = s.db.Exec(ctx, `DELETE FROM fused_revoked_tokens WHERE expires_at <= NOW()`)

	rows, err := s.db.Query(ctx, `
		SELECT jti, grant_id, parent_token_id, revoked_by_subject, revoked_at, expires_at
		FROM fused_revoked_tokens
		WHERE expires_at > NOW()
	`)
	if err != nil {
		return nil, fmt.Errorf("load active revoked JTIs: %w", err)
	}
	defer rows.Close()

	out := make([]RevokedMintedToken, 0)
	for rows.Next() {
		var row RevokedMintedToken
		if err := rows.Scan(&row.JTI, &row.GrantID, &row.ParentTokenID, &row.RevokedBySubject, &row.RevokedAt, &row.ExpiresAt); err != nil {
			return nil, fmt.Errorf("scan revoked JTI: %w", err)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// --- Internal SQL & Transaction Helpers ---

const executionGrantColumnsSQL = `
	id, name, principal_id, grant_rev, owner_subject_id, owner_team_id,
	default_bucket_id, service_buckets, webhook_buckets,
	allowed_operations, version_pins, allowed_events, allowed_transports,
	binding_mode, actor_mode, default_ttl_sec, max_ttl_sec, cap_ttl_to_subject_exp,
	allow_static_tokens, allow_developer_mint, can_delegate,
	max_child_ttl_sec, rate_limit_rpm, concurrency_limit,
	approval_status, scope_digest, revoked_at, revoked_by_subject, created_at, updated_at
`

const executionGrantColumnsAliasedSQL = `
	g.id, g.name, g.principal_id, g.grant_rev, g.owner_subject_id, g.owner_team_id,
	g.default_bucket_id, g.service_buckets, g.webhook_buckets,
	g.allowed_operations, g.version_pins, g.allowed_events, g.allowed_transports,
	g.binding_mode, g.actor_mode, g.default_ttl_sec, g.max_ttl_sec, g.cap_ttl_to_subject_exp,
	g.allow_static_tokens, g.allow_developer_mint, g.can_delegate,
	g.max_child_ttl_sec, g.rate_limit_rpm, g.concurrency_limit,
	g.approval_status, g.scope_digest, g.revoked_at, g.revoked_by_subject, g.created_at, g.updated_at
`

// grantRowQuerier abstracts *pgxpool.Pool / storeDatabase and pgx.Tx for shared Grant hydration helpers.
type grantRowQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// scanExecutionGrant decodes one fused_execution_grants row into an ExecutionGrant struct.
func scanExecutionGrant(scanner interface{ Scan(...any) error }) (*ExecutionGrant, error) {
	var g ExecutionGrant
	var sbRaw, wbRaw, vpRaw []byte
	var bindingMode, actorMode, approvalStatus string
	if err := scanner.Scan(
		&g.ID, &g.Name, &g.PrincipalID, &g.GrantRev, &g.OwnerSubjectID, &g.OwnerTeamID,
		&g.DefaultBucketID, &sbRaw, &wbRaw,
		&g.AllowedOperations, &vpRaw, &g.AllowedEvents, &g.AllowedTransports,
		&bindingMode, &actorMode, &g.DefaultTTLSec, &g.MaxTTLSec, &g.CapTTLToSubjectExp,
		&g.AllowStaticTokens, &g.AllowDeveloperMint, &g.CanDelegate,
		&g.MaxChildTTLSec, &g.RateLimitRPM, &g.ConcurrencyLimit,
		&approvalStatus, &g.ScopeDigest, &g.RevokedAt, &g.RevokedBySubject, &g.CreatedAt, &g.UpdatedAt,
	); err != nil {
		return nil, err
	}
	g.BindingMode = ExecutionTokenBindingMode(bindingMode)
	g.ActorMode = ExecutionGrantActorMode(actorMode)
	g.ApprovalStatus = ExecutionGrantApprovalStatus(approvalStatus)
	if err := unmarshalTokenJSONFields(sbRaw, wbRaw, vpRaw, &g.ServiceBuckets, &g.WebhookBuckets, &g.VersionPins); err != nil {
		return nil, fmt.Errorf("decode execution grant JSONB fields: %w", err)
	}
	// Normalize empty Postgres arrays to non-nil slices for consistent JSON serialization.
	if g.AllowedOperations == nil {
		g.AllowedOperations = []string{}
	}
	if g.AllowedEvents == nil {
		g.AllowedEvents = []string{}
	}
	if g.AllowedTransports == nil {
		g.AllowedTransports = []string{}
	}
	return &g, nil
}

// hydrateExecutionGrantTx populates fixed bindings, OIDC bindings, live approvals, and any pending change request within tx.
func hydrateExecutionGrantTx(ctx context.Context, tx pgx.Tx, grant *ExecutionGrant) (*ExecutionGrant, error) {
	return hydrateExecutionGrantQuerier(ctx, tx, grant)
}

// hydrateExecutionGrantQuerier populates fixed bindings, OIDC bindings, live approvals, and any pending change request.
func hydrateExecutionGrantQuerier(ctx context.Context, q grantRowQuerier, grant *ExecutionGrant) (*ExecutionGrant, error) {
	fixed, err := loadGrantFixedBindingsQuerier(ctx, q, grant.ID)
	if err != nil {
		return nil, err
	}
	oidcBindings, err := loadGrantOIDCBindingsQuerier(ctx, q, grant.ID)
	if err != nil {
		return nil, err
	}
	approvals, err := loadGrantServiceApprovalsQuerier(ctx, q, grant.ID, nil)
	if err != nil {
		return nil, err
	}
	pendingCR, err := loadPendingGrantChangeRequestQuerier(ctx, q, grant.ID)
	if err != nil {
		return nil, err
	}
	grant.FixedBindings = fixed
	grant.OIDCBindings = oidcBindings
	grant.Approvals = approvals
	grant.PendingChangeRequest = pendingCR
	return grant, nil
}

// loadGrantFixedBindingsQuerier loads all fixed connection pins attached to grantID.
func loadGrantFixedBindingsQuerier(ctx context.Context, q grantRowQuerier, grantID uuid.UUID) ([]GrantFixedBinding, error) {
	rows, err := q.Query(ctx, `
		SELECT grant_id, service_id, auth_name, auth_connection_id, resource_id, created_at
		FROM fused_grant_fixed_bindings
		WHERE grant_id = $1
		ORDER BY service_id ASC, auth_name ASC
	`, grantID)
	if err != nil {
		return nil, fmt.Errorf("load grant fixed bindings: %w", err)
	}
	defer rows.Close()

	out := make([]GrantFixedBinding, 0)
	for rows.Next() {
		var b GrantFixedBinding
		if err := rows.Scan(&b.GrantID, &b.ServiceID, &b.AuthName, &b.AuthConnectionID, &b.ResourceID, &b.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan grant fixed binding: %w", err)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// loadGrantOIDCBindingsQuerier loads all OIDC trust bindings attached to grantID with joined provider metadata.
func loadGrantOIDCBindingsQuerier(ctx context.Context, q grantRowQuerier, grantID uuid.UUID) ([]GrantOIDCBinding, error) {
	rows, err := q.Query(ctx, `
		SELECT b.id, b.grant_id, b.oidc_provider_id, COALESCE(p.name, ''), COALESCE(p.issuer, ''),
		       b.name, b.claim_rules, b.actor_provider_id, COALESCE(ap.name, ''),
		       b.actor_expected_audience, b.actor_claim_rules, b.actor_end_user_ref_claim,
		       b.max_ttl_override_sec, b.enabled, b.created_by_subject, b.created_at, b.updated_at
		FROM fused_grant_oidc_bindings b
		LEFT JOIN fused_oidc_providers p ON p.id = b.oidc_provider_id
		LEFT JOIN fused_oidc_providers ap ON ap.id = b.actor_provider_id
		WHERE b.grant_id = $1
		ORDER BY b.name ASC, b.created_at ASC
	`, grantID)
	if err != nil {
		return nil, fmt.Errorf("load grant OIDC bindings: %w", err)
	}
	defer rows.Close()

	out := make([]GrantOIDCBinding, 0)
	for rows.Next() {
		var b GrantOIDCBinding
		var claimRulesRaw, actorClaimRulesRaw []byte
		if err := rows.Scan(
			&b.ID, &b.GrantID, &b.OIDCProviderID, &b.ProviderName, &b.ProviderIssuer,
			&b.Name, &claimRulesRaw, &b.ActorProviderID, &b.ActorProviderName,
			&b.ActorExpectedAudience, &actorClaimRulesRaw, &b.ActorEndUserRefClaim,
			&b.MaxTTLOverrideSec, &b.Enabled, &b.CreatedBySubject, &b.CreatedAt, &b.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan grant OIDC binding: %w", err)
		}
		b.ClaimRules = json.RawMessage(append([]byte(nil), claimRulesRaw...))
		if len(actorClaimRulesRaw) > 0 {
			b.ActorClaimRules = json.RawMessage(append([]byte(nil), actorClaimRulesRaw...))
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// loadGrantServiceApprovalsQuerier loads per-service and per-app team approval rows for either a live Grant (changeReqID==nil) or a staged change request.
func loadGrantServiceApprovalsQuerier(ctx context.Context, q grantRowQuerier, grantID uuid.UUID, changeReqID *uuid.UUID) ([]GrantServiceApproval, error) {
	var rows pgx.Rows
	var err error
	// Filter strictly on change_request_id IS NULL for live approvals vs exact change_request_id for staged approvals.
	if changeReqID == nil {
		rows, err = q.Query(ctx, `
			SELECT a.id, a.grant_id, a.change_request_id,
			       a.service_id, COALESCE(ws.service_slug, ''),
			       a.app_family_id, COALESCE(af.canonical_name, ''),
			       a.approving_team_id, COALESCE(t.slug, ''), COALESCE(t.name, ''),
			       a.scope_digest, a.status, a.decided_by_subject, a.decision_reason, a.decided_at, a.created_at
			FROM fused_grant_service_approvals a
			LEFT JOIN fused_workspace_services ws ON ws.service_id = a.service_id
			LEFT JOIN fused_app_families af ON af.app_family_id = a.app_family_id
			LEFT JOIN fused_teams t ON t.id = a.approving_team_id
			WHERE a.grant_id = $1 AND a.change_request_id IS NULL
			ORDER BY COALESCE(ws.service_slug, af.canonical_name, '') ASC, a.id ASC
		`, grantID)
	} else {
		rows, err = q.Query(ctx, `
			SELECT a.id, a.grant_id, a.change_request_id,
			       a.service_id, COALESCE(ws.service_slug, ''),
			       a.app_family_id, COALESCE(af.canonical_name, ''),
			       a.approving_team_id, COALESCE(t.slug, ''), COALESCE(t.name, ''),
			       a.scope_digest, a.status, a.decided_by_subject, a.decision_reason, a.decided_at, a.created_at
			FROM fused_grant_service_approvals a
			LEFT JOIN fused_workspace_services ws ON ws.service_id = a.service_id
			LEFT JOIN fused_app_families af ON af.app_family_id = a.app_family_id
			LEFT JOIN fused_teams t ON t.id = a.approving_team_id
			WHERE a.grant_id = $1 AND a.change_request_id = $2
			ORDER BY COALESCE(ws.service_slug, af.canonical_name, '') ASC, a.id ASC
		`, grantID, *changeReqID)
	}
	if err != nil {
		return nil, fmt.Errorf("load grant service approvals: %w", err)
	}
	defer rows.Close()

	out := make([]GrantServiceApproval, 0)
	for rows.Next() {
		var a GrantServiceApproval
		var statusStr string
		if err := rows.Scan(
			&a.ID, &a.GrantID, &a.ChangeRequestID,
			&a.ServiceID, &a.ServiceSlug,
			&a.AppFamilyID, &a.AppSlug,
			&a.ApprovingTeamID, &a.ApprovingTeamSlug, &a.ApprovingTeamName,
			&a.ScopeDigest, &statusStr, &a.DecidedBySubject, &a.DecisionReason, &a.DecidedAt, &a.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan grant service approval: %w", err)
		}
		a.Status = GrantServiceApprovalStatus(statusStr)
		out = append(out, a)
	}
	return out, rows.Err()
}

// loadPendingGrantChangeRequestQuerier returns the single pending staged change request (if any) for grantID.
func loadPendingGrantChangeRequestQuerier(ctx context.Context, q grantRowQuerier, grantID uuid.UUID) (*GrantChangeRequest, error) {
	var cr GrantChangeRequest
	var proposedRaw []byte
	var statusStr string
	err := q.QueryRow(ctx, `
		SELECT id, grant_id, base_grant_rev, proposed_spec, proposed_scope_digest,
		       status, requested_by_subject, created_at, resolved_at
		FROM fused_grant_change_requests
		WHERE grant_id = $1 AND status = 'pending'
		LIMIT 1
	`, grantID).Scan(
		&cr.ID, &cr.GrantID, &cr.BaseGrantRev, &proposedRaw, &cr.ProposedScopeDigest,
		&statusStr, &cr.RequestedBySubject, &cr.CreatedAt, &cr.ResolvedAt,
	)
	// Most approved Grants have no pending change request.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load pending grant change request: %w", err)
	}
	cr.Status = GrantChangeRequestStatus(statusStr)
	cr.ProposedSpec = json.RawMessage(append([]byte(nil), proposedRaw...))
	approvals, err := loadGrantServiceApprovalsQuerier(ctx, q, grantID, &cr.ID)
	if err != nil {
		return nil, err
	}
	cr.Approvals = approvals
	return &cr, nil
}

// loadGrantChangeRequestByIDTx reloads one change request and its approval rows by ID within tx.
func loadGrantChangeRequestByIDTx(ctx context.Context, tx pgx.Tx, changeID uuid.UUID) (*GrantChangeRequest, error) {
	var cr GrantChangeRequest
	var proposedRaw []byte
	var statusStr string
	err := tx.QueryRow(ctx, `
		SELECT id, grant_id, base_grant_rev, proposed_spec, proposed_scope_digest,
		       status, requested_by_subject, created_at, resolved_at
		FROM fused_grant_change_requests
		WHERE id = $1
	`, changeID).Scan(
		&cr.ID, &cr.GrantID, &cr.BaseGrantRev, &proposedRaw, &cr.ProposedScopeDigest,
		&statusStr, &cr.RequestedBySubject, &cr.CreatedAt, &cr.ResolvedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("load grant change request by id: %w", err)
	}
	cr.Status = GrantChangeRequestStatus(statusStr)
	cr.ProposedSpec = json.RawMessage(append([]byte(nil), proposedRaw...))
	approvals, err := loadGrantServiceApprovalsQuerier(ctx, tx, cr.GrantID, &cr.ID)
	if err != nil {
		return nil, err
	}
	cr.Approvals = approvals
	return &cr, nil
}

// lockExecutionGrantTx acquires a FOR UPDATE row lock on fused_execution_grants and decodes the current Grant.
func lockExecutionGrantTx(ctx context.Context, tx pgx.Tx, grantID uuid.UUID) (*ExecutionGrant, error) {
	row := tx.QueryRow(ctx, `SELECT `+executionGrantColumnsSQL+` FROM fused_execution_grants WHERE id = $1 FOR UPDATE`, grantID)
	grant, err := scanExecutionGrant(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrExecutionGrantNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lock execution grant: %w", err)
	}
	return grant, nil
}

// ensureActiveTeamLockedTx locks a team row FOR UPDATE and confirms it is active before attaching Grant ownership or approval gates.
func ensureActiveTeamLockedTx(ctx context.Context, tx pgx.Tx, teamID uuid.UUID) error {
	var status string
	err := tx.QueryRow(ctx, `SELECT status FROM fused_teams WHERE id = $1 FOR UPDATE`, teamID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrTeamNotFound
	}
	if err != nil {
		return fmt.Errorf("lock team for execution grant: %w", err)
	}
	// Reject archived teams fail-closed so archived teams can never acquire new Grant ownership or pending approvals.
	if TeamStatus(status) != TeamStatusActive {
		return ErrTeamArchived
	}
	return nil
}

// replaceGrantFixedBindingsTx replaces all fixed connection pins for grantID inside tx after verifying
// every connection belongs to the Grant's SINGLE exact outbound bucket for that service and any resource is active.
func replaceGrantFixedBindingsTx(
	ctx context.Context,
	tx pgx.Tx,
	grantID uuid.UUID,
	defaultBucketID *uuid.UUID,
	serviceBuckets map[string]uuid.UUID,
	bindings []GrantFixedBinding,
) error {
	if _, err := tx.Exec(ctx, `DELETE FROM fused_grant_fixed_bindings WHERE grant_id = $1`, grantID); err != nil {
		return fmt.Errorf("clear grant fixed bindings: %w", err)
	}
	for _, b := range bindings {
		// Reject invalid or nil fixed binding identities before executing SQL.
		if b.ServiceID == uuid.Nil || b.AuthConnectionID == uuid.Nil || (b.ResourceID != nil && *b.ResourceID == uuid.Nil) {
			return fmt.Errorf("%w: invalid grant fixed binding", ErrExecutionGrantInvalid)
		}
		serviceID, serviceSlug, err := resolveCanonicalServiceIdentity(ctx, tx, b.ServiceID.String())
		// Fail closed if the binding's canonical service identity cannot be verified.
		if err != nil {
			return ErrExecutionTokenBindingInvalid
		}
		exactBucketID, err := resolveExactServiceOutboundBucket(defaultBucketID, serviceBuckets, serviceID, serviceSlug)
		// Fail closed if the service has no unambiguous bound outbound bucket on this Grant.
		if err != nil {
			return ErrExecutionTokenBindingInvalid
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO fused_grant_fixed_bindings (grant_id, service_id, auth_name, auth_connection_id, resource_id)
			SELECT $1, c.service_id, c.auth_name, c.id, res.id
			FROM fused_auth_connections c
			LEFT JOIN fused_connection_resources res
			  ON res.id = $5
			 AND res.connection_id = c.id
			 AND res.is_active
			WHERE c.id = $4
			  AND c.bucket_id = $6
			  AND c.service_id = $2
			  AND ($3 = '' OR c.auth_name = $3)
			  AND ($5::uuid IS NULL OR res.id IS NOT NULL)
		`, grantID, serviceID, strings.TrimSpace(b.AuthName), b.AuthConnectionID, nullableUUIDPtr(b.ResourceID), exactBucketID)
		if err != nil {
			return mapExecutionGrantPGError(err)
		}
		// Zero inserted rows means the connection was missing, belonged to another bucket/service/auth_name, or referenced an inactive/foreign resource.
		if tag.RowsAffected() != 1 {
			return ErrExecutionTokenBindingInvalid
		}
	}
	return nil
}

// insertGrantServiceApprovalsTx locks each approving team FOR UPDATE and inserts per-service and per-app approval rows inside tx.
func insertGrantServiceApprovalsTx(
	ctx context.Context,
	tx pgx.Tx,
	grantID uuid.UUID,
	changeReqID *uuid.UUID,
	approvals []CreateGrantServiceApprovalParams,
) error {
	lockedTeams := make(map[uuid.UUID]struct{}, len(approvals))
	for _, a := range approvals {
		hasService := a.ServiceID != nil && *a.ServiceID != uuid.Nil
		hasApp := a.AppFamilyID != nil && *a.AppFamilyID != uuid.Nil
		// Enforce exact XOR between service_id and app_family_id along with required approving team and digest.
		if hasService == hasApp || a.ApprovingTeamID == uuid.Nil || !isValidScopeDigestHex(a.ScopeDigest) {
			return fmt.Errorf("%w: invalid grant approval entry", ErrExecutionGrantInvalid)
		}
		// Lock each approving team once to serialize against concurrent ArchiveTeam.
		if _, locked := lockedTeams[a.ApprovingTeamID]; !locked {
			if err := ensureActiveTeamLockedTx(ctx, tx, a.ApprovingTeamID); err != nil {
				return err
			}
			lockedTeams[a.ApprovingTeamID] = struct{}{}
		}
		status := a.Status
		// Default omitted approval statuses cleanly to pending.
		if status == "" {
			status = GrantServiceApprovalPending
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO fused_grant_service_approvals (
				grant_id, change_request_id, service_id, app_family_id, approving_team_id, scope_digest,
				status, decided_by_subject, decision_reason, decided_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		`, grantID, nullableUUIDPtr(changeReqID), nullableUUIDPtr(a.ServiceID), nullableUUIDPtr(a.AppFamilyID),
			a.ApprovingTeamID, a.ScopeDigest, string(status),
			nullableUUIDPtr(a.DecidedBySubject), strings.TrimSpace(a.DecisionReason), a.DecidedAt); err != nil {
			return mapExecutionGrantPGError(err)
		}
	}
	return nil
}

// replaceGrantOIDCBindingsTx reconciles all OIDC trust bindings for grantID inside tx, preserving existing binding UUIDs
// for unchanged binding names while inserting added bindings and removing omitted ones atomically.
func replaceGrantOIDCBindingsTx(ctx context.Context, tx pgx.Tx, grantID uuid.UUID, desired []CreateGrantOIDCBindingParams) error {
	desiredNames := make([]string, 0, len(desired))
	seenNames := make(map[string]struct{}, len(desired))
	for _, b := range desired {
		name := strings.TrimSpace(b.Name)
		// Reject blank or duplicate binding names before mutating persisted trust bindings.
		if name == "" || b.OIDCProviderID == uuid.Nil || len(b.ClaimRules) == 0 {
			return fmt.Errorf("%w: binding name, oidc_provider_id, and claim_rules are required", ErrExecutionGrantInvalid)
		}
		if _, dup := seenNames[name]; dup {
			return ErrGrantOIDCBindingConflict
		}
		seenNames[name] = struct{}{}
		desiredNames = append(desiredNames, name)
	}
	// Delete any existing bindings removed from the declarative config.
	if _, err := tx.Exec(ctx, `
		DELETE FROM fused_grant_oidc_bindings
		WHERE grant_id = $1 AND NOT (name = ANY($2::text[]))
	`, grantID, desiredNames); err != nil {
		return fmt.Errorf("prune removed grant OIDC bindings: %w", err)
	}
	// Upsert each desired binding by (grant_id, name) to preserve stable IDs across declarative applies.
	for _, b := range desired {
		name := strings.TrimSpace(b.Name)
		bindingID := b.ID
		// Allocate a durable UUID for newly created bindings.
		if bindingID == uuid.Nil {
			bindingID = uuid.New()
		}
		actorRules := b.ActorClaimRules
		// Default absent actor_claim_rules to an empty JSON array matching the schema CHECK constraint.
		if len(actorRules) == 0 {
			actorRules = json.RawMessage(`[]`)
		}
		endUserClaim := strings.TrimSpace(b.ActorEndUserRefClaim)
		// Default actor_end_user_ref_claim to "sub" matching schema default.
		if endUserClaim == "" {
			endUserClaim = "sub"
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO fused_grant_oidc_bindings (
				id, grant_id, oidc_provider_id, name, claim_rules,
				actor_provider_id, actor_expected_audience, actor_claim_rules,
				actor_end_user_ref_claim, max_ttl_override_sec, enabled, created_by_subject
			) VALUES (
				$1, $2, $3, $4, $5,
				$6, $7, $8,
				$9, $10, $11, $12
			)
			ON CONFLICT (grant_id, name) DO UPDATE SET
				oidc_provider_id = EXCLUDED.oidc_provider_id,
				claim_rules = EXCLUDED.claim_rules,
				actor_provider_id = EXCLUDED.actor_provider_id,
				actor_expected_audience = EXCLUDED.actor_expected_audience,
				actor_claim_rules = EXCLUDED.actor_claim_rules,
				actor_end_user_ref_claim = EXCLUDED.actor_end_user_ref_claim,
				max_ttl_override_sec = EXCLUDED.max_ttl_override_sec,
				enabled = EXCLUDED.enabled,
				updated_at = NOW()
		`, bindingID, grantID, b.OIDCProviderID, name, []byte(b.ClaimRules),
			nullableUUIDPtr(b.ActorProviderID), strings.TrimSpace(b.ActorExpectedAudience), []byte(actorRules),
			endUserClaim, b.MaxTTLOverrideSec, b.Enabled, nullableUUIDPtr(b.CreatedBySubject),
		); err != nil {
			return mapGrantOIDCBindingPGError(err)
		}
	}
	return nil
}

// insertGrantOIDCBindingTx inserts one OIDC trust binding row for grantID inside tx.
func insertGrantOIDCBindingTx(ctx context.Context, tx pgx.Tx, grantID uuid.UUID, b CreateGrantOIDCBindingParams) (*GrantOIDCBinding, error) {
	name := strings.TrimSpace(b.Name)
	// Require non-empty name, provider UUID, and non-empty claim_rules array.
	if name == "" || b.OIDCProviderID == uuid.Nil || len(b.ClaimRules) == 0 {
		return nil, fmt.Errorf("%w: binding name, oidc_provider_id, and claim_rules are required", ErrExecutionGrantInvalid)
	}
	bindingID := b.ID
	if bindingID == uuid.Nil {
		bindingID = uuid.New()
	}
	actorRules := b.ActorClaimRules
	// Default absent actor_claim_rules to an empty JSON array matching the schema CHECK constraint.
	if len(actorRules) == 0 {
		actorRules = json.RawMessage(`[]`)
	}
	endUserClaim := strings.TrimSpace(b.ActorEndUserRefClaim)
	// Default actor_end_user_ref_claim to "sub" matching schema default.
	if endUserClaim == "" {
		endUserClaim = "sub"
	}

	var stored GrantOIDCBinding
	var claimRulesRaw, actorClaimRulesRaw []byte
	err := tx.QueryRow(ctx, `
		INSERT INTO fused_grant_oidc_bindings (
			id, grant_id, oidc_provider_id, name, claim_rules,
			actor_provider_id, actor_expected_audience, actor_claim_rules,
			actor_end_user_ref_claim, max_ttl_override_sec, enabled, created_by_subject
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8,
			$9, $10, $11, $12
		)
		RETURNING id, grant_id, oidc_provider_id, name, claim_rules,
		          actor_provider_id, actor_expected_audience, actor_claim_rules,
		          actor_end_user_ref_claim, max_ttl_override_sec, enabled,
		          created_by_subject, created_at, updated_at
	`, bindingID, grantID, b.OIDCProviderID, name, []byte(b.ClaimRules),
		nullableUUIDPtr(b.ActorProviderID), strings.TrimSpace(b.ActorExpectedAudience), []byte(actorRules),
		endUserClaim, b.MaxTTLOverrideSec, b.Enabled, nullableUUIDPtr(b.CreatedBySubject),
	).Scan(
		&stored.ID, &stored.GrantID, &stored.OIDCProviderID, &stored.Name, &claimRulesRaw,
		&stored.ActorProviderID, &stored.ActorExpectedAudience, &actorClaimRulesRaw,
		&stored.ActorEndUserRefClaim, &stored.MaxTTLOverrideSec, &stored.Enabled,
		&stored.CreatedBySubject, &stored.CreatedAt, &stored.UpdatedAt,
	)
	if err != nil {
		return nil, mapGrantOIDCBindingPGError(err)
	}
	stored.ClaimRules = json.RawMessage(append([]byte(nil), claimRulesRaw...))
	stored.ActorClaimRules = json.RawMessage(append([]byte(nil), actorClaimRulesRaw...))
	return &stored, nil
}

// resolveApprovalTargetChangeRequestTx selects the staged change request (if explicitly specified OR when the Grant is already approved with a pending change).
func resolveApprovalTargetChangeRequestTx(ctx context.Context, tx pgx.Tx, grant *ExecutionGrant, explicitChangeID *uuid.UUID) (*GrantChangeRequest, error) {
	// If caller named a specific change_request_id, lock and verify it belongs to this Grant and is pending.
	if explicitChangeID != nil && *explicitChangeID != uuid.Nil {
		cr, err := lockGrantChangeRequestByIDTx(ctx, tx, grant.ID, *explicitChangeID)
		if err != nil {
			return nil, err
		}
		if cr.Status != GrantChangeRequestPending {
			return nil, fmt.Errorf("%w: change request is already %s", ErrExecutionGrantConflict, cr.Status)
		}
		return cr, nil
	}
	// When the Grant itself is already approved, default omitted change_request_id to its active pending change request.
	if grant.ApprovalStatus == ExecutionGrantApproved {
		cr, err := loadPendingGrantChangeRequestQuerier(ctx, tx, grant.ID)
		if err != nil {
			return nil, err
		}
		if cr == nil {
			return nil, ErrGrantServiceApprovalNotFound
		}
		return cr, nil
	}
	// Initial pending Grant approval has change_request_id == NULL.
	return nil, nil
}

// lockGrantChangeRequestByIDTx locks one change request row belonging to grantID FOR UPDATE.
func lockGrantChangeRequestByIDTx(ctx context.Context, tx pgx.Tx, grantID, changeID uuid.UUID) (*GrantChangeRequest, error) {
	var cr GrantChangeRequest
	var proposedRaw []byte
	var statusStr string
	err := tx.QueryRow(ctx, `
		SELECT id, grant_id, base_grant_rev, proposed_spec, proposed_scope_digest,
		       status, requested_by_subject, created_at, resolved_at
		FROM fused_grant_change_requests
		WHERE id = $1 AND grant_id = $2
		FOR UPDATE
	`, changeID, grantID).Scan(
		&cr.ID, &cr.GrantID, &cr.BaseGrantRev, &proposedRaw, &cr.ProposedScopeDigest,
		&statusStr, &cr.RequestedBySubject, &cr.CreatedAt, &cr.ResolvedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrGrantServiceApprovalNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lock grant change request: %w", err)
	}
	cr.Status = GrantChangeRequestStatus(statusStr)
	cr.ProposedSpec = json.RawMessage(append([]byte(nil), proposedRaw...))
	return &cr, nil
}

// hasExactlyOneApprovalTarget verifies that exactly one of serviceID, appFamilyID, or teamID is a non-nil non-zero UUID.
func hasExactlyOneApprovalTarget(serviceID, appFamilyID, teamID *uuid.UUID) bool {
	count := 0
	// Count non-nil non-zero target selectors.
	if serviceID != nil && *serviceID != uuid.Nil {
		count++
	}
	if appFamilyID != nil && *appFamilyID != uuid.Nil {
		count++
	}
	if teamID != nil && *teamID != uuid.Nil {
		count++
	}
	return count == 1
}

// lockGrantApprovalRowsForDecisionTx locks one service/app approval row or all rows belonging to teamID FOR UPDATE.
func lockGrantApprovalRowsForDecisionTx(
	ctx context.Context,
	tx pgx.Tx,
	grantID uuid.UUID,
	changeReqID *uuid.UUID,
	serviceID, appFamilyID, teamID *uuid.UUID,
) ([]GrantServiceApproval, error) {
	var query string
	var args []any
	baseSelect := `
		SELECT id, grant_id, change_request_id, service_id, app_family_id, approving_team_id,
		       scope_digest, status, decided_by_subject, decision_reason, decided_at, created_at
		FROM fused_grant_service_approvals
		WHERE grant_id = $1`
	// Select exact predicate matching service_id, app_family_id, or approving_team_id plus live vs staged scope.
	switch {
	case serviceID != nil && *serviceID != uuid.Nil:
		if changeReqID == nil {
			query = baseSelect + ` AND service_id = $2 AND change_request_id IS NULL FOR UPDATE`
			args = []any{grantID, *serviceID}
		} else {
			query = baseSelect + ` AND service_id = $2 AND change_request_id = $3 FOR UPDATE`
			args = []any{grantID, *serviceID, *changeReqID}
		}
	case appFamilyID != nil && *appFamilyID != uuid.Nil:
		if changeReqID == nil {
			query = baseSelect + ` AND app_family_id = $2 AND change_request_id IS NULL FOR UPDATE`
			args = []any{grantID, *appFamilyID}
		} else {
			query = baseSelect + ` AND app_family_id = $2 AND change_request_id = $3 FOR UPDATE`
			args = []any{grantID, *appFamilyID, *changeReqID}
		}
	default:
		if changeReqID == nil {
			query = baseSelect + ` AND approving_team_id = $2 AND change_request_id IS NULL ORDER BY id ASC FOR UPDATE`
			args = []any{grantID, *teamID}
		} else {
			query = baseSelect + ` AND approving_team_id = $2 AND change_request_id = $3 ORDER BY id ASC FOR UPDATE`
			args = []any{grantID, *teamID, *changeReqID}
		}
	}

	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("lock grant approval rows: %w", err)
	}
	defer rows.Close()

	locked := make([]GrantServiceApproval, 0)
	for rows.Next() {
		var a GrantServiceApproval
		var statusStr string
		if scanErr := rows.Scan(
			&a.ID, &a.GrantID, &a.ChangeRequestID, &a.ServiceID, &a.AppFamilyID, &a.ApprovingTeamID,
			&a.ScopeDigest, &statusStr, &a.DecidedBySubject, &a.DecisionReason, &a.DecidedAt, &a.CreatedAt,
		); scanErr != nil {
			return nil, fmt.Errorf("scan locked grant approval row: %w", scanErr)
		}
		a.Status = GrantServiceApprovalStatus(statusStr)
		locked = append(locked, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate locked grant approval rows: %w", err)
	}
	// Absent approval rows fail closed with ErrGrantServiceApprovalNotFound.
	if len(locked) == 0 {
		return nil, ErrGrantServiceApprovalNotFound
	}
	return locked, nil
}

// validateDecisionRowsAndOwnershipTx enforces active team membership, current target ownership under FOR SHARE,
// pending row state, and scope_digest alignment across every locked approval row being decided.
func validateDecisionRowsAndOwnershipTx(
	ctx context.Context,
	tx pgx.Tx,
	lockedRows []GrantServiceApproval,
	actorSubjectID uuid.UUID,
	expectedDigest string,
	teamBatch bool,
) ([]GrantServiceApproval, error) {
	verifiedTeams := make(map[uuid.UUID]struct{})
	pending := make([]GrantServiceApproval, 0, len(lockedRows))
	for _, row := range lockedRows {
		// Verify active membership on the approving team before exposing ownership or status conflicts.
		if _, checked := verifiedTeams[row.ApprovingTeamID]; !checked {
			isMember, err := isActiveTeamMemberTx(ctx, tx, row.ApprovingTeamID, actorSubjectID)
			if err != nil {
				return nil, err
			}
			if !isMember {
				return nil, ErrExecutionGrantForbidden
			}
			verifiedTeams[row.ApprovingTeamID] = struct{}{}
		}
		// Skip already-approved sibling rows in a team-wide batch so remaining pending gates can be decided cleanly.
		if teamBatch && row.Status != GrantServiceApprovalPending {
			continue
		}
		// Reject duplicate or already-resolved transitions on single-target decisions deterministically.
		if row.Status != GrantServiceApprovalPending {
			return nil, fmt.Errorf("%w: approval is already %s", ErrExecutionGrantConflict, row.Status)
		}
		// Reject decisions whose approval row digest drifted from the current Grant or change request digest.
		if row.ScopeDigest != expectedDigest {
			return nil, fmt.Errorf("%w: approval scope digest is stale", ErrExecutionGrantConflict)
		}
		// Lock the target service or Capability App family FOR SHARE to verify live ownership has not drifted.
		currentOwnerTeamID, exists, err := lockTargetOwnerTeamTx(ctx, tx, row.ServiceID, row.AppFamilyID)
		if err != nil {
			return nil, err
		}
		if !exists || currentOwnerTeamID == nil || *currentOwnerTeamID != row.ApprovingTeamID {
			return nil, fmt.Errorf("%w: resource ownership changed since approval was requested", ErrExecutionGrantConflict)
		}
		pending = append(pending, row)
	}
	// Team-wide batch decisions must match at least one pending approval row.
	if len(pending) == 0 {
		return nil, fmt.Errorf("%w: no pending approvals remain for this team", ErrExecutionGrantConflict)
	}
	return pending, nil
}

// lockTargetOwnerTeamTx locks either a workspace service or an active Capability App family FOR SHARE and returns its live owner_team_id.
func lockTargetOwnerTeamTx(ctx context.Context, tx pgx.Tx, serviceID, appFamilyID *uuid.UUID) (*uuid.UUID, bool, error) {
	var ownerTeamID *uuid.UUID
	var err error
	// Dispatch FOR SHARE ownership lock to either workspace services or active Capability App families.
	if serviceID != nil && *serviceID != uuid.Nil {
		err = tx.QueryRow(ctx, `
			SELECT owner_team_id
			FROM fused_workspace_services
			WHERE service_id = $1
			FOR SHARE
		`, *serviceID).Scan(&ownerTeamID)
	} else if appFamilyID != nil && *appFamilyID != uuid.Nil {
		err = tx.QueryRow(ctx, `
			SELECT owner_team_id
			FROM fused_app_families
			WHERE app_family_id = $1
			  AND kind = 'unified_app'
			  AND archived_at IS NULL
			FOR SHARE
		`, *appFamilyID).Scan(&ownerTeamID)
	} else {
		return nil, false, ErrGrantServiceApprovalNotFound
	}
	// Absent services or archived Capability Apps return exists=false cleanly.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("lock approval target owner: %w", err)
	}
	return ownerTeamID, true, nil
}

// revokeSingleGrantTargetApprovalTx verifies live ownership and active team membership for one service or Capability App target
// (including post-creation ownership locks proven via resolveDeps) and updates or inserts its revoked audit row.
func revokeSingleGrantTargetApprovalTx(
	ctx context.Context,
	tx pgx.Tx,
	grant *ExecutionGrant,
	serviceID, appFamilyID *uuid.UUID,
	actorSubjectID uuid.UUID,
	reason string,
	resolveDeps func(ctx context.Context, lockedGrant ExecutionGrant) ([]uuid.UUID, []uuid.UUID, error),
) error {
	lockedRows, err := lockGrantApprovalRowsForDecisionTx(ctx, tx, grant.ID, nil, serviceID, appFamilyID, nil)
	if errors.Is(err, ErrGrantServiceApprovalNotFound) {
		// Fail closed without a dependency resolver so an unrelated resource's owning team can never revoke this Grant.
		if resolveDeps == nil {
			return ErrGrantServiceApprovalNotFound
		}
		svcIDs, appIDs, depErr := resolveDeps(ctx, *grant)
		if depErr != nil {
			return depErr
		}
		// Prove the target service or Capability App is an active direct or transitive dependency of the locked Grant.
		if !containsTargetUUID(serviceID, svcIDs) && !containsTargetUUID(appFamilyID, appIDs) {
			return ErrGrantServiceApprovalNotFound
		}
		ownerTeamID, exists, ownerErr := lockTargetOwnerTeamTx(ctx, tx, serviceID, appFamilyID)
		if ownerErr != nil {
			return ownerErr
		}
		// Unlocked or absent targets cannot trigger team approval revocation.
		if !exists || ownerTeamID == nil || *ownerTeamID == uuid.Nil {
			return ErrGrantServiceApprovalNotFound
		}
		isMember, memErr := isActiveTeamMemberTx(ctx, tx, *ownerTeamID, actorSubjectID)
		if memErr != nil {
			return memErr
		}
		if !isMember {
			return ErrExecutionGrantForbidden
		}
		// Insert an explicit revoked approval audit row for the post-creation locked service or Capability App.
		if _, insErr := tx.Exec(ctx, `
			INSERT INTO fused_grant_service_approvals (
				grant_id, change_request_id, service_id, app_family_id, approving_team_id, scope_digest,
				status, decided_by_subject, decision_reason, decided_at
			) VALUES ($1, NULL, $2, $3, $4, $5, 'revoked', $6, $7, NOW())
		`, grant.ID, nullableUUIDPtr(serviceID), nullableUUIDPtr(appFamilyID), *ownerTeamID, grant.ScopeDigest, actorSubjectID, reason); insErr != nil {
			return fmt.Errorf("insert revoked grant approval audit row: %w", insErr)
		}
		return nil
	}
	if err != nil {
		return err
	}
	approvalRow := lockedRows[0]
	// Verify current ownership under FOR SHARE so a former owning team cannot revoke after transferring ownership.
	currentOwnerTeamID, exists, ownerErr := lockTargetOwnerTeamTx(ctx, tx, approvalRow.ServiceID, approvalRow.AppFamilyID)
	if ownerErr != nil {
		return ownerErr
	}
	if !exists || currentOwnerTeamID == nil || *currentOwnerTeamID == uuid.Nil {
		return ErrGrantServiceApprovalNotFound
	}
	// Enforce active membership on the live owning team for this locked resource.
	isMember, memErr := isActiveTeamMemberTx(ctx, tx, *currentOwnerTeamID, actorSubjectID)
	if memErr != nil {
		return memErr
	}
	if !isMember {
		return ErrExecutionGrantForbidden
	}
	if _, updErr := tx.Exec(ctx, `
		UPDATE fused_grant_service_approvals
		SET status = 'revoked',
		    approving_team_id = $4,
		    decided_by_subject = $2,
		    decision_reason = $3,
		    decided_at = NOW()
		WHERE id = $1
	`, approvalRow.ID, actorSubjectID, reason, *currentOwnerTeamID); updErr != nil {
		return fmt.Errorf("mark grant approval revoked: %w", updErr)
	}
	return nil
}

// revokeGrantApprovalsByTeamTx verifies active team membership and atomically revokes every live or post-creation locked
// service and Capability App approval row owned by teamID on this Grant.
func revokeGrantApprovalsByTeamTx(
	ctx context.Context,
	tx pgx.Tx,
	grant *ExecutionGrant,
	teamID, actorSubjectID uuid.UUID,
	reason string,
	resolveDeps func(ctx context.Context, lockedGrant ExecutionGrant) ([]uuid.UUID, []uuid.UUID, error),
) error {
	// Verify active team membership FIRST before probing Grant dependencies or approval rows.
	isMember, err := isActiveTeamMemberTx(ctx, tx, teamID, actorSubjectID)
	if err != nil {
		return err
	}
	if !isMember {
		return ErrExecutionGrantForbidden
	}

	existingRows, err := lockGrantApprovalRowsForDecisionTx(ctx, tx, grant.ID, nil, nil, nil, &teamID)
	// Missing existing rows are tolerated when post-creation ownership locks exist on resolved Grant dependencies.
	if err != nil && !errors.Is(err, ErrGrantServiceApprovalNotFound) {
		return err
	}

	coveredServices := make(map[uuid.UUID]struct{})
	coveredApps := make(map[uuid.UUID]struct{})
	revokedAny := false
	for _, row := range existingRows {
		// Re-verify current ownership under FOR SHARE so former owning teams cannot revoke transferred resources.
		currentOwnerTeamID, exists, ownerErr := lockTargetOwnerTeamTx(ctx, tx, row.ServiceID, row.AppFamilyID)
		if ownerErr != nil {
			return ownerErr
		}
		if !exists || currentOwnerTeamID == nil || *currentOwnerTeamID != teamID {
			continue
		}
		if _, updErr := tx.Exec(ctx, `
			UPDATE fused_grant_service_approvals
			SET status = 'revoked',
			    decided_by_subject = $2,
			    decision_reason = $3,
			    decided_at = NOW()
			WHERE id = $1
		`, row.ID, actorSubjectID, reason); updErr != nil {
			return fmt.Errorf("mark team grant approval revoked: %w", updErr)
		}
		if row.ServiceID != nil {
			coveredServices[*row.ServiceID] = struct{}{}
		}
		if row.AppFamilyID != nil {
			coveredApps[*row.AppFamilyID] = struct{}{}
		}
		revokedAny = true
	}

	// Also check post-creation locked dependencies currently owned by teamID when resolveDeps is available.
	if resolveDeps != nil {
		svcIDs, appIDs, depErr := resolveDeps(ctx, *grant)
		if depErr != nil {
			return depErr
		}
		for _, svcID := range svcIDs {
			if _, seen := coveredServices[svcID]; seen || svcID == uuid.Nil {
				continue
			}
			idCopy := svcID
			ownerTeamID, exists, ownerErr := lockTargetOwnerTeamTx(ctx, tx, &idCopy, nil)
			if ownerErr != nil {
				return ownerErr
			}
			if !exists || ownerTeamID == nil || *ownerTeamID != teamID {
				continue
			}
			if _, insErr := tx.Exec(ctx, `
				INSERT INTO fused_grant_service_approvals (
					grant_id, change_request_id, service_id, app_family_id, approving_team_id, scope_digest,
					status, decided_by_subject, decision_reason, decided_at
				) VALUES ($1, NULL, $2, NULL, $3, $4, 'revoked', $5, $6, NOW())
				ON CONFLICT (grant_id, service_id) WHERE change_request_id IS NULL AND service_id IS NOT NULL
				DO UPDATE SET status = 'revoked', approving_team_id = EXCLUDED.approving_team_id, decided_by_subject = EXCLUDED.decided_by_subject, decision_reason = EXCLUDED.decision_reason, decided_at = NOW()
			`, grant.ID, svcID, teamID, grant.ScopeDigest, actorSubjectID, reason); insErr != nil {
				return fmt.Errorf("upsert revoked service approval for team: %w", insErr)
			}
			revokedAny = true
		}
		for _, appID := range appIDs {
			if _, seen := coveredApps[appID]; seen || appID == uuid.Nil {
				continue
			}
			idCopy := appID
			ownerTeamID, exists, ownerErr := lockTargetOwnerTeamTx(ctx, tx, nil, &idCopy)
			if ownerErr != nil {
				return ownerErr
			}
			if !exists || ownerTeamID == nil || *ownerTeamID != teamID {
				continue
			}
			if _, insErr := tx.Exec(ctx, `
				INSERT INTO fused_grant_service_approvals (
					grant_id, change_request_id, service_id, app_family_id, approving_team_id, scope_digest,
					status, decided_by_subject, decision_reason, decided_at
				) VALUES ($1, NULL, NULL, $2, $3, $4, 'revoked', $5, $6, NOW())
				ON CONFLICT (grant_id, app_family_id) WHERE change_request_id IS NULL AND app_family_id IS NOT NULL
				DO UPDATE SET status = 'revoked', approving_team_id = EXCLUDED.approving_team_id, decided_by_subject = EXCLUDED.decided_by_subject, decision_reason = EXCLUDED.decision_reason, decided_at = NOW()
			`, grant.ID, appID, teamID, grant.ScopeDigest, actorSubjectID, reason); insErr != nil {
				return fmt.Errorf("upsert revoked app approval for team: %w", insErr)
			}
			revokedAny = true
		}
	}

	// Teams owning zero locked services or Capability Apps referenced by this Grant fail closed with 404.
	if !revokedAny {
		return ErrGrantServiceApprovalNotFound
	}
	return nil
}

// containsTargetUUID reports whether target is non-nil and appears inside candidates.
func containsTargetUUID(target *uuid.UUID, candidates []uuid.UUID) bool {
	// Absent selectors never match any candidate list.
	if target == nil || *target == uuid.Nil {
		return false
	}
	for _, candidate := range candidates {
		if candidate == *target {
			return true
		}
	}
	return false
}

// countNonApprovedGrantServicesTx counts rows for the target Grant or change request that have not yet approved expectedDigest.
func countNonApprovedGrantServicesTx(ctx context.Context, tx pgx.Tx, grantID uuid.UUID, changeReqID *uuid.UUID, expectedDigest string) (int, error) {
	var count int
	var err error
	if changeReqID == nil {
		err = tx.QueryRow(ctx, `
			SELECT COUNT(*)
			FROM fused_grant_service_approvals
			WHERE grant_id = $1
			  AND change_request_id IS NULL
			  AND (status <> 'approved' OR scope_digest <> $2)
		`, grantID, expectedDigest).Scan(&count)
	} else {
		err = tx.QueryRow(ctx, `
			SELECT COUNT(*)
			FROM fused_grant_service_approvals
			WHERE grant_id = $1
			  AND change_request_id = $2
			  AND (status <> 'approved' OR scope_digest <> $3)
		`, grantID, *changeReqID, expectedDigest).Scan(&count)
	}
	if err != nil {
		return 0, fmt.Errorf("count non-approved grant services: %w", err)
	}
	return count, nil
}

// verifyGrantOwnerDriftTx locks all referenced workspace services and Capability App families FOR SHARE inside tx
// and verifies that no resource was removed, archived, newly locked, or transferred to another team since approval.
func verifyGrantOwnerDriftTx(
	ctx context.Context,
	tx pgx.Tx,
	grantID uuid.UUID,
	changeReqID *uuid.UUID,
	expectedDigest string,
	resolvedServiceIDs []uuid.UUID,
	resolvedAppFamilyIDs []uuid.UUID,
) error {
	// Load all approved service and app gates recorded for this exact Grant/change-request and scope_digest.
	var rows pgx.Rows
	var err error
	if changeReqID == nil {
		rows, err = tx.Query(ctx, `
			SELECT service_id, app_family_id, approving_team_id
			FROM fused_grant_service_approvals
			WHERE grant_id = $1
			  AND change_request_id IS NULL
			  AND scope_digest = $2
			  AND status = 'approved'
		`, grantID, expectedDigest)
	} else {
		rows, err = tx.Query(ctx, `
			SELECT service_id, app_family_id, approving_team_id
			FROM fused_grant_service_approvals
			WHERE grant_id = $1
			  AND change_request_id = $2
			  AND scope_digest = $3
			  AND status = 'approved'
		`, grantID, *changeReqID, expectedDigest)
	}
	if err != nil {
		return fmt.Errorf("load approved grant gates for drift check: %w", err)
	}
	approvedTeamByService := make(map[uuid.UUID]uuid.UUID)
	approvedTeamByApp := make(map[uuid.UUID]uuid.UUID)
	for rows.Next() {
		var svcID, appID *uuid.UUID
		var teamID uuid.UUID
		if scanErr := rows.Scan(&svcID, &appID, &teamID); scanErr != nil {
			rows.Close()
			return fmt.Errorf("scan approved grant gate: %w", scanErr)
		}
		// Partition service gates from Capability App gates for independent FOR SHARE checks.
		if svcID != nil && *svcID != uuid.Nil {
			approvedTeamByService[*svcID] = teamID
		} else if appID != nil && *appID != uuid.Nil {
			approvedTeamByApp[*appID] = teamID
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate approved grant gates: %w", err)
	}

	// Verify workspace service existence and live owner_team_id parity under FOR SHARE.
	if err := verifyServiceOwnerDriftSetTx(ctx, tx, resolvedServiceIDs, approvedTeamByService); err != nil {
		return err
	}
	// Verify active Capability App family existence and live owner_team_id parity under FOR SHARE.
	if err := verifyAppOwnerDriftSetTx(ctx, tx, resolvedAppFamilyIDs, approvedTeamByApp); err != nil {
		return err
	}
	return nil
}

// verifyServiceOwnerDriftSetTx locks referenced workspace services FOR SHARE and rejects removal or team-owner drift.
func verifyServiceOwnerDriftSetTx(
	ctx context.Context,
	tx pgx.Tx,
	resolvedServiceIDs []uuid.UUID,
	approvedTeamByService map[uuid.UUID]uuid.UUID,
) error {
	allSet := make(map[uuid.UUID]struct{}, len(resolvedServiceIDs)+len(approvedTeamByService))
	for _, svcID := range resolvedServiceIDs {
		if svcID != uuid.Nil {
			allSet[svcID] = struct{}{}
		}
	}
	for svcID := range approvedTeamByService {
		allSet[svcID] = struct{}{}
	}
	// Skip database query when no workspace service dependencies or approvals exist.
	if len(allSet) == 0 {
		return nil
	}
	allIDs := make([]uuid.UUID, 0, len(allSet))
	for svcID := range allSet {
		allIDs = append(allIDs, svcID)
	}

	svcRows, err := tx.Query(ctx, `
		SELECT service_id, owner_team_id
		FROM fused_workspace_services
		WHERE service_id = ANY($1)
		FOR SHARE
	`, allIDs)
	if err != nil {
		return fmt.Errorf("lock workspace services for owner drift verification: %w", err)
	}
	liveOwnerByService := make(map[uuid.UUID]*uuid.UUID, len(allIDs))
	for svcRows.Next() {
		var svcID uuid.UUID
		var ownerTeamID *uuid.UUID
		if scanErr := svcRows.Scan(&svcID, &ownerTeamID); scanErr != nil {
			svcRows.Close()
			return fmt.Errorf("scan workspace service owner for drift verification: %w", scanErr)
		}
		liveOwnerByService[svcID] = ownerTeamID
	}
	svcRows.Close()
	if err := svcRows.Err(); err != nil {
		return fmt.Errorf("iterate workspace service owners for drift verification: %w", err)
	}

	for _, svcID := range resolvedServiceIDs {
		if svcID == uuid.Nil {
			continue
		}
		ownerTeamID, exists := liveOwnerByService[svcID]
		// Reject promotion if a resolved service was removed from the workspace.
		if !exists {
			return fmt.Errorf("%w: referenced workspace service no longer exists", ErrExecutionGrantConflict)
		}
		// Reject promotion if a service was newly locked or transferred to a team that did not approve this scope_digest.
		if ownerTeamID != nil && *ownerTeamID != uuid.Nil {
			approvedTeamID, approved := approvedTeamByService[svcID]
			if !approved || approvedTeamID != *ownerTeamID {
				return fmt.Errorf("%w: workspace service ownership changed since approval was requested", ErrExecutionGrantConflict)
			}
		}
	}
	for svcID, approvedTeamID := range approvedTeamByService {
		ownerTeamID, exists := liveOwnerByService[svcID]
		// Every approved service gate must still match the service's live owner_team_id.
		if !exists || ownerTeamID == nil || *ownerTeamID != approvedTeamID {
			return fmt.Errorf("%w: workspace service ownership changed since approval was recorded", ErrExecutionGrantConflict)
		}
	}
	return nil
}

// verifyAppOwnerDriftSetTx locks referenced active Capability App families FOR SHARE and rejects archival or team-owner drift.
func verifyAppOwnerDriftSetTx(
	ctx context.Context,
	tx pgx.Tx,
	resolvedAppFamilyIDs []uuid.UUID,
	approvedTeamByApp map[uuid.UUID]uuid.UUID,
) error {
	allSet := make(map[uuid.UUID]struct{}, len(resolvedAppFamilyIDs)+len(approvedTeamByApp))
	for _, appID := range resolvedAppFamilyIDs {
		if appID != uuid.Nil {
			allSet[appID] = struct{}{}
		}
	}
	for appID := range approvedTeamByApp {
		allSet[appID] = struct{}{}
	}
	// Skip database query when no Capability App dependencies or approvals exist.
	if len(allSet) == 0 {
		return nil
	}
	allIDs := make([]uuid.UUID, 0, len(allSet))
	for appID := range allSet {
		allIDs = append(allIDs, appID)
	}

	appRows, err := tx.Query(ctx, `
		SELECT app_family_id, owner_team_id
		FROM fused_app_families
		WHERE app_family_id = ANY($1)
		  AND kind = 'unified_app'
		  AND archived_at IS NULL
		FOR SHARE
	`, allIDs)
	if err != nil {
		return fmt.Errorf("lock capability app families for owner drift verification: %w", err)
	}
	liveOwnerByApp := make(map[uuid.UUID]*uuid.UUID, len(allIDs))
	for appRows.Next() {
		var appID uuid.UUID
		var ownerTeamID *uuid.UUID
		if scanErr := appRows.Scan(&appID, &ownerTeamID); scanErr != nil {
			appRows.Close()
			return fmt.Errorf("scan capability app owner for drift verification: %w", scanErr)
		}
		liveOwnerByApp[appID] = ownerTeamID
	}
	appRows.Close()
	if err := appRows.Err(); err != nil {
		return fmt.Errorf("iterate capability app owners for drift verification: %w", err)
	}

	for _, appID := range resolvedAppFamilyIDs {
		if appID == uuid.Nil {
			continue
		}
		ownerTeamID, exists := liveOwnerByApp[appID]
		// Reject promotion if a referenced Capability App family was archived or deleted.
		if !exists {
			return fmt.Errorf("%w: referenced capability app no longer exists", ErrExecutionGrantConflict)
		}
		// Reject promotion if a team-owned Capability App was transferred or newly gated without approval from its live team.
		if ownerTeamID != nil && *ownerTeamID != uuid.Nil {
			approvedTeamID, approved := approvedTeamByApp[appID]
			if !approved || approvedTeamID != *ownerTeamID {
				return fmt.Errorf("%w: capability app ownership changed since approval was requested", ErrExecutionGrantConflict)
			}
		}
	}
	for appID, approvedTeamID := range approvedTeamByApp {
		ownerTeamID, exists := liveOwnerByApp[appID]
		// Every approved Capability App gate must still match the live app family's owner_team_id.
		if !exists || ownerTeamID == nil || *ownerTeamID != approvedTeamID {
			return fmt.Errorf("%w: capability app ownership changed since approval was recorded", ErrExecutionGrantConflict)
		}
	}
	return nil
}

// promoteGrantChangeRequestTx atomically applies proposed_spec (including any staged OIDC binding updates), increments grant_rev,
// verifies zero service and Capability App ownership drift under FOR SHARE, promotes live approvals, and marks the change applied.
func promoteGrantChangeRequestTx(
	ctx context.Context,
	tx pgx.Tx,
	grant *ExecutionGrant,
	cr *GrantChangeRequest,
	resolveDeps func(ctx context.Context, allowedOps, allowedEvents []string, versionPins map[string]string) ([]uuid.UUID, []uuid.UUID, error),
) (*ExecutionGrant, error) {
	// Guard against stale change requests whose Grant revision already advanced underneath them.
	if cr.BaseGrantRev != grant.GrantRev {
		return nil, fmt.Errorf("%w: grant revision changed since change request was staged", ErrExecutionGrantConflict)
	}
	var spec ProposedGrantSpec
	if err := json.Unmarshal(cr.ProposedSpec, &spec); err != nil {
		return nil, fmt.Errorf("decode staged proposed_spec: %w", err)
	}
	if err := validateProposedGrantSpec(spec); err != nil {
		return nil, err
	}
	var resolvedServiceIDs, resolvedAppFamilyIDs []uuid.UUID
	// Re-resolve direct and transitive service and Capability App dependencies of proposed_spec to catch newly locked or transferred resources.
	if resolveDeps != nil {
		var depErr error
		resolvedServiceIDs, resolvedAppFamilyIDs, depErr = resolveDeps(ctx, spec.AllowedOperations, spec.AllowedEvents, spec.VersionPins)
		if depErr != nil {
			return nil, fmt.Errorf("%w: failed to verify staged grant dependencies: %v", ErrExecutionGrantConflict, depErr)
		}
	}
	// Lock all referenced services and Capability Apps FOR SHARE and fail closed if any owner drifted before promotion.
	if err := verifyGrantOwnerDriftTx(ctx, tx, grant.ID, &cr.ID, cr.ProposedScopeDigest, resolvedServiceIDs, resolvedAppFamilyIDs); err != nil {
		return nil, err
	}
	// Re-verify all referenced buckets still exist at promotion time.
	if err := verifyBucketsExistTx(ctx, tx, collectBoundBucketIDs(spec.DefaultBucketID, spec.ServiceBuckets, spec.WebhookBuckets)); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrExecutionGrantInvalid, err)
	}
	nextOwnerTeamID := grant.OwnerTeamID
	// Lock active owning team FOR UPDATE when a declarative change request updates owner_team_id.
	if spec.UpdateOwnerTeam {
		if spec.OwnerTeamID != nil && *spec.OwnerTeamID != uuid.Nil {
			if err := ensureActiveTeamLockedTx(ctx, tx, *spec.OwnerTeamID); err != nil {
				return nil, err
			}
			copied := *spec.OwnerTeamID
			nextOwnerTeamID = &copied
		} else {
			nextOwnerTeamID = nil
		}
	}
	serviceBucketsJSON, webhookBucketsJSON, versionPinsJSON, err := marshalTokenJSONFields(spec.ServiceBuckets, spec.WebhookBuckets, spec.VersionPins)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrExecutionGrantInvalid, err)
	}

	row := tx.QueryRow(ctx, `
		UPDATE fused_execution_grants
		SET owner_team_id = $2,
		    default_bucket_id = $3,
		    service_buckets = $4,
		    webhook_buckets = $5,
		    allowed_operations = $6,
		    version_pins = $7,
		    allowed_events = $8,
		    allowed_transports = $9,
		    binding_mode = $10,
		    actor_mode = $11,
		    default_ttl_sec = $12,
		    max_ttl_sec = $13,
		    cap_ttl_to_subject_exp = $14,
		    allow_static_tokens = $15,
		    allow_developer_mint = $16,
		    can_delegate = $17,
		    max_child_ttl_sec = $18,
		    rate_limit_rpm = $19,
		    concurrency_limit = $20,
		    approval_status = 'approved',
		    scope_digest = $21,
		    grant_rev = grant_rev + 1,
		    updated_at = NOW()
		WHERE id = $1
		RETURNING `+executionGrantColumnsSQL,
		grant.ID,
		nullableUUIDPtr(nextOwnerTeamID),
		nullableUUIDPtr(spec.DefaultBucketID), serviceBucketsJSON, webhookBucketsJSON,
		nonNilStrings(spec.AllowedOperations), versionPinsJSON, nonNilStrings(spec.AllowedEvents), nonNilStrings(spec.AllowedTransports),
		string(spec.BindingMode), string(spec.ActorMode),
		spec.DefaultTTLSec, spec.MaxTTLSec, spec.CapTTLToSubjectExp,
		spec.AllowStaticTokens, spec.AllowDeveloperMint, spec.CanDelegate,
		spec.MaxChildTTLSec, spec.RateLimitRPM, spec.ConcurrencyLimit,
		cr.ProposedScopeDigest,
	)
	promoted, err := scanExecutionGrant(row)
	if err != nil {
		return nil, mapExecutionGrantPGError(err)
	}

	// Apply fixed binding updates if staged in the change request, validating every connection against its exact service bucket.
	if spec.ReplaceFixed || spec.BindingMode == ExecutionTokenBindingDynamic {
		if err := replaceGrantFixedBindingsTx(ctx, tx, promoted.ID, promoted.DefaultBucketID, promoted.ServiceBuckets, spec.FixedBindings); err != nil {
			return nil, err
		}
	}
	// Apply full declarative OIDC trust-binding reconciliation when staged via /grant-config/apply.
	if spec.ReplaceOIDCBindings {
		if err := replaceGrantOIDCBindingsTx(ctx, tx, promoted.ID, spec.OIDCBindings); err != nil {
			return nil, err
		}
	} else if spec.AddOIDCBinding != nil {
		// Apply incremental OIDC trust binding addition atomically when staged via POST /oidc-bindings.
		if _, err := insertGrantOIDCBindingTx(ctx, tx, promoted.ID, *spec.AddOIDCBinding); err != nil {
			return nil, err
		}
	}

	// Prune live approval rows whose service or Capability App is no longer present in the promoted change request.
	if _, err := tx.Exec(ctx, `
		DELETE FROM fused_grant_service_approvals
		WHERE grant_id = $1
		  AND change_request_id IS NULL
		  AND (
		      (service_id IS NOT NULL AND service_id NOT IN (
		          SELECT service_id FROM fused_grant_service_approvals WHERE change_request_id = $2 AND service_id IS NOT NULL
		      ))
		      OR (app_family_id IS NOT NULL AND app_family_id NOT IN (
		          SELECT app_family_id FROM fused_grant_service_approvals WHERE change_request_id = $2 AND app_family_id IS NOT NULL
		      ))
		  )
	`, promoted.ID, cr.ID); err != nil {
		return nil, fmt.Errorf("prune superseded live grant approvals: %w", err)
	}
	// Promote staged workspace service approval rows into live Grant approvals.
	if _, err := tx.Exec(ctx, `
		INSERT INTO fused_grant_service_approvals (
			grant_id, change_request_id, service_id, app_family_id, approving_team_id, scope_digest,
			status, decided_by_subject, decision_reason, decided_at
		)
		SELECT grant_id, NULL, service_id, NULL, approving_team_id, scope_digest,
		       status, decided_by_subject, decision_reason, decided_at
		FROM fused_grant_service_approvals
		WHERE change_request_id = $1 AND service_id IS NOT NULL
		ON CONFLICT (grant_id, service_id) WHERE change_request_id IS NULL AND service_id IS NOT NULL
		DO UPDATE SET
			approving_team_id = EXCLUDED.approving_team_id,
			scope_digest = EXCLUDED.scope_digest,
			status = EXCLUDED.status,
			decided_by_subject = EXCLUDED.decided_by_subject,
			decision_reason = EXCLUDED.decision_reason,
			decided_at = EXCLUDED.decided_at
	`, cr.ID); err != nil {
		return nil, fmt.Errorf("promote staged service approvals to live grant: %w", err)
	}
	// Promote staged Capability App family approval rows into live Grant approvals.
	if _, err := tx.Exec(ctx, `
		INSERT INTO fused_grant_service_approvals (
			grant_id, change_request_id, service_id, app_family_id, approving_team_id, scope_digest,
			status, decided_by_subject, decision_reason, decided_at
		)
		SELECT grant_id, NULL, NULL, app_family_id, approving_team_id, scope_digest,
		       status, decided_by_subject, decision_reason, decided_at
		FROM fused_grant_service_approvals
		WHERE change_request_id = $1 AND app_family_id IS NOT NULL
		ON CONFLICT (grant_id, app_family_id) WHERE change_request_id IS NULL AND app_family_id IS NOT NULL
		DO UPDATE SET
			approving_team_id = EXCLUDED.approving_team_id,
			scope_digest = EXCLUDED.scope_digest,
			status = EXCLUDED.status,
			decided_by_subject = EXCLUDED.decided_by_subject,
			decision_reason = EXCLUDED.decision_reason,
			decided_at = EXCLUDED.decided_at
	`, cr.ID); err != nil {
		return nil, fmt.Errorf("promote staged capability app approvals to live grant: %w", err)
	}

	// Mark the staged change request as applied cleanly.
	if _, err := tx.Exec(ctx, `
		UPDATE fused_grant_change_requests
		SET status = 'applied', resolved_at = NOW()
		WHERE id = $1
	`, cr.ID); err != nil {
		return nil, fmt.Errorf("mark grant change request applied: %w", err)
	}
	return promoted, nil
}

// validateExecutionGrantForCreate enforces core schema and security invariants before inserting a Grant.
func validateExecutionGrantForCreate(g ExecutionGrant, fixedBindings []GrantFixedBinding) error {
	// Every Execution Grant needs a non-empty unique name.
	if strings.TrimSpace(g.Name) == "" {
		return fmt.Errorf("%w: grant name is required", ErrExecutionGrantInvalid)
	}
	if !g.ApprovalStatus.Valid() {
		return fmt.Errorf("%w: invalid approval_status", ErrExecutionGrantInvalid)
	}
	if !isValidScopeDigestHex(g.ScopeDigest) {
		return fmt.Errorf("%w: invalid scope_digest", ErrExecutionGrantInvalid)
	}
	return validateProposedGrantSpec(ProposedGrantSpec{
		DefaultBucketID:    g.DefaultBucketID,
		ServiceBuckets:     g.ServiceBuckets,
		WebhookBuckets:     g.WebhookBuckets,
		AllowedOperations:  g.AllowedOperations,
		VersionPins:        g.VersionPins,
		AllowedEvents:      g.AllowedEvents,
		AllowedTransports:  g.AllowedTransports,
		BindingMode:        g.BindingMode,
		ActorMode:          g.ActorMode,
		DefaultTTLSec:      g.DefaultTTLSec,
		MaxTTLSec:          g.MaxTTLSec,
		CapTTLToSubjectExp: g.CapTTLToSubjectExp,
		AllowStaticTokens:  g.AllowStaticTokens,
		AllowDeveloperMint: g.AllowDeveloperMint,
		CanDelegate:        g.CanDelegate,
		MaxChildTTLSec:     g.MaxChildTTLSec,
		RateLimitRPM:       g.RateLimitRPM,
		ConcurrencyLimit:   g.ConcurrencyLimit,
		FixedBindings:      fixedBindings,
	})
}

// validateProposedGrantSpec enforces capability, transport, mode, actor/static mutual exclusion, TTL, and quota bounds.
func validateProposedGrantSpec(spec ProposedGrantSpec) error {
	// Reject dead Grants declaring zero operations and zero events.
	if len(spec.AllowedOperations) == 0 && len(spec.AllowedEvents) == 0 {
		return fmt.Errorf("%w: at least one allowed operation or event is required", ErrExecutionGrantInvalid)
	}
	if len(spec.AllowedTransports) == 0 {
		return fmt.Errorf("%w: at least one allowed transport is required", ErrExecutionGrantInvalid)
	}
	if !spec.BindingMode.Valid() {
		return fmt.Errorf("%w: invalid binding_mode", ErrExecutionGrantInvalid)
	}
	if !spec.ActorMode.Valid() {
		return fmt.Errorf("%w: invalid actor_mode", ErrExecutionGrantInvalid)
	}
	// Static tokens cannot carry a verified end-user actor_token, so actor_mode='required' must forbid allow_static_tokens.
	if spec.ActorMode == ExecutionGrantActorRequired && spec.AllowStaticTokens {
		return fmt.Errorf("%w: actor_mode=required cannot be combined with allow_static_tokens", ErrExecutionGrantInvalid)
	}
	// Enforce schema TTL bounds (60s..3600s and default <= max and max_child <= max).
	if spec.DefaultTTLSec < 60 || spec.DefaultTTLSec > 3600 || spec.MaxTTLSec < 60 || spec.MaxTTLSec > 3600 || spec.DefaultTTLSec > spec.MaxTTLSec {
		return fmt.Errorf("%w: default_ttl_sec and max_ttl_sec must be within [60, 3600] with default_ttl_sec <= max_ttl_sec", ErrExecutionGrantInvalid)
	}
	if err := validateOptionalPositiveLimits(spec.MaxChildTTLSec, spec.RateLimitRPM, spec.ConcurrencyLimit); err != nil {
		return fmt.Errorf("%w: %v", ErrExecutionGrantInvalid, err)
	}
	if spec.MaxChildTTLSec != nil && *spec.MaxChildTTLSec > spec.MaxTTLSec {
		return fmt.Errorf("%w: max_child_ttl_sec cannot exceed max_ttl_sec", ErrExecutionGrantInvalid)
	}
	// Dynamic mode cannot carry fixed bindings; fixed mode requires bindings when explicitly replacing them.
	if spec.BindingMode == ExecutionTokenBindingDynamic && len(spec.FixedBindings) > 0 {
		return fmt.Errorf("%w: dynamic binding_mode cannot include fixed bindings", ErrExecutionGrantInvalid)
	}
	return nil
}

// isValidScopeDigestHex checks that digest is a lowercase 64-char SHA-256 hex string matching the SQL CHECK constraint.
func isValidScopeDigestHex(digest string) bool {
	// Require exact 64 hex bytes matching ^[0-9a-f]{64}$.
	if len(digest) != 64 {
		return false
	}
	for i := 0; i < 64; i++ {
		c := digest[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// mapExecutionGrantPGError translates PostgreSQL unique, FK, and CHECK violations into ExecutionGrant domain sentinels.
func mapExecutionGrantPGError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505":
			if pgErr.ConstraintName == "uq_fused_grant_change_requests_one_pending" {
				return ErrGrantChangeRequestConflict
			}
			return ErrExecutionGrantConflict
		case "23503":
			// Foreign key RESTRICT on delete indicates static tokens or triggers still reference this Grant.
			if strings.Contains(pgErr.ConstraintName, "grant_id") {
				return ErrExecutionGrantInUse
			}
			return fmt.Errorf("%w: referenced entity does not exist", ErrExecutionGrantInvalid)
		case "23514":
			return fmt.Errorf("%w: %s", ErrExecutionGrantInvalid, pgErr.ConstraintName)
		}
	}
	return err
}

// mapGrantOIDCBindingPGError translates PostgreSQL errors from fused_grant_oidc_bindings inserts into domain sentinels.
func mapGrantOIDCBindingPGError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505":
			return ErrGrantOIDCBindingConflict
		case "23503", "23514":
			return fmt.Errorf("%w: invalid OIDC trust binding", ErrExecutionGrantInvalid)
		}
	}
	return err
}
