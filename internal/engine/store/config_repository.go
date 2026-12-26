package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/shared/canonical"
	"github.com/Usefused/engine/internal/shared/capability"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/secretref"
	"github.com/Usefused/engine/internal/shared/signaturepolicy"
	"github.com/Usefused/engine/internal/shared/webhooklifecycle"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

type ConfigType string

const (
	ConfigTypeWorkspace  ConfigType = "workspace"
	ConfigTypeSDK        ConfigType = "sdk"
	ConfigTypeMCP        ConfigType = "mcp"
	ConfigTypeUnifiedApp ConfigType = "unified_app"
	ConfigTypeWebhook    ConfigType = "webhook"
)

type ConfigPlanStatus string

const (
	ConfigPlanStatusPending    ConfigPlanStatus = "pending"
	ConfigPlanStatusApplied    ConfigPlanStatus = "applied"
	ConfigPlanStatusSuperseded ConfigPlanStatus = "superseded"
)

type WorkspaceNotificationStatus string

const (
	WorkspaceNotificationStatusPending      WorkspaceNotificationStatus = "pending"
	WorkspaceNotificationStatusAcknowledged WorkspaceNotificationStatus = "acknowledged"
	WorkspaceNotificationStatusDismissed    WorkspaceNotificationStatus = "dismissed"
)

type WorkspaceNotificationSeverity string

const (
	WorkspaceNotificationSeverityBreaking WorkspaceNotificationSeverity = "breaking"
	// WorkspaceNotificationSeverityNonBreaking reuses models.DriftChange's
	// own two-value vocabulary ("breaking" | "non-breaking") rather than a
	// graduated scale -- every diff shape in this system already speaks that
	// vocabulary. Added for changelog-derived notifications, which (unlike
	// the two existing types below) can genuinely be non-breaking (e.g. a new
	// version, or a deprecation warning).
	WorkspaceNotificationSeverityNonBreaking WorkspaceNotificationSeverity = "non-breaking"
)

type WorkspaceNotificationType string

const (
	WorkspaceNotificationTypeServiceRemoved WorkspaceNotificationType = "workspace_service_removed"
	WorkspaceNotificationTypeVersionRemoved WorkspaceNotificationType = "workspace_version_removed"

	// The registry_* types below are changelog-derived notifications --
	// deliberately distinct from the two workspace_* types above, which
	// only fire when the user runs apply and explicitly force_removes a
	// service/version their own config still references (a decision-audit
	// record). registry_* notifications are proactive discoveries from the
	// Registry changelog feed, surfaced before the user ever syncs; the
	// prefix keeps the two mechanisms visually and semantically separable.
	// in the notification list.
	WorkspaceNotificationTypeRegistryVersionAdded             WorkspaceNotificationType = "registry_version_added"
	WorkspaceNotificationTypeRegistryVersionChanged           WorkspaceNotificationType = "registry_version_changed"
	WorkspaceNotificationTypeRegistryVersionDeprecated        WorkspaceNotificationType = "registry_version_deprecated"
	WorkspaceNotificationTypeRegistryVersionRemoved           WorkspaceNotificationType = "registry_version_removed"
	WorkspaceNotificationTypeRegistryExecutionPolicyChanged   WorkspaceNotificationType = "registry_execution_policy_changed"
	WorkspaceNotificationTypeRegistryConnectionProfileChanged WorkspaceNotificationType = "registry_connection_profile_changed"
)

var (
	ErrConfigKeyRequired           = errors.New("config key is required")
	ErrConfigHashRequired          = errors.New("source hash is required")
	ErrConfigTypeInvalid           = errors.New("config type must be workspace, sdk, mcp, execution, or webhook")
	ErrConfigJSONInvalid           = errors.New("config JSON payload is invalid")
	ErrConfigJSONObjectRequired    = errors.New("config JSON payload must be an object")
	ErrConfigJSONArrayRequired     = errors.New("config JSON payload must be an array")
	ErrRequiredPermissions         = errors.New("required permissions must contain at least one valid permission scope")
	ErrAppOwnerRequired            = errors.New("owner is required for app plans")
	ErrAppOwnerUnexpected          = errors.New("owner is not valid for workspace plans")
	ErrConfigPlanNotFound          = errors.New("config plan not found")
	ErrConfigStateIdentityMismatch = errors.New("config type and owner are immutable")
	ErrConfigOwnerInactive         = errors.New("config owner is not active")
	ErrConfigPlanRevisionMismatch  = errors.New("config plan revision changed")
	ErrConfigPlanApplyInProgress   = errors.New("config plan apply is in progress")
	// ErrWorkspaceNotificationStatusInvalid guards
	// UpdateWorkspaceNotificationStatus's only two valid targets -- 'pending'
	// is set exclusively at creation (CreateWorkspaceNotification), never a
	// transition target.
	ErrWorkspaceNotificationStatusInvalid = errors.New("workspace notification status must be acknowledged or dismissed")
	ErrWorkspaceNotificationNotFound      = errors.New("workspace notification not found")
	// ErrWorkspaceNotificationImmutable means the row exists but is already
	// 'dismissed' -- Phase 4 (plans/plan-service-changelog.md) has no
	// "undismiss" path, dismissed is a terminal state.
	ErrWorkspaceNotificationImmutable = errors.New("workspace notification is dismissed and cannot be changed")
	// ErrOperationGrantDenied indicates live apply-time operation grant verification denied one or more entries.
	ErrOperationGrantDenied = errors.New("operation grant denied")
	// ErrOperationGrantRevisionMismatch indicates authorization state changed between plan and apply.
	ErrOperationGrantRevisionMismatch = errors.New("operation grant authorization revision changed")
)

// OperationGrantDeniedError carries the exact per-entry denials produced inside an apply transaction.
type OperationGrantDeniedError struct {
	Missing []MissingOperationGrant
}

// Error formats a concise summary while leaving full per-entry details on Missing.
func (e *OperationGrantDeniedError) Error() string {
	return fmt.Sprintf("%s: %d missing operation grant(s)", ErrOperationGrantDenied.Error(), len(e.Missing))
}

// Unwrap lets callers match with errors.Is(err, ErrOperationGrantDenied).
func (e *OperationGrantDeniedError) Unwrap() error {
	return ErrOperationGrantDenied
}

// OperationGrantApplyInput enables atomic apply-time re-checking, revision enforcement,
// approval sealing, and entry-grant audit persistence inside ApplyAppConfigPlan.
type OperationGrantApplyInput struct {
	ActorSubjectID   uuid.UUID
	Requirements     []OperationGrantRequirement
	ManifestDigest   string
	ApprovalRevision int64
	// SealApproval builds the canonical approval record and digest from the live
	// transaction check result so sealed metadata matches persisted audit rows.
	SealApproval func(result *OperationGrantCheckResult, ownerTeamID, ownerSubjectID *uuid.UUID) (json.RawMessage, string, error)
}

// ConfigPlanApplyInProgressError preserves the database-owned lease expiry so
// control clients can make a bounded retry decision instead of treating a 409
// as a permanent lock.
type ConfigPlanApplyInProgressError struct {
	ExpiresAt time.Time
}

// Error returns the stable apply-in-progress sentinel message.
func (e *ConfigPlanApplyInProgressError) Error() string {
	return ErrConfigPlanApplyInProgress.Error()
}

// Is makes the timed error compatible with ErrConfigPlanApplyInProgress checks.
func (e *ConfigPlanApplyInProgressError) Is(target error) bool {
	return target == ErrConfigPlanApplyInProgress
}

type ConfigState struct {
	ID               uuid.UUID       `json:"id"`
	ConfigKey        string          `json:"config_key"`
	ConfigType       ConfigType      `json:"config_type"`
	OwnerSubjectID   *uuid.UUID      `json:"owner_subject_id,omitempty"`
	OwnerTeamID      *uuid.UUID      `json:"owner_team_id,omitempty"`
	SourceHash       string          `json:"source_hash"`
	Generation       int             `json:"generation"`
	DesiredState     json.RawMessage `json:"desired_state"`
	ManagedResources json.RawMessage `json:"managed_resources"`
	LatestResourceID *uuid.UUID      `json:"latest_resource_id,omitempty"`
	UpdatedBy        uuid.UUID       `json:"updated_by"`
	CreatedAt        time.Time       `json:"created_at"`
	UpdatedAt        time.Time       `json:"updated_at"`
}

type ConfigPlan struct {
	ID                    uuid.UUID                `json:"id"`
	ConfigKey             string                   `json:"config_key"`
	ConfigType            ConfigType               `json:"config_type"`
	OwnerSubjectID        *uuid.UUID               `json:"owner_subject_id,omitempty"`
	OwnerTeamID           *uuid.UUID               `json:"owner_team_id,omitempty"`
	SourceHash            string                   `json:"source_hash"`
	BaseGeneration        int                      `json:"base_generation"`
	ApplyGeneration       *int                     `json:"apply_generation,omitempty"`
	WorkspaceApplyVersion int                      `json:"workspace_apply_version,omitempty"`
	ApplyResults          []WorkspaceApplyProgress `json:"apply_results,omitempty"`
	Status                ConfigPlanStatus         `json:"status"`
	Actions               json.RawMessage          `json:"actions"`
	DesiredState          json.RawMessage          `json:"desired_state"`
	ResolvedPayload       json.RawMessage          `json:"resolved_payload"`
	Blockers              json.RawMessage          `json:"blockers"`
	Warnings              json.RawMessage          `json:"warnings"`
	RequiredPermissions   json.RawMessage          `json:"required_permissions"`
	Revision              int                      `json:"revision"`
	CreatedBy             uuid.UUID                `json:"created_by"`
	CreatedAt             time.Time                `json:"created_at"`
	AppliedAt             *time.Time               `json:"applied_at,omitempty"`
	SupersededAt          *time.Time               `json:"superseded_at,omitempty"`
}

