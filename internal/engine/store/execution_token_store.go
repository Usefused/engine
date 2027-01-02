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
	executionTokenDefaultListLimit = 200
	executionTokenMaxListLimit     = 1000
)

var (
	// ErrTokenPolicyNotFound indicates no named token policy matches the requested identity.
	ErrTokenPolicyNotFound = errors.New("token policy not found")
	// ErrTokenPolicyNameConflict indicates another token policy already owns that unique name.
	ErrTokenPolicyNameConflict = errors.New("token policy name already exists")
	// ErrTokenPolicyInvalid indicates a token policy failed structural or reference validation.
	ErrTokenPolicyInvalid = errors.New("token policy is invalid")
	// ErrExecutionTokenNotFound indicates no matching active or persisted execution token exists.
	ErrExecutionTokenNotFound = errors.New("execution token not found")
	// ErrExecutionTokenInvalid indicates an execution token payload violates persistence invariants.
	ErrExecutionTokenInvalid = errors.New("execution token is invalid")
	// ErrExecutionTokenBindingInvalid indicates a fixed end-user connection or resource binding cannot be admitted.
	ErrExecutionTokenBindingInvalid = errors.New("execution token binding is invalid or unavailable")
	// ErrExecutionTokenDelegationForbidden indicates a token is ineligible to mint depth-1 substitute tokens.
	ErrExecutionTokenDelegationForbidden = errors.New("execution token delegation is forbidden")
	// ErrExecutionTokenHashConflict indicates a duplicate token digest collided at persistence.
	ErrExecutionTokenHashConflict = errors.New("execution token hash already exists")
	// ErrExecutionTokenGrantNotApproved indicates the backing Execution Grant is not approved or has been revoked.
	ErrExecutionTokenGrantNotApproved = errors.New("execution grant is not approved")
	// ErrExecutionTokenGrantStaticDisabled indicates the backing Execution Grant forbids issuing static tokens.
	ErrExecutionTokenGrantStaticDisabled = errors.New("execution grant does not allow static tokens")
	// ErrExecutionTokenGrantDeveloperMintDisabled indicates the backing Execution Grant forbids developer minting.
	ErrExecutionTokenGrantDeveloperMintDisabled = errors.New("execution grant does not allow developer mint")
)

// ExecutionTokenMintMode classifies how a root execution token was minted under an Execution Grant
// so the FOR SHARE transaction check enforces the exact policy flag (static, developer mint, or OIDC exchange).
type ExecutionTokenMintMode string

const (
	// ExecutionTokenMintStatic marks break-glass/static tokens issued via POST /v1/grants/{grant}/tokens.
	ExecutionTokenMintStatic ExecutionTokenMintMode = ""
	// ExecutionTokenMintDeveloper marks short-lived opaque tokens minted via POST /v1/grants/{grant}/mint.
	ExecutionTokenMintDeveloper ExecutionTokenMintMode = "developer"
	// ExecutionTokenMintOIDC marks short-lived opaque tokens minted via POST /v1/tokens/exchange.
	ExecutionTokenMintOIDC ExecutionTokenMintMode = "oidc"
)

// ExecutionTokenExpiryCleaner prunes long-expired short-lived execution tokens from fused_execution_tokens.
type ExecutionTokenExpiryCleaner interface {
	CleanupExpiredTokens(ctx context.Context, retention time.Duration, limit int) (int64, error)
}

// ExecutionTokenBindingMode governs whether end-user OAuth connections are supplied dynamically
// per call or pinned immutably at token issuance.
type ExecutionTokenBindingMode string

const (
	ExecutionTokenBindingDynamic ExecutionTokenBindingMode = "dynamic"
	ExecutionTokenBindingFixed   ExecutionTokenBindingMode = "fixed"
)

// Valid reports whether the binding mode is one of the two schema-admitted values.
func (m ExecutionTokenBindingMode) Valid() bool {
	return m == ExecutionTokenBindingDynamic || m == ExecutionTokenBindingFixed
}

// ExecutionTokenStore exposes workspace execution-token and policy persistence without caching.
type ExecutionTokenStore interface {
	ExecutionTokens() ExecutionTokenRepository
}

// ExecutionTokenRepository owns durable persistence for Token Policies, Execution Tokens,
// depth-1 substitute tokens, fixed end-user bindings, and single-JOIN authorization lookups.
type ExecutionTokenRepository interface {
	CreatePolicy(ctx context.Context, policy TokenPolicy) (*TokenPolicy, error)
	GetPolicy(ctx context.Context, policyID uuid.UUID) (*TokenPolicy, error)
	GetPolicyByName(ctx context.Context, name string) (*TokenPolicy, error)
	ListPolicies(ctx context.Context) ([]TokenPolicy, error)
	UpdatePolicy(ctx context.Context, policy TokenPolicy) (*TokenPolicy, error)
	DeletePolicy(ctx context.Context, policyID uuid.UUID) error

	CreateRootToken(ctx context.Context, issue ExecutionTokenIssue) (*ExecutionToken, error)
	CreateSubstituteToken(ctx context.Context, issue ExecutionTokenIssue) (*ExecutionToken, error)
	GetToken(ctx context.Context, tokenID uuid.UUID) (*ExecutionToken, error)
	ListTokens(ctx context.Context, filter ExecutionTokenListFilter) ([]ExecutionToken, error)
	RevokeToken(ctx context.Context, tokenID uuid.UUID) (*ExecutionTokenRevocation, error)
	ListTokenBindings(ctx context.Context, tokenID uuid.UUID) ([]ExecutionTokenBinding, error)
	ResolveServiceIdentity(ctx context.Context, serviceRef string) (uuid.UUID, string, error)
	VerifyConnectionResource(ctx context.Context, authConnectionID, resourceID uuid.UUID) error
	ResolveBinding(ctx context.Context, lookup ExecutionTokenBindingLookup) (*ExecutionTokenBinding, error)

	AuthorizeToken(ctx context.Context, tokenHash string) (*AuthorizedExecutionToken, error)
}

