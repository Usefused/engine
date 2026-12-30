package store

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/ratelimitpolicy"
)

var (
	ErrAppRuntimeNotFound                = errors.New("sdk scope not found")
	ErrSDKBucketImmutable                = errors.New("sdk bucket assignment is immutable")
	ErrBucketNotFound                    = errors.New("bucket not found")
	ErrBucketBound                       = errors.New("bucket is bound to an app")
	ErrDefaultBucketProtected            = errors.New("default bucket cannot be deleted")
	ErrAuthConnectionNotFound            = errors.New("auth connection not found")
	ErrInvalidAuthConnectionIdentity     = errors.New("invalid auth connection identity")
	ErrInvalidAuthConnectionRefreshClaim = errors.New("invalid auth connection refresh claim")
	ErrConnectSessionUnavailable         = errors.New("connect session not found or already used")
	ErrInvalidEncryptedAuthMaterial      = errors.New("invalid encrypted auth material")

	// App-family errors
	ErrAppFamilyNotFound              = errors.New("app family not found")
	ErrAppFamilyNotEmpty              = errors.New("app family still has active versions")
	ErrAppNotFound                    = errors.New("app not found")
	ErrAppVersionImmutable            = errors.New("app version is immutable: same version with changed source or scope")
	ErrAppDeactivated                 = errors.New("app is deactivated")
	ErrAppDeliveryModeMismatch        = errors.New("app delivery mode is immutable")
	ErrAppTokenNotFound               = errors.New("app token not found")
	ErrAppTokenNameConflict           = errors.New("a token with this name already exists for this app")
	ErrAppTokenBindingInvalid         = errors.New("app token binding is invalid or unavailable")
	ErrAppTombstoneExists             = errors.New("app version was deactivated and cannot be reused")
	ErrAppKindInvalid                 = errors.New("app kind is invalid")
	ErrAppFamilyKindMismatch          = errors.New("app kind does not match app family")
	ErrAPIFamilyLimitExceeded         = errors.New("API family limit exceeded")
	ErrUnifiedAppFamilyLimitExceeded  = errors.New("Unified App family limit exceeded")
	ErrSDKFamilyLimitExceeded         = errors.New("SDK family limit exceeded")
	ErrMCPFamilyLimitExceeded         = errors.New("MCP family limit exceeded")
	ErrSDKGenerationTransitionInvalid = errors.New("SDK generation transition is invalid")
	ErrAppStatusInvalid               = errors.New("app status is invalid")

	// ErrIdempotentExecutionNotFound means there's no unexpired cached
	// response for the given (app_id, idempotency key) -- the caller should
	// dispatch to the vendor normally.
	ErrIdempotentExecutionNotFound = errors.New("idempotent execution not found")
	// ErrIdempotencyKeyConflict means the idempotency key was reused with a
	// different request body than the cached one -- the caller reused a key
	// for a logically different request and must use a new one.
	ErrIdempotencyKeyConflict = errors.New("idempotency key reused with a different request body")
)

type AppRuntime struct {
	AccountID   uuid.UUID
	AppFamilyID uuid.UUID
	AppID       uuid.UUID
	ActiveAppID uuid.UUID
	// Exactly one owner is set: subject ownership by default or explicit team ownership.
	OwnerSubjectID     uuid.UUID
	OwnerTeamID        uuid.UUID
	Selections         []byte
	ScopeSchemaVersion int
	// BundleDigest pins the compiled Capability App bytes at apply time.
	BundleDigest string
	Status       AppStatus
	Kind         AppKind
	Name         string
	Description  string
	Version      string
	ConfigKey    string
	CreatedAt    time.Time
}

// --- Capability App family types ---