type WorkspaceNotification struct {
	ID        uuid.UUID                     `json:"id"`
	Type      WorkspaceNotificationType     `json:"type"`
	Severity  WorkspaceNotificationSeverity `json:"severity"`
	Status    WorkspaceNotificationStatus   `json:"status"`
	ServiceID *uuid.UUID                    `json:"service_id,omitempty"`
	Version   string                        `json:"version,omitempty"`
	ConfigKey string                        `json:"config_key,omitempty"`
	Message   string                        `json:"message"`
	Metadata  json.RawMessage               `json:"metadata"`
	CreatedBy uuid.UUID                     `json:"created_by"`
	// ResolvedBy is nil until the notification's first transition out of
	// 'pending' (see UpdateWorkspaceNotificationStatus) -- the account that
	// acknowledged or dismissed it. Engine has no per-human-user identity
	// below account level, so this attributes to the same granularity
	// CreatedBy already uses, not a distinct "which person" answer.
	ResolvedBy *uuid.UUID `json:"resolved_by,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

type UpsertConfigStateParams struct {
	ConfigKey        string
	ConfigType       ConfigType
	OwnerSubjectID   *uuid.UUID
	OwnerTeamID      *uuid.UUID
	SourceHash       string
	DesiredState     json.RawMessage
	ManagedResources json.RawMessage
	LatestResourceID *uuid.UUID
	UpdatedBy        uuid.UUID
}

type CreateWorkspaceNotificationParams struct {
	Type      WorkspaceNotificationType
	Severity  WorkspaceNotificationSeverity
	ServiceID *uuid.UUID
	Version   string
	ConfigKey string
	Message   string
	Metadata  json.RawMessage
	CreatedBy uuid.UUID
}

type CreateConfigPlanParams struct {
	ConfigKey           string
	ConfigType          ConfigType
	OwnerSubjectID      *uuid.UUID
	OwnerTeamID         *uuid.UUID
	SourceHash          string
	BaseGeneration      int
	Actions             json.RawMessage
	DesiredState        json.RawMessage
	ResolvedPayload     json.RawMessage
	Blockers            json.RawMessage
	Warnings            json.RawMessage
	RequiredPermissions json.RawMessage
	CreatedBy           uuid.UUID
	SupersedeExisting   bool
}

// ApplyConfigPlanParams keeps the desired-state write and plan transition
// together so a failed apply cannot leave either record claiming success on
// its own.
type ApplyConfigPlanParams struct {
	State            UpsertConfigStateParams
	PlanID           uuid.UUID
	BaseGeneration   int
	ExpectedRevision int
	ApplyLeaseID     uuid.UUID
}

type ConfigPlanApplyLease struct {
	ID        uuid.UUID
	ExpiresAt time.Time
}

// ApplyAppConfigPlanParams makes app runtime creation and config-plan
// finalization one database operation. TokenHash is generated by the API so
// the raw credential never crosses into persistence or telemetry.
type ApplyAppConfigPlanParams struct {
	Plan                 ApplyConfigPlanParams
	Scope                AppRuntime
	AuthorizedBucketName string
	// SkipTokenIssuance opts a family's first-ever apply out of automatic
	// token creation, for callers who will mint their own token separately
	// (see fused-cli sdk|mcp token generate). Ignored once a family already
	// has a token -- ensureAppFamilyTokenTx is already a no-op then.
	SkipTokenIssuance bool
	// AuthorizedServiceBuckets carries every per-service bucket override
	// (keyed by ServiceID) already re-verified against live bucket identity by
	// the API layer, mirroring AuthorizedBucketName's role for the family
	// default bucket. A nil/empty map means no service overrides its bucket.
	AuthorizedServiceBuckets map[uuid.UUID]AppServiceBucketBinding
	TokenHash                string
	TokenName                string
	TokenPolicy              AppTokenPolicy
	// Token issuer identity is distinct from the account-level config author so
	// durable token audit references the authenticated local principal.
	TokenIssuedBySubjectID    *uuid.UUID
	TokenIssuedByCredentialID *uuid.UUID
	TargetLanguage            string
	GeneratorVersion          string
	// AppStatus and SDK generation identity let SDK apply commit a non-runnable
	// building version while preserving the same atomic plan/token boundary.
	AppStatus           AppStatus
	SDKGenerationJobID  string
	SDKGenerationStatus string
	// ExecutionBundle is published with app identity so a failed activation rolls back the version and plan together.
	ExecutionBundle *UnifiedAppBundle
	// OperationGrantCheck re-runs live CheckOperationGrantsTx inside the apply transaction
	// and atomically persists fused_app_entry_grants alongside bundle promotion.
	OperationGrantCheck *OperationGrantApplyInput
	// AppSDKArtifacts carries verified per-language v2 artifact rows staged before entering this transaction.
	AppSDKArtifacts []AppSDKArtifact
}

type ApplyAppConfigPlanResult struct {
	State            *ConfigState
	AppFamilyID      uuid.UUID
	AppID            uuid.UUID
	VersionCreated   bool
	TokenCreated     bool
	ApprovalRevision int64
}

// AppServiceBucketBinding pairs a resolved bucket ID with the authored bucket
// name it must still match at apply time, mirroring AuthorizedBucketName's
// re-verification pattern for the family default bucket, but scoped to a
// single service's override.
type AppServiceBucketBinding struct {
	BucketID   uuid.UUID
	BucketName string
}

// ApplyWebhookConfigPlanParams places the complete Engine-owned webhook
// reconciliation behind one PostgreSQL transaction. Service metadata and
// secret references are resolved before this call; no external work runs
// while the owner-team and config rows are locked.
type ApplyWebhookConfigPlanParams struct {
	Plan           ApplyConfigPlanParams
	Registrations  []WorkspaceWebhook
	KeepServiceIDs []uuid.UUID
}

// ApplyWebhookConfigPlanResult reports the committed config state, upserted registrations,
// and any webhook registration IDs pruned by this reconciliation pass.
type ApplyWebhookConfigPlanResult struct {
	State            *ConfigState
	Registrations    []WorkspaceWebhook
	PrunedWebhookIDs []uuid.UUID
}

type ConfigRepository interface {
	GetConfigState(ctx context.Context, configKey string) (*ConfigState, error)
	GetConfigStatesByKeys(ctx context.Context, configKeys []string) (map[string]ConfigState, error)
	ListConfigStates(ctx context.Context, configType ConfigType) ([]ConfigState, error)
	UpsertConfigState(ctx context.Context, params UpsertConfigStateParams) (*ConfigState, error)
	CreateConfigPlan(ctx context.Context, params CreateConfigPlanParams) (*ConfigPlan, error)
	GetConfigPlan(ctx context.Context, planID uuid.UUID) (*ConfigPlan, error)
	ReplaceConfigPlanActions(ctx context.Context, planID uuid.UUID, actions, requiredPermissions json.RawMessage, actorID uuid.UUID) (*ConfigPlan, error)
	ReserveConfigPlanApply(ctx context.Context, planID uuid.UUID, expectedRevision int) (*ConfigPlanApplyLease, error)
	RenewConfigPlanApply(ctx context.Context, planID uuid.UUID, expectedRevision int, leaseID uuid.UUID) (*ConfigPlanApplyLease, error)
	ReleaseConfigPlanApply(ctx context.Context, planID uuid.UUID, expectedRevision int, leaseID uuid.UUID) error
	ApplyConfigPlan(ctx context.Context, params ApplyConfigPlanParams) (*ConfigState, error)
	ApplyAppConfigPlan(ctx context.Context, params ApplyAppConfigPlanParams) (*ApplyAppConfigPlanResult, error)
	ApplyWebhookConfigPlan(ctx context.Context, params ApplyWebhookConfigPlanParams) (*ApplyWebhookConfigPlanResult, error)
	CreateWorkspaceNotification(ctx context.Context, params CreateWorkspaceNotificationParams) (*WorkspaceNotification, error)
	ListWorkspaceNotifications(ctx context.Context, status WorkspaceNotificationStatus) ([]WorkspaceNotification, error)
	// ListUnresolvedWorkspaceNotificationsPage, CountUnresolvedWorkspaceNotifications,
	// and CountPendingWorkspaceNotifications back the paginated
	// workspaceNotifications GraphQL page (see plans/plan-service-changelog.md's
	// Phase 4 pagination follow-up) -- additive alongside ListWorkspaceNotifications
	// above, which every existing unbounded caller keeps using unchanged.
	ListUnresolvedWorkspaceNotificationsPage(ctx context.Context, limit, offset int, pendingOnly, readOnly bool) ([]WorkspaceNotification, error)
	CountUnresolvedWorkspaceNotifications(ctx context.Context) (int, error)
	CountPendingWorkspaceNotifications(ctx context.Context) (int, error)
	// UpdateWorkspaceNotificationStatus is Phase 4's one status-transition
	// method covering all three valid edges of the small state machine
	// (pending->acknowledged, pending->dismissed, acknowledged->dismissed) --
	// see plans/plan-service-changelog.md's "## Phase 4" for why this is one
	// generic method rather than separate Acknowledge/Dismiss methods.
	UpdateWorkspaceNotificationStatus(ctx context.Context, id uuid.UUID, status WorkspaceNotificationStatus, resolvedBy uuid.UUID) (*WorkspaceNotification, error)
}

type postgresConfigRepository struct {
	db storeDatabase
}

func NewPostgresConfigRepository(db *pgxpool.Pool) ConfigRepository {
	return &postgresConfigRepository{db: db}
}

func (r *postgresConfigRepository) GetConfigState(ctx context.Context, configKey string) (*ConfigState, error) {
	if strings.TrimSpace(configKey) == "" {
		return nil, ErrConfigKeyRequired
	}

	row := r.db.QueryRow(ctx, `
		SELECT id, config_key, config_type, owner_subject_id, owner_team_id, source_hash, generation,
		       desired_state, managed_resources, latest_resource_id, updated_by,
		       created_at, updated_at
		FROM fused_config_states
		WHERE config_key = $1
	`, strings.TrimSpace(configKey))
	return scanConfigState(row)
}

func (r *postgresConfigRepository) GetConfigStatesByKeys(ctx context.Context, configKeys []string) (map[string]ConfigState, error) {
	states := make(map[string]ConfigState, len(configKeys))
	if len(configKeys) == 0 {
		return states, nil
	}
	rows, err := r.db.Query(ctx, `
		SELECT id, config_key, config_type, owner_subject_id, owner_team_id, source_hash, generation,
		       desired_state, managed_resources, latest_resource_id, updated_by, created_at, updated_at
		FROM fused_config_states WHERE config_key = ANY($1)
	`, configKeys)
	if err != nil {
		return nil, fmt.Errorf("GetConfigStatesByKeys: query: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		state, err := scanConfigState(rows)
		if err != nil {
			return nil, err
		}
		states[state.ConfigKey] = *state
	}
	return states, rows.Err()
}

func (r *postgresConfigRepository) ListConfigStates(ctx context.Context, configType ConfigType) ([]ConfigState, error) {
	if !validConfigType(configType) {
		return nil, ErrConfigTypeInvalid
	}
	rows, err := r.db.Query(ctx, `
		SELECT id, config_key, config_type, owner_subject_id, owner_team_id, source_hash, generation,
		       desired_state, managed_resources, latest_resource_id, updated_by,
		       created_at, updated_at
		FROM fused_config_states
		WHERE config_type = $1
		ORDER BY config_key
	`, configType)
	if err != nil {
		return nil, fmt.Errorf("ListConfigStates: query: %w", err)
	}
	defer rows.Close()

	var out []ConfigState
	for rows.Next() {
		state, err := scanConfigState(rows)
		if err != nil {
			return nil, fmt.Errorf("ListConfigStates: scan: %w", err)
		}
		out = append(out, *state)
	}
	return out, rows.Err()
}

func (r *postgresConfigRepository) UpsertConfigState(ctx context.Context, params UpsertConfigStateParams) (*ConfigState, error) {
	if err := validateStateParams(&params); err != nil {
		return nil, err
	}
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.config_state.upsert")
	defer span.End()
	span.SetAttributes(configAttrs(params.ConfigKey, params.ConfigType)...)

	return upsertConfigState(ctx, r.db, params)
}

// ApplyConfigPlan locks the current state generation before writing. This
// closes the race between an apply-time freshness check and final persistence
// without holding a transaction open during external generation work.
func (r *postgresConfigRepository) ApplyConfigPlan(ctx context.Context, params ApplyConfigPlanParams) (*ConfigState, error) {
	if params.ExpectedRevision <= 0 {
		return nil, ErrConfigPlanRevisionMismatch
	}
	if params.State.ConfigType == ConfigTypeWorkspace && params.ApplyLeaseID == uuid.Nil {
		return nil, ErrConfigPlanApplyInProgress
	}
	if err := validateConfigIdentity(params.State.ConfigKey, params.State.ConfigType, params.State.SourceHash); err != nil {
		return nil, err
	}
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.config_plan.apply")
	defer span.End()
	span.SetAttributes(configAttrs(params.State.ConfigKey, params.State.ConfigType)...)

	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("ApplyConfigPlan: begin: %w", err)
	}
	defer tx.Rollback(ctx)
	return applyConfigPlanTx(ctx, tx, params)
}

func applyConfigPlanTx(ctx context.Context, tx pgx.Tx, params ApplyConfigPlanParams) (*ConfigState, error) {
	if err := lockConfigGeneration(ctx, tx, params); err != nil {
		return nil, rollbackConfigMutation(ctx, tx, err)
	}
	ownerSubjectID, ownerTeamID, err := loadApplyOwner(ctx, tx, params)
	if err != nil {
		return nil, rollbackConfigMutation(ctx, tx, err)
	}
	// Apply ownership is read from the locked plan. A request cannot replace
	// the actor or team selected and authorized during planning.
	params.State.OwnerSubjectID = ownerSubjectID
	params.State.OwnerTeamID = ownerTeamID
	if err := validateStateParams(&params.State); err != nil {
		return nil, rollbackConfigMutation(ctx, tx, err)
	}
	state, err := upsertConfigState(ctx, tx, params.State)
	if err != nil {
		return nil, rollbackConfigMutation(ctx, tx, err)
	}
	if err := markConfigPlanApplied(ctx, tx, params); err != nil {
		return nil, rollbackConfigMutation(ctx, tx, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("ApplyConfigPlan: commit: %w", err)
	}
	return state, nil
}

// ApplyWebhookConfigPlan atomically publishes webhook registrations and the
// config state that owns them. The team row is locked before config state,
// matching ArchiveTeam's serialization order and preventing an archive from
// committing between the ownership check and state publication.
func (r *postgresConfigRepository) ApplyWebhookConfigPlan(ctx context.Context, params ApplyWebhookConfigPlanParams) (*ApplyWebhookConfigPlanResult, error) {
	if params.Plan.ExpectedRevision <= 0 {
		return nil, ErrConfigPlanRevisionMismatch
	}
	if err := validateWebhookApplyParams(&params); err != nil {
		return nil, err
	}
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.config_plan.webhook_apply")
	defer span.End()
	span.SetAttributes(configAttrs(params.Plan.State.ConfigKey, ConfigTypeWebhook)...)
	span.SetAttributes(attribute.Int("webhook.registrations", len(params.Registrations)))

	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("ApplyWebhookConfigPlan: begin: %w", err)
	}
	defer tx.Rollback(ctx)
	return applyWebhookConfigPlanTx(ctx, tx, params)
}

func applyWebhookConfigPlanTx(ctx context.Context, tx pgx.Tx, params ApplyWebhookConfigPlanParams) (*ApplyWebhookConfigPlanResult, error) {
	if err := lockActiveWebhookOwner(ctx, tx, params.Plan); err != nil {
		return nil, rollbackConfigMutation(ctx, tx, err)
	}
	if err := lockConfigGeneration(ctx, tx, params.Plan); err != nil {
		return nil, rollbackConfigMutation(ctx, tx, err)
	}
	ownerSubjectID, ownerTeamID, err := loadApplyOwner(ctx, tx, params.Plan)
	if err != nil {
		return nil, rollbackConfigMutation(ctx, tx, err)
	}
	params.Plan.State.OwnerSubjectID = ownerSubjectID
	params.Plan.State.OwnerTeamID = ownerTeamID

	saved, prunedIDs, err := reconcileWebhookRegistrations(ctx, tx, params)
	// Abort the apply transaction if batch upsert or pruning fails.
	if err != nil {
		return nil, rollbackConfigMutation(ctx, tx, err)
	}
	state, err := upsertConfigState(ctx, tx, params.Plan.State)
	// Abort if desired-state generation cannot be updated atomically with the registrations.
	if err != nil {
		return nil, rollbackConfigMutation(ctx, tx, err)
	}
	if err := markConfigPlanApplied(ctx, tx, params.Plan); err != nil {
		return nil, rollbackConfigMutation(ctx, tx, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("ApplyWebhookConfigPlan: commit: %w", err)
	}
	return &ApplyWebhookConfigPlanResult{State: state, Registrations: saved, PrunedWebhookIDs: prunedIDs}, nil
}

func validateWebhookApplyParams(params *ApplyWebhookConfigPlanParams) error {
	if params.Plan.State.ConfigType != ConfigTypeWebhook {
		return ErrConfigTypeInvalid
	}
	if err := validateStateParams(&params.Plan.State); err != nil {
		return err
	}
	identities := make(map[string]struct{}, len(params.Registrations))
	for i := range params.Registrations {
		registration := &params.Registrations[i]
		if err := validateWebhookRegistration(*registration, params.Plan.State.ConfigKey); err != nil {
			return err
		}
		if registration.VerificationHeaders == nil {
			registration.VerificationHeaders = []string{}
		}
		identity := registration.ServiceID.String() + "\x00" + registration.Label
		if _, duplicate := identities[identity]; duplicate {
			return ErrWorkspaceWebhookDuplicate
		}
		identities[identity] = struct{}{}
	}
	if params.KeepServiceIDs == nil {
		params.KeepServiceIDs = []uuid.UUID{}
	}
	return nil
}

// validateWebhookRegistration checks ownership, identity, secret binding, and policy validity before persistence.
func validateWebhookRegistration(registration WorkspaceWebhook, configKey string) error {
	// Registrations must belong exclusively to the config being applied.
	if registration.OwningConfigKey != configKey {
		return ErrConfigStateIdentityMismatch
	}
	// Every registration requires immutable service and version identities.
	if registration.ServiceID == uuid.Nil || registration.ServiceVersionID == uuid.Nil {
		return ErrWorkspaceWebhookNotFound
	}
	// Label and slug form the unique routing identity of the registration.
	if strings.TrimSpace(registration.Label) == "" || strings.TrimSpace(registration.Slug) == "" {
		return ErrWorkspaceWebhookNotFound
	}
	if err := validateWebhookSecretBinding(registration); err != nil {
		return err
	}
	if err := signaturepolicy.Validate(registration.SignaturePolicy); err != nil {
		return ErrWorkspaceWebhookNotFound
	}
	// Managed lifecycle registrations must carry a valid contract and immutable bucket identity together.
	if err := validateWebhookManagedBinding(registration); err != nil {
		return err
	}
	return nil
}

// validateWebhookManagedBinding guarantees managed lifecycle policy, config, and bucket ID are consistent.
func validateWebhookManagedBinding(registration WorkspaceWebhook) error {
	// Validate any persisted lifecycle contract through the closed shared validator.
	if err := webhooklifecycle.Validate(registration.LifecyclePolicy); err != nil {
		return ErrWorkspaceWebhookNotFound
	}
	hasManagedConfig := registration.ManagedConfig != nil
	hasManagedBucket := registration.ManagedBucketID != nil && *registration.ManagedBucketID != uuid.Nil
	// Managed config and immutable bucket ID must always be present or absent together.
	if hasManagedConfig != hasManagedBucket {
		return ErrWorkspaceWebhookNotFound
	}
	// Managed config requires a lifecycle contract to execute against.
	if hasManagedConfig && registration.LifecyclePolicy == nil {
		return ErrWorkspaceWebhookNotFound
	}
	return nil
}

func validateWebhookSecretBinding(registration WorkspaceWebhook) error {
	// A signing reference without its immutable bucket identity (or vice
	// versa) would make runtime verification ambiguous, so malformed rows are
	// rejected before the transaction touches registrations.
	if (strings.TrimSpace(registration.SecretRef) == "") != (registration.SecretBucketID == nil) {
		return ErrWorkspaceWebhookNotFound
	}
	if registration.SecretBucketID == nil {
		return nil
	}
	ref, err := secretref.Parse(registration.SecretRef)
	if *registration.SecretBucketID == uuid.Nil || err != nil || ref.Kind != secretref.KindSecret {
		return ErrWorkspaceWebhookNotFound
	}
	return nil
}

func lockActiveWebhookOwner(ctx context.Context, tx pgx.Tx, params ApplyConfigPlanParams) error {
	var ownerSubjectID, ownerTeamID *uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT plan.owner_subject_id, plan.owner_team_id
		FROM fused_config_plans plan
		WHERE plan.id = $1 AND plan.config_key = $2 AND plan.config_type = 'webhook'
		  AND plan.source_hash = $3 AND plan.base_generation = $4
		  AND plan.status = 'pending' AND plan.revision = $5
	`, params.PlanID, params.State.ConfigKey, params.State.SourceHash, params.BaseGeneration, params.ExpectedRevision).Scan(&ownerSubjectID, &ownerTeamID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrConfigPlanNotFound
	}
	if err != nil {
		return fmt.Errorf("ApplyWebhookConfigPlan: load owner team: %w", err)
	}
	var active bool
	if ownerSubjectID != nil {
		err = tx.QueryRow(ctx, `SELECT status = 'active' FROM fused_subjects WHERE id = $1 FOR UPDATE`, ownerSubjectID).Scan(&active)
	} else {
		err = tx.QueryRow(ctx, `SELECT status = 'active' FROM fused_teams WHERE id = $1 FOR UPDATE`, ownerTeamID).Scan(&active)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrConfigOwnerInactive
	}
	if err != nil {
		return fmt.Errorf("ApplyWebhookConfigPlan: lock owner: %w", err)
	}
	// A suspended personal owner cannot publish a new webhook. Existing
	// webhooks remain manageable by administrators or explicitly shared teams.
	if !active && (ownerTeamID != nil || params.BaseGeneration == 0) {
		return ErrConfigOwnerInactive
	}
	return nil
}