// TokenPolicy persists a reviewed, reusable workspace execution-token template.
type TokenPolicy struct {
	ID                uuid.UUID
	Name              string
	OwnerSubjectID    *uuid.UUID
	OwnerTeamID       *uuid.UUID
	DefaultBucketID   *uuid.UUID
	ServiceBuckets    map[string]uuid.UUID
	WebhookBuckets    map[string]uuid.UUID
	AllowedOperations []string
	VersionPins       map[string]string
	AllowedEvents     []string
	AllowedTransports []string
	CanDelegate       bool
	MaxChildTTLSec    *int
	RateLimitRPM      *int
	ConcurrencyLimit  *int
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// ExecutionToken is the secret-free persisted metadata projection for a root or substitute token.
// Token hashes deliberately never appear on read models.
type ExecutionToken struct {
	ID                uuid.UUID
	Name              string
	PolicyID          *uuid.UUID
	GrantID           *uuid.UUID
	GrantRev          *int64
	ParentTokenID     *uuid.UUID
	PrincipalID       uuid.UUID
	DefaultBucketID   *uuid.UUID
	ServiceBuckets    map[string]uuid.UUID
	WebhookBuckets    map[string]uuid.UUID
	AllowedOperations []string
	VersionPins       map[string]string
	AllowedEvents     []string
	AllowedTransports        []string
	BindingMode              ExecutionTokenBindingMode
	VerifiedActorFingerprint string
	CanDelegate              bool
	MaxChildTTLSec    *int
	RateLimitRPM      *int
	ConcurrencyLimit  *int
	IssuedBySubject   *uuid.UUID
	ExpiresAt         *time.Time
	RevokedAt         *time.Time
	LastUsedAt        *time.Time
	CreatedAt         time.Time
}

// ExecutionTokenBinding pins one service authentication slot to an exact OAuth connection
// and optional active provider resource.
type ExecutionTokenBinding struct {
	TokenID          uuid.UUID  `json:"token_id"`
	ServiceID        uuid.UUID  `json:"service_id"`
	AuthName         string     `json:"auth_name"`
	AuthConnectionID uuid.UUID  `json:"auth_connection_id"`
	ResourceID       *uuid.UUID `json:"resource_id,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
}

// ExecutionTokenBindingLookup resolves a human-facing service and end-user reference into
// a verified fixed connection binding inside the SINGLE exact outbound bucket bound to that service.
type ExecutionTokenBindingLookup struct {
	DefaultBucketID *uuid.UUID
	ServiceBuckets  map[string]uuid.UUID
	ServiceRef      string
	AuthName        string
	EndUserRef      string
	ResourceID      *uuid.UUID
}

// ExecutionTokenIssue pairs the token metadata with its one-way SHA-256 verifier hash, bindings, and mint mode.
type ExecutionTokenIssue struct {
	Token     ExecutionToken
	TokenHash string
	Bindings  []ExecutionTokenBinding
	MintMode  ExecutionTokenMintMode
}

// ExecutionTokenListFilter bounds management queries over workspace execution tokens.
type ExecutionTokenListFilter struct {
	PolicyID       *uuid.UUID
	GrantID        *uuid.UUID
	ParentTokenID  *uuid.UUID
	IncludeRevoked bool
	IncludeExpired bool
	Limit          int
}

// ExecutionTokenRevocation carries the secret-free result of revoking a root or substitute token.
type ExecutionTokenRevocation struct {
	TokenID         uuid.UUID
	ParentTokenID   *uuid.UUID
	RevokedAt       time.Time
	RevokedChildren int64
	AlreadyRevoked  bool
}

// AuthorizedExecutionToken is returned by the hot-path single-JOIN lookup with active parent and Grant ceilings.
type AuthorizedExecutionToken struct {
	Token                  ExecutionToken
	Bindings               []ExecutionTokenBinding
	ParentExpiresAt        *time.Time
	ParentRateLimitRPM     *int
	ParentConcurrencyLimit *int
	GrantRateLimitRPM      *int
	GrantConcurrencyLimit  *int
}

type postgresExecutionTokens struct {
	db storeDatabase
}

// ExecutionTokens exposes the live PostgreSQL execution-token repository directly without caching.
func (s *postgresStore) ExecutionTokens() ExecutionTokenRepository {
	return &postgresExecutionTokens{db: s.db}
}

// CreatePolicy validates and persists a new named Token Policy atomically.
func (r *postgresExecutionTokens) CreatePolicy(ctx context.Context, policy TokenPolicy) (*TokenPolicy, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.token_policy.create")
	defer span.End()
	// Reject invalid policy definitions before opening a database transaction.
	if err := validateTokenPolicy(policy); err != nil {
		span.SetAttributes(attribute.String("outcome", "invalid"))
		return nil, err
	}
	// Assign a durable identity when the caller did not preallocate one.
	if policy.ID == uuid.Nil {
		policy.ID = uuid.New()
	}
	serviceBucketsJSON, webhookBucketsJSON, versionPinsJSON, err := marshalTokenJSONFields(policy.ServiceBuckets, policy.WebhookBuckets, policy.VersionPins)
	// Serialization failures must abort before touching Postgres.
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTokenPolicyInvalid, err)
	}
	tx, err := r.db.Begin(ctx)
	// Policy persistence and bucket existence verification share one transaction.
	if err != nil {
		return nil, fmt.Errorf("begin create token policy transaction: %w", err)
	}
	defer tx.Rollback(ctx)
	// Ensure every bucket ID referenced in JSONB maps exists because JSONB cannot hold SQL FKs.
	if err := verifyBucketsExistTx(ctx, tx, collectBoundBucketIDs(policy.DefaultBucketID, policy.ServiceBuckets, policy.WebhookBuckets)); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTokenPolicyInvalid, err)
	}
	row := tx.QueryRow(ctx, `
		INSERT INTO fused_token_policies (
			id, name, owner_subject_id, owner_team_id, default_bucket_id,
			service_buckets, webhook_buckets, allowed_operations, version_pins,
			allowed_events, allowed_transports, can_delegate,
			max_child_ttl_sec, rate_limit_rpm, concurrency_limit
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9,
			$10, $11, $12,
			$13, $14, $15
		)
		RETURNING id, name, owner_subject_id, owner_team_id, default_bucket_id,
		          service_buckets, webhook_buckets, allowed_operations, version_pins,
		          allowed_events, allowed_transports, can_delegate,
		          max_child_ttl_sec, rate_limit_rpm, concurrency_limit,
		          created_at, updated_at
	`, policy.ID, strings.TrimSpace(policy.Name), nullableUUIDPtr(policy.OwnerSubjectID),
		nullableUUIDPtr(policy.OwnerTeamID), nullableUUIDPtr(policy.DefaultBucketID),
		serviceBucketsJSON, webhookBucketsJSON, nonNilStrings(policy.AllowedOperations),
		versionPinsJSON, nonNilStrings(policy.AllowedEvents), nonNilStrings(policy.AllowedTransports),
		policy.CanDelegate, policy.MaxChildTTLSec, policy.RateLimitRPM, policy.ConcurrencyLimit)
	stored, err := scanTokenPolicy(row)
	// Translate unique-name and check-constraint violations into stable domain errors.
	if err != nil {
		return nil, mapTokenPolicyPGError(err)
	}
	// Commit only after both validation and insertion succeed.
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit create token policy: %w", err)
	}
	span.SetAttributes(attribute.String("outcome", "created"))
	return stored, nil
}

// GetPolicy loads one named Token Policy by its immutable UUID.
func (r *postgresExecutionTokens) GetPolicy(ctx context.Context, policyID uuid.UUID) (*TokenPolicy, error) {
	// Reject nil IDs immediately without issuing a wasted query.
	if policyID == uuid.Nil {
		return nil, ErrTokenPolicyNotFound
	}
	row := r.db.QueryRow(ctx, `
		SELECT id, name, owner_subject_id, owner_team_id, default_bucket_id,
		       service_buckets, webhook_buckets, allowed_operations, version_pins,
		       allowed_events, allowed_transports, can_delegate,
		       max_child_ttl_sec, rate_limit_rpm, concurrency_limit,
		       created_at, updated_at
		FROM fused_token_policies
		WHERE id = $1
	`, policyID)
	policy, err := scanTokenPolicy(row)
	// Absent rows map cleanly to the domain not-found error.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrTokenPolicyNotFound
	}
	return policy, err
}

// GetPolicyByName loads one named Token Policy by its exact unique name.
func (r *postgresExecutionTokens) GetPolicyByName(ctx context.Context, name string) (*TokenPolicy, error) {
	trimmed := strings.TrimSpace(name)
	// Reject empty policy lookups before querying Postgres.
	if trimmed == "" {
		return nil, ErrTokenPolicyNotFound
	}
	row := r.db.QueryRow(ctx, `
		SELECT id, name, owner_subject_id, owner_team_id, default_bucket_id,
		       service_buckets, webhook_buckets, allowed_operations, version_pins,
		       allowed_events, allowed_transports, can_delegate,
		       max_child_ttl_sec, rate_limit_rpm, concurrency_limit,
		       created_at, updated_at
		FROM fused_token_policies
		WHERE name = $1
	`, trimmed)
	policy, err := scanTokenPolicy(row)
	// Missing names return the canonical not-found sentinel.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrTokenPolicyNotFound
	}
	return policy, err
}

// ListPolicies returns bounded workspace Token Policies ordered newest-first.
func (r *postgresExecutionTokens) ListPolicies(ctx context.Context) ([]TokenPolicy, error) {
	rows, err := r.db.Query(ctx, `
		SELECT id, name, owner_subject_id, owner_team_id, default_bucket_id,
		       service_buckets, webhook_buckets, allowed_operations, version_pins,
		       allowed_events, allowed_transports, can_delegate,
		       max_child_ttl_sec, rate_limit_rpm, concurrency_limit,
		       created_at, updated_at
		FROM fused_token_policies
		ORDER BY created_at DESC, id DESC
		LIMIT $1
	`, executionTokenMaxListLimit)
	// Surface query errors rather than masquerading as an empty catalog.
	if err != nil {
		return nil, fmt.Errorf("list token policies: %w", err)
	}
	defer rows.Close()
	policies := make([]TokenPolicy, 0)
	for rows.Next() {
		policy, scanErr := scanTokenPolicy(rows)
		// Abort on any corrupt row so callers never observe a partial policy catalog.
		if scanErr != nil {
			return nil, scanErr
		}
		policies = append(policies, *policy)
	}
	return policies, rows.Err()
}

// UpdatePolicy replaces mutable policy fields for an existing Token Policy atomically.
func (r *postgresExecutionTokens) UpdatePolicy(ctx context.Context, policy TokenPolicy) (*TokenPolicy, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.token_policy.update")
	defer span.End()
	// Updates require an existing target identity and valid policy bounds.
	if policy.ID == uuid.Nil {
		return nil, ErrTokenPolicyNotFound
	}
	if err := validateTokenPolicy(policy); err != nil {
		return nil, err
	}
	serviceBucketsJSON, webhookBucketsJSON, versionPinsJSON, err := marshalTokenJSONFields(policy.ServiceBuckets, policy.WebhookBuckets, policy.VersionPins)
	// Reject unserializable map payloads before opening a transaction.
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTokenPolicyInvalid, err)
	}
	tx, err := r.db.Begin(ctx)
	// Bucket verification and update commit together in one transaction.
	if err != nil {
		return nil, fmt.Errorf("begin update token policy transaction: %w", err)
	}
	defer tx.Rollback(ctx)
	// Reject any bucket reference absent from fused_buckets.
	if err := verifyBucketsExistTx(ctx, tx, collectBoundBucketIDs(policy.DefaultBucketID, policy.ServiceBuckets, policy.WebhookBuckets)); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTokenPolicyInvalid, err)
	}
	row := tx.QueryRow(ctx, `
		UPDATE fused_token_policies
		SET name = $2,
		    owner_subject_id = $3,
		    owner_team_id = $4,
		    default_bucket_id = $5,
		    service_buckets = $6,
		    webhook_buckets = $7,
		    allowed_operations = $8,
		    version_pins = $9,
		    allowed_events = $10,
		    allowed_transports = $11,
		    can_delegate = $12,
		    max_child_ttl_sec = $13,
		    rate_limit_rpm = $14,
		    concurrency_limit = $15,
		    updated_at = NOW()
		WHERE id = $1
		RETURNING id, name, owner_subject_id, owner_team_id, default_bucket_id,
		          service_buckets, webhook_buckets, allowed_operations, version_pins,
		          allowed_events, allowed_transports, can_delegate,
		          max_child_ttl_sec, rate_limit_rpm, concurrency_limit,
		          created_at, updated_at
	`, policy.ID, strings.TrimSpace(policy.Name), nullableUUIDPtr(policy.OwnerSubjectID),
		nullableUUIDPtr(policy.OwnerTeamID), nullableUUIDPtr(policy.DefaultBucketID),
		serviceBucketsJSON, webhookBucketsJSON, nonNilStrings(policy.AllowedOperations),
		versionPinsJSON, nonNilStrings(policy.AllowedEvents), nonNilStrings(policy.AllowedTransports),
		policy.CanDelegate, policy.MaxChildTTLSec, policy.RateLimitRPM, policy.ConcurrencyLimit)
	updated, err := scanTokenPolicy(row)
	// Absent policies return ErrTokenPolicyNotFound; unique collisions return ErrTokenPolicyNameConflict.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrTokenPolicyNotFound
	}
	if err != nil {
		return nil, mapTokenPolicyPGError(err)
	}
	// Commit only after the updated policy row has been materialized cleanly.
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit update token policy: %w", err)
	}
	span.SetAttributes(attribute.String("outcome", "updated"))
	return updated, nil
}

// DeletePolicy removes a Token Policy by ID; issued tokens retain their snapshotted scope with policy_id = NULL.
func (r *postgresExecutionTokens) DeletePolicy(ctx context.Context, policyID uuid.UUID) error {
	// Reject nil IDs immediately without issuing a delete.
	if policyID == uuid.Nil {
		return ErrTokenPolicyNotFound
	}
	tag, err := r.db.Exec(ctx, `DELETE FROM fused_token_policies WHERE id = $1`, policyID)
	// Surface infrastructure errors directly.
	if err != nil {
		return fmt.Errorf("delete token policy: %w", err)
	}
	// Report missing rows explicitly so callers get an accurate 404.
	if tag.RowsAffected() == 0 {
		return ErrTokenPolicyNotFound
	}
	return nil
}

// CreateRootToken persists a new root execution token and any fixed end-user bindings atomically.
func (r *postgresExecutionTokens) CreateRootToken(ctx context.Context, issue ExecutionTokenIssue) (*ExecutionToken, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.execution_token.create_root")
	defer span.End()
	// Enforce root-token invariants before touching the database.
	if err := validateExecutionTokenIssue(issue, false); err != nil {
		span.SetAttributes(attribute.String("outcome", "invalid"))
		return nil, err
	}
	return r.insertExecutionToken(ctx, issue, false)
}

// CreateSubstituteToken locks the parent row FOR SHARE, re-verifies depth-1 delegation
// eligibility inside PostgreSQL, and commits the child token and its fixed bindings atomically.
func (r *postgresExecutionTokens) CreateSubstituteToken(ctx context.Context, issue ExecutionTokenIssue) (*ExecutionToken, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.execution_token.create_substitute")
	defer span.End()
	// Enforce depth-1 and non-delegable substitute invariants before opening a transaction.
	if err := validateExecutionTokenIssue(issue, true); err != nil {
		span.SetAttributes(attribute.String("outcome", "invalid"))
		return nil, err
	}
	return r.insertExecutionToken(ctx, issue, true)
}

// insertExecutionToken opens a transaction and delegates token persistence to insertExecutionTokenTx.
func (r *postgresExecutionTokens) insertExecutionToken(ctx context.Context, issue ExecutionTokenIssue, isSubstitute bool) (*ExecutionToken, error) {
	tx, err := r.db.Begin(ctx)
	// Token row, parent delegation check, bucket verification, and bindings commit as one unit.
	if err != nil {
		return nil, fmt.Errorf("begin create execution token transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	stored, err := insertExecutionTokenTx(ctx, tx, issue, isSubstitute)
	// Abort without committing when any token, bucket, delegation, or binding check fails.
	if err != nil {
		return nil, err
	}

	// Commit only after every token and binding invariant holds.
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit create execution token: %w", err)
	}
	return stored, nil
}

// insertExecutionTokenTx inserts a root or substitute execution token and its fixed bindings inside an existing TX,
// enforcing parent-token and Execution Grant FOR SHARE invariants so revoked or unapproved Grants never mint tokens.
func insertExecutionTokenTx(ctx context.Context, tx pgx.Tx, issue ExecutionTokenIssue, isSubstitute bool) (*ExecutionToken, error) {
	tok := issue.Token
	// Generate unique token and durable principal identities when callers omit them.
	if tok.ID == uuid.Nil {
		tok.ID = uuid.New()
	}
	if tok.PrincipalID == uuid.Nil {
		tok.PrincipalID = uuid.New()
	}
	serviceBucketsJSON, webhookBucketsJSON, versionPinsJSON, err := marshalTokenJSONFields(tok.ServiceBuckets, tok.WebhookBuckets, tok.VersionPins)
	// Reject JSON encoding failures before writing rows.
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrExecutionTokenInvalid, err)
	}

	// Serialize substitute creation against concurrent parent or Grant revocation via FOR SHARE.
	if isSubstitute {
		parentGrantID, parentGrantRev, parentActorFP, err := lockAndVerifyDelegableParentTx(ctx, tx, *tok.ParentTokenID)
		if err != nil {
			return nil, err
		}
		// Inherit the parent's Grant lineage so Grant revocation/revision-bump cascades directly onto depth-1 children.
		if parentGrantID != nil {
			copiedID := *parentGrantID
			tok.GrantID = &copiedID
			if parentGrantRev != nil {
				copiedRev := *parentGrantRev
				tok.GrantRev = &copiedRev
			}
		}
		// Inherit the parent's verified end-user actor fingerprint so depth-1 substitutes can never shed actor isolation.
		if parentActorFP != "" {
			tok.VerifiedActorFingerprint = parentActorFP
			tok.BindingMode = ExecutionTokenBindingFixed
		}
	} else if tok.GrantID != nil && *tok.GrantID != uuid.Nil {
		// Serialize Grant-backed token creation against concurrent Grant revocation or revision bump via FOR SHARE.
		liveRev, err := lockAndVerifyTokenGrantTx(ctx, tx, *tok.GrantID, tok.GrantRev, issue.MintMode, strings.TrimSpace(tok.VerifiedActorFingerprint) != "")
		if err != nil {
			return nil, err
		}
		tok.GrantRev = &liveRev
	}

	boundBuckets := collectBoundBucketIDs(tok.DefaultBucketID, tok.ServiceBuckets, tok.WebhookBuckets)
	// Verify every referenced bucket ID exists before persisting the token.
	if err := verifyBucketsExistTx(ctx, tx, boundBuckets); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrExecutionTokenInvalid, err)
	}

	row := tx.QueryRow(ctx, `
		INSERT INTO fused_execution_tokens (
			id, token_hash, name, policy_id, grant_id, grant_rev, parent_token_id, principal_id,
			default_bucket_id, service_buckets, webhook_buckets,
			allowed_operations, version_pins, allowed_events, allowed_transports,
			binding_mode, verified_actor_fingerprint, can_delegate, max_child_ttl_sec, rate_limit_rpm,
			concurrency_limit, issued_by_subject, expires_at
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8,
			$9, $10, $11,
			$12, $13, $14, $15,
			$16, $17, $18, $19, $20,
			$21, $22, $23
		)
		RETURNING id, name, policy_id, grant_id, grant_rev, parent_token_id, principal_id,
		          default_bucket_id, service_buckets, webhook_buckets,
		          allowed_operations, version_pins, allowed_events, allowed_transports,
		          binding_mode, verified_actor_fingerprint, can_delegate, max_child_ttl_sec, rate_limit_rpm,
		          concurrency_limit, issued_by_subject, expires_at, revoked_at,
		          last_used_at, created_at
	`, tok.ID, issue.TokenHash, strings.TrimSpace(tok.Name), nullableUUIDPtr(tok.PolicyID),
		nullableUUIDPtr(tok.GrantID), tok.GrantRev, nullableUUIDPtr(tok.ParentTokenID), tok.PrincipalID,
		nullableUUIDPtr(tok.DefaultBucketID), serviceBucketsJSON, webhookBucketsJSON,
		nonNilStrings(tok.AllowedOperations), versionPinsJSON, nonNilStrings(tok.AllowedEvents), nonNilStrings(tok.AllowedTransports),
		string(tok.BindingMode), strings.TrimSpace(tok.VerifiedActorFingerprint), tok.CanDelegate, tok.MaxChildTTLSec, tok.RateLimitRPM,
		tok.ConcurrencyLimit, nullableUUIDPtr(tok.IssuedBySubject), tok.ExpiresAt)
	stored, err := scanExecutionToken(row)
	// Map constraint failures to explicit domain errors without exposing hashes or SQL internals.
	if err != nil {
		return nil, mapExecutionTokenPGError(err)
	}

	// Fixed bindings must verify connection membership in the SINGLE exact outbound bucket
	// assigned to each binding's canonical service identity inside the same transaction.
	if len(issue.Bindings) > 0 {
		if err := insertExecutionTokenBindingsTx(ctx, tx, stored.ID, *stored, issue.Bindings); err != nil {
			return nil, err
		}
	}
	return stored, nil
}

// lockAndVerifyTokenGrantTx locks a Grant row FOR SHARE and verifies it is approved, unrevoked,
// permits the requested mint mode (static, developer mint, or OIDC exchange), satisfies actor_mode,
// and matches any expected revision fence.
func lockAndVerifyTokenGrantTx(
	ctx context.Context,
	tx pgx.Tx,
	grantID uuid.UUID,
	expectedRev *int64,
	mintMode ExecutionTokenMintMode,
	hasVerifiedActor bool,
) (int64, error) {
	var approvalStatus string
	var revokedAt *time.Time
	var allowStaticTokens bool
	var allowDeveloperMint bool
	var actorMode string
	var liveGrantRev int64
	err := tx.QueryRow(ctx, `
		SELECT approval_status, revoked_at, allow_static_tokens, allow_developer_mint, actor_mode, grant_rev
		FROM fused_execution_grants
		WHERE id = $1
		FOR SHARE
	`, grantID).Scan(&approvalStatus, &revokedAt, &allowStaticTokens, &allowDeveloperMint, &actorMode, &liveGrantRev)
	// Missing Grants map cleanly to ErrExecutionGrantNotFound.
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrExecutionGrantNotFound
	}
	// Propagate database lock errors fail-closed.
	if err != nil {
		return 0, fmt.Errorf("lock execution grant for token issuance: %w", err)
	}
	// Unapproved or revoked Grants may never issue credentials.
	if ExecutionGrantApprovalStatus(approvalStatus) != ExecutionGrantApproved || revokedAt != nil {
		return 0, ErrExecutionTokenGrantNotApproved
	}
	// Enforce the exact issuance policy gate for static, developer-mint, or OIDC exchange paths.
	switch mintMode {
	case ExecutionTokenMintOIDC:
		// OIDC exchange tokens on actor_mode=required Grants must carry a cryptographically verified actor fingerprint.
		if ExecutionGrantActorMode(actorMode) == ExecutionGrantActorRequired && !hasVerifiedActor {
			return 0, ErrExecutionTokenGrantNotApproved
		}
	case ExecutionTokenMintDeveloper:
		// Developer mint requires allow_developer_mint and forbids actor_mode=required Grants.
		if !allowDeveloperMint || ExecutionGrantActorMode(actorMode) == ExecutionGrantActorRequired {
			return 0, ErrExecutionTokenGrantDeveloperMintDisabled
		}
	default:
		// Static token issuance requires allow_static_tokens and forbids actor_mode=required Grants.
		if !allowStaticTokens || ExecutionGrantActorMode(actorMode) == ExecutionGrantActorRequired {
			return 0, ErrExecutionTokenGrantStaticDisabled
		}
	}
	// Reject issuance if the Grant revision drifted after scope narrowing validation ran.
	if expectedRev != nil && *expectedRev != liveGrantRev {
		return 0, ErrExecutionGrantConflict
	}
	return liveGrantRev, nil
}

// lockAndVerifyDelegableParentTx takes a FOR SHARE lock on the parent token (and its backing Grant if any)
// so concurrent parent or Grant revocation cannot race with substitute creation and leave an unrevoked child active.
// Expiry is evaluated against PostgreSQL NOW() to avoid Engine/DB clock skew.
func lockAndVerifyDelegableParentTx(ctx context.Context, tx pgx.Tx, parentID uuid.UUID) (*uuid.UUID, *int64, string, error) {
	var parentOfParent *uuid.UUID
	var parentGrantID *uuid.UUID
	var parentGrantRev *int64
	var parentActorFP string
	var canDelegate bool
	var revokedAt *time.Time
	var isExpired bool
	err := tx.QueryRow(ctx, `
		SELECT parent_token_id, grant_id, grant_rev, verified_actor_fingerprint, can_delegate, revoked_at,
		       (expires_at IS NOT NULL AND expires_at <= NOW()) AS is_expired
		FROM fused_execution_tokens
		WHERE id = $1
		FOR SHARE
	`, parentID).Scan(&parentOfParent, &parentGrantID, &parentGrantRev, &parentActorFP, &canDelegate, &revokedAt, &isExpired)
	// Missing parents fail closed with delegation forbidden rather than leaking existence.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, "", ErrExecutionTokenDelegationForbidden
	}
	// Propagate unexpected database failures directly.
	if err != nil {
		return nil, nil, "", fmt.Errorf("lock parent execution token: %w", err)
	}
	// Hard depth-1 invariant: only an active, unexpired, delegable root token may mint a substitute.
	if parentOfParent != nil || !canDelegate || revokedAt != nil || isExpired {
		return nil, nil, "", ErrExecutionTokenDelegationForbidden
	}
	// When the parent token was issued under a Grant, verify that Grant is still approved, unbumped, and satisfies actor_mode under FOR SHARE.
	if parentGrantID != nil && *parentGrantID != uuid.Nil {
		var approvalStatus string
		var actorMode string
		var grantRevokedAt *time.Time
		var liveGrantRev int64
		gErr := tx.QueryRow(ctx, `
			SELECT approval_status, actor_mode, revoked_at, grant_rev
			FROM fused_execution_grants
			WHERE id = $1
			FOR SHARE
		`, *parentGrantID).Scan(&approvalStatus, &actorMode, &grantRevokedAt, &liveGrantRev)
		// Missing, unapproved, actor-missing, revoked, or revision-advanced backing Grants forbid child delegation fail-closed.
		if errors.Is(gErr, pgx.ErrNoRows) {
			return nil, nil, "", ErrExecutionTokenDelegationForbidden
		}
		if gErr != nil {
			return nil, nil, "", fmt.Errorf("lock parent execution grant: %w", gErr)
		}
		actorMissing := ExecutionGrantActorMode(actorMode) == ExecutionGrantActorRequired && strings.TrimSpace(parentActorFP) == ""
		if ExecutionGrantApprovalStatus(approvalStatus) != ExecutionGrantApproved || actorMissing || grantRevokedAt != nil || (parentGrantRev != nil && *parentGrantRev < liveGrantRev) {
			return nil, nil, "", ErrExecutionTokenDelegationForbidden
		}
	}
	return parentGrantID, parentGrantRev, strings.TrimSpace(parentActorFP), nil
}

// GetToken loads secret-free execution token metadata by UUID.
func (r *postgresExecutionTokens) GetToken(ctx context.Context, tokenID uuid.UUID) (*ExecutionToken, error) {
	// Reject nil UUIDs immediately without querying Postgres.
	if tokenID == uuid.Nil {
		return nil, ErrExecutionTokenNotFound
	}
	row := r.db.QueryRow(ctx, `
		SELECT id, name, policy_id, grant_id, grant_rev, parent_token_id, principal_id,
		       default_bucket_id, service_buckets, webhook_buckets,
		       allowed_operations, version_pins, allowed_events, allowed_transports,
		       binding_mode, verified_actor_fingerprint, can_delegate, max_child_ttl_sec, rate_limit_rpm,
		       concurrency_limit, issued_by_subject, expires_at, revoked_at,
		       last_used_at, created_at
		FROM fused_execution_tokens
		WHERE id = $1
	`, tokenID)
	tok, err := scanExecutionToken(row)
	// Absent token IDs map to the canonical not-found sentinel.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrExecutionTokenNotFound
	}
	return tok, err
}

// ListTokens returns bounded secret-free execution token metadata matching optional filters.
func (r *postgresExecutionTokens) ListTokens(ctx context.Context, filter ExecutionTokenListFilter) ([]ExecutionToken, error) {
	limit := filter.Limit
	// Clamp omitted or out-of-range page sizes to protect database latency.
	if limit <= 0 {
		limit = executionTokenDefaultListLimit
	}
	if limit > executionTokenMaxListLimit {
		limit = executionTokenMaxListLimit
	}
	conditions := make([]string, 0, 5)
	args := make([]any, 0, 4)
	// Scope by policy when requested for policy-backed rotation views.
	if filter.PolicyID != nil && *filter.PolicyID != uuid.Nil {
		args = append(args, *filter.PolicyID)
		conditions = append(conditions, fmt.Sprintf("policy_id = $%d", len(args)))
	}
	// Scope by Execution Grant when listing static tokens issued under a specific Grant.
	if filter.GrantID != nil && *filter.GrantID != uuid.Nil {
		args = append(args, *filter.GrantID)
		conditions = append(conditions, fmt.Sprintf("grant_id = $%d", len(args)))
	}
	// Scope by parent token to inspect active or historical substitute lineages.
	if filter.ParentTokenID != nil && *filter.ParentTokenID != uuid.Nil {
		args = append(args, *filter.ParentTokenID)
		conditions = append(conditions, fmt.Sprintf("parent_token_id = $%d", len(args)))
	}
	// Exclude revoked credentials unless the caller explicitly requests audit history.
	if !filter.IncludeRevoked {
		conditions = append(conditions, "revoked_at IS NULL")
	}
	// Exclude expired credentials unless the caller explicitly requests historical entries.
	if !filter.IncludeExpired {
		conditions = append(conditions, "(expires_at IS NULL OR expires_at > NOW())")
	}
	query := `
		SELECT id, name, policy_id, grant_id, grant_rev, parent_token_id, principal_id,
		       default_bucket_id, service_buckets, webhook_buckets,
		       allowed_operations, version_pins, allowed_events, allowed_transports,
		       binding_mode, verified_actor_fingerprint, can_delegate, max_child_ttl_sec, rate_limit_rpm,
		       concurrency_limit, issued_by_subject, expires_at, revoked_at,
		       last_used_at, created_at
		FROM fused_execution_tokens`
	// Append WHERE only when at least one filter predicate is active.
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	args = append(args, limit)
	query += fmt.Sprintf(" ORDER BY created_at DESC, id DESC LIMIT $%d", len(args))

	rows, err := r.db.Query(ctx, query, args...)
	// Return database failures directly rather than returning a deceptive empty slice.
	if err != nil {
		return nil, fmt.Errorf("list execution tokens: %w", err)
	}
	defer rows.Close()
	tokens := make([]ExecutionToken, 0)
	for rows.Next() {
		tok, scanErr := scanExecutionToken(rows)
		// Abort on any corrupt row rather than truncating the list silently.
		if scanErr != nil {
			return nil, scanErr
		}
		tokens = append(tokens, *tok)
	}
	return tokens, rows.Err()
}

// RevokeToken marks revoked_at = NOW() on the target token and, when revoking a root token,
// cascades revocation to all of its active substitute children in the same transaction.
func (r *postgresExecutionTokens) RevokeToken(ctx context.Context, tokenID uuid.UUID) (*ExecutionTokenRevocation, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.execution_token.revoke")
	defer span.End()
	// Reject nil IDs before opening a transaction.
	if tokenID == uuid.Nil {
		return nil, ErrExecutionTokenNotFound
	}
	tx, err := r.db.Begin(ctx)
	// Parent and substitute revocations must commit atomically so no child survives parent revocation.
	if err != nil {
		return nil, fmt.Errorf("begin revoke execution token transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	var parentTokenID *uuid.UUID
	var existingRevokedAt *time.Time
	err = tx.QueryRow(ctx, `
		SELECT parent_token_id, revoked_at
		FROM fused_execution_tokens
		WHERE id = $1
		FOR UPDATE
	`, tokenID).Scan(&parentTokenID, &existingRevokedAt)
	// Missing tokens return ErrExecutionTokenNotFound so callers receive 404.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrExecutionTokenNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lock execution token for revocation: %w", err)
	}

	var revokedAt time.Time
	alreadyRevoked := existingRevokedAt != nil
	// Set revoked_at only on the first revocation so the original audit timestamp stays immutable.
	if !alreadyRevoked {
		if err := tx.QueryRow(ctx, `
			UPDATE fused_execution_tokens
			SET revoked_at = NOW()
			WHERE id = $1
			RETURNING revoked_at
		`, tokenID).Scan(&revokedAt); err != nil {
			return nil, fmt.Errorf("revoke execution token: %w", err)
		}
	} else {
		revokedAt = *existingRevokedAt
	}

	var revokedChildren int64
	// Root revocation cascades atomically to every active depth-1 substitute token in the same transaction.
	if parentTokenID == nil {
		tag, cascadeErr := tx.Exec(ctx, `
			UPDATE fused_execution_tokens
			SET revoked_at = $2
			WHERE parent_token_id = $1 AND revoked_at IS NULL
		`, tokenID, revokedAt)
		// Abort the whole revocation if child cascade fails so no orphan substitute stays live.
		if cascadeErr != nil {
			return nil, fmt.Errorf("cascade revoke substitute tokens: %w", cascadeErr)
		}
		revokedChildren = tag.RowsAffected()
	}

	// Commit parent and child revocations together.
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit revoke execution token: %w", err)
	}
	span.SetAttributes(
		attribute.String("outcome", "revoked"),
		attribute.Int64("execution_token.revoked_children", revokedChildren),
	)
	return &ExecutionTokenRevocation{
		TokenID:         tokenID,
		ParentTokenID:   parentTokenID,
		RevokedAt:       revokedAt,
		RevokedChildren: revokedChildren,
		AlreadyRevoked:  alreadyRevoked,
	}, nil
}

// ListTokenBindings returns the immutable fixed end-user connection bindings for one execution token.
func (r *postgresExecutionTokens) ListTokenBindings(ctx context.Context, tokenID uuid.UUID) ([]ExecutionTokenBinding, error) {
	// Nil token IDs have no bindings.
	if tokenID == uuid.Nil {
		return nil, ErrExecutionTokenNotFound
	}
	rows, err := r.db.Query(ctx, `
		SELECT token_id, service_id, auth_name, auth_connection_id, resource_id, created_at
		FROM fused_execution_token_bindings
		WHERE token_id = $1
		ORDER BY service_id, auth_name
	`, tokenID)
	// Surface storage failures rather than misreporting a fixed token as having zero bindings.
	if err != nil {
		return nil, fmt.Errorf("list execution token bindings: %w", err)
	}
	defer rows.Close()
	bindings := make([]ExecutionTokenBinding, 0)
	for rows.Next() {
		var binding ExecutionTokenBinding
		// Fail closed on corrupt binding rows.
		if err := rows.Scan(
			&binding.TokenID, &binding.ServiceID, &binding.AuthName,
			&binding.AuthConnectionID, &binding.ResourceID, &binding.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan execution token binding: %w", err)
		}
		bindings = append(bindings, binding)
	}
	return bindings, rows.Err()
}

// ResolveServiceIdentity resolves a service UUID or workspace slug against fused_workspace_services
// without touching fused_auth_connections so callers can verify scope/fixed bindings oracle-free.
func (r *postgresExecutionTokens) ResolveServiceIdentity(ctx context.Context, serviceRef string) (uuid.UUID, string, error) {
	return resolveCanonicalServiceIdentity(ctx, r.db, serviceRef)
}

// VerifyConnectionResource checks that resourceID is an active resource belonging to authConnectionID.
func (r *postgresExecutionTokens) VerifyConnectionResource(ctx context.Context, authConnectionID, resourceID uuid.UUID) error {
	// Reject nil UUIDs immediately without querying PostgreSQL.
	if authConnectionID == uuid.Nil || resourceID == uuid.Nil {
		return ErrExecutionTokenBindingInvalid
	}
	var exists bool
	err := r.db.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1
			FROM fused_connection_resources
			WHERE id = $1
			  AND connection_id = $2
			  AND is_active
		)
	`, resourceID, authConnectionID).Scan(&exists)
	// Propagate database failures instead of misclassifying them as invalid bindings.
	if err != nil {
		return fmt.Errorf("verify connection resource: %w", err)
	}
	// Missing, inactive, or foreign-connection resources fail closed.
	if !exists {
		return ErrExecutionTokenBindingInvalid
	}
	return nil
}