// AppFamily is the stable authorization and ownership boundary for a Capability App across all versions.
type AppFamily struct {
	AppFamilyID    uuid.UUID
	AccountID      uuid.UUID
	Kind           AppKind
	CanonicalName  string
	DisplayName    string
	TargetLanguage string
	OwnerSubjectID uuid.UUID
	OwnerTeamID    uuid.UUID
	ArchivedAt     *time.Time
	ArchivedBy     uuid.UUID
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// App is one immutable published version within a Capability App family.
type App struct {
	AppID                 uuid.UUID
	AppFamilyID           uuid.UUID
	AccountID             uuid.UUID
	Version               string
	ConfigKey             string
	SourceHash            string
	BundleDigest          string
	CapabilityHash        string
	CapabilityKeys        []string
	ScopeSchemaVersion    int
	Selections            []byte
	GeneratorVersion      string
	Status                AppStatus
	DeprecationMessage    string
	PlannedDeactivationAt *time.Time
	CreatedBy             uuid.UUID
	CreatedAt             time.Time
	ActivatedAt           *time.Time
	ExpectedFamilyKind    AppKind
}

// EngineInstallationStore is intentionally narrower than Store because the
// stable installation identity is needed only during process bootstrap.
type EngineInstallationStore interface {
	LoadEngineInstallationID(ctx context.Context) (uuid.UUID, error)
}

type Bucket struct {
	ID        uuid.UUID
	Name      string
	IsDefault bool
	CreatedAt time.Time
	UpdatedAt time.Time
}

type BucketSummary struct {
	Bucket
	SecretCount        int
	ValueCount         int
	ConnectedUserCount int
}

type BucketConnectSummary struct {
	BucketID                   uuid.UUID
	ApplicationCredentialCount int
	ConnectedUserCount         int
}

const (
	DefaultConnectBrandingDisplayName  = "Fused"
	DefaultConnectBrandingPrimaryColor = "#6941ff"
)

// ConnectBranding is the Engine-local presentation contract for hosted connect pages.
// URLs remain references only; the Engine never retrieves or proxies their content.
type ConnectBranding struct {
	DisplayName  string `json:"display_name"`
	LogoURL      string `json:"logo_url"`
	PrimaryColor string `json:"primary_color"`
	SupportURL   string `json:"support_url"`
	PrivacyURL   string `json:"privacy_url"`
}

// DefaultConnectBranding returns the compiled fallback used before customization.
func DefaultConnectBranding() ConnectBranding {
	return ConnectBranding{
		DisplayName:  DefaultConnectBrandingDisplayName,
		PrimaryColor: DefaultConnectBrandingPrimaryColor,
	}
}

type BucketServiceSummary struct {
	ServiceID                  uuid.UUID
	ServiceName                string
	SecretCount                int
	ValueCount                 int
	ApplicationCredentialCount int
	ConnectedUserCount         int
}

type BucketValue struct {
	ID         uuid.UUID
	BucketID   uuid.UUID
	ServiceID  uuid.UUID
	KeyName    string
	Location   string
	Value      string
	Mode       string
	SourceKind string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// WorkspaceConnectionProfile is one layer (baseline or override) of the
// workspace + service + service_version + auth_type profile identity. The
// effective profile is resolved in SQL (override wins over baseline when both
// exist) rather than by loading both layers into Go -- see
// plans/workspace_connection_profile_scope_plan.md, "Effective Profile Query".
type WorkspaceConnectionProfile struct {
	ID        uuid.UUID
	ServiceID uuid.UUID
	// ServiceVersionID pins the exact version this profile governs -- a
	// profile for one version never affects another, even for the same
	// service and auth type.
	ServiceVersionID uuid.UUID
	AuthType         string
	// Layer is "baseline" (pinned Registry/Fused publication) or "override"
	// (workspace-authored). Keeping them as separate rows, rather than one row
	// with an override flag, makes reset a targeted delete of the override
	// while the baseline stays in place as an always-available fallback.
	Layer             string
	RegistryProfileID *uuid.UUID
	ProfileRevision   int
	ProfileHash       string
	Provenance        string
	ProfileSnapshot   []byte
	// IsPublic records whether this profile was published to the Registry as a
	// public baseline (workspace.yaml connection_profiles[*].public: true).
	// Local bookkeeping only, so `fused sync` can round-trip the intent.
	IsPublic  bool
	CreatedAt time.Time
	UpdatedAt time.Time
}

// WorkspaceProfileRef identifies one workspace + service + service_version +
// auth_type tuple, independent of any bucket. This is the effective profile's
// full identity per the plan.
type WorkspaceProfileRef struct {
	ServiceID        uuid.UUID
	ServiceVersionID uuid.UUID
	AuthType         string
}

// WorkspaceConnectionBinding is the compiled runtime representation of one
// profile expression. It has no BucketID and no LocallyOverridden flag: the
// parent profile's Layer alone determines precedence, and routing bindings
// follow the same workspace-scoped identity as the profile that owns them.
type WorkspaceConnectionBinding struct {
	ID                    uuid.UUID
	ServiceID             uuid.UUID
	ServiceVersionID      uuid.UUID
	ProfileID             uuid.UUID
	SourceKind            string
	LiteralValue          *string
	SourcePath            *string
	TargetLocation        string
	TargetName            string
	OperationIDs          []string
	Mode                  string
	Provenance            string
	SourceProfileRevision *int
	CreatedAt             time.Time
	UpdatedAt             time.Time
}

// WorkspaceProfileReplacement groups one profile layer with the bindings it
// owns so workspace apply can reconcile many versions in one transaction.
type WorkspaceProfileReplacement struct {
	Profile  WorkspaceConnectionProfile
	Bindings []WorkspaceConnectionBinding
}

// WorkspaceProfileStore is kept separate from Store while rollout is in
// progress, allowing existing narrow test doubles to remain focused. Runtime
// paths require this capability and never fall back to broad bucket reads.
type WorkspaceProfileStore interface {
	// UpsertWorkspaceProfileOverride creates or updates the workspace override
	// layer and replaces its bindings in one transaction. Callers never choose
	// between create and update -- editing an effective profile is always an
	// upsert of the override, per the plan's product rules.
	UpsertWorkspaceProfileOverride(ctx context.Context, profile WorkspaceConnectionProfile, bindings []WorkspaceConnectionBinding) (*WorkspaceConnectionProfile, error)
	// ResetWorkspaceProfile deletes only the override layer (and its bindings,
	// via FK cascade); the baseline, if any, is left untouched so it becomes
	// the new effective profile without a Registry call.
	ResetWorkspaceProfile(ctx context.Context, serviceID, serviceVersionID uuid.UUID, authType string) error
	// GetEffectiveWorkspaceProfile resolves the override-if-present-else-
	// baseline precedence in one SQL query.
	GetEffectiveWorkspaceProfile(ctx context.Context, serviceID, serviceVersionID uuid.UUID, authType string) (*WorkspaceConnectionProfile, error)
	// GetEffectiveWorkspaceProfiles is GetEffectiveWorkspaceProfile's batched
	// sibling for workspace apply and multi-service UI/sync reads.
	GetEffectiveWorkspaceProfiles(ctx context.Context, refs []WorkspaceProfileRef) ([]WorkspaceConnectionProfile, error)
	// ListWorkspaceProfileBindings returns the effective profile's compiled
	// rows for admin/read views (no operation filtering).
	ListWorkspaceProfileBindings(ctx context.Context, serviceID, serviceVersionID uuid.UUID, authType string) ([]WorkspaceConnectionBinding, error)
	// ListWorkspaceBindingsForExecution filters by workspace, service, exact
	// version, auth type, and operation in one query -- the runtime dispatch
	// hot path. bucketID is accepted only to derive and enforce workspace
	// ownership through a join; it is not part of the profile identity.
	ListWorkspaceBindingsForExecution(ctx context.Context, bucketID, serviceID, serviceVersionID uuid.UUID, authType, operationID string) ([]WorkspaceConnectionBinding, error)
	// MarkWorkspaceProfilePublished sets is_public on the effective profile row
	// (override if present, else baseline) after a successful Registry publish.
	// A no-op (not an error) if no row exists yet for the tuple.
	MarkWorkspaceProfilePublished(ctx context.Context, serviceID, serviceVersionID uuid.UUID, authType string) error
}

// WorkspaceProfileBatchStore is required only by multi-version workspace
// apply; individual GraphQL edits retain the narrower WorkspaceProfileStore
// operation.
type WorkspaceProfileBatchStore interface {
	// ReconcileWorkspaceProfiles applies all replacements and deletes in one
	// transaction, keyed by workspace tuples rather than bucket tuples.
	ReconcileWorkspaceProfiles(ctx context.Context, replacements []WorkspaceProfileReplacement, deletes []WorkspaceProfileRef) error
}

// WorkspaceServiceVersionStatusStore exposes the exact activation check used
// by profile mutations without widening Store and every unrelated test double.
type WorkspaceServiceVersionStatusStore interface {
	IsWorkspaceServiceVersionActive(ctx context.Context, serviceID, serviceVersionID uuid.UUID) (bool, error)
}

// WorkspaceServiceVersionLookupStore resolves one exact activated version.
// Refresh uses this instead of listing a service's versions and filtering in
// Go, because a pinned refresh must never accidentally float to latest.
type WorkspaceServiceVersionLookupStore interface {
	GetWorkspaceServiceVersion(ctx context.Context, serviceID, serviceVersionID uuid.UUID) (*WorkspaceServiceVersion, error)
}

// WorkspaceServiceVersionContractBackfillStore lists active version rows whose
// Engine-local runtime snapshot is missing or lacks retained SDK generation authority.
// The bounded SQL query avoids listing every activation and filtering snapshots in Go.
type WorkspaceServiceVersionContractBackfillStore interface {
	ListWorkspaceServiceVersionsMissingContractSnapshots(ctx context.Context, limit int) ([]WorkspaceServiceVersion, error)
}

// WorkspaceExecutionPolicyOverride is a workspace-local declaration of
// rate_limit/retry_config/pagination/event_extraction_path/
// incoming_webhook_config for a service the workspace does not own or has not
// published. There is no Layer field here: a row existing always means
// "override" -- published provider values are read from the runtime contract
// snapshot and never duplicated into this table as a local baseline.
// ServiceVersionID nil scopes the row to the service default; set, it scopes
// to that one version.
type WorkspaceExecutionPolicyOverride struct {
	ID                    uuid.UUID
	ServiceID             uuid.UUID
	ServiceVersionID      *uuid.UUID
	RateLimit             *fusedobject.RateLimitConfig
	RetryConfig           *fusedobject.RetryConfig
	TimeoutMs             *int
	Pagination            *fusedobject.PaginationConfig
	EventExtractionPath   *string
	IncomingWebhookConfig *fusedobject.IncomingWebhookConfig
	// BaseURL is this workspace's local override for a wrong or missing
	// spec-derived base_url -- see LocalObjectCache.applyExecutionPolicyOverride,
	// which is where this takes effect.
	BaseURL         *string
	ServerVariables map[string]string
	// AfterHooks carries workspace-local ordered post-call PII tokenization hooks; never published to Registry.
	AfterHooks []fusedobject.AfterHookPolicy
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

type WorkspaceExecutionPolicyRef struct {
	ServiceID        uuid.UUID
	ServiceVersionID uuid.UUID
}

type WorkspaceExecutionPolicyBatchStore interface {
	GetEffectiveWorkspaceExecutionPolicyOverrides(ctx context.Context, refs []WorkspaceExecutionPolicyRef) (map[WorkspaceExecutionPolicyRef]*WorkspaceExecutionPolicyOverride, error)
}

type WorkspaceExecutionPolicyExactBatchStore interface {
	GetWorkspaceExecutionPolicyOverrides(ctx context.Context, refs []WorkspaceExecutionPolicyRef) (map[WorkspaceExecutionPolicyRef]*WorkspaceExecutionPolicyOverride, error)
}

// ProviderRateLimitStore coordinates provider quotas through one shared
// atomic AND decision. Production wires JetStream; PostgreSQL is only its
// eventual projection and cold recovery source.
type ProviderRateLimitStore interface {
	AcquireProviderRateLimit(ctx context.Context, request ratelimitpolicy.AcquireRequest) (ratelimitpolicy.Decision, error)
	ReleaseProviderRateLimit(ctx context.Context, request ratelimitpolicy.ReleaseRequest) error
	SyncProviderRateLimit(ctx context.Context, request ratelimitpolicy.SyncRequest) error
}

// WorkspaceExecutionPolicyStore is kept separate from Store for the same
// staged-rollout reason as WorkspaceProfileStore: the consolidated
// resolution point (and the plan-action wiring that writes overrides) can
// depend on this narrow surface without widening Store and every existing
// test double.
type WorkspaceExecutionPolicyStore interface {
	// UpsertWorkspaceExecutionPolicyOverride creates or updates the override row
	// for override.ServiceID (+ override.ServiceVersionID, if set). Callers
	// never choose between create and update -- editing a workspace's local
	// execution policy is always an upsert, same product rule as connection
	// profile overrides.
	UpsertWorkspaceExecutionPolicyOverride(ctx context.Context, override WorkspaceExecutionPolicyOverride) (*WorkspaceExecutionPolicyOverride, error)
	// GetEffectiveWorkspaceExecutionPolicyOverride resolves the
	// version-override-if-present-else-service-default precedence in one SQL
	// query, mirroring GetEffectiveWorkspaceProfile. Returns (nil, nil) when no
	// override exists at either tier -- the caller falls back to the runtime
	// contract snapshot in that case.
	GetEffectiveWorkspaceExecutionPolicyOverride(ctx context.Context, serviceID, serviceVersionID uuid.UUID) (*WorkspaceExecutionPolicyOverride, error)
	// ResetWorkspaceExecutionPolicyOverride deletes the override row at the
	// given tier (serviceVersionID nil targets the service-default row, set
	// targets that version's row). A no-op, not an error, if no row exists.
	ResetWorkspaceExecutionPolicyOverride(ctx context.Context, serviceID uuid.UUID, serviceVersionID *uuid.UUID) error
}

type WorkspaceSecretMeta struct {
	Exportable     bool
	ID             uuid.UUID
	BucketID       uuid.UUID
	ServiceID      uuid.UUID
	KeyName        string
	KeyNames       []string
	CredentialType string
	LastUsedAt     *time.Time
	ExpiresAt      *time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

type WorkspaceSecret struct {
	WorkspaceSecretMeta
	EncryptedDEK   string
	EncryptedValue string
}

// AppCredentialRequirement is the secret-free exact credential tuple an app
// plan needs to validate. SecretKeys contains storage identifiers only; values
// never cross this read-only readiness boundary.
type AppCredentialRequirement struct {
	ServiceID       uuid.UUID `json:"service_id"`
	AuthType        string    `json:"auth_type"`
	AuthName        string    `json:"auth_name"`
	SecretKeys      []string  `json:"secret_keys"`
	SourceServiceID uuid.UUID `json:"source_service_id,omitempty"`
	SourceAuthType  string    `json:"source_auth_type,omitempty"`
	SourceAuthName  string    `json:"source_auth_name,omitempty"`
}

// AppCredentialPresence reports only material that exists for one requested
// tuple. It deliberately excludes encrypted and plaintext credential columns.
type AppCredentialPresence struct {
	ServiceID  uuid.UUID
	AuthType   string
	AuthName   string
	Connected  bool
	SecretKeys []string
}

// AppBucketReadinessStore keeps app planning on one set-based query over the
// exact requested tuples, rather than listing a bucket and filtering secrets
// or connection configurations in Go.
type AppBucketReadinessStore interface {
	GetAppBucketCredentialPresence(ctx context.Context, bucketID uuid.UUID, requirements []AppCredentialRequirement) ([]AppCredentialPresence, error)
}

// SecretKeyAlternative describes one ordered OR branch. Required keys decide
// satisfiability; optional keys are returned only when the chosen branch has
// them, which lets optional Basic passwords remain useful without making them
// mandatory.
type SecretKeyAlternative struct {
	Required []string `json:"required"`
	Optional []string `json:"optional,omitempty"`
	// AuthNames pins every requested storage key to its reviewed scheme so
	// overlapping provider names cannot redirect a reference during SQL lookup.
	AuthNames map[string]string `json:"auth_names,omitempty"`
	// AuthTypes carries the canonical family reviewed with each key so an
	// immutable-version change cannot reinterpret referenced credential material.
	AuthTypes map[string]string `json:"auth_types,omitempty"`
	// Source fields rebase one app-owned credential family without a workspace-global reference edge.
	SourceServiceID uuid.UUID `json:"source_service_id,omitempty"`
	SourceAuthType  string    `json:"source_auth_type,omitempty"`
	SourceAuthName  string    `json:"source_auth_name,omitempty"`
}

// WorkspaceServiceBatchRemovalStore removes one desired membership set in a statement.
type WorkspaceServiceBatchRemovalStore interface {
	RemoveWorkspaceServices(ctx context.Context, serviceIDs []uuid.UUID) error
}

// WorkspaceConnectSyncStore exposes effective profile snapshots to changelog matching.
type WorkspaceConnectSyncStore interface {
	// ListWorkspaceConnectProfiles returns the effective (override-if-present-
	// else-baseline) profile for every active service version in the
	// workspace, in one query. CLI sync (Batch 6) reads this independently of
	// bucket credential material, since profiles are no longer bucket-owned.
	ListWorkspaceConnectProfiles(ctx context.Context) ([]WorkspaceConnectionProfile, error)
}

// WorkspaceServiceCapacityStore projects the post-apply service count in one
// database query. Declarative state can lag a successful import activation,
// so entitlement decisions must compare against live service identities.
type WorkspaceServiceCapacityStore interface {
	CountProjectedActiveServices(ctx context.Context, desiredIDs, removableIDs []uuid.UUID) (current, projected int, err error)
}

type AuthConnection struct {
	ID                        uuid.UUID
	BucketID                  uuid.UUID
	ServiceID                 uuid.UUID
	ServiceVersionID          uuid.UUID
	EndUserRef                string
	CreatedByAppID            uuid.UUID
	AuthType                  string
	AuthName                  string
	CredentialSourceServiceID uuid.UUID
	CredentialSourceAuthType  string
	CredentialSourceAuthName  string
	// ManagedAuth is true only when the connecting app's config explicitly
	// referenced ${fused.bucket.auth.<service>.<authName>} -- never set as
	// a fallback when no local application credentials exist.
	ManagedAuth           bool
	EncryptedDEK          string
	EncryptedAccessToken  string
	EncryptedRefreshToken string
	EncryptedIDToken      string
	TokenType             string
	Scopes                []string
	ScopeSource           string
	Issuer                string
	Subject               string
	IdentityClaims        []byte
	ExpiresAt             *time.Time
	RefreshTokenExpiresAt *time.Time
	LastUsedAt            *time.Time
	LastRefreshAttemptAt  *time.Time
	LastRefreshedAt       *time.Time
	RefreshRetryNotBefore *time.Time
	RefreshState          string
	// Failure metadata is deliberately limited to stable codes and OTEL
	// correlation; raw provider responses and user identifiers do not belong here.
	LastFailureCode    string
	LastFailureAt      *time.Time
	LastFailureTraceID string
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// AuthConnectionRefreshClaim carries the private CAS token beside, rather than
// inside, the user-facing connection model so lease material cannot leak into
// GraphQL projections that expose AuthConnection fields.
type AuthConnectionRefreshClaim struct {
	Connection     AuthConnection
	LeaseToken     uuid.UUID
	LeaseExpiresAt time.Time
}

// AuthConnectionRefreshStore is the narrow persistence boundary shared by the
// background worker and request-time fallback refresh coordinator.
type AuthConnectionRefreshStore interface {
	ClaimAuthConnectionsForRefresh(ctx context.Context, cutoff, passStartedAt, now, leaseExpiresAt time.Time, limit int) ([]AuthConnectionRefreshClaim, error)
	TryClaimAuthConnectionRefresh(ctx context.Context, id uuid.UUID, now, leaseExpiresAt time.Time) (*AuthConnectionRefreshClaim, error)
	CompleteAuthConnectionRefresh(ctx context.Context, id, leaseToken uuid.UUID, refreshed AuthConnection, refreshedAt time.Time) (*AuthConnection, bool, error)
	ReleaseAuthConnectionRefresh(ctx context.Context, id, leaseToken uuid.UUID, retryNotBefore time.Time, failureCode, traceID string, failedAt time.Time) (bool, error)
	MarkAuthConnectionReconnectRequired(ctx context.Context, id, leaseToken uuid.UUID, failureCode, traceID string, failedAt time.Time) (bool, error)
	GetAuthConnectionByID(ctx context.Context, id uuid.UUID) (*AuthConnection, error)
}

type ConnectSession struct {
	ID                        uuid.UUID
	BucketID                  uuid.UUID
	ServiceID                 uuid.UUID
	ServiceVersionID          uuid.UUID
	AuthType                  string
	AuthName                  string
	CredentialSourceServiceID uuid.UUID
	CredentialSourceAuthType  string
	CredentialSourceAuthName  string
	ManagedAuth               bool
	RedirectURI               string
	EndUserRef                string
	StateHash                 string
	NonceHash                 string
	EncryptedDEK              string
	EncryptedPKCEVerifier     string
	CreatedByAppID            uuid.UUID
	ReturnURL                 string
	ResourceInputJSON         []byte
	RequestedScopes           []string
	ExpiresAt                 time.Time
	UsedAt                    *time.Time
	CreatedAt                 time.Time
}

// ConnectInputSession is a one-time browser handoff used only when a caller
// omitted required, non-secret provider routing fields. The raw browser token
// is never persisted; completing this row and creating the OAuth session is
// one atomic store operation.
type ConnectInputSession struct {
	ID                        uuid.UUID
	BucketID                  uuid.UUID
	ServiceID                 uuid.UUID
	AuthType                  string
	AuthName                  string
	CredentialSourceServiceID uuid.UUID
	CredentialSourceAuthType  string
	CredentialSourceAuthName  string
	ManagedAuth               bool
	ContractHash              string
	EndUserRef                string
	TokenHash                 string
	CreatedByAppID            uuid.UUID
	ReturnURL                 string
	ResourceInputJSON         []byte
	RequestedScopes           []string
	ExpiresAt                 time.Time
	UsedAt                    *time.Time
	CreatedAt                 time.Time
}

// ConnectionResource is non-secret provider context discovered for one
// connected user. Provider tokens remain exclusively on AuthConnection.
type ConnectionResource struct {
	ID                 uuid.UUID
	ConnectionID       uuid.UUID
	BucketID           uuid.UUID
	ServiceID          uuid.UUID
	ProviderResourceID string
	ResourceType       string
	DisplayName        string
	BaseURL            string
	MetadataJSON       []byte
	Scopes             []string
	IsDefault          bool
	IsActive           bool
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

type Store interface {
	// BootstrapWorkspace initializes the Engine's one local workspace after a
	// successful Registry handshake. It is idempotent for the owning account
	// and returns ErrWorkspaceOwnerMismatch for any other account.
	BootstrapWorkspace(ctx context.Context, accountID uuid.UUID, name string) (uuid.UUID, error)
	// GetConnectBranding reads the singleton workspace branding in one query.
	GetConnectBranding(ctx context.Context) (ConnectBranding, error)
	// UpsertConnectBranding replaces the singleton workspace branding atomically.
	UpsertConnectBranding(ctx context.Context, branding ConnectBranding) (ConnectBranding, error)
	// AddWorkspaceServiceVersion captures
	// the cached service name (for offline resilience) and the account that
	// triggered the add (for the compliance audit trail).
	AddWorkspaceServiceVersion(ctx context.Context, serviceID uuid.UUID, serviceSlug string, version string, serviceVersionID uuid.UUID, serviceName string, addedBy uuid.UUID) error
	EnableWorkspaceServiceVersion(ctx context.Context, serviceID uuid.UUID, version string, serviceVersionID uuid.UUID, enabledBy uuid.UUID) error
	DisableWorkspaceServiceVersion(ctx context.Context, serviceID uuid.UUID, version string) error
	ListWorkspaceServiceVersions(ctx context.Context, serviceID uuid.UUID) ([]WorkspaceServiceVersion, error)
	// ListWorkspaceServiceVersionsForServices is ListWorkspaceServiceVersions's batched
	// sibling: workspace/SDK config plan callers that need every enabled
	// service version call this once instead of looping
	// ListWorkspaceServiceVersions per service.
	ListWorkspaceServiceVersionsForServices(ctx context.Context, serviceIDs []uuid.UUID) (map[uuid.UUID][]WorkspaceServiceVersion, error)
	GetLatestWorkspaceServiceVersion(ctx context.Context, accountID uuid.UUID, serviceID uuid.UUID) (string, error)
	// GetLatestWorkspaceServiceVersionID is GetLatestWorkspaceServiceVersion's
	// sibling returning the service_version_id UUID instead of the version
	// name -- callers that need to key a snapshot/cache lookup (which is
	// keyed by service_version_id, not name) use this one.
	GetLatestWorkspaceServiceVersionID(ctx context.Context, accountID uuid.UUID, serviceID uuid.UUID) (uuid.UUID, error)
	GetLatestWorkspaceServiceVersionByWorkspace(ctx context.Context, serviceID uuid.UUID) (string, error)
	GetLatestWorkspaceServiceVersionIDByWorkspace(ctx context.Context, serviceID uuid.UUID) (uuid.UUID, error)
	GetAppRuntime(ctx context.Context, appID uuid.UUID) (*AppRuntime, error)
	ListAppRuntimes(ctx context.Context, appIDs []uuid.UUID) (map[uuid.UUID]*AppRuntime, error)

	// --- Capability App family methods ---

	// AppFamily CRUD
	CreateOrGetAppFamily(ctx context.Context, family AppFamily) (*AppFamily, bool, error)
	GetAppFamily(ctx context.Context, appFamilyID uuid.UUID) (*AppFamily, error)
	GetAppFamilyByIdentity(ctx context.Context, accountID uuid.UUID, kind, canonicalName string) (*AppFamily, error)
	AppFamilyHasHistory(ctx context.Context, appFamilyID uuid.UUID) (bool, error)
	ListAppFamilies(ctx context.Context, accountID uuid.UUID, kind string, limit, offset int) ([]AppFamily, int, error)
	ArchiveAppFamily(ctx context.Context, accountID, appFamilyID uuid.UUID) error

	// App (version) CRUD
	PublishAppVersion(ctx context.Context, app App) (*App, bool, error)
	GetApp(ctx context.Context, appID uuid.UUID) (*App, error)
	GetAppByFamilyAndVersion(ctx context.Context, appFamilyID uuid.UUID, version string) (*App, error)
	ListApps(ctx context.Context, appFamilyID uuid.UUID) ([]App, error)

	// App lifecycle
	DeprecateApp(ctx context.Context, appID uuid.UUID, message string, plannedDeactivationAt *time.Time) error
	UndeprecateApp(ctx context.Context, appID uuid.UUID) error
	DeactivateAppVersion(ctx context.Context, appID, deactivatedBy uuid.UUID) error

	// App tombstones
	AppTombstoneExists(ctx context.Context, appFamilyID uuid.UUID, version string) (bool, error)

	// License-tier count queries (single-row, no pagination).
	// Implementations must keep the query scoped to the calling workspace.
	CountBuckets(ctx context.Context) (int, error)
	GetAppFamilyQuotaUsage(ctx context.Context, accountID uuid.UUID, kind, canonicalName string) (AppFamilyQuotaUsage, error)
	CountActiveServices(ctx context.Context) (int, error)

	// Bucket methods
	CreateBucket(ctx context.Context, name string, isDefault bool) (*Bucket, error)
	ListBuckets(ctx context.Context) ([]Bucket, error)
	GetBucketsByNames(ctx context.Context, names []string) ([]Bucket, error)
	ListBucketSummaries(ctx context.Context, limit, offset int) ([]BucketSummary, int, error)
	ListAuthorizedBucketSummaries(ctx context.Context, scope accesscontrol.AuthorizedScope, limit, offset int) ([]BucketSummary, int, error)
	GetBucketSummary(ctx context.Context, bucketID uuid.UUID) (*BucketSummary, error)
	GetBucket(ctx context.Context, bucketID uuid.UUID) (*Bucket, error)
	GetBucketByName(ctx context.Context, name string) (*Bucket, error)
	DeleteBucket(ctx context.Context, name string, authorizedBucketID uuid.UUID) error

	// Bucket Value methods
	UpsertBucketValue(ctx context.Context, val BucketValue) error
	GetBucketValues(ctx context.Context, bucketID, serviceID uuid.UUID, keyNames []string) ([]BucketValue, error)
	ListBucketValues(ctx context.Context, bucketID uuid.UUID) ([]BucketValue, error)
	ListBucketValuePage(ctx context.Context, bucketID uuid.UUID, limit, offset int) ([]BucketValue, int, error)
	ListBucketValuesForBuckets(ctx context.Context, bucketIDs []uuid.UUID) ([]BucketValue, error)
	DeleteBucketValue(ctx context.Context, bucketID uuid.UUID, serviceID uuid.UUID, keyName string) error

	// Reveal reads bypass runtime caches so policy revocation is effective on the next request.
	GetExportableSecret(ctx context.Context, bucketID, secretID uuid.UUID) (*WorkspaceSecret, error)
	SetSecretExportable(ctx context.Context, bucketID, secretID uuid.UUID, exportable bool) (bool, error)

	// Workspace Secret methods
	UpsertSecret(ctx context.Context, secret WorkspaceSecret) error
	// UpsertSecrets is the transactional sibling for credential families that
	// must rotate together, such as mTLS cert/key and basic username/password.
	UpsertSecrets(ctx context.Context, secrets []WorkspaceSecret) error
	DeleteSecret(ctx context.Context, bucketID uuid.UUID, serviceID uuid.UUID, keyName string) error
	DeleteSecrets(ctx context.Context, bucketID uuid.UUID, serviceID uuid.UUID, keyNames []string) error
	ListSecretMeta(ctx context.Context, bucketID uuid.UUID) ([]WorkspaceSecretMeta, error)
	ListSecretMetaPage(ctx context.Context, bucketID uuid.UUID, limit, offset int) ([]WorkspaceSecretMeta, int, error)
	// ListSecretsForBucket loads the secrets for a specific bucket and service.
	ListSecretsForBucket(ctx context.Context, bucketID, serviceID uuid.UUID) ([]WorkspaceSecret, error)
	ListSecretsForBuckets(ctx context.Context, bucketIDs []uuid.UUID, serviceID uuid.UUID) ([]WorkspaceSecret, error)
	// GetSecret fetches a single secret by its natural key (bucket + service + key_name).
	// Intended for point lookups that do not require an app identity, such as
	// webhook signing keys.
	GetSecret(ctx context.Context, bucketID, serviceID uuid.UUID, keyName string) (*WorkspaceSecret, error)
	// GetSecrets fetches a bounded exact key set for hot-path auth resolution.
	GetSecrets(ctx context.Context, bucketID, serviceID uuid.UUID, keyNames []string) ([]WorkspaceSecret, error)
	// GetFirstCompleteSecretSet selects the earliest fully present auth
	// alternative and returns only that branch's encrypted values in one query.
	GetFirstCompleteSecretSet(ctx context.Context, bucketID, serviceID uuid.UUID, alternatives []SecretKeyAlternative) ([]WorkspaceSecret, error)

	// Connect auth methods. User auth is bucket-attached rather than SDK-
	// attached so newly generated SDKs can reuse connected users by linking to
	// the same credential bucket.
	GetBucketConnectSummary(ctx context.Context, bucketID uuid.UUID) (*BucketConnectSummary, error)
	UpsertAuthConnection(ctx context.Context, conn AuthConnection) (*AuthConnection, error)
	GetAuthConnection(ctx context.Context, bucketID, serviceID uuid.UUID, endUserRef, authName string) (*AuthConnection, error)
	GetAuthConnectionByIDForBuckets(ctx context.Context, id uuid.UUID, bucketIDs []uuid.UUID) (*AuthConnection, error)
	GetAuthConnectionsByIDs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]AuthConnection, error)
	ListAuthConnections(ctx context.Context, bucketID uuid.UUID, serviceID *uuid.UUID, endUserRef string) ([]AuthConnection, error)
	// ListAuthConnectionsPage treats whole-service and exact-version filters as one server-paginated union.
	ListAuthConnectionsPage(ctx context.Context, bucketID uuid.UUID, serviceIDs, serviceVersionIDs []uuid.UUID, endUserRef string, limit, offset int) ([]AuthConnection, int, error)
	DeleteAuthConnection(ctx context.Context, bucketID, id uuid.UUID) error
	TouchAuthConnectionLastUsed(ctx context.Context, id uuid.UUID, usedAt time.Time) error
	// RecordAuthConnectionFailure updates only sanitized operational metadata so
	// observing a provider response cannot overwrite connection credentials.
	RecordAuthConnectionFailure(ctx context.Context, id uuid.UUID, code, traceID string, failedAt time.Time) error
	CreateConnectSession(ctx context.Context, session ConnectSession) (*ConnectSession, error)
	GetConnectSessionByStateHash(ctx context.Context, stateHash string) (*ConnectSession, error)
	MarkConnectSessionUsed(ctx context.Context, stateHash string, usedAt time.Time) error
	CreateConnectInputSession(ctx context.Context, session ConnectInputSession) (*ConnectInputSession, error)
	GetActiveConnectInputSessionByTokenHash(ctx context.Context, tokenHash string) (*ConnectInputSession, error)
	CompleteConnectInputSession(ctx context.Context, tokenHash, contractHash string, usedAt time.Time, session ConnectSession) (*ConnectSession, error)
	DeleteExpiredConnectSessions(ctx context.Context, before time.Time) (int64, error)
	// UpsertAuthConnectionAndReconcileResources commits callback credentials and
	// their authoritative routing projection in one required transaction.
	UpsertAuthConnectionAndReconcileResources(ctx context.Context, conn AuthConnection, resources []ConnectionResource) (*AuthConnection, []ConnectionResource, error)
	// ReconcileConnectionResources atomically upserts the latest authoritative
	// discovery result and deactivates resources the provider no longer returns.
	ReconcileConnectionResources(ctx context.Context, connectionID uuid.UUID, resources []ConnectionResource) ([]ConnectionResource, error)
	GetConnectionResourceForExecution(ctx context.Context, connectionID uuid.UUID, resourceID *uuid.UUID) (*ConnectionResource, int, error)
	ListConnectionResources(ctx context.Context, connectionID uuid.UUID) ([]ConnectionResource, error)
	SetDefaultConnectionResource(ctx context.Context, connectionID, resourceID uuid.UUID) (*ConnectionResource, error)

	// GetWorkspaceIDForAccount resolves the singleton workspace without side
	// effects and verifies that it belongs to the authenticated account.
	VerifyWorkspaceOwner(ctx context.Context, accountID uuid.UUID) error

	// ListWorkspaceServices returns all services the workspace has added.
	// Used heavily internally when pagination is unnecessary.
	ListWorkspaceServices(ctx context.Context, names []string) ([]WorkspaceService, error)
	ListAuthorizedWorkspaceServices(ctx context.Context, scope accesscontrol.AuthorizedScope, names []string) ([]WorkspaceService, error)

	// ListWorkspaceServicesPage returns a paginated slice of workspace services
	// along with the total count matching the names filter.
	ListWorkspaceServicesPage(ctx context.Context, names []string, limit, offset int) ([]WorkspaceService, int, error)
	ListAuthorizedWorkspaceServicesPage(ctx context.Context, scope accesscontrol.AuthorizedScope, names []string, limit, offset int) ([]WorkspaceService, int, error)
	// Search retains exact names filters while matching free text within authorized service names and slugs.
	SearchAuthorizedWorkspaceServicesPage(ctx context.Context, scope accesscontrol.AuthorizedScope, names []string, search string, limit, offset int) ([]WorkspaceService, int, error)
	ResolveWorkspaceServiceIDsByKeys(ctx context.Context, keys []string) (map[string]uuid.UUID, error)
	ListBucketServiceSummaries(ctx context.Context, bucketID uuid.UUID, search string, limit, offset int) ([]BucketServiceSummary, int, error)
	ListAuthorizedBucketServiceSummaries(ctx context.Context, bucketID uuid.UUID, scope accesscontrol.AuthorizedScope, search string, limit, offset int) ([]BucketServiceSummary, int, error)
	// RemoveWorkspaceService removes the workspace-service row.
	// Returns ErrWorkspaceServiceNotFound if no such row exists.
	RemoveWorkspaceService(ctx context.Context, serviceID uuid.UUID) error
	// IsWorkspaceServiceEnabled is a targeted single-row existence check -- not
	// ListWorkspaceServices's full fetch -- for callers that only need a yes/no answer.
	IsWorkspaceServiceEnabled(ctx context.Context, serviceID uuid.UUID) (bool, error)

	BatchCreateEngineExecutionEvents(ctx context.Context, events []models.EngineExecutionEvent) error
	// BatchCreateEngineExecutionEventsAndUsage atomically persists receipts and event-ID-deduplicated commercial counters.
	BatchCreateEngineExecutionEventsAndUsage(ctx context.Context, events []models.EngineExecutionEvent, aggregateUsage bool) error
	DeleteEngineExecutionEventsBefore(ctx context.Context, before time.Time, limit int) (int64, error)
	ListEngineExecutionEventsByService(ctx context.Context, filter EngineExecutionFilter) ([]models.EngineExecutionEvent, int64, error)
	GetEngineExecutionAnalyticsByService(ctx context.Context, filter EngineExecutionFilter) (models.EngineExecutionAnalytics, error)
	GetWorkspaceExecutionAnalytics(ctx context.Context, accountID uuid.UUID, startDate, endDate time.Time) (models.WorkspaceExecutionAnalytics, error)
	ListUnprojectedPublicInsightServiceIDs(ctx context.Context, before time.Time, limit int) ([]uuid.UUID, error)
	ProjectPublicServiceInsightReports(ctx context.Context, reportableServiceIDs []uuid.UUID, before time.Time, eventLimit int) (int64, error)
	ListPendingPublicServiceInsightReports(ctx context.Context, limit int, now time.Time) ([]models.PublicServiceInsightReport, error)
	MarkPublicServiceInsightReportResults(ctx context.Context, results []models.PublicServiceInsightReportResult, at time.Time) error
	MarkPublicServiceInsightReportDeliveryFailure(ctx context.Context, reportIDs []uuid.UUID, errorCode string, at time.Time) error

	// Webhook activity is projected from the canonical execution-event table.
	// Both reads keep account and service scoping in SQL so tenant isolation is
	// enforced by the data access boundary, not by filtering returned rows.
	ListWebhookEventsByService(ctx context.Context, accountID, serviceID uuid.UUID, eventName string, limit, offset int, startDate, endDate *time.Time) ([]models.WebhookEvent, int64, error)
	GetWebhookAnalytics(ctx context.Context, accountID, serviceID uuid.UUID, eventName string, startDate, endDate *time.Time) (models.WebhookAnalytics, error)

	// GetServiceChangelogCursor returns the poll cursor for one service.
	// see plans/plan-service-changelog.md's "## Phase 2" for why this is one
	// row per service (an explicit, deliberate trade-off) rather than a
	// single global cursor. Returns the epoch (matching the column's own
	// DEFAULT 'epoch') if no row exists yet, so a newly activated service's
	// first-ever poll fetches its entire history instead of erroring.
	GetServiceChangelogCursor(ctx context.Context, serviceID uuid.UUID) (time.Time, error)
	// UpsertServiceChangelogCursor advances one service's poll cursor.
	// Callers must pass the max registry_created_at among the rows actually
	// returned by that poll, never wall-clock time -- using wall-clock time
	// could skip a row whose async insert on the Registry side lands after
	// the poll but is timestamped before it (see the plan doc's race
	// explanation).
	UpsertServiceChangelogCursor(ctx context.Context, serviceID uuid.UUID, lastCheckedAt time.Time) error
	// InsertServiceChangelogCacheEntries idempotently inserts fetched rows
	// into fused_service_changelog_cache, keyed on registry_changelog_id
	// (entry.ID) -- ON CONFLICT DO NOTHING, so re-fetching the same row after
	// a crash between insert and cursor advance never duplicates it.
	InsertServiceChangelogCacheEntries(ctx context.Context, entries []models.ServiceChangelogEntry) error
}