// reconcileWebhookRegistrations atomically upserts declared webhooks and returns IDs of pruned rows.
func reconcileWebhookRegistrations(ctx context.Context, tx pgx.Tx, params ApplyWebhookConfigPlanParams) ([]WorkspaceWebhook, []uuid.UUID, error) {
	saved, err := upsertWorkspaceWebhooks(ctx, tx, params.Registrations)
	// Do not prune removed registrations if the upsert batch failed.
	if err != nil {
		return nil, nil, fmt.Errorf("ApplyWebhookConfigPlan: upsert registration: %w", err)
	}
	// Snapshot lifecycle config and transition non-stopped subscriptions to draining before pruning their
	// parent webhook rows so ON DELETE SET NULL preserves them for asynchronous remote unregistration.
	if _, err := tx.Exec(ctx, `
		UPDATE fused_webhook_lifecycle_subscriptions sub
		SET teardown_lifecycle_policy = COALESCE(sub.teardown_lifecycle_policy, w.lifecycle_policy),
			teardown_managed_config = COALESCE(sub.teardown_managed_config, w.managed_config),
			status = 'draining',
			drain_until = NOW(),
			next_action_at = NOW(),
			hydrate_pending = false,
			updated_at = NOW()
		FROM fused_workspace_webhooks w
		WHERE sub.webhook_id = w.id
		  AND w.owning_config_key = $1
		  AND NOT (w.service_id = ANY($2::uuid[]))
		  AND sub.status <> 'stopped'
	`, params.Plan.State.ConfigKey, params.KeepServiceIDs); err != nil {
		return nil, nil, fmt.Errorf("ApplyWebhookConfigPlan: drain pruned subscriptions: %w", err)
	}
	rows, err := tx.Query(ctx, `
		DELETE FROM fused_workspace_webhooks
		WHERE owning_config_key = $1 AND NOT (service_id = ANY($2::uuid[]))
		RETURNING id
	`, params.Plan.State.ConfigKey, params.KeepServiceIDs)
	// Pruning failures abort the transaction so stale rows are not left half-removed.
	if err != nil {
		return nil, nil, fmt.Errorf("ApplyWebhookConfigPlan: prune registrations: %w", err)
	}
	defer rows.Close()
	var prunedIDs []uuid.UUID
	// Collect deleted registration IDs so callers can reconcile dependent lifecycle state.
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, nil, fmt.Errorf("ApplyWebhookConfigPlan: scan pruned registration: %w", err)
		}
		prunedIDs = append(prunedIDs, id)
	}
	// Check deferred row iteration errors before treating pruning as complete.
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("ApplyWebhookConfigPlan: pruned rows: %w", err)
	}
	return saved, prunedIDs, nil
}

// ApplyAppConfigPlan commits the runtime and its desired-state pointer in
// one transaction. SDK callers must carry the database lease acquired before
// Registry generation, so only that reviewed plan revision can finalize.
func (r *postgresConfigRepository) ApplyAppConfigPlan(ctx context.Context, params ApplyAppConfigPlanParams) (*ApplyAppConfigPlanResult, error) {
	if params.Plan.ExpectedRevision <= 0 {
		return nil, ErrConfigPlanRevisionMismatch
	}
	if (params.Plan.State.ConfigType == ConfigTypeSDK || params.Plan.State.ConfigType == ConfigTypeUnifiedApp) && params.Plan.ApplyLeaseID == uuid.Nil {
		return nil, ErrConfigPlanApplyInProgress
	}
	if err := validateAppApplyParams(params); err != nil {
		return nil, err
	}
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.config_plan.apply_app")
	defer span.End()
	span.SetAttributes(configAttrs(params.Plan.State.ConfigKey, params.Plan.State.ConfigType)...)
	span.SetAttributes(
		attribute.String("app.id", params.Scope.AppID.String()),
		attribute.String("app.kind", params.Scope.Kind.String()),
	)

	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("ApplyAppConfigPlan: begin: %w", err)
	}
	defer tx.Rollback(ctx)
	// Serialize app apply transactions with grant/role mutations so live checks stay linearizable.
	if _, err := lockAuthorizationState(ctx, tx); err != nil {
		return nil, rollbackConfigMutation(ctx, tx, err)
	}
	result, err := applyAppConfigPlanTx(ctx, tx, &params)
	if err != nil {
		return nil, rollbackConfigMutation(ctx, tx, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("ApplyAppConfigPlan: commit: %w", err)
	}
	span.SetAttributes(attribute.String("outcome", "success"))
	return result, nil
}

func rollbackConfigMutation(ctx context.Context, tx pgx.Tx, mutationErr error) error {
	// A commit error can be ambiguous, so callers invoke this helper only on
	// pre-commit failures. Only a successful rollback becomes durable evidence.
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := tx.Rollback(rollbackCtx); err == nil {
		accesscontrol.MarkMutationAuditRolledBack(ctx)
	}
	if errors.Is(mutationErr, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		accesscontrol.MarkMutationAuditCancelled(ctx)
	}
	return mutationErr
}

func applyAppConfigPlanTx(ctx context.Context, tx pgx.Tx, params *ApplyAppConfigPlanParams) (*ApplyAppConfigPlanResult, error) {
	if err := prepareAppApplyTx(ctx, tx, params); err != nil {
		return nil, err
	}
	familyID, appID, versionCreated, tokenCreated, grantCheck, err := persistAppRuntimeTx(ctx, tx, params)
	if err != nil {
		return nil, err
	}
	// A source-authored Unified App becomes a traffic target only with its exact compiled artifact.
	if params.ExecutionBundle != nil {
		if err := createUnifiedAppBundleTx(ctx, tx, *params.ExecutionBundle); err != nil {
			return nil, err
		}
		// Materialize Manifest v2 trigger bindings atomically with the immutable bundle so multi-handler
		// routing works immediately on promotion without requiring legacy webhook_attachment config.
		if err := MaterializeUnifiedAppTriggersTx(ctx, tx, appID, params.Scope.AccountID, familyID, params.ExecutionBundle.Manifest); err != nil {
			return nil, err
		}
		// Persist verified per-language v2 SDK artifacts atomically before promoting traffic.
		if len(params.AppSDKArtifacts) > 0 {
			stamped := make([]AppSDKArtifact, len(params.AppSDKArtifacts))
			for i, artifact := range params.AppSDKArtifacts {
				artifact.AppID = appID
				artifact.AppFamilyID = familyID
				artifact.AccountID = params.Scope.AccountID
				stamped[i] = artifact
			}
			if err := upsertAppSDKArtifactsTx(ctx, tx, stamped); err != nil {
				return nil, err
			}
		}
		// Verify declared SDK artifacts match publicContractDigest before switching the active pointer.
		if err := verifyPromotionSDKArtifactsTx(ctx, tx, familyID, appID, params.ExecutionBundle.Manifest); err != nil {
			return nil, err
		}
		if err := promoteUnifiedAppVersionTx(ctx, tx, familyID, appID); err != nil {
			return nil, err
		}
	}
	// Persist immutable entry-grant audit rows inside the same commit boundary as bundle promotion.
	if params.OperationGrantCheck != nil && grantCheck != nil {
		if err := InsertAppEntryGrantsTx(ctx, tx, appID, grantCheck.ApprovalRevision, params.OperationGrantCheck.ManifestDigest, grantCheck.AuditEntries); err != nil {
			return nil, err
		}
	}
	state, err := upsertConfigState(ctx, tx, params.Plan.State)
	if err != nil {
		return nil, err
	}
	if err := markConfigPlanApplied(ctx, tx, params.Plan); err != nil {
		return nil, err
	}
	var approvalRevision int64
	// Expose the exact revision verified during apply so callers can sync caches.
	if grantCheck != nil {
		approvalRevision = grantCheck.ApprovalRevision
	}
	return &ApplyAppConfigPlanResult{
		State: state, AppFamilyID: familyID, AppID: appID,
		VersionCreated: versionCreated, TokenCreated: tokenCreated,
		ApprovalRevision: approvalRevision,
	}, nil
}