// ResolveBinding resolves a service reference (UUID or workspace slug), auth_name, end_user_ref,
// and optional active resource_id strictly inside the SINGLE exact outbound bucket for that service.
func (r *postgresExecutionTokens) ResolveBinding(ctx context.Context, lookup ExecutionTokenBindingLookup) (*ExecutionTokenBinding, error) {
	serviceRef := strings.TrimSpace(lookup.ServiceRef)
	authName := strings.TrimSpace(lookup.AuthName)
	endUserRef := strings.TrimSpace(lookup.EndUserRef)
	// Reject incomplete binding selectors before querying PostgreSQL.
	if serviceRef == "" || endUserRef == "" {
		return nil, ErrExecutionTokenBindingInvalid
	}
	// Reject explicit nil resource UUID pointers.
	if lookup.ResourceID != nil && *lookup.ResourceID == uuid.Nil {
		return nil, ErrExecutionTokenBindingInvalid
	}

	serviceID, serviceSlug, err := resolveCanonicalServiceIdentity(ctx, r.db, serviceRef)
	// Unresolvable services fail closed without probing connections.
	if err != nil {
		return nil, err
	}
	exactBucketID, err := resolveExactServiceOutboundBucket(lookup.DefaultBucketID, lookup.ServiceBuckets, serviceID, serviceSlug)
	// Missing or conflicting service bucket assignments fail closed.
	if err != nil {
		return nil, err
	}

	var connectionID uuid.UUID
	var resolvedResourceID *uuid.UUID
	err = r.db.QueryRow(ctx, `
		SELECT c.id, res.id
		FROM fused_auth_connections c
		LEFT JOIN fused_connection_resources res
		  ON res.id = $5
		 AND res.connection_id = c.id
		 AND res.is_active
		WHERE c.bucket_id = $1
		  AND c.service_id = $2
		  AND c.auth_name = $3
		  AND c.end_user_ref = $4
		  AND ($5::uuid IS NULL OR res.id IS NOT NULL)
	`, exactBucketID, serviceID, authName, endUserRef, nullableUUIDPtr(lookup.ResourceID)).Scan(&connectionID, &resolvedResourceID)
	// Absent connections or inactive/foreign resources fail closed.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrExecutionTokenBindingInvalid
	}
	if err != nil {
		return nil, fmt.Errorf("resolve execution token binding: %w", err)
	}
	return &ExecutionTokenBinding{
		ServiceID:        serviceID,
		AuthName:         authName,
		AuthConnectionID: connectionID,
		ResourceID:       resolvedResourceID,
	}, nil
}