// prepareAppApplyTx locks the reviewed generation and rechecks its owner and any credential bindings.
func prepareAppApplyTx(ctx context.Context, tx pgx.Tx, params *ApplyAppConfigPlanParams) error {
	if err := lockConfigGeneration(ctx, tx, params.Plan); err != nil {
		return err
	}
	ownerSubjectID, ownerTeamID, err := loadApplyOwner(ctx, tx, params.Plan)
	if err != nil {
		return err
	}
	if !equalOwner(ownerSubjectID, ownerTeamID, optionalUUID(params.Scope.OwnerSubjectID), optionalUUID(params.Scope.OwnerTeamID)) {
		return ErrAppOwnerMismatch
	}
	// Only an explicitly authorized default can be rechecked against a live bucket.
	if params.Scope.BucketID != uuid.Nil {
		// Abort the entire transaction if the reviewed identity was replaced.
		if err := verifyAuthorizedAppBucketTx(ctx, tx, params.Scope.BucketID, params.AuthorizedBucketName); err != nil {
			return err
		}
	}
	// Every per-service override must independently match a live bucket by
	// ID and name before any of them can be trusted for this apply.
	for _, binding := range params.AuthorizedServiceBuckets {
		if err := verifyAuthorizedAppBucketTx(ctx, tx, binding.BucketID, binding.BucketName); err != nil {
			return err
		}
	}
	params.Plan.State.OwnerSubjectID = ownerSubjectID
	params.Plan.State.OwnerTeamID = ownerTeamID
	return validateStateParams(&params.Plan.State)
}

func verifyAuthorizedAppBucketTx(ctx context.Context, tx pgx.Tx, bucketID uuid.UUID, bucketName string) error {
	var present bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM fused_buckets WHERE id = $1 AND name = $2
		)
	`, bucketID, strings.TrimSpace(bucketName)).Scan(&present)
	if err != nil {
		return fmt.Errorf("ApplyAppConfigPlan: verify bucket identity: %w", err)
	}
	if !present {
		return ErrSDKBucketImmutable
	}
	return nil
}

// persistAppRuntimeTx binds family ownership, bucket, activation quota, immutable version, and first token inside one transaction.
func persistAppRuntimeTx(ctx context.Context, tx pgx.Tx, params *ApplyAppConfigPlanParams) (uuid.UUID, uuid.UUID, bool, bool, *OperationGrantCheckResult, error) {
	familyID, err := upsertAppFamilyTx(ctx, tx, *params)
	// Family identity must be durable before ownership, bucket, or quota state can bind to it.
	if err != nil {
		return uuid.Nil, uuid.Nil, false, false, nil, err
	}
	// Re-verify live operation grants after acquiring locks (authorization state -> config generation -> plan -> app family)
	// and before ensureAppFamilyOwnerBindingTx can bump authorization revision for a brand-new family binding.
	grantCheck, err := verifyAndSealOperationGrantsTx(ctx, tx, params)
	if err != nil {
		return uuid.Nil, uuid.Nil, false, false, nil, err
	}
	// Every version inherits the same explicit family owner.
	if err := ensureAppFamilyOwnerBindingTx(ctx, tx, familyID, params.Scope); err != nil {
		return uuid.Nil, uuid.Nil, false, false, nil, err
	}
	// An attachment-only release must not create a default or clear overrides used by older service versions.
	if params.Scope.BucketID != uuid.Nil {
		// A family can acquire its first bucket when services are added but cannot replace an existing default.
		if err := bindAppFamilyBucketTx(ctx, tx, familyID, params.Scope.BucketID); err != nil {
			return uuid.Nil, uuid.Nil, false, false, nil, err
		}
		// Keep service overrides atomic with their authorized default.
		if err := bindAppFamilyServiceBucketsTx(ctx, tx, familyID, params.AuthorizedServiceBuckets); err != nil {
			return uuid.Nil, uuid.Nil, false, false, nil, err
		}
	}
	// The entitlement lock is shared by every path that can activate this version.
	if err := admitConfiguredAppActivation(ctx, tx, familyID, *params); err != nil {
		return uuid.Nil, uuid.Nil, false, false, nil, err
	}
	appID, versionCreated, err := publishConfigAppTx(ctx, tx, familyID, *params)
	// Publication failure rolls back quota admission and every preceding family binding.
	if err != nil {
		return uuid.Nil, uuid.Nil, false, false, nil, err
	}
	params.Plan.State.LatestResourceID = &appID
	tokenCreated, err := ensureAppFamilyTokenTx(ctx, tx, familyID, *params)
	// Token issue remains in the same transaction so no runnable app can exist without family authentication.
	if err != nil {
		return uuid.Nil, uuid.Nil, false, false, nil, err
	}
	return familyID, appID, versionCreated, tokenCreated, grantCheck, nil
}

// verifyAndSealOperationGrantsTx enforces live operation grants and approval revision freshness
// inside the apply transaction before any family binding or version row is persisted.
func verifyAndSealOperationGrantsTx(ctx context.Context, tx pgx.Tx, params *ApplyAppConfigPlanParams) (*OperationGrantCheckResult, error) {
	// Legacy apps and non-v2 bundles skip operation-grant verification.
	if params.OperationGrantCheck == nil {
		return nil, nil
	}
	input := params.OperationGrantCheck
	result, err := CheckOperationGrantsTx(
		ctx, tx, params.Scope.AccountID, input.ActorSubjectID,
		params.Plan.State.OwnerTeamID, params.Plan.State.OwnerSubjectID, input.Requirements,
	)
	// Abort the transaction on evaluation errors so authorization never fails open.
	if err != nil {
		return nil, err
	}
	// Reject revocations or principal suspensions that happened between plan and apply.
	if !result.Allowed {
		return nil, &OperationGrantDeniedError{Missing: result.Missing}
	}
	// Require a fresh plan when authorization revision moved since planning approved this build.
	if input.ApprovalRevision > 0 && result.ApprovalRevision != input.ApprovalRevision {
		return nil, ErrOperationGrantRevisionMismatch
	}
	// Seal the bundle approval record using the exact live authorization result when configured.
	if input.SealApproval != nil && params.ExecutionBundle != nil {
		record, digest, err := input.SealApproval(result, params.Plan.State.OwnerTeamID, params.Plan.State.OwnerSubjectID)
		// Abort publication if approval sealing fails so no unsealed v2 bundle commits.
		if err != nil {
			return nil, fmt.Errorf("seal unified app approval: %w", err)
		}
		params.ExecutionBundle.ApprovalRecord = record
		params.ExecutionBundle.ApprovalDigest = digest
	}
	return result, nil
}

// admitConfiguredAppActivation reserves the applicable package-free, SDK, and hosted MCP quotas atomically.
func admitConfiguredAppActivation(ctx context.Context, tx pgx.Tx, familyID uuid.UUID, params ApplyAppConfigPlanParams) error {
	status := params.AppStatus
	// Omitted status is the established immediately-runnable terminal path.
	if status == "" {
		status = AppStatusActive
	}
	// Building SDKs consume no runnable capacity until their result is confirmed.
	if status != AppStatusActive {
		return nil
	}
	if err := admitConfiguredPrimaryCapacity(ctx, tx, familyID, params); err != nil {
		return err
	}
	// Either standalone or shared hosted MCP delivery occupies one MCP unit.
	if params.Scope.Kind == AppKindMCP || params.Scope.HostedMCP {
		return admitMCPFamilyActivation(ctx, tx, params.Scope.AccountID, familyID)
	}
	return nil
}

// admitConfiguredPrimaryCapacity keeps SDK package and hosted execute quotas separate from MCP transport capacity.
func admitConfiguredPrimaryCapacity(ctx context.Context, tx pgx.Tx, familyID uuid.UUID, params ApplyAppConfigPlanParams) error {
	// The skipped marker is authoritative for package-free SDK APIs only.
	if params.Scope.Kind == AppKindSDK {
		return admitSDKFamilyActivation(ctx, tx, params.Scope.AccountID, familyID, params.SDKGenerationStatus == models.SDKGenerationStatusSkipped)
	}
	// Hosted execute uses the API entitlement under a distinct family count.
	if params.Scope.Kind == AppKindUnifiedApp {
		return admitExecutionFamilyActivation(ctx, tx, params.Scope.AccountID, familyID)
	}
	return nil
}

func ensureAppFamilyOwnerBindingTx(ctx context.Context, tx pgx.Tx, familyID uuid.UUID, scope AppRuntime) error {
	subjectType, subjectID := "subject", scope.OwnerSubjectID
	if scope.OwnerTeamID != uuid.Nil {
		subjectType, subjectID = "team", scope.OwnerTeamID
	}
	var inserted, roleExists bool
	err := tx.QueryRow(ctx, `
		WITH role AS (
			SELECT id FROM fused_roles WHERE slug = $4 AND scope_type = 'app'
		), inserted AS (
			INSERT INTO fused_role_bindings
				(subject_type, subject_id, role_id, resource_type, resource_id)
			SELECT $1, $2, role.id, 'app', $3 FROM role
			ON CONFLICT (subject_type, subject_id, role_id, resource_type, resource_id) DO NOTHING
			RETURNING true
		)
		SELECT COALESCE((SELECT true FROM inserted), false), EXISTS (SELECT 1 FROM role)
	`, subjectType, subjectID, familyID, accesscontrol.RoleAppManager).Scan(&inserted, &roleExists)
	if err != nil {
		return fmt.Errorf("ApplyAppConfigPlan: bind app family owner: %w", err)
	}
	if !roleExists {
		return errors.New("app manager role is unavailable")
	}
	// Family access is shared by every version. Inserting once prevents a new
	// version from accidentally widening or narrowing a sibling's authority.
	_, err = bumpAuthorizationRevision(ctx, tx, inserted)
	return err
}

func upsertAppFamilyTx(ctx context.Context, tx pgx.Tx, params ApplyAppConfigPlanParams) (uuid.UUID, error) {
	canonicalName, displayName, err := canonical.AppName(params.Scope.Name)
	if err != nil {
		return uuid.Nil, fmt.Errorf("ApplyAppConfigPlan: canonical app name: %w", err)
	}
	requested := AppFamily{
		AppFamilyID: uuid.New(), AccountID: params.Scope.AccountID, Kind: params.Scope.Kind,
		CanonicalName: canonicalName, DisplayName: displayName,
		TargetLanguage: params.TargetLanguage,
		OwnerSubjectID: params.Scope.OwnerSubjectID, OwnerTeamID: params.Scope.OwnerTeamID,
	}
	// SDK-kind families bind once to either generated-package or direct-REST delivery; MCP has no delivery submode.
	if params.Scope.Kind == AppKindSDK {
		requested.DeliveryMode = AppDeliveryModeSDK
		// The skipped marker is the authoritative package-free API outcome established by apply validation.
		if params.SDKGenerationStatus == models.SDKGenerationStatusSkipped {
			requested.DeliveryMode = AppDeliveryModeAPI
		}
	}
	family, _, err := createOrGetAppFamily(ctx, tx, requested)
	if err != nil {
		return uuid.Nil, fmt.Errorf("ApplyAppConfigPlan: upsert app family: %w", err)
	}
	// Delivery mode has its own actionable conflict and must not be disguised as an ownership mismatch.
	if family.DeliveryMode != requested.DeliveryMode {
		return uuid.Nil, ErrAppDeliveryModeMismatch
	}
	if !family.HasSameBinding(requested) {
		return uuid.Nil, ErrAppOwnerMismatch
	}
	return family.AppFamilyID, nil
}

func bindAppFamilyBucketTx(ctx context.Context, tx pgx.Tx, familyID, bucketID uuid.UUID) error {
	var bound uuid.UUID
	err := tx.QueryRow(ctx, `
		INSERT INTO fused_app_family_buckets AS binding (app_family_id, bucket_id)
		VALUES ($1, $2)
		ON CONFLICT (app_family_id) WHERE service_id IS NULL DO UPDATE SET updated_at = binding.updated_at
		WHERE binding.bucket_id = EXCLUDED.bucket_id
		RETURNING bucket_id
	`, familyID, bucketID).Scan(&bound)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSDKBucketImmutable
	}
	if err != nil {
		return fmt.Errorf("ApplyAppConfigPlan: bind family bucket: %w", err)
	}
	return nil
}

// bindAppFamilyServiceBucketsTx reconciles every per-service bucket override
// for one app family: reverted overrides (present at a prior apply, absent
// now) are deleted so runtime resolution falls back to the family default
// rather than keeping a stale routing row, and every remaining override is
// upserted by service_id. overrides may be nil/empty, meaning "no service
// overrides its bucket" -- in that case every existing override row is
// cleared.
func bindAppFamilyServiceBucketsTx(ctx context.Context, tx pgx.Tx, familyID uuid.UUID, overrides map[uuid.UUID]AppServiceBucketBinding) error {
	serviceIDs := make([]uuid.UUID, 0, len(overrides))
	bucketIDs := make([]uuid.UUID, 0, len(overrides))
	for serviceID, binding := range overrides {
		serviceIDs = append(serviceIDs, serviceID)
		bucketIDs = append(bucketIDs, binding.BucketID)
	}
	// NOT (service_id = ANY(serviceIDs)) is true for every existing override
	// row when serviceIDs is empty, so this single statement also handles
	// "clear every override" without a separate branch.
	if _, err := tx.Exec(ctx, `
		DELETE FROM fused_app_family_buckets
		WHERE app_family_id = $1 AND service_id IS NOT NULL AND NOT (service_id = ANY($2::uuid[]))
	`, familyID, serviceIDs); err != nil {
		return fmt.Errorf("ApplyAppConfigPlan: revert stale family service buckets: %w", err)
	}
	// Nothing left to upsert once stale rows are cleared and no overrides are desired.
	if len(overrides) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO fused_app_family_buckets (app_family_id, service_id, bucket_id)
		SELECT $1, service_id, bucket_id
		FROM unnest($2::uuid[], $3::uuid[]) AS t(service_id, bucket_id)
		ON CONFLICT (app_family_id, service_id) DO UPDATE SET
			bucket_id = EXCLUDED.bucket_id,
			updated_at = NOW()
	`, familyID, serviceIDs, bucketIDs)
	if err != nil {
		return fmt.Errorf("ApplyAppConfigPlan: bind family service buckets: %w", err)
	}
	return nil
}