// AuthorizeToken performs the hot-path single-JOIN lookup across child, parent, and backing Execution Grant rows,
// rejecting revoked, expired, unapproved, actor-required, or revision-superseded tokens while recording last_used_at = NOW().
func (r *postgresExecutionTokens) AuthorizeToken(ctx context.Context, tokenHash string) (*AuthorizedExecutionToken, error) {
	// Empty digests can never match a valid credential.
	if strings.TrimSpace(tokenHash) == "" {
		return nil, ErrExecutionTokenNotFound
	}
	row := r.db.QueryRow(ctx, `
		WITH matched AS (
			SELECT c.id, c.name, c.policy_id,
			       COALESCE(c.grant_id, p.grant_id) AS grant_id,
			       COALESCE(c.grant_rev, p.grant_rev) AS grant_rev,
			       c.parent_token_id, c.principal_id,
			       c.default_bucket_id, c.service_buckets, c.webhook_buckets,
			       c.allowed_operations, c.version_pins, c.allowed_events, c.allowed_transports,
			       c.binding_mode, c.verified_actor_fingerprint, c.can_delegate, c.max_child_ttl_sec, c.rate_limit_rpm,
			       c.concurrency_limit, c.issued_by_subject, c.expires_at, c.revoked_at,
			       c.created_at,
			       p.expires_at AS parent_expires_at,
			       p.rate_limit_rpm AS parent_rate_limit_rpm,
			       p.concurrency_limit AS parent_concurrency_limit,
			       g.rate_limit_rpm AS grant_rate_limit_rpm,
			       g.concurrency_limit AS grant_concurrency_limit
			FROM fused_execution_tokens c
			LEFT JOIN fused_execution_tokens p ON c.parent_token_id = p.id
			LEFT JOIN fused_execution_grants g ON g.id = COALESCE(c.grant_id, p.grant_id)
			WHERE c.token_hash = $1
			  AND c.revoked_at IS NULL
			  AND (c.expires_at IS NULL OR c.expires_at > NOW())
			  AND (c.parent_token_id IS NULL OR (
			      p.id IS NOT NULL
			      AND p.revoked_at IS NULL
			      AND (p.expires_at IS NULL OR p.expires_at > NOW())
			  ))
			  AND (COALESCE(c.grant_id, p.grant_id) IS NULL OR (
			      g.id IS NOT NULL
			      AND g.approval_status = 'approved'
			      AND g.revoked_at IS NULL
			      AND (g.actor_mode <> 'required' OR c.verified_actor_fingerprint <> '')
			      AND (COALESCE(c.grant_rev, p.grant_rev) IS NULL OR COALESCE(c.grant_rev, p.grant_rev) >= g.grant_rev)
			  ))
		), touched AS (
			UPDATE fused_execution_tokens
			SET last_used_at = NOW()
			WHERE id IN (SELECT id FROM matched)
			  AND revoked_at IS NULL
			RETURNING id, last_used_at
		)
		SELECT m.id, m.name, m.policy_id, m.grant_id, m.grant_rev, m.parent_token_id, m.principal_id,
		       m.default_bucket_id, m.service_buckets, m.webhook_buckets,
		       m.allowed_operations, m.version_pins, m.allowed_events, m.allowed_transports,
		       m.binding_mode, m.verified_actor_fingerprint, m.can_delegate, m.max_child_ttl_sec, m.rate_limit_rpm,
		       m.concurrency_limit, m.issued_by_subject, m.expires_at, m.revoked_at,
		       t.last_used_at, m.created_at,
		       m.parent_expires_at, m.parent_rate_limit_rpm, m.parent_concurrency_limit,
		       m.grant_rate_limit_rpm, m.grant_concurrency_limit,
		       COALESCE((
		           SELECT jsonb_agg(jsonb_build_object(
		               'token_id', b.token_id,
		               'service_id', b.service_id,
		               'auth_name', b.auth_name,
		               'auth_connection_id', b.auth_connection_id,
		               'resource_id', b.resource_id,
		               'created_at', b.created_at
		           ) ORDER BY b.service_id, b.auth_name)
		           FROM fused_execution_token_bindings b
		           WHERE b.token_id = m.id
		       ), '[]'::jsonb) AS bindings
		FROM matched m
		JOIN touched t ON t.id = m.id
	`, tokenHash)

	var authz AuthorizedExecutionToken
	var serviceBucketsRaw, webhookBucketsRaw, versionPinsRaw, bindingsRaw []byte
	var bindingMode string
	err := row.Scan(
		&authz.Token.ID, &authz.Token.Name, &authz.Token.PolicyID, &authz.Token.GrantID, &authz.Token.GrantRev,
		&authz.Token.ParentTokenID, &authz.Token.PrincipalID, &authz.Token.DefaultBucketID, &serviceBucketsRaw, &webhookBucketsRaw,
		&authz.Token.AllowedOperations, &versionPinsRaw, &authz.Token.AllowedEvents, &authz.Token.AllowedTransports,
		&bindingMode, &authz.Token.VerifiedActorFingerprint, &authz.Token.CanDelegate, &authz.Token.MaxChildTTLSec, &authz.Token.RateLimitRPM,
		&authz.Token.ConcurrencyLimit, &authz.Token.IssuedBySubject, &authz.Token.ExpiresAt, &authz.Token.RevokedAt,
		&authz.Token.LastUsedAt, &authz.Token.CreatedAt,
		&authz.ParentExpiresAt, &authz.ParentRateLimitRPM, &authz.ParentConcurrencyLimit,
		&authz.GrantRateLimitRPM, &authz.GrantConcurrencyLimit,
		&bindingsRaw,
	)
	// Unknown, revoked, or expired child/parent tokens all map identically to ErrExecutionTokenNotFound.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrExecutionTokenNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("authorize execution token: %w", err)
	}
	authz.Token.BindingMode = ExecutionTokenBindingMode(bindingMode)
	// Decode JSONB maps and fixed bindings strictly before returning runtime authority.
	if err := unmarshalTokenJSONFields(serviceBucketsRaw, webhookBucketsRaw, versionPinsRaw, &authz.Token.ServiceBuckets, &authz.Token.WebhookBuckets, &authz.Token.VersionPins); err != nil {
		return nil, fmt.Errorf("decode authorized execution token metadata: %w", err)
	}
	if err := json.Unmarshal(bindingsRaw, &authz.Bindings); err != nil {
		return nil, fmt.Errorf("decode authorized execution token bindings: %w", err)
	}
	return &authz, nil
}