// publishConfigAppTx persists immutable app publication identity atomically while preserving immutability checks.
func publishConfigAppTx(ctx context.Context, tx pgx.Tx, familyID uuid.UUID, params ApplyAppConfigPlanParams) (uuid.UUID, bool, error) {
	// Hold selected registrations until commit; explicit caller grants are checked on each runtime call.
	if err := validateAgentPublicationTx(ctx, tx, params.Scope.AccountID, params.Scope.Agents); err != nil {
		return uuid.Nil, false, err
	}
	// Separately resolved local and agent bindings extend the canonical family capability surface.
	capabilityKeys, capabilityHash, err := capability.KeysAndHashWithAgents(params.Scope.Selections, params.Scope.Bridges, params.Scope.Agents, params.Scope.UnifiedApps...)
	if err != nil {
		return uuid.Nil, false, err
	}
	status := params.AppStatus
	// Existing MCP and terminal SDK callers retain active publication unless
	// they explicitly select the SDK building state.
	if status == "" {
		status = AppStatusActive
	}
	app := App{
		AppID: params.Scope.AppID, AppFamilyID: familyID,
		AccountID: params.Scope.AccountID, Version: params.Scope.Version,
		ConfigKey: params.Plan.State.ConfigKey, SourceHash: params.Plan.State.SourceHash,
		BundleDigest:   params.Scope.BundleDigest,
		CapabilityHash: capabilityHash, CapabilityKeys: capabilityKeys,
		ScopeSchemaVersion: params.Scope.ScopeSchemaVersion, Selections: params.Scope.Selections,
		GeneratorVersion:    params.GeneratorVersion,
		SDKGenerationJobID:  params.SDKGenerationJobID,
		SDKGenerationStatus: params.SDKGenerationStatus,
		HostedMCP:           params.Scope.HostedMCP,
		Status:              status,
		ExpectedFamilyKind:  params.Scope.Kind,
	}
	persisted, created, err := publishAppVersionTx(ctx, tx, app)
	if err != nil {
		return uuid.Nil, false, err
	}
	if err := reconcilePublishedSDKStateTx(ctx, tx, app, *persisted, created); err != nil {
		return uuid.Nil, false, err
	}
	return persisted.AppID, created, nil
}

// reconcilePublishedSDKStateTx lets only Registry package state change on an immutable SDK retry.
func reconcilePublishedSDKStateTx(ctx context.Context, tx pgx.Tx, app, persisted App, created bool) error {
	// Reapplying the same immutable SDK after a failed or pending build may
	// replace only its mutable generation state, never its runtime scope.
	if !created && app.ExpectedFamilyKind == AppKindSDK {
		if err := updateSDKGenerationStateTx(ctx, tx, app); err != nil {
			return err
		}
		// A recovered build can become runnable during reapply, after ordinary publication promotion was deferred.
		if app.HostedMCP && app.Status.Runnable() && !persisted.Status.Runnable() {
			if err := promoteStableMCPVersionTx(ctx, tx, app); err != nil {
				return err
			}
		}
	}
	return nil
}

// updateSDKGenerationStateTx advances or retries package generation for one
// immutable SDK version inside the same plan-apply transaction.
func updateSDKGenerationStateTx(ctx context.Context, tx pgx.Tx, app App) error {
	var currentStatus AppStatus
	var currentJobID, currentGenerationStatus string
	err := tx.QueryRow(ctx, `
		SELECT status, COALESCE(sdk_generation_job_id, ''), COALESCE(sdk_generation_status, '')
		FROM fused_apps
		WHERE app_id = $1 AND app_family_id = $2
		FOR UPDATE
	`, app.AppID, app.AppFamilyID).Scan(&currentStatus, &currentJobID, &currentGenerationStatus)
	// Existing immutable identity must be locked before evaluating its sole mutable lifecycle transition.
	if err != nil {
		return fmt.Errorf("update SDK generation state: inspect current state: %w", err)
	}
	// Only exact idempotency or an explicit failed-build retry may change package lifecycle metadata.
	if !validSDKGenerationTransition(currentStatus, currentJobID, currentGenerationStatus, app.Status, app.SDKGenerationJobID, app.SDKGenerationStatus) {
		return ErrSDKGenerationTransitionInvalid
	}
	// Exact state is already authoritative and needs no timestamp rewrite.
	if currentStatus == app.Status && currentJobID == app.SDKGenerationJobID && currentGenerationStatus == app.SDKGenerationStatus {
		return nil
	}
	result, err := tx.Exec(ctx, `
		UPDATE fused_apps
		SET status = $2,
		    sdk_generation_job_id = NULLIF($3, ''),
		    sdk_generation_status = NULLIF($4, ''),
		    activated_at = CASE WHEN $2 = 'active' THEN COALESCE(activated_at, NOW()) ELSE NULL END
		WHERE app_id = $1
		  AND app_family_id = $5
	`, app.AppID, app.Status, app.SDKGenerationJobID, app.SDKGenerationStatus, app.AppFamilyID)
	if err != nil {
		return fmt.Errorf("update SDK generation state: %w", err)
	}
	// The immutable row was locked by publication, so a missing update proves
	// an internal identity mismatch rather than a concurrent deletion.
	if result.RowsAffected() != 1 {
		return errors.New("update SDK generation state: app not found")
	}
	return nil
}

// validSDKGenerationTransition permits idempotency and failed-build retry without allowing a runnable or deprecated version to regress to building.
func validSDKGenerationTransition(currentStatus AppStatus, currentJobID, currentGenerationStatus string, nextStatus AppStatus, nextJobID, nextGenerationStatus string) bool {
	// Replaying an already persisted lifecycle state is harmless and preserves immutable job identity.
	if sameSDKGenerationState(currentStatus, currentJobID, currentGenerationStatus, nextStatus, nextJobID, nextGenerationStatus) {
		return true
	}
	// Only a confirmed failed building version is eligible to start a newly reviewed generation attempt.
	if currentStatus != AppStatusBuilding || currentGenerationStatus != models.SDKGenerationStatusFailed {
		return false
	}
	// A reclaimed Registry job may keep its durable job ID, but it must retain a non-empty exact identity.
	if strings.TrimSpace(nextJobID) == "" || nextJobID != currentJobID {
		return false
	}
	return validSDKGenerationRetryTarget(nextStatus, nextGenerationStatus)
}

// sameSDKGenerationState recognizes exact idempotency without granting any lifecycle transition authority.
func sameSDKGenerationState(currentStatus AppStatus, currentJobID, currentGenerationStatus string, nextStatus AppStatus, nextJobID, nextGenerationStatus string) bool {
	return currentStatus == nextStatus && currentJobID == nextJobID && currentGenerationStatus == nextGenerationStatus
}

// validSDKGenerationRetryTarget admits only queued or terminal-success outcomes for a failed immutable package retry.
func validSDKGenerationRetryTarget(status AppStatus, generationStatus string) bool {
	// Queued retry remains non-runnable until the finalizer confirms completion.
	if status == AppStatusBuilding {
		return generationStatus == models.SDKGenerationStatusPending
	}
	// Any non-active state other than building would widen lifecycle semantics.
	if status != AppStatusActive {
		return false
	}
	// A failed generated-package version may complete the same job, but it cannot switch its family into package-free API delivery.
	return generationStatus == models.SDKGenerationStatusComplete
}

func ensureAppFamilyTokenTx(ctx context.Context, tx pgx.Tx, familyID uuid.UUID, params ApplyAppConfigPlanParams) (bool, error) {
	// The caller intends to mint their own token later; leave the family
	// without one rather than creating material nobody asked for.
	if params.SkipTokenIssuance {
		return false, nil
	}
	var tokenExists bool
	// Locking the family serializes the check-and-create boundary across app
	// versions without widening uniqueness rules onto retained token history.
	err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM fused_app_tokens WHERE app_family_id = family.app_family_id)
		FROM fused_app_families family WHERE family.app_family_id = $1
		FOR UPDATE
	`, familyID).Scan(&tokenExists)
	if err != nil {
		return false, fmt.Errorf("ApplyAppConfigPlan: inspect family token: %w", err)
	}
	if tokenExists {
		return false, nil
	}
	_, err = createAppTokenTx(ctx, tx, AppTokenIssue{
		ID: uuid.New(), AppFamilyID: familyID, TokenHash: params.TokenHash,
		Name: params.TokenName, Policy: params.TokenPolicy,
		BindingMode:          AppTokenBindingDynamic,
		IssuedBySubjectID:    params.TokenIssuedBySubjectID,
		IssuedByCredentialID: params.TokenIssuedByCredentialID,
	})
	if err != nil {
		return false, fmt.Errorf("ApplyAppConfigPlan: create family token: %w", err)
	}
	return true, nil
}

func validateAppApplyParams(params ApplyAppConfigPlanParams) error {
	// Config identity is the immutable source boundary shared by SDK and MCP applies.
	if err := validateConfigIdentity(params.Plan.State.ConfigKey, params.Plan.State.ConfigType, params.Plan.State.SourceHash); err != nil {
		return err
	}
	// Runtime identity and bucket binding must be complete before lifecycle publication.
	if err := validateAppApplyScopeIdentity(params.Scope, params.AuthorizedBucketName); err != nil {
		return err
	}
	if err := validatePlannedExecutionBundle(params); err != nil {
		return err
	}
	// Validate optional operation-grant verification metadata before opening a DB transaction.
	if err := validateOperationGrantApplyInput(params.OperationGrantCheck); err != nil {
		return err
	}
	// Adapter kind cannot be inferred from generation metadata or config key text.
	if !appKindMatchesConfigType(params.Scope.Kind, params.Plan.State.ConfigType) {
		return ErrAppKindInvalid
	}
	// Overrides cannot stand alone without an authorized family default.
	if params.Scope.BucketID == uuid.Nil && len(params.AuthorizedServiceBuckets) > 0 {
		return errors.New("service bucket overrides require an authorized app bucket")
	}
	// Persistence and runtime reads share one strict selection decoder for explicit provider authority.
	if err := validateAppApplySelections(params.Scope); err != nil {
		return err
	}
	// Language and token metadata remain independent of SDK package state.
	if err := validateAppApplyMetadata(params); err != nil {
		return err
	}
	// Generator compatibility and building-state coherence both fail before transaction start.
	if err := validateAppGeneratorVersion(params.Plan.State.ConfigType, params.GeneratorVersion); err != nil {
		return err
	}
	return validateAppGenerationState(params)
}

// validateOperationGrantApplyInput validates required identity and digest fields before starting apply tx.
func validateOperationGrantApplyInput(input *OperationGrantApplyInput) error {
	// Skip validation when callers do not request per-operation grant verification.
	if input == nil {
		return nil
	}
	// Actor subject and canonical manifest digest are required to evaluate and record entry grants.
	if input.ActorSubjectID == uuid.Nil || !IsCanonicalUnifiedAppBundleDigest(input.ManifestDigest) {
		return ErrInvalidOperationGrantRequest
	}
	// Negative approval revisions are invalid; zero means "no prior planned revision pin".
	if input.ApprovalRevision < 0 {
		return ErrInvalidOperationGrantRequest
	}
	return nil
}

// validatePlannedExecutionBundle binds the Engine-compiled artifact to one reviewed Unified App version.
func validatePlannedExecutionBundle(params ApplyAppConfigPlanParams) error {
	// Every Unified App version must commit its compiled bundle atomically with publication; other kinds carry no bundle.
	if params.ExecutionBundle == nil {
		// Reject Unified App publication without a compiled artifact now that post-apply bundle upload is removed.
		if params.Scope.Kind == AppKindUnifiedApp {
			return ErrUnifiedAppBundleNotFound
		}
		return nil
	}
	bundle := *params.ExecutionBundle
	// A source, identity, or digest mismatch must fail before opening the publication transaction.
	if params.Scope.Kind != AppKindUnifiedApp || bundle.AppID != params.Scope.AppID || bundle.SourceHash != params.Plan.State.SourceHash || UnifiedAppBundleDigest([]byte(bundle.BundleJS)) != params.Scope.BundleDigest {
		return ErrUnifiedAppBundleDigestMismatch
	}
	return validateUnifiedAppBundle(bundle)
}

// validateAppApplySelections requires reviewed provider or Bridge authority while preserving strict provider schema decoding.
func validateAppApplySelections(scope AppRuntime) error {
	selections, err := models.DecodeAppSelections(scope.ScopeSchemaVersion, scope.Selections)
	// Missing or malformed selections cannot become an implicit provider scope.
	if err != nil {
		return err
	}
	// Recheck the actual decoded operations so a missing default cannot slip past the planning layer.
	if scope.BucketID == uuid.Nil && scope.Kind.RequiresBucket(len(selections)) {
		return errors.New("authorized app bucket identity is required")
	}
	// A pinned bundle alone grants no operations; separately admitted Bridge bindings supply explicit local scope.
	if len(selections) == 0 && len(scope.Bridges) == 0 && len(scope.Agents) == 0 {
		return models.ErrAppSelectionSchemaMismatch
	}
	return nil
}

// validateAppGenerationState prevents callers from publishing runnable SDKs
// for pending jobs or attaching package lifecycle state to MCP versions.
func validateAppGenerationState(params ApplyAppConfigPlanParams) error {
	status := params.AppStatus
	// Omitted status is the established immediately-active path.
	if status == "" {
		status = AppStatusActive
	}
	if !status.Valid() {
		return ErrAppStatusInvalid
	}
	// Hosted runtime kinds never acquire a Registry SDK package or building state.
	if params.Plan.State.ConfigType == ConfigTypeMCP || params.Plan.State.ConfigType == ConfigTypeUnifiedApp {
		return validateMCPGenerationState(status, params.SDKGenerationJobID, params.SDKGenerationStatus)
	}
	return validateSDKGenerationState(status, params.SDKGenerationJobID, params.SDKGenerationStatus)
}

// validateMCPGenerationState keeps Registry package metadata exclusive to SDK adapters.
func validateMCPGenerationState(status AppStatus, jobID, generationStatus string) error {
	// Any package identity or non-active state would create a competing MCP lifecycle.
	if jobID != "" || generationStatus != "" || status != AppStatusActive {
		return errors.New("mcp must not set SDK generation state")
	}
	return nil
}

// validateSDKGenerationState binds runnable state to terminal generation and building state to pending work.
func validateSDKGenerationState(status AppStatus, jobID, generationStatus string) error {
	// A direct API deliberately has no Registry job, while its skipped marker keeps it distinct from an incomplete SDK package.
	if generationStatus == models.SDKGenerationStatusSkipped {
		// Any job identity would attach package-generation authority to a direct API and must fail closed.
		if strings.TrimSpace(jobID) != "" {
			return errors.New("skipped SDK generation cannot retain a generation job")
		}
		// Skipped generation is terminal and can only describe a runnable lifecycle state.
		if status == AppStatusActive || status == AppStatusDeprecated {
			return nil
		}
		return errors.New("skipped SDK generation must remain runnable")
	}
	// Every generated package result must retain its exact Registry job for recovery.
	if strings.TrimSpace(jobID) == "" {
		return errors.New("sdk generation job identity is required")
	}
	// Pending is the sole non-runnable package state admitted by apply.
	if generationStatus == models.SDKGenerationStatusPending {
		if status != AppStatusBuilding {
			return errors.New("pending SDK generation must remain building")
		}
		return nil
	}
	// A generated package becomes runnable only after Registry reports terminal completion.
	if status == AppStatusActive && generationStatus == models.SDKGenerationStatusComplete {
		return nil
	}
	return errors.New("sdk generation state is invalid")
}

// appKindMatchesConfigType prevents one config route from publishing another kind's family.
func appKindMatchesConfigType(kind AppKind, configType ConfigType) bool {
	return (kind == AppKindSDK && configType == ConfigTypeSDK) ||
		(kind == AppKindMCP && configType == ConfigTypeMCP) ||
		(kind == AppKindUnifiedApp && configType == ConfigTypeUnifiedApp)
}

// validateAppApplyMetadata enforces adapter metadata while respecting explicit deferred token issuance.
func validateAppApplyMetadata(params ApplyAppConfigPlanParams) error {
	// Generated SDK identity requires a language even when token issuance is deferred.
	if (params.Plan.State.ConfigType == ConfigTypeSDK || params.Plan.State.ConfigType == ConfigTypeUnifiedApp) && strings.TrimSpace(params.TargetLanguage) == "" {
		return errors.New("sdk target language is required")
	}
	// Hosted MCP runtimes must not inherit SDK package settings.
	if params.Plan.State.ConfigType == ConfigTypeMCP && params.TargetLanguage != "" {
		return errors.New("mcp must not set a target language")
	}
	// The transaction deliberately skips token creation for --no-token; requiring a hash would reject that valid path.
	if !params.SkipTokenIssuance && (strings.TrimSpace(params.TokenHash) == "" || strings.TrimSpace(params.TokenName) == "") {
		return errors.New("app token identity is required")
	}
	return nil
}

func validateAppGeneratorVersion(configType ConfigType, generatorVersion string) error {
	switch configType {
	case ConfigTypeSDK:
		if strings.TrimSpace(generatorVersion) != "" {
			return nil
		}
		return errors.New("sdk generator version is required")
	case ConfigTypeMCP:
		if generatorVersion == "" {
			return nil
		}
		return errors.New("mcp must not set a generator version")
	case ConfigTypeUnifiedApp:
		// Compiler bundle provenance is pinned separately from Registry SDK generator metadata.
		if generatorVersion == "" {
			return nil
		}
		return errors.New("execution must not set a generator version")
	default:
		return ErrConfigTypeInvalid
	}
}

// validateAppApplyScopeIdentity validates complete identity pairs before checking the decoded provider scope.
func validateAppApplyScopeIdentity(scope AppRuntime, bucketName string) error {
	if scope.AccountID == uuid.Nil || scope.AppID == uuid.Nil || !validAppOwner(optionalUUID(scope.OwnerSubjectID), optionalUUID(scope.OwnerTeamID)) {
		return errors.New("app runtime identity is required")
	}
	if !scope.Kind.Valid() {
		return ErrAppKindInvalid
	}
	// A partial binding must not be treated as an intentional omission.
	if (scope.BucketID == uuid.Nil) != (strings.TrimSpace(bucketName) == "") {
		return errors.New("authorized app bucket identity is required")
	}
	return nil
}

func loadApplyOwner(ctx context.Context, tx pgx.Tx, params ApplyConfigPlanParams) (*uuid.UUID, *uuid.UUID, error) {
	var ownerSubjectID, ownerTeamID *uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT owner_subject_id, owner_team_id FROM fused_config_plans
		WHERE id = $1 AND config_key = $2 AND config_type = $3
			AND source_hash = $4 AND base_generation = $5 AND status = 'pending'
			AND revision = $6
		FOR UPDATE
	`, params.PlanID, params.State.ConfigKey, params.State.ConfigType, params.State.SourceHash, params.BaseGeneration, params.ExpectedRevision).Scan(&ownerSubjectID, &ownerTeamID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, ErrConfigPlanRevisionMismatch
	}
	if err != nil {
		return nil, nil, fmt.Errorf("ApplyConfigPlan: load owner: %w", err)
	}
	return ownerSubjectID, ownerTeamID, nil
}