// CleanupExpiredTokens deletes expired short-lived execution tokens older than retention in bounded batches,
// removing depth-1 substitute children before root parents so foreign-key references remain intact.
func (r *postgresExecutionTokens) CleanupExpiredTokens(ctx context.Context, retention time.Duration, limit int) (int64, error) {
	// Default retention to 24 hours so recently expired tokens remain visible for audit correlation before pruning.
	if retention <= 0 {
		retention = 24 * time.Hour
	}
	// Bound batch size to prevent long lock holds on busy workspaces.
	if limit <= 0 {
		limit = 500
	}
	if limit > 5000 {
		limit = 5000
	}
	cutoff := time.Now().UTC().Add(-retention)
	// Delete expired depth-1 substitutes first so root rows without active children can be pruned cleanly.
	childTag, err := r.db.Exec(ctx, `
		WITH doomed AS (
			SELECT id
			FROM fused_execution_tokens
			WHERE parent_token_id IS NOT NULL
			  AND expires_at IS NOT NULL
			  AND expires_at <= $1
			ORDER BY expires_at ASC, id ASC
			LIMIT $2
		)
		DELETE FROM fused_execution_tokens t
		USING doomed d
		WHERE t.id = d.id
	`, cutoff, limit)
	if err != nil {
		return 0, fmt.Errorf("cleanup expired substitute execution tokens: %w", err)
	}
	deleted := childTag.RowsAffected()
	remaining := limit - int(deleted)
	// Skip parent pruning if the batch budget was already consumed by child rows.
	if remaining <= 0 {
		return deleted, nil
	}
	// Delete expired root tokens that no longer have child tokens or active triggers referencing them.
	rootTag, err := r.db.Exec(ctx, `
		WITH doomed AS (
			SELECT t.id
			FROM fused_execution_tokens t
			WHERE t.parent_token_id IS NULL
			  AND t.expires_at IS NOT NULL
			  AND t.expires_at <= $1
			  AND NOT EXISTS (
			      SELECT 1 FROM fused_execution_tokens c WHERE c.parent_token_id = t.id
			  )
			  AND NOT EXISTS (
			      SELECT 1 FROM fused_triggers tr WHERE tr.execution_token_id = t.id
			  )
			ORDER BY t.expires_at ASC, t.id ASC
			LIMIT $2
		)
		DELETE FROM fused_execution_tokens t
		USING doomed d
		WHERE t.id = d.id
	`, cutoff, remaining)
	if err != nil {
		return deleted, fmt.Errorf("cleanup expired root execution tokens: %w", err)
	}
	return deleted + rootTag.RowsAffected(), nil
}

// validateTokenPolicy checks non-empty name, capability scope, transports, and positive numeric bounds.
func validateTokenPolicy(policy TokenPolicy) error {
	// Every named policy requires a non-blank stable name.
	if strings.TrimSpace(policy.Name) == "" {
		return fmt.Errorf("%w: policy name is required", ErrTokenPolicyInvalid)
	}
	// Empty dead policies are rejected at both application and schema boundaries.
	if len(policy.AllowedOperations) == 0 && len(policy.AllowedEvents) == 0 {
		return fmt.Errorf("%w: at least one operation or event is required", ErrTokenPolicyInvalid)
	}
	// Every policy must permit at least one transport.
	if len(policy.AllowedTransports) == 0 {
		return fmt.Errorf("%w: at least one transport is required", ErrTokenPolicyInvalid)
	}
	// Positive optional ceilings mirror the database CHECK constraints.
	if err := validateOptionalPositiveLimits(policy.MaxChildTTLSec, policy.RateLimitRPM, policy.ConcurrencyLimit); err != nil {
		return fmt.Errorf("%w: %v", ErrTokenPolicyInvalid, err)
	}
	return nil
}

// validateExecutionTokenIssue enforces persistence-layer structural and depth-1 invariants.
func validateExecutionTokenIssue(issue ExecutionTokenIssue, isSubstitute bool) error {
	tok := issue.Token
	// Credential hash and non-empty display label are mandatory on every issued token.
	if strings.TrimSpace(issue.TokenHash) == "" || strings.TrimSpace(tok.Name) == "" {
		return fmt.Errorf("%w: token hash and name are required", ErrExecutionTokenInvalid)
	}
	// Root tokens must not have a parent; substitute tokens must reference a parent and never delegate further.
	if isSubstitute {
		if tok.ParentTokenID == nil || *tok.ParentTokenID == uuid.Nil {
			return fmt.Errorf("%w: substitute token requires parent_token_id", ErrExecutionTokenInvalid)
		}
		if tok.CanDelegate || tok.MaxChildTTLSec != nil {
			return ErrExecutionTokenDelegationForbidden
		}
	} else if tok.ParentTokenID != nil {
		return fmt.Errorf("%w: root token cannot specify parent_token_id", ErrExecutionTokenInvalid)
	}
	// Mirror the non-empty capability database constraint.
	if len(tok.AllowedOperations) == 0 && len(tok.AllowedEvents) == 0 {
		return fmt.Errorf("%w: at least one operation or event is required", ErrExecutionTokenInvalid)
	}
	// Require at least one admitted transport.
	if len(tok.AllowedTransports) == 0 {
		return fmt.Errorf("%w: at least one transport is required", ErrExecutionTokenInvalid)
	}
	// Enforce schema binding_mode values and binding slice consistency.
	if !tok.BindingMode.Valid() {
		return fmt.Errorf("%w: invalid binding_mode", ErrExecutionTokenInvalid)
	}
	if err := validateExecutionTokenBindings(tok.BindingMode, issue.Bindings, strings.TrimSpace(tok.VerifiedActorFingerprint) != ""); err != nil {
		return err
	}
	// Validate positive optional ceilings.
	if err := validateOptionalPositiveLimits(tok.MaxChildTTLSec, tok.RateLimitRPM, tok.ConcurrencyLimit); err != nil {
		return fmt.Errorf("%w: %v", ErrExecutionTokenInvalid, err)
	}
	return nil
}