type configQueryRower interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// upsertConfigState accepts both a pool and a transaction so standalone state
// reconciliation and atomic plan apply share exactly the same write contract.
func upsertConfigState(ctx context.Context, q configQueryRower, params UpsertConfigStateParams) (*ConfigState, error) {
	row := q.QueryRow(ctx, `
		INSERT INTO fused_config_states (
			config_key, config_type, owner_subject_id, owner_team_id, source_hash, desired_state,
			managed_resources, latest_resource_id, updated_by
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (config_key) DO UPDATE SET
			source_hash = EXCLUDED.source_hash,
			generation = fused_config_states.generation + 1,
			desired_state = EXCLUDED.desired_state,
			managed_resources = EXCLUDED.managed_resources,
			latest_resource_id = EXCLUDED.latest_resource_id,
			updated_by = EXCLUDED.updated_by,
			updated_at = NOW()
		WHERE fused_config_states.config_type = EXCLUDED.config_type
		  AND fused_config_states.owner_subject_id IS NOT DISTINCT FROM EXCLUDED.owner_subject_id
		  AND fused_config_states.owner_team_id IS NOT DISTINCT FROM EXCLUDED.owner_team_id
		RETURNING id, config_key, config_type, owner_subject_id, owner_team_id, source_hash, generation,
		          desired_state, managed_resources, latest_resource_id, updated_by,
		          created_at, updated_at
	`, params.ConfigKey, params.ConfigType, params.OwnerSubjectID, params.OwnerTeamID, params.SourceHash, params.DesiredState,
		params.ManagedResources, params.LatestResourceID, params.UpdatedBy)
	state, err := scanConfigState(row)
	if err != nil {
		return nil, err
	}
	if state == nil {
		return nil, ErrConfigStateIdentityMismatch
	}
	return state, nil
}

// lockConfigGeneration serializes applies for one config key and fails if a
// newer desired state won while external work was running.
func lockConfigGeneration(ctx context.Context, tx pgx.Tx, params ApplyConfigPlanParams) error {
	expected := params.BaseGeneration
	// Workspace groups advance their own generation while retaining the original reviewed plan.
	if params.State.ConfigType == ConfigTypeWorkspace {
		// Finalization checks direct workspace mutations as well as this plan's own state generation.
		if _, err := lockWorkspaceApplyStep(ctx, tx, WorkspaceApplyStep{PlanID: params.PlanID, Revision: params.ExpectedRevision, LeaseID: params.ApplyLeaseID}); err != nil {
			return err
		}
		// Lock the plan before state, matching service commits and preventing an expired worker from finalizing.
		if err := tx.QueryRow(ctx, `SELECT COALESCE(apply_generation,base_generation) FROM fused_config_plans
		WHERE id=$1 AND revision=$2 AND apply_lease_id=$3 AND apply_lease_expires_at>NOW() FOR UPDATE`, params.PlanID, params.ExpectedRevision, params.ApplyLeaseID).Scan(&expected); err != nil {
			return ErrConfigPlanRevisionMismatch
		}
	}
	var generation int
	err := tx.QueryRow(ctx, `
		SELECT generation
		FROM fused_config_states
		WHERE config_key = $1
		FOR UPDATE
	`, params.State.ConfigKey).Scan(&generation)
	if errors.Is(err, pgx.ErrNoRows) {
		generation = 0
	} else if err != nil {
		return fmt.Errorf("ApplyConfigPlan: lock state: %w", err)
	}
	// A different writer must not be overwritten by the plan's final snapshot.
	if generation != expected {
		return fmt.Errorf("ApplyConfigPlan: config generation changed")
	}
	return nil
}

// markConfigPlanApplied verifies the immutable plan identity inside the same
// transaction as the state write, preventing a stale or superseded plan from
// being finalized after the earlier HTTP-layer check.
func markConfigPlanApplied(ctx context.Context, tx pgx.Tx, params ApplyConfigPlanParams) error {
	result, err := tx.Exec(ctx, `
		UPDATE fused_config_plans
		SET status = 'applied', applied_at = NOW()
		WHERE id = $1 AND config_key = $2
		  AND config_type = $3 AND source_hash = $4 AND base_generation = $5
		  AND revision = $6
		  AND (config_type NOT IN ('workspace', 'sdk', 'unified_app') OR apply_lease_id = $7)
		  AND status = 'pending'
	`, params.PlanID, params.State.ConfigKey, params.State.ConfigType,
		params.State.SourceHash, params.BaseGeneration, params.ExpectedRevision, nullableUUID(params.ApplyLeaseID))
	if err != nil {
		return fmt.Errorf("ApplyConfigPlan: mark applied: %w", err)
	}
	if result.RowsAffected() != 1 {
		return ErrConfigPlanRevisionMismatch
	}
	return nil
}

func (r *postgresConfigRepository) CreateConfigPlan(ctx context.Context, params CreateConfigPlanParams) (*ConfigPlan, error) {
	if err := validatePlanParams(&params); err != nil {
		return nil, err
	}
	_, requiredCount, _ := normalizeRequiredPermissions(params.RequiredPermissions)
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.config_plan.create")
	defer span.End()
	attrs := append(configAttrs(params.ConfigKey, params.ConfigType), attribute.Int("required_permissions_count", requiredCount))
	span.SetAttributes(attrs...)

	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("CreateConfigPlan: begin: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := validatePlanOwnerConsistency(ctx, tx, params); err != nil {
		return nil, err
	}

	if params.SupersedeExisting {
		if err := supersedePendingPlans(ctx, tx, params.ConfigKey); err != nil {
			return nil, err
		}
	}
	plan, err := insertConfigPlan(ctx, tx, params)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("CreateConfigPlan: commit: %w", err)
	}
	return plan, nil
}

func validatePlanOwnerConsistency(ctx context.Context, tx pgx.Tx, params CreateConfigPlanParams) error {
	var existingType ConfigType
	var existingOwnerSubjectID, existingOwnerTeamID *uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT config_type, owner_subject_id, owner_team_id FROM fused_config_states WHERE config_key = $1 FOR UPDATE
	`, params.ConfigKey).Scan(&existingType, &existingOwnerSubjectID, &existingOwnerTeamID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("CreateConfigPlan: lock current ownership: %w", err)
	}
	if existingType != params.ConfigType || !equalOwner(existingOwnerSubjectID, existingOwnerTeamID, params.OwnerSubjectID, params.OwnerTeamID) {
		return ErrAppOwnerMismatch
	}
	return nil
}

func equalOptionalUUID(left, right *uuid.UUID) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func equalOwner(leftSubject, leftTeam, rightSubject, rightTeam *uuid.UUID) bool {
	return equalOptionalUUID(leftSubject, rightSubject) && equalOptionalUUID(leftTeam, rightTeam)
}

func optionalUUID(value uuid.UUID) *uuid.UUID {
	if value == uuid.Nil {
		return nil
	}
	copy := value
	return &copy
}

// GetConfigPlan attaches mutable apply progress without changing the immutable reviewed base generation.
func (r *postgresConfigRepository) GetConfigPlan(ctx context.Context, planID uuid.UUID) (*ConfigPlan, error) {
	row := r.db.QueryRow(ctx, selectConfigPlanSQL()+` WHERE id = $1`, planID)
	plan, err := scanConfigPlan(row)
	// Only workspace plans have per-service commits between admission and completion.
	if err != nil || plan.ConfigType != ConfigTypeWorkspace {
		return plan, err
	}
	err = r.db.QueryRow(ctx, `SELECT apply_generation,workspace_apply_version FROM fused_config_plans WHERE id=$1`, planID).Scan(&plan.ApplyGeneration, &plan.WorkspaceApplyVersion)
	// Historical or unreadable plans must not fabricate recovery metadata.
	if err != nil {
		return nil, err
	}
	plan.ApplyResults, err = (&postgresStore{db: r.db}).WorkspaceApplyProgress(ctx, planID, plan.Revision)
	return plan, err
}

// ReplaceConfigPlanActions forbids changing approvals once durable execution receipts exist.
func (r *postgresConfigRepository) ReplaceConfigPlanActions(ctx context.Context, planID uuid.UUID, actions, requiredPermissions json.RawMessage, actorID uuid.UUID) (*ConfigPlan, error) {
	normalized, err := normalizeJSONArray(actions)
	if err != nil {
		return nil, err
	}
	requiredPermissions, requiredCount, err := normalizeRequiredPermissions(requiredPermissions)
	if err != nil {
		return nil, err
	}
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.config_plan.actions_replace")
	defer span.End()
	span.SetAttributes(
		attribute.String("plan_id", planID.String()),
		attribute.String("actor_id", actorID.String()),
		attribute.Int("required_permissions_count", requiredCount),
	)

	row := r.db.QueryRow(ctx, `
		UPDATE fused_config_plans
		SET actions = $2, required_permissions = $3, revision = revision + 1
		WHERE id = $1 AND status = 'pending'
		  AND (apply_lease_id IS NULL OR apply_lease_expires_at <= NOW())
		  AND NOT EXISTS (SELECT 1 FROM fused_workspace_apply_steps steps WHERE steps.plan_id=fused_config_plans.id)
		RETURNING id, config_key, config_type, owner_subject_id, owner_team_id, source_hash, base_generation,
		          status, actions, desired_state, resolved_payload, blockers, warnings, required_permissions, revision,
		          created_by, created_at, applied_at, superseded_at
	`, planID, normalized, requiredPermissions)
	plan, err := scanConfigPlan(row)
	if !errors.Is(err, pgx.ErrNoRows) && !errors.Is(err, ErrConfigPlanNotFound) {
		return plan, err
	}
	current, getErr := r.GetConfigPlan(ctx, planID)
	if getErr != nil {
		return nil, getErr
	}
	if current.Status == ConfigPlanStatusPending {
		return nil, ErrConfigPlanApplyInProgress
	}
	return nil, ErrConfigPlanNotFound
}

const (
	configPlanApplyLeaseTTL        = 15 * time.Minute
	configPlanApplyLeaseTTLSeconds = int64(configPlanApplyLeaseTTL / time.Second)
)

// ReserveConfigPlanApply pins the exact reviewed revision before any external
// workspace side effect. Expiry makes a crashed Engine recoverable without an
// operator clearing database state.
func (r *postgresConfigRepository) ReserveConfigPlanApply(ctx context.Context, planID uuid.UUID, expectedRevision int) (*ConfigPlanApplyLease, error) {
	if expectedRevision <= 0 {
		return nil, ErrConfigPlanRevisionMismatch
	}
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.config_plan.apply_reserve")
	defer span.End()
	span.SetAttributes(attribute.String("user_action", "config.apply.reserve"), attribute.String("plan_id", planID.String()), attribute.Int("revision", expectedRevision))
	lease := &ConfigPlanApplyLease{ID: uuid.New()}
	// PostgreSQL owns both the eligibility check and expiry calculation so an
	// Engine host with a skewed clock cannot steal or prolong an apply lease.
	err := r.db.QueryRow(ctx, `
		UPDATE fused_config_plans
		SET apply_lease_id = $3,
		    apply_lease_expires_at = NOW() + ($4 * INTERVAL '1 second')
		WHERE id = $1 AND revision = $2 AND status = 'pending'
		  AND (apply_lease_id IS NULL OR apply_lease_expires_at <= NOW())
		RETURNING apply_lease_expires_at
	`, planID, expectedRevision, lease.ID, configPlanApplyLeaseTTLSeconds).Scan(&lease.ExpiresAt)
	if err == nil {
		return lease, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("ReserveConfigPlanApply: %w", err)
	}
	var status ConfigPlanStatus
	var revision int
	var leaseActive bool
	var expiresAt time.Time
	getErr := r.db.QueryRow(ctx, `
		SELECT status, revision,
		       apply_lease_id IS NOT NULL AND apply_lease_expires_at > NOW(),
		       COALESCE(apply_lease_expires_at, NOW())
		FROM fused_config_plans
		WHERE id = $1
	`, planID).Scan(&status, &revision, &leaseActive, &expiresAt)
	if errors.Is(getErr, pgx.ErrNoRows) {
		return nil, ErrConfigPlanNotFound
	}
	if getErr != nil {
		return nil, fmt.Errorf("read config plan apply lease: %w", getErr)
	}
	if status == ConfigPlanStatusPending && revision == expectedRevision && leaseActive {
		return nil, &ConfigPlanApplyInProgressError{ExpiresAt: expiresAt}
	}
	return nil, ErrConfigPlanRevisionMismatch
}

// RenewConfigPlanApply keeps a live apply fenced while a slow Registry call is
// in flight. Once a lease has expired it cannot be revived: a replacement may
// already have acquired the right to change the reviewed revision.
func (r *postgresConfigRepository) RenewConfigPlanApply(ctx context.Context, planID uuid.UUID, expectedRevision int, leaseID uuid.UUID) (*ConfigPlanApplyLease, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.config_plan.apply_renew")
	defer span.End()
	span.SetAttributes(attribute.String("user_action", "config.apply.renew"), attribute.String("plan_id", planID.String()), attribute.Int("revision", expectedRevision))
	lease := &ConfigPlanApplyLease{ID: leaseID}
	// Keep renewal on the same database clock used by the fencing predicate.
	err := r.db.QueryRow(ctx, `
		UPDATE fused_config_plans
		SET apply_lease_expires_at = NOW() + ($4 * INTERVAL '1 second')
		WHERE id = $1 AND revision = $2 AND status = 'pending'
		  AND apply_lease_id = $3 AND apply_lease_expires_at > NOW()
		RETURNING apply_lease_expires_at
	`, planID, expectedRevision, leaseID, configPlanApplyLeaseTTLSeconds).Scan(&lease.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrConfigPlanRevisionMismatch
	}
	if err != nil {
		return nil, fmt.Errorf("RenewConfigPlanApply: %w", err)
	}
	return lease, nil
}

// ReleaseConfigPlanApply is intentionally idempotent. Callers release after
// pre-external failures or a proven final commit; once external execution has
// begun, failed/cancelled applies retain the lease until recovery expiry.
func (r *postgresConfigRepository) ReleaseConfigPlanApply(ctx context.Context, planID uuid.UUID, expectedRevision int, leaseID uuid.UUID) error {
	if expectedRevision <= 0 || leaseID == uuid.Nil {
		return nil
	}
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.config_plan.apply_release")
	defer span.End()
	span.SetAttributes(attribute.String("user_action", "config.apply.release"), attribute.String("plan_id", planID.String()), attribute.Int("revision", expectedRevision))
	_, err := r.db.Exec(ctx, `
		UPDATE fused_config_plans
		SET apply_lease_id = NULL, apply_lease_expires_at = NULL
		WHERE id = $1 AND revision = $2 AND apply_lease_id = $3
	`, planID, expectedRevision, leaseID)
	if err != nil {
		return fmt.Errorf("ReleaseConfigPlanApply: %w", err)
	}
	return nil
}

// workspaceNotificationDedupeMatchSQL is CreateWorkspaceNotification's
// dedupe predicate, shared by both halves of its WITH/UNION ALL query so
// the two can never drift apart. It has two branches:
//
//   - If the incoming metadata (the `$7::jsonb` parameter) carries a
//     registry_changelog_id key, dedupe purely on that value --
//     changelog-derived notifications key on the changelog row's own
//     already-unique ID, one notification per row regardless of how many
//     configs it impacts.
//   - Otherwise, fall through to the original plan_id+action_id match --
//     callers from the workspace_service_removed/workspace_version_removed
//     apply-plan-action flow have no registry_changelog_id key at all, so
//     this branch is exactly the dedupe behavior that existed before
//     changelog notifications were added, byte-for-byte.
//
// The jsonb `?` operator tests key existence, not value, so an incoming
// registry_changelog_id can never accidentally match an existing row that
// lacks the key (that row's `metadata->>'registry_changelog_id'` is SQL
// NULL, and NULL never equals anything).
const workspaceNotificationDedupeMatchSQL = `(
	(($7::jsonb) ? 'registry_changelog_id' AND metadata->>'registry_changelog_id' = ($7::jsonb)->>'registry_changelog_id')
	OR
	(NOT (($7::jsonb) ? 'registry_changelog_id')
		AND metadata->>'plan_id' = ($7::jsonb)->>'plan_id'
		AND COALESCE(metadata->>'action_id', '') = COALESCE(($7::jsonb)->>'action_id', ''))
)`

func (r *postgresConfigRepository) CreateWorkspaceNotification(ctx context.Context, params CreateWorkspaceNotificationParams) (*WorkspaceNotification, error) {
	if params.Metadata == nil {
		params.Metadata = json.RawMessage("{}")
	}
	if _, err := normalizeJSONObject(params.Metadata); err != nil {
		return nil, err
	}
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.workspace_notification.create")
	defer span.End()
	span.SetAttributes(
		attribute.String("user_action", "workspace.notification.create"),

		attribute.String("type", string(params.Type)),
		attribute.String("severity", string(params.Severity)),
		attribute.String("config_key", params.ConfigKey),
	)

	// dedupeMatch is shared by both halves of the WITH/UNION ALL below --
	// see workspaceNotificationDedupeMatchSQL's own doc comment for what it
	// does and why the registry_changelog_id branch is additive.
	row := r.db.QueryRow(ctx, `
		WITH new_row AS (
			INSERT INTO fused_workspace_notifications (
				type, severity, status, service_id, version,
				config_key, message, metadata, created_by
			)
			SELECT $1, $2, 'pending', $3, $4, $5, $6, $7, $8
			WHERE NOT EXISTS (
				SELECT 1 FROM fused_workspace_notifications
				WHERE type = $1
					  AND (service_id = $3 OR (service_id IS NULL AND $3 IS NULL))
					  AND COALESCE(version, '') = COALESCE($4, '')
					  AND status = 'pending'
					  AND `+workspaceNotificationDedupeMatchSQL+`
				)
				RETURNING id, type, severity, status, service_id,
			              version, config_key, message, metadata, created_by, resolved_by, created_at, updated_at
		)
		SELECT * FROM new_row
		UNION ALL
		SELECT id, type, severity, status, service_id,
		       version, config_key, message, metadata, created_by, resolved_by, created_at, updated_at
		FROM fused_workspace_notifications
		WHERE type = $1
			  AND (service_id = $3 OR (service_id IS NULL AND $3 IS NULL))
			  AND COALESCE(version, '') = COALESCE($4, '')
			  AND status = 'pending'
			  AND `+workspaceNotificationDedupeMatchSQL+`
			LIMIT 1
	`, params.Type, params.Severity, params.ServiceID, params.Version,
		params.ConfigKey, params.Message, params.Metadata, params.CreatedBy)
	return scanWorkspaceNotification(row)
}

func (r *postgresConfigRepository) ListWorkspaceNotifications(ctx context.Context, status WorkspaceNotificationStatus) ([]WorkspaceNotification, error) {
	var args []any
	query := `
		SELECT id, type, severity, status, service_id,
		       version, config_key, message, metadata, created_by, resolved_by, created_at, updated_at
		FROM fused_workspace_notifications`
	if status != "" {
		args = append(args, status)
		query += " WHERE status = $1"
	}
	// Pending rows sort before acknowledged ones (within the same created_at
	// ordering) so unread notifications float to the top wherever this
	// unbounded list is rendered without a dedicated read/unread toggle --
	// notably the bell panel/banners (see workspace_config_handlers.go's
	// workspaceNotificationInbox). Callers that pass an explicit status
	// (CLI plan/apply always passes "pending") are unaffected since every
	// row already shares one status.
	query += " ORDER BY (status = 'pending') DESC, created_at DESC"

	rows, err := r.db.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("ListWorkspaceNotifications: query: %w", err)
	}
	defer rows.Close()

	var out []WorkspaceNotification
	for rows.Next() {
		note, err := scanWorkspaceNotification(rows)
		if err != nil {
			return nil, fmt.Errorf("ListWorkspaceNotifications: scan: %w", err)
		}
		out = append(out, *note)
	}
	return out, rows.Err()
}

// ListUnresolvedWorkspaceNotificationsPage is ListWorkspaceNotifications'
// paginated sibling, purpose-built for the UI's full notifications page (see
// plans/plan-service-changelog.md's Phase 4 pagination follow-up) -- a new,
// additive method rather than changing ListWorkspaceNotifications' own
// signature, so CLI plan/apply's unbounded pending-only fetch and the
// contextual banners'/bell panel's unbounded pending+acknowledged fetch are
// both untouched. "Unresolved" matches unresolvedWorkspaceNotifications'
// own definition (internal/engine/api/workspace_config_handlers.go):
// pending or acknowledged, never dismissed -- done here as `status <>
// 'dismissed'` directly in SQL rather than fetching everything and
// filtering in Go, since a paginated query needs the exclusion applied
// before LIMIT/OFFSET, not after.
//
// pendingOnly narrows the same query to status = 'pending' -- backs the
// notifications page's default "unread only" view (a checkbox opts into
// seeing acknowledged rows too, which passes pendingOnly=false). Within
// either mode, pending rows still sort before acknowledged ones so unread
// items float to the top when both are shown, matching
// ListWorkspaceNotifications' own ordering above.
func (r *postgresConfigRepository) ListUnresolvedWorkspaceNotificationsPage(ctx context.Context, limit, offset int, pendingOnly, readOnly bool) ([]WorkspaceNotification, error) {
	where := "status <> 'dismissed'"
	if pendingOnly {
		where = "status = 'pending'"
	} else if readOnly {
		where = "status = 'acknowledged'"
	}
	rows, err := r.db.Query(ctx, `
		SELECT id, type, severity, status, service_id,
		       version, config_key, message, metadata, created_by, resolved_by, created_at, updated_at
		FROM fused_workspace_notifications
		WHERE `+where+`
		ORDER BY (status = 'pending') DESC, created_at DESC
		LIMIT $1 OFFSET $2
	`, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("ListUnresolvedWorkspaceNotificationsPage: query: %w", err)
	}
	defer rows.Close()

	var out []WorkspaceNotification
	for rows.Next() {
		note, err := scanWorkspaceNotification(rows)
		if err != nil {
			return nil, fmt.Errorf("ListUnresolvedWorkspaceNotificationsPage: scan: %w", err)
		}
		out = append(out, *note)
	}
	return out, rows.Err()
}

// CountUnresolvedWorkspaceNotifications and CountPendingWorkspaceNotifications
// back the paginated page's "total_count"/"pending_count" fields -- the
// client can no longer derive these by counting a fully-loaded array once
// the underlying fetch is windowed.
func (r *postgresConfigRepository) CountUnresolvedWorkspaceNotifications(ctx context.Context) (int, error) {
	var count int
	err := r.db.QueryRow(ctx, `SELECT COUNT(*) FROM fused_workspace_notifications WHERE status <> 'dismissed'`).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("CountUnresolvedWorkspaceNotifications: %w", err)
	}
	return count, nil
}