// validateOptionalPositiveLimits checks nullable integer ceilings mirror SQL CHECK (> 0).
func validateOptionalPositiveLimits(maxChildTTL, rateLimitRPM, concurrencyLimit *int) error {
	// Zero or negative child TTL caps cannot produce valid substitute lifetimes.
	if maxChildTTL != nil && *maxChildTTL <= 0 {
		return errors.New("max_child_ttl_sec must be positive")
	}
	// Zero or negative rate limits violate the database constraint.
	if rateLimitRPM != nil && *rateLimitRPM <= 0 {
		return errors.New("rate_limit_rpm must be positive")
	}
	// Zero or negative concurrency limits violate the database constraint.
	if concurrencyLimit != nil && *concurrencyLimit <= 0 {
		return errors.New("concurrency_limit must be positive")
	}
	return nil
}

// validateExecutionTokenBindings enforces consistency between binding_mode and binding entries.
func validateExecutionTokenBindings(mode ExecutionTokenBindingMode, bindings []ExecutionTokenBinding, hasVerifiedActor bool) error {
	// Dynamic tokens cannot carry pre-pinned connection rows.
	if mode == ExecutionTokenBindingDynamic && len(bindings) > 0 {
		return ErrExecutionTokenBindingInvalid
	}
	// Fixed tokens require at least one pinned connection row unless locked in actor-isolated mode for API-key services.
	if mode == ExecutionTokenBindingFixed && len(bindings) == 0 && !hasVerifiedActor {
		return ErrExecutionTokenBindingInvalid
	}
	type bindingKey struct {
		serviceID uuid.UUID
		authName  string
	}
	seen := make(map[bindingKey]struct{}, len(bindings))
	for _, b := range bindings {
		// Every binding requires valid non-nil service and connection identities.
		if b.ServiceID == uuid.Nil || b.AuthConnectionID == uuid.Nil {
			return ErrExecutionTokenBindingInvalid
		}
		// Reject explicit nil UUID resource pointers.
		if b.ResourceID != nil && *b.ResourceID == uuid.Nil {
			return ErrExecutionTokenBindingInvalid
		}
		key := bindingKey{serviceID: b.ServiceID, authName: b.AuthName}
		// Duplicate (service_id, auth_name) pairs would collide on the primary key.
		if _, dup := seen[key]; dup {
			return ErrExecutionTokenBindingInvalid
		}
		seen[key] = struct{}{}
	}
	return nil
}

// collectBoundBucketIDs deduplicates every bucket UUID referenced by default, service, or webhook maps.
func collectBoundBucketIDs(defaultBucketID *uuid.UUID, serviceBuckets, webhookBuckets map[string]uuid.UUID) []uuid.UUID {
	unique := make(map[uuid.UUID]struct{})
	// Include the default bucket when present.
	if defaultBucketID != nil && *defaultBucketID != uuid.Nil {
		unique[*defaultBucketID] = struct{}{}
	}
	for _, id := range serviceBuckets {
		// Retain non-nil bucket references for existence validation.
		if id != uuid.Nil {
			unique[id] = struct{}{}
		}
	}
	for _, id := range webhookBuckets {
		// Retain non-nil webhook bucket references for existence validation.
		if id != uuid.Nil {
			unique[id] = struct{}{}
		}
	}
	result := make([]uuid.UUID, 0, len(unique))
	for id := range unique {
		result = append(result, id)
	}
	return result
}

// verifyBucketsExistTx checks that every referenced bucket UUID exists in fused_buckets.
func verifyBucketsExistTx(ctx context.Context, tx pgx.Tx, bucketIDs []uuid.UUID) error {
	// Tokens without bucket bindings require no bucket verification query.
	if len(bucketIDs) == 0 {
		return nil
	}
	var count int
	err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM fused_buckets WHERE id = ANY($1::uuid[])`, bucketIDs).Scan(&count)
	// Surface query errors directly rather than masking them as missing buckets.
	if err != nil {
		return fmt.Errorf("verify bound buckets: %w", err)
	}
	// Every distinct bucket UUID must resolve to a live fused_buckets row.
	if count != len(bucketIDs) {
		return ErrBucketNotFound
	}
	return nil
}

// serviceRowQuerier abstracts pool and transaction QueryRow for shared canonical service resolution.
type serviceRowQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// resolveCanonicalServiceIdentity resolves a service UUID or slug to its canonical (service_id, service_slug)
// pair via fused_workspace_services so slug-keyed and UUID-keyed service_buckets maps can never diverge.
func resolveCanonicalServiceIdentity(ctx context.Context, q serviceRowQuerier, serviceRef string) (uuid.UUID, string, error) {
	trimmed := strings.TrimSpace(serviceRef)
	// Reject empty service selectors before querying PostgreSQL.
	if trimmed == "" {
		return uuid.Nil, "", ErrExecutionTokenBindingInvalid
	}
	// UUID references look up any canonical slug registered in fused_workspace_services.
	if parsed, err := uuid.Parse(trimmed); err == nil {
		if parsed == uuid.Nil {
			return uuid.Nil, "", ErrExecutionTokenBindingInvalid
		}
		var slug string
		queryErr := q.QueryRow(ctx, `
			SELECT COALESCE(lower(service_slug), '')
			FROM fused_workspace_services
			WHERE service_id = $1
		`, parsed).Scan(&slug)
		// Absent workspace service rows leave slug empty so downstream bucket checks fail closed whenever slug overrides exist.
		if errors.Is(queryErr, pgx.ErrNoRows) {
			return parsed, "", nil
		}
		if queryErr != nil {
			return uuid.Nil, "", fmt.Errorf("resolve canonical service slug: %w", queryErr)
		}
		return parsed, slug, nil
	}
	// Non-UUID references prefer an exact lower(service_slug) match, then fall back to an
	// unambiguous "@provider/<slug>" suffix match, failing closed on missing or colliding rows.
	var serviceID uuid.UUID
	var slug string
	err := q.QueryRow(ctx, `
		WITH candidates AS (
			SELECT service_id,
			       COALESCE(lower(service_slug), '') AS service_slug,
			       CASE
			           WHEN lower(service_slug) = lower($1) THEN 0
			           ELSE 1
			       END AS match_priority
			FROM fused_workspace_services
			WHERE lower(service_slug) = lower($1)
			   OR (
			       lower($1) NOT LIKE '@%'
			       AND lower(service_slug) LIKE '@%/%'
			       AND split_part(lower(service_slug), '/', 2) = lower($1)
			       AND split_part(lower(service_slug), '/', 3) = ''
			   )
		), ranked AS (
			SELECT service_id,
			       service_slug,
			       match_priority,
			       MIN(match_priority) OVER () AS best_priority,
			       COUNT(*) OVER (PARTITION BY match_priority) AS priority_matches
			FROM candidates
		)
		SELECT service_id, service_slug
		FROM ranked
		WHERE match_priority = best_priority AND priority_matches = 1
	`, trimmed).Scan(&serviceID, &slug)
	// Unknown or ambiguous service slugs fail closed without falling back across services.
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, "", ErrExecutionTokenBindingInvalid
	}
	// Propagate database query errors directly instead of masking them as invalid bindings.
	if err != nil {
		return uuid.Nil, "", fmt.Errorf("resolve canonical service ID: %w", err)
	}
	return serviceID, slug, nil
}

// bareServiceSlugSuffix extracts the lowercase bare "<slug>" suffix from a provider-qualified
// "@provider/<slug>" workspace service slug so token maps keyed by bare flat-catalog slugs match cleanly.
func bareServiceSlugSuffix(normalizedSlug string) string {
	// Only provider-qualified "@provider/<slug>" slugs carry a bare suffix alias.
	if !strings.HasPrefix(normalizedSlug, "@") {
		return ""
	}
	// Require a non-empty single-slash suffix to avoid aliasing malformed nested paths.
	if _, bare, hasSlash := strings.Cut(normalizedSlug, "/"); hasSlash && bare != "" && !strings.Contains(bare, "/") {
		return bare
	}
	return ""
}

// resolveExactServiceOutboundBucket computes the SINGLE exact outbound bucket bound to (serviceID, serviceSlug).
// It checks UUID, canonical slug, and bare "@provider/<slug>" suffix keys in serviceBuckets,
// rejects conflicting or nil aliases deterministically, refuses default fallback when an unknown-slug UUID
// could alias a slug override, and falls back to defaultBucketID only when unambiguous.
func resolveExactServiceOutboundBucket(
	defaultBucketID *uuid.UUID,
	serviceBuckets map[string]uuid.UUID,
	serviceID uuid.UUID,
	serviceSlug string,
) (uuid.UUID, error) {
	// Require a valid non-nil service identity.
	if serviceID == uuid.Nil {
		return uuid.Nil, ErrExecutionTokenBindingInvalid
	}
	idKey := strings.ToLower(serviceID.String())
	slugKey := strings.ToLower(strings.TrimSpace(serviceSlug))
	bareSlug := bareServiceSlugSuffix(slugKey)

	var matchedBucket uuid.UUID
	hasMatch := false
	hasNilMatch := false
	hasConflict := false
	hasNonUUIDKey := false
	for rawKey, bktID := range serviceBuckets {
		key := strings.ToLower(strings.TrimSpace(rawKey))
		// Ignore empty map keys safely.
		if key == "" {
			continue
		}
		// Track non-UUID slug overrides so an unresolved UUID cannot silently bypass a slug override.
		if _, parseErr := uuid.Parse(key); parseErr != nil {
			hasNonUUIDKey = true
		}
		matches := key == idKey ||
			(slugKey != "" && key == slugKey) ||
			(bareSlug != "" && key == bareSlug)
		// Skip overrides belonging to unrelated services.
		if !matches {
			continue
		}
		// Record explicit uuid.Nil overrides so they fail closed instead of falling back to default_bucket_id.
		if bktID == uuid.Nil {
			hasNilMatch = true
			continue
		}
		// Detect conflicting bucket overrides deterministically regardless of Go map iteration order.
		if hasMatch && matchedBucket != bktID {
			hasConflict = true
			continue
		}
		matchedBucket = bktID
		hasMatch = true
	}

	// Conflicting or nil overrides for the same service fail closed unconditionally.
	if hasConflict || hasNilMatch {
		return uuid.Nil, ErrExecutionTokenBindingInvalid
	}
	// Exact unambiguous service override wins over default_bucket_id.
	if hasMatch {
		return matchedBucket, nil
	}
	// If the service had no slug record while slug-keyed overrides exist, fail closed rather than falling back to default.
	if slugKey == "" && hasNonUUIDKey {
		return uuid.Nil, ErrExecutionTokenBindingInvalid
	}
	// Fall back to default_bucket_id only when no service-specific override matched.
	if defaultBucketID != nil && *defaultBucketID != uuid.Nil {
		return *defaultBucketID, nil
	}
	return uuid.Nil, ErrExecutionTokenBindingInvalid
}

// insertExecutionTokenBindingsTx inserts fixed bindings only after verifying every connection
// belongs to the SINGLE exact outbound bucket assigned to that binding's canonical service identity
// and every optional resource is active on that connection.
func insertExecutionTokenBindingsTx(ctx context.Context, tx pgx.Tx, tokenID uuid.UUID, tok ExecutionToken, bindings []ExecutionTokenBinding) error {
	for _, b := range bindings {
		serviceID, serviceSlug, err := resolveCanonicalServiceIdentity(ctx, tx, b.ServiceID.String())
		// Fail closed if the binding's canonical service identity cannot be verified.
		if err != nil {
			return err
		}
		exactBucketID, err := resolveExactServiceOutboundBucket(tok.DefaultBucketID, tok.ServiceBuckets, serviceID, serviceSlug)
		// Fail closed if the service has no unambiguous bound outbound bucket.
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO fused_execution_token_bindings (
				token_id, service_id, auth_name, auth_connection_id, resource_id
			)
			SELECT $1, c.service_id, c.auth_name, c.id, res.id
			FROM fused_auth_connections c
			LEFT JOIN fused_connection_resources res
			  ON res.id = $5
			 AND res.connection_id = c.id
			 AND res.is_active
			WHERE c.id = $4
			  AND c.bucket_id = $6
			  AND c.service_id = $2
			  AND c.auth_name = $3
			  AND ($5::uuid IS NULL OR res.id IS NOT NULL)
		`, tokenID, serviceID, b.AuthName, b.AuthConnectionID, nullableUUIDPtr(b.ResourceID), exactBucketID)
		// Surface database failures directly without leaking connection details.
		if err != nil {
			return fmt.Errorf("insert execution token binding: %w", err)
		}
		// Zero inserted rows means the connection was missing, lived in another service's bucket, or referenced an inactive/foreign resource.
		if tag.RowsAffected() != 1 {
			return ErrExecutionTokenBindingInvalid
		}
	}
	return nil
}