func (r *postgresConfigRepository) CountPendingWorkspaceNotifications(ctx context.Context) (int, error) {
	var count int
	err := r.db.QueryRow(ctx, `SELECT COUNT(*) FROM fused_workspace_notifications WHERE status = 'pending'`).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("CountPendingWorkspaceNotifications: %w", err)
	}
	return count, nil
}

// UpdateWorkspaceNotificationStatus is the write path added on top of
// changelog-derived read-only notifications (plans/plan-service-changelog.md's
// "## Phase 4"). The WHERE clause enforces the one state-machine invariant
// that matters -- 'dismissed' is terminal, no "undismiss" -- directly in the
// UPDATE itself rather than in a separate check-then-write (avoiding a
// read-then-write race between two callers acting on the same notification
// at once). A zero-row result is ambiguous between "no such id" and
// "already dismissed", so workspaceNotificationUpdateFailureReason does one
// follow-up existence check purely to return the more useful of the two
// errors -- this only runs on the already-uncommon failure path, never on
// a successful update.
func (r *postgresConfigRepository) UpdateWorkspaceNotificationStatus(ctx context.Context, id uuid.UUID, status WorkspaceNotificationStatus, resolvedBy uuid.UUID) (*WorkspaceNotification, error) {
	if status != WorkspaceNotificationStatusAcknowledged && status != WorkspaceNotificationStatusDismissed {
		return nil, ErrWorkspaceNotificationStatusInvalid
	}
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.workspace_notification.update_status")
	defer span.End()
	span.SetAttributes(
		attribute.String("user_action", "workspace.notification.update_status"),
		attribute.String("notification_id", id.String()),
		attribute.String("status", string(status)),
	)

	row := r.db.QueryRow(ctx, `
		UPDATE fused_workspace_notifications
		SET status = $2, resolved_by = $3, updated_at = NOW()
		WHERE id = $1 AND status <> 'dismissed'
		RETURNING id, type, severity, status, service_id,
		          version, config_key, message, metadata, created_by, resolved_by, created_at, updated_at
	`, id, status, resolvedBy)
	note, err := scanWorkspaceNotification(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, r.workspaceNotificationUpdateFailureReason(ctx, id)
		}
		return nil, fmt.Errorf("UpdateWorkspaceNotificationStatus: %w", err)
	}
	return note, nil
}

func (r *postgresConfigRepository) workspaceNotificationUpdateFailureReason(ctx context.Context, id uuid.UUID) error {
	var exists bool
	if err := r.db.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM fused_workspace_notifications WHERE id = $1)`, id,
	).Scan(&exists); err != nil {
		return fmt.Errorf("UpdateWorkspaceNotificationStatus: check existence: %w", err)
	}
	if !exists {
		return ErrWorkspaceNotificationNotFound
	}
	return ErrWorkspaceNotificationImmutable
}

func validateStateParams(params *UpsertConfigStateParams) error {
	if err := validateConfigIdentity(params.ConfigKey, params.ConfigType, params.SourceHash); err != nil {
		return err
	}
	params.ConfigKey = strings.TrimSpace(params.ConfigKey)
	params.SourceHash = strings.TrimSpace(params.SourceHash)
	var err error
	if params.DesiredState, err = normalizeJSONObject(params.DesiredState); err != nil {
		return err
	}
	params.ManagedResources, err = normalizeJSONObject(params.ManagedResources)
	if err != nil {
		return err
	}
	return validateConfigOwner(params.ConfigType, params.OwnerSubjectID, params.OwnerTeamID)
}

func validatePlanParams(params *CreateConfigPlanParams) error {
	if err := validateConfigIdentity(params.ConfigKey, params.ConfigType, params.SourceHash); err != nil {
		return err
	}
	params.ConfigKey = strings.TrimSpace(params.ConfigKey)
	params.SourceHash = strings.TrimSpace(params.SourceHash)
	var err error
	params.Actions, err = normalizeJSONArray(params.Actions)
	if err != nil {
		return err
	}
	if params.DesiredState, err = normalizeJSONObject(params.DesiredState); err != nil {
		return err
	}
	if params.ResolvedPayload, err = normalizeJSONObject(params.ResolvedPayload); err != nil {
		return err
	}
	if params.Blockers, err = normalizeJSONArray(params.Blockers); err != nil {
		return err
	}
	params.Warnings, err = normalizeJSONArray(params.Warnings)
	if err != nil {
		return err
	}
	if err := validateConfigOwner(params.ConfigType, params.OwnerSubjectID, params.OwnerTeamID); err != nil {
		return err
	}
	params.RequiredPermissions, _, err = normalizeRequiredPermissions(params.RequiredPermissions)
	return err
}

func validateConfigOwner(configType ConfigType, ownerSubjectID, ownerTeamID *uuid.UUID) error {
	if configType == ConfigTypeWorkspace {
		if ownerSubjectID != nil || ownerTeamID != nil {
			return ErrAppOwnerUnexpected
		}
		return nil
	}
	if !validAppOwner(ownerSubjectID, ownerTeamID) {
		return ErrAppOwnerRequired
	}
	return nil
}

func validAppOwner(ownerSubjectID, ownerTeamID *uuid.UUID) bool {
	subjectSet := ownerSubjectID != nil && *ownerSubjectID != uuid.Nil
	teamSet := ownerTeamID != nil && *ownerTeamID != uuid.Nil
	return subjectSet != teamSet
}

func normalizeRequiredPermissions(raw json.RawMessage) (json.RawMessage, int, error) {
	canonical, requirements, err := accesscontrol.NormalizeRequiredPermissions(raw)
	if err != nil || len(requirements) == 0 {
		return nil, 0, ErrRequiredPermissions
	}
	return canonical, len(requirements), nil
}

func validateConfigIdentity(configKey string, configType ConfigType, sourceHash string) error {
	if strings.TrimSpace(configKey) == "" {
		return ErrConfigKeyRequired
	}
	if strings.TrimSpace(sourceHash) == "" {
		return ErrConfigHashRequired
	}
	if !validConfigType(configType) {
		return ErrConfigTypeInvalid
	}
	return nil
}

// validConfigType centralizes the persisted enum so reads and writes cannot
// accidentally accept different config kinds as the product grows.
func validConfigType(configType ConfigType) bool {
	return configType == ConfigTypeWorkspace || configType == ConfigTypeSDK || configType == ConfigTypeMCP || configType == ConfigTypeUnifiedApp || configType == ConfigTypeWebhook
}

func normalizeJSONObject(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return json.RawMessage("{}"), nil
	}
	if !json.Valid(raw) {
		return nil, ErrConfigJSONInvalid
	}
	trimmed := bytes.TrimSpace(raw)
	if trimmed[0] != '{' {
		return nil, ErrConfigJSONObjectRequired
	}
	return raw, nil
}

func normalizeJSONArray(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return json.RawMessage("[]"), nil
	}
	if !json.Valid(raw) {
		return nil, ErrConfigJSONInvalid
	}
	trimmed := bytes.TrimSpace(raw)
	if trimmed[0] != '[' {
		return nil, ErrConfigJSONArrayRequired
	}
	return raw, nil
}

// supersedePendingPlans preserves outstanding external outcomes even after a worker lease expires.
func supersedePendingPlans(ctx context.Context, tx pgx.Tx, configKey string) error {
	var planID uuid.UUID
	var activelyLeased bool
	err := tx.QueryRow(ctx, `
		SELECT id, apply_lease_id IS NOT NULL AND apply_lease_expires_at > NOW()
		FROM fused_config_plans
		WHERE config_key = $1 AND status = 'pending'
		FOR UPDATE
	`, configKey).Scan(&planID, &activelyLeased)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("CreateConfigPlan: lock pending plan: %w", err)
	}
	// An expired lease cannot prove an external mutation did not commit.
	var externalUnknown bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM fused_workspace_apply_steps WHERE plan_id=$1 AND status='running')`, planID).Scan(&externalUnknown); err != nil {
		return err
	}
	if activelyLeased || externalUnknown {
		return ErrConfigPlanApplyInProgress
	}
	_, err = tx.Exec(ctx, `
		UPDATE fused_config_plans
		SET status = 'superseded', superseded_at = NOW()
		WHERE id = $1 AND status = 'pending'
	`, planID)
	if err != nil {
		return fmt.Errorf("CreateConfigPlan: supersede pending plans: %w", err)
	}
	return nil
}

// insertConfigPlan captures the workspace revision alongside immutable reviewed plan identity.
func insertConfigPlan(ctx context.Context, tx pgx.Tx, params CreateConfigPlanParams) (*ConfigPlan, error) {
	row := tx.QueryRow(ctx, `
		INSERT INTO fused_config_plans (
			config_key, config_type, owner_subject_id, owner_team_id, source_hash, base_generation,
			actions, desired_state, resolved_payload, blockers, warnings, required_permissions, created_by, base_workspace_revision, workspace_apply_version
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, (SELECT revision FROM fused_workspace_apply_revision WHERE singleton=true), CASE WHEN $2='workspace' THEN 1 ELSE 0 END)
		RETURNING id, config_key, config_type, owner_subject_id, owner_team_id, source_hash, base_generation,
		          status, actions, desired_state, resolved_payload, blockers, warnings, required_permissions, revision,
		          created_by, created_at, applied_at, superseded_at
	`, params.ConfigKey, params.ConfigType, params.OwnerSubjectID, params.OwnerTeamID, params.SourceHash, params.BaseGeneration,
		params.Actions, params.DesiredState, params.ResolvedPayload, params.Blockers, params.Warnings, params.RequiredPermissions, params.CreatedBy)
	plan, err := scanConfigPlan(row)
	if err != nil {
		return nil, fmt.Errorf("CreateConfigPlan: insert: %w", err)
	}
	return plan, nil
}

func scanConfigState(row pgx.Row) (*ConfigState, error) {
	var state ConfigState
	var latestResourceID *uuid.UUID
	if err := row.Scan(
		&state.ID, &state.ConfigKey, &state.ConfigType, &state.OwnerSubjectID, &state.OwnerTeamID, &state.SourceHash,
		&state.Generation, &state.DesiredState, &state.ManagedResources, &latestResourceID,
		&state.UpdatedBy, &state.CreatedAt, &state.UpdatedAt,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("scan config state: %w", err)
	}
	state.LatestResourceID = latestResourceID
	return &state, nil
}

func scanConfigPlan(row pgx.Row) (*ConfigPlan, error) {
	var plan ConfigPlan
	var appliedAt, supersededAt sql.NullTime
	if err := row.Scan(
		&plan.ID, &plan.ConfigKey, &plan.ConfigType, &plan.OwnerSubjectID, &plan.OwnerTeamID, &plan.SourceHash,
		&plan.BaseGeneration, &plan.Status, &plan.Actions, &plan.DesiredState, &plan.ResolvedPayload,
		&plan.Blockers, &plan.Warnings, &plan.RequiredPermissions, &plan.Revision, &plan.CreatedBy, &plan.CreatedAt,
		&appliedAt, &supersededAt,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrConfigPlanNotFound
		}
		return nil, fmt.Errorf("scan config plan: %w", err)
	}
	plan.AppliedAt = nullableTime(appliedAt)
	plan.SupersededAt = nullableTime(supersededAt)
	return &plan, nil
}

func scanWorkspaceNotification(row pgx.Row) (*WorkspaceNotification, error) {
	var note WorkspaceNotification
	if err := row.Scan(
		&note.ID, &note.Type, &note.Severity, &note.Status,
		&note.ServiceID, &note.Version, &note.ConfigKey, &note.Message, &note.Metadata,
		&note.CreatedBy, &note.ResolvedBy, &note.CreatedAt, &note.UpdatedAt,
	); err != nil {
		return nil, fmt.Errorf("scan workspace notification: %w", err)
	}
	return &note, nil
}

func nullableTime(value sql.NullTime) *time.Time {
	if !value.Valid {
		return nil
	}
	return &value.Time
}

func selectConfigPlanSQL() string {
	return `
		SELECT id, config_key, config_type, owner_subject_id, owner_team_id, source_hash, base_generation,
		       status, actions, desired_state, resolved_payload, blockers, warnings, required_permissions, revision,
		       created_by, created_at, applied_at, superseded_at
		FROM fused_config_plans`
}

func configAttrs(configKey string, configType ConfigType) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.String("user_action", "config."+string(configType)),

		attribute.String("config_key", configKey),
		attribute.String("config_type", string(configType)),
	}
}