// scanTokenPolicy decodes one fused_token_policies row into a TokenPolicy struct.
func scanTokenPolicy(scanner interface{ Scan(...any) error }) (*TokenPolicy, error) {
	var policy TokenPolicy
	var serviceBucketsRaw, webhookBucketsRaw, versionPinsRaw []byte
	err := scanner.Scan(
		&policy.ID, &policy.Name, &policy.OwnerSubjectID, &policy.OwnerTeamID, &policy.DefaultBucketID,
		&serviceBucketsRaw, &webhookBucketsRaw, &policy.AllowedOperations, &versionPinsRaw,
		&policy.AllowedEvents, &policy.AllowedTransports, &policy.CanDelegate,
		&policy.MaxChildTTLSec, &policy.RateLimitRPM, &policy.ConcurrencyLimit,
		&policy.CreatedAt, &policy.UpdatedAt,
	)
	// Propagate pgx.ErrNoRows and scan errors directly to the caller.
	if err != nil {
		return nil, err
	}
	// Decode JSONB maps into non-nil Go maps so callers never hit nil-map surprises.
	if err := unmarshalTokenJSONFields(serviceBucketsRaw, webhookBucketsRaw, versionPinsRaw, &policy.ServiceBuckets, &policy.WebhookBuckets, &policy.VersionPins); err != nil {
		return nil, fmt.Errorf("decode token policy JSON fields: %w", err)
	}
	return &policy, nil
}

// scanExecutionToken decodes one fused_execution_tokens row without exposing token_hash.
func scanExecutionToken(scanner interface{ Scan(...any) error }) (*ExecutionToken, error) {
	var tok ExecutionToken
	var serviceBucketsRaw, webhookBucketsRaw, versionPinsRaw []byte
	var bindingMode string
	err := scanner.Scan(
		&tok.ID, &tok.Name, &tok.PolicyID, &tok.GrantID, &tok.GrantRev, &tok.ParentTokenID, &tok.PrincipalID,
		&tok.DefaultBucketID, &serviceBucketsRaw, &webhookBucketsRaw,
		&tok.AllowedOperations, &versionPinsRaw, &tok.AllowedEvents, &tok.AllowedTransports,
		&bindingMode, &tok.VerifiedActorFingerprint, &tok.CanDelegate, &tok.MaxChildTTLSec, &tok.RateLimitRPM,
		&tok.ConcurrencyLimit, &tok.IssuedBySubject, &tok.ExpiresAt, &tok.RevokedAt,
		&tok.LastUsedAt, &tok.CreatedAt,
	)
	// Propagate pgx.ErrNoRows and scan errors unchanged.
	if err != nil {
		return nil, err
	}
	tok.BindingMode = ExecutionTokenBindingMode(bindingMode)
	// Decode JSONB maps strictly so malformed stored records fail closed.
	if err := unmarshalTokenJSONFields(serviceBucketsRaw, webhookBucketsRaw, versionPinsRaw, &tok.ServiceBuckets, &tok.WebhookBuckets, &tok.VersionPins); err != nil {
		return nil, fmt.Errorf("decode execution token JSON fields: %w", err)
	}
	return &tok, nil
}

// marshalTokenJSONFields encodes optional bucket and version-pin maps into canonical JSONB payloads.
func marshalTokenJSONFields(serviceBuckets, webhookBuckets map[string]uuid.UUID, versionPins map[string]string) ([]byte, []byte, []byte, error) {
	// Ensure nil maps persist as '{}' rather than JSON null so JSONB queries stay consistent.
	if serviceBuckets == nil {
		serviceBuckets = map[string]uuid.UUID{}
	}
	if webhookBuckets == nil {
		webhookBuckets = map[string]uuid.UUID{}
	}
	if versionPins == nil {
		versionPins = map[string]string{}
	}
	sbRaw, err := json.Marshal(serviceBuckets)
	// Fail immediately on any serialization error.
	if err != nil {
		return nil, nil, nil, err
	}
	wbRaw, err := json.Marshal(webhookBuckets)
	if err != nil {
		return nil, nil, nil, err
	}
	vpRaw, err := json.Marshal(versionPins)
	if err != nil {
		return nil, nil, nil, err
	}
	return sbRaw, wbRaw, vpRaw, nil
}

// unmarshalTokenJSONFields decodes stored JSONB maps into initialized Go maps.
func unmarshalTokenJSONFields(sbRaw, wbRaw, vpRaw []byte, sbDst, wbDst *map[string]uuid.UUID, vpDst *map[string]string) error {
	sb := map[string]uuid.UUID{}
	// Decode service_buckets when non-empty.
	if len(sbRaw) > 0 {
		if err := json.Unmarshal(sbRaw, &sb); err != nil {
			return err
		}
	}
	wb := map[string]uuid.UUID{}
	// Decode webhook_buckets when non-empty.
	if len(wbRaw) > 0 {
		if err := json.Unmarshal(wbRaw, &wb); err != nil {
			return err
		}
	}
	vp := map[string]string{}
	// Decode version_pins when non-empty.
	if len(vpRaw) > 0 {
		if err := json.Unmarshal(vpRaw, &vp); err != nil {
			return err
		}
	}
	*sbDst = sb
	*wbDst = wb
	*vpDst = vp
	return nil
}

// mapTokenPolicyPGError translates PostgreSQL integrity violations into stable policy errors.
func mapTokenPolicyPGError(err error) error {
	var pgErr *pgconn.PgError
	// Only inspect structured PostgreSQL errors; pass generic transport errors through.
	if !errors.As(err, &pgErr) {
		return err
	}
	switch pgErr.Code {
	case "23505":
		return ErrTokenPolicyNameConflict
	case "23503", "23514":
		return ErrTokenPolicyInvalid
	default:
		return err
	}
}

// mapExecutionTokenPGError translates PostgreSQL constraint failures into domain execution-token errors.
func mapExecutionTokenPGError(err error) error {
	var pgErr *pgconn.PgError
	// Pass non-PostgreSQL transport failures through unchanged.
	if !errors.As(err, &pgErr) {
		return err
	}
	switch pgErr.Code {
	case "23505":
		return ErrExecutionTokenHashConflict
	case "23514":
		// Map the hard depth-1 check constraint explicitly to delegation forbidden.
		if pgErr.ConstraintName == "chk_execution_tokens_depth_one" {
			return ErrExecutionTokenDelegationForbidden
		}
		return ErrExecutionTokenInvalid
	case "23503":
		return ErrExecutionTokenInvalid
	default:
		return err
	}
}
