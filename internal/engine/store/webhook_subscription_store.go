package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/shared/webhooklifecycle"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// WebhookSubscriptionStatus represents the durable lifecycle state of an Engine-managed remote subscription.
type WebhookSubscriptionStatus string

const (
	// WebhookSubscriptionStatusPending marks a subscription awaiting initial remote registration.
	WebhookSubscriptionStatusPending WebhookSubscriptionStatus = "pending"
	// WebhookSubscriptionStatusActive marks a registered subscription actively receiving deliveries.
	WebhookSubscriptionStatusActive WebhookSubscriptionStatus = "active"
	// WebhookSubscriptionStatusRotating marks a subscription undergoing replacement channel cutover.
	WebhookSubscriptionStatusRotating WebhookSubscriptionStatus = "rotating"
	// WebhookSubscriptionStatusRenewFailed marks a subscription backing off after a transient lifecycle error.
	WebhookSubscriptionStatusRenewFailed WebhookSubscriptionStatus = "renew_failed"
	// WebhookSubscriptionStatusReconnectRequired pauses keep-alive until the user re-authenticates OAuth.
	WebhookSubscriptionStatusReconnectRequired WebhookSubscriptionStatus = "reconnect_required"
	// WebhookSubscriptionStatusDraining marks a superseded or removed channel awaiting unregister after drain_until.
	WebhookSubscriptionStatusDraining WebhookSubscriptionStatus = "draining"
	// WebhookSubscriptionStatusStopped marks a torn-down channel whose encrypted secret has been cleared.
	WebhookSubscriptionStatusStopped WebhookSubscriptionStatus = "stopped"
)

// farFutureWebhookActionAt keeps non-expiring active subscriptions out of due-claim scans.
var farFutureWebhookActionAt = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

var (
	// ErrWebhookSubscriptionNotFound is returned when no matching managed webhook subscription exists.
	ErrWebhookSubscriptionNotFound = errors.New("webhook subscription not found")
	// ErrInvalidWebhookSubscriptionClaim is returned when a worker passes invalid lease or batch parameters.
	ErrInvalidWebhookSubscriptionClaim = errors.New("invalid webhook subscription claim parameters")
)

// WebhookManagedConfig stores non-secret apply-time resolved lifecycle settings on fused_workspace_webhooks.
type WebhookManagedConfig struct {
	AuthType string         `json:"auth_type,omitempty"`
	AuthName string         `json:"auth_name,omitempty"`
	Events   []string       `json:"events,omitempty"`
	Params   map[string]any `json:"params,omitempty"`
}

// WebhookSubscription is one Engine-managed remote webhook or expiring watch channel row
// persisted in fused_webhook_lifecycle_subscriptions.
type WebhookSubscription struct {
	ID                     uuid.UUID
	WebhookID              uuid.UUID
	ServiceID              uuid.UUID
	ServiceVersionID       uuid.UUID
	BucketID               uuid.UUID
	AuthConnectionID       *uuid.UUID
	UserRef                string
	Scope                  webhooklifecycle.Scope
	Status                 WebhookSubscriptionStatus
	ChannelID              string
	RemoteID               string
	ResourceID             string
	SecretCiphertext       []byte
	State                  json.RawMessage
	ExpiresAt              *time.Time
	NextActionAt           time.Time
	LeaseOwner             string
	LeaseExpiresAt         *time.Time
	AttemptCount           int
	LastErrorCode          string
	LastErrorAt            *time.Time
	HydratePending         bool
	HydrateLeaseOwner      string
	HydrateLeaseExpiresAt  *time.Time
	RegisteringAppFamilyID *uuid.UUID
	RegisteringAppID       *uuid.UUID
	RegisterHookEntryID    *string
	RemoveHookEntryID      *string
	CleanupBlockedReason   *string
	SupersededBy           *uuid.UUID
	DrainUntil             *time.Time
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

// WebhookSubscriptionClaim pairs a leased subscription with its owning workspace webhook row
// so lifecycle workers execute hooks without per-subscription lookup fan-out.
type WebhookSubscriptionClaim struct {
	Subscription WebhookSubscription
	Webhook      WorkspaceWebhook
}

// WebhookHydrationClaim pairs a hydration-leased subscription with its owning workspace webhook row
// so hydration workers fetch deltas and publish events in one batched claim query.
type WebhookHydrationClaim struct {
	Subscription WebhookSubscription
	Webhook      WorkspaceWebhook
}

// WebhookSubscriptionSummary aggregates non-secret subscription counts and health for one workspace webhook.
type WebhookSubscriptionSummary struct {
	Active            int        `json:"active"`
	Pending           int        `json:"pending"`
	Rotating          int        `json:"rotating"`
	RenewFailed       int        `json:"renew_failed"`
	ReconnectRequired int        `json:"reconnect_required"`
	Draining          int        `json:"draining"`
	NextRenewAt       *time.Time `json:"next_renew_at,omitempty"`
	LastErrorCode     string     `json:"last_error_code,omitempty"`
}

// WebhookSubscriptionStore is the narrow persistence boundary shared by webhook config apply,
// lifecycle workers, OAuth connection hooks, ingress verification, hydration workers, and read summaries.
type WebhookSubscriptionStore interface {
	UpsertPendingWebhookSubscription(ctx context.Context, sub WebhookSubscription) (*WebhookSubscription, error)
	BackfillConnectionWebhookSubscriptions(ctx context.Context, webhookID, serviceID, serviceVersionID, bucketID uuid.UUID) (int64, error)
	ListManagedConnectionWebhooks(ctx context.Context, bucketID, serviceID uuid.UUID) ([]WorkspaceWebhook, error)
	DrainWebhookSubscriptionsByWebhookID(ctx context.Context, webhookID uuid.UUID, now time.Time) (int64, error)
	DrainWebhookSubscriptionsByConnectionID(ctx context.Context, connectionID uuid.UUID, now time.Time) (int64, error)
	MarkConnectionWebhookSubscriptionsReconnectRequired(ctx context.Context, connectionID uuid.UUID, errorCode string, now time.Time) (int64, error)
	ReopenConnectionWebhookSubscriptions(ctx context.Context, connectionID uuid.UUID, now time.Time) (int64, error)
	GetWebhookSubscriptionByChannel(ctx context.Context, webhookID uuid.UUID, channelID string, now time.Time) (*WebhookSubscription, error)
	GetPrimaryWebhookSubscription(ctx context.Context, webhookID uuid.UUID, authConnectionID *uuid.UUID) (*WebhookSubscription, error)
	ClaimDueWebhookSubscriptions(ctx context.Context, leaseOwner string, now, leaseExpiresAt time.Time, limit int) ([]WebhookSubscriptionClaim, error)
	CompleteWebhookSubscriptionRegistration(ctx context.Context, id uuid.UUID, leaseOwner, remoteID, resourceID string, secretCiphertext []byte, state json.RawMessage, expiresAt *time.Time, nextActionAt, now time.Time) (bool, error)
	CompleteWebhookSubscriptionRenewal(ctx context.Context, id uuid.UUID, leaseOwner string, expiresAt *time.Time, nextActionAt, now time.Time) (bool, error)
	RotateWebhookSubscription(ctx context.Context, oldID uuid.UUID, leaseOwner string, replacement WebhookSubscription, drainUntil, now time.Time) (*WebhookSubscription, bool, error)
	MarkWebhookSubscriptionStopped(ctx context.Context, id uuid.UUID, leaseOwner string, now time.Time) (bool, error)
	RecordWebhookSubscriptionFailure(ctx context.Context, id uuid.UUID, leaseOwner string, nextStatus WebhookSubscriptionStatus, errorCode string, nextActionAt, now time.Time) (bool, error)
	FlagWebhookSubscriptionHydratePending(ctx context.Context, webhookID uuid.UUID, channelID string, now time.Time) (bool, error)
	ClaimPendingWebhookHydrations(ctx context.Context, leaseOwner string, now, leaseExpiresAt time.Time, limit int) ([]WebhookHydrationClaim, error)
	CompleteWebhookHydrationCursor(ctx context.Context, id uuid.UUID, leaseOwner string, state json.RawMessage, morePages bool, now time.Time) (bool, error)
	ListWebhookSubscriptionSummaries(ctx context.Context, webhookIDs []uuid.UUID) (map[uuid.UUID]WebhookSubscriptionSummary, error)
}

// WebhookSubscriptionAppLifecycleStore persists app-owned useWebhook hook outcomes
// (blocked cleanup after credential revocation and ambiguous registration review flags)
// without breaking existing WebhookSubscriptionStore adapters.
type WebhookSubscriptionAppLifecycleStore interface {
	RecordWebhookSubscriptionCleanupBlocked(ctx context.Context, id uuid.UUID, leaseOwner, reason, errorCode string, now time.Time) (bool, error)
	RecordWebhookSubscriptionAmbiguousRegistration(ctx context.Context, id uuid.UUID, leaseOwner, errorCode string, now time.Time) (bool, error)
}

// UnifiedAppWebhookOwningKeyPrefix namespaces fused_workspace_webhooks rows automatically managed
// by Unified App useWebhook declarations so they never collide with static kind: webhook configs.
const UnifiedAppWebhookOwningKeyPrefix = "unified_app_webhook:"

// PromotedUnifiedAppRef identifies an active promoted Unified App version bound to a runtime bucket.
type PromotedUnifiedAppRef struct {
	AccountID   uuid.UUID
	AppFamilyID uuid.UUID
	ActiveAppID uuid.UUID
}

// UnifiedAppWebhookProvisionStore reconciles app-owned useWebhook ingress registrations,
// workspace/connection subscriptions, active promoted app discovery on OAuth connect, and
// draining of removed hooks across promotions without breaking existing WebhookSubscriptionStore mocks.
type UnifiedAppWebhookProvisionStore interface {
	UpsertUnifiedAppManagedWebhook(ctx context.Context, webhook WorkspaceWebhook) (*WorkspaceWebhook, error)
	UpsertAppWebhookSubscription(ctx context.Context, sub WebhookSubscription) (*WebhookSubscription, error)
	BackfillAppConnectionWebhookSubscriptions(ctx context.Context, sub WebhookSubscription) (int64, error)
	ListPrimaryAppWebhookSubscriptionsByFamily(ctx context.Context, familyID uuid.UUID) ([]WebhookSubscription, error)
	DrainWebhookSubscriptionByID(ctx context.Context, subscriptionID uuid.UUID, now time.Time) (bool, error)
	ListActivePromotedUnifiedAppsForBucketService(ctx context.Context, bucketID, serviceID uuid.UUID) ([]PromotedUnifiedAppRef, error)
}

var _ WebhookSubscriptionStore = (*postgresStore)(nil)
var _ WebhookSubscriptionAppLifecycleStore = (*postgresStore)(nil)
var _ UnifiedAppWebhookProvisionStore = (*postgresStore)(nil)
var _ UnifiedAppWebhookProvisionStore = (*cachedStore)(nil)

const webhookSubscriptionColumns = `
	id, webhook_id, service_id, service_version_id, bucket_id,
	auth_connection_id, user_ref, scope, status,
	channel_id, remote_id, resource_id, secret_ciphertext, state,
	expires_at, next_action_at, lease_owner, lease_expires_at,
	attempt_count, last_error_code, last_error_at,
	hydrate_pending, hydrate_lease_owner, hydrate_lease_expires_at,
	registering_app_family_id, registering_app_id, register_hook_entry_id, remove_hook_entry_id, cleanup_blocked_reason,
	superseded_by, drain_until, created_at, updated_at`

// prefixedWebhookSubscriptionColumns qualifies subscription columns for joined worker claim queries.
func prefixedWebhookSubscriptionColumns(alias string) string {
	return fmt.Sprintf(`
		%s.id, %s.webhook_id, %s.service_id, %s.service_version_id, %s.bucket_id,
		%s.auth_connection_id, %s.user_ref, %s.scope, %s.status,
		%s.channel_id, %s.remote_id, %s.resource_id, %s.secret_ciphertext, %s.state,
		%s.expires_at, %s.next_action_at, %s.lease_owner, %s.lease_expires_at,
		%s.attempt_count, %s.last_error_code, %s.last_error_at,
		%s.hydrate_pending, %s.hydrate_lease_owner, %s.hydrate_lease_expires_at,
		%s.registering_app_family_id, %s.registering_app_id, %s.register_hook_entry_id, %s.remove_hook_entry_id, %s.cleanup_blocked_reason,
		%s.superseded_by, %s.drain_until, %s.created_at, %s.updated_at`,
		alias, alias, alias, alias, alias,
		alias, alias, alias, alias,
		alias, alias, alias, alias, alias,
		alias, alias, alias, alias,
		alias, alias, alias,
		alias, alias, alias,
		alias, alias, alias, alias, alias,
		alias, alias, alias, alias,
	)
}

// prefixedWorkspaceWebhookWithAccountColumns qualifies webhook and singleton workspace columns for claim joins.
func prefixedWorkspaceWebhookWithAccountColumns(webhookAlias, workspaceAlias string) string {
	return fmt.Sprintf(`
		%s.id, %s.service_id, %s.service_version_id,
		%s.label, %s.slug,
		%s.auth_type, %s.auth_location, %s.auth_key_name,
		%s.signature_header, %s.verification_headers, %s.event_extraction_path,
		%s.signature_policy, %s.callback_url,
		%s.secret_ref, %s.secret_bucket_id, %s.owning_config_key,
		%s.created_at, %s.updated_at, %s.relay_config,
		%s.lifecycle_policy, %s.managed_config, %s.managed_bucket_id,
		COALESCE(%s.account_id, '00000000-0000-0000-0000-000000000000'::uuid)`,
		webhookAlias, webhookAlias, webhookAlias,
		webhookAlias, webhookAlias,
		webhookAlias, webhookAlias, webhookAlias,
		webhookAlias, webhookAlias, webhookAlias,
		webhookAlias, webhookAlias,
		webhookAlias, webhookAlias, webhookAlias,
		webhookAlias, webhookAlias, webhookAlias,
		webhookAlias, webhookAlias, webhookAlias,
		workspaceAlias,
	)
}

// normalizeSubscriptionState guarantees PostgreSQL jsonb parameters always receive a valid JSON object.
func normalizeSubscriptionState(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	// Empty or null state defaults to an empty JSON object so jsonb NOT NULL constraints always hold.
	if trimmed == "" || trimmed == "null" {
		return "{}"
	}
	return trimmed
}

// normalizeNextActionAt supplies a safe non-null schedule timestamp for both expiring and non-expiring subscriptions.
func normalizeNextActionAt(nextActionAt time.Time, expiresAt *time.Time, fallback time.Time) time.Time {
	// Respect explicit caller scheduling whenever provided.
	if !nextActionAt.IsZero() {
		return nextActionAt
	}
	// Non-expiring active registrations park in the far future so due scans never spin on them.
	if expiresAt == nil {
		return farFutureWebhookActionAt
	}
	// Default expiring registrations without an explicit schedule to the supplied fallback time.
	return fallback
}

// primaryWebhookSubscriptionConflictUpdateSQL generates the shared ON CONFLICT DO UPDATE SET clause
// for primary webhook subscriptions, gating service_version_id, bucket_id, and app attribution
// updates on unregistered pending rows when flagExpr is true while preserving active channels and cursor state.
func primaryWebhookSubscriptionConflictUpdateSQL(flagExpr string) string {
	unregistered := fmt.Sprintf("(%s AND fused_webhook_lifecycle_subscriptions.status = 'pending' AND fused_webhook_lifecycle_subscriptions.remote_id = '')", flagExpr)
	return fmt.Sprintf(`
			service_version_id = CASE
				WHEN fused_webhook_lifecycle_subscriptions.registering_app_id IS NULL OR %[1]s
				THEN EXCLUDED.service_version_id
				ELSE fused_webhook_lifecycle_subscriptions.service_version_id
			END,
			bucket_id = CASE
				WHEN fused_webhook_lifecycle_subscriptions.registering_app_id IS NULL OR %[1]s
				THEN EXCLUDED.bucket_id
				ELSE fused_webhook_lifecycle_subscriptions.bucket_id
			END,
			user_ref = CASE
				WHEN EXCLUDED.user_ref <> '' THEN EXCLUDED.user_ref
				ELSE fused_webhook_lifecycle_subscriptions.user_ref
			END,
			registering_app_family_id = CASE
				WHEN %[1]s
				THEN COALESCE(EXCLUDED.registering_app_family_id, fused_webhook_lifecycle_subscriptions.registering_app_family_id)
				ELSE COALESCE(fused_webhook_lifecycle_subscriptions.registering_app_family_id, EXCLUDED.registering_app_family_id)
			END,
			registering_app_id = CASE
				WHEN %[1]s
				THEN COALESCE(EXCLUDED.registering_app_id, fused_webhook_lifecycle_subscriptions.registering_app_id)
				ELSE COALESCE(fused_webhook_lifecycle_subscriptions.registering_app_id, EXCLUDED.registering_app_id)
			END,
			register_hook_entry_id = CASE
				WHEN %[1]s
				THEN COALESCE(EXCLUDED.register_hook_entry_id, fused_webhook_lifecycle_subscriptions.register_hook_entry_id)
				ELSE COALESCE(fused_webhook_lifecycle_subscriptions.register_hook_entry_id, EXCLUDED.register_hook_entry_id)
			END,
			remove_hook_entry_id = CASE
				WHEN %[1]s
				THEN EXCLUDED.remove_hook_entry_id
				ELSE COALESCE(fused_webhook_lifecycle_subscriptions.remove_hook_entry_id, EXCLUDED.remove_hook_entry_id)
			END,
			cleanup_blocked_reason = COALESCE(EXCLUDED.cleanup_blocked_reason, fused_webhook_lifecycle_subscriptions.cleanup_blocked_reason),
			updated_at = NOW()`, unregistered)
}

// upsertPrimaryWebhookSubscription inserts or reconciles one primary webhook subscription row,
// allowing unregistered pending app attribution updates only when updatePendingAttribution is true.
func (s *postgresStore) upsertPrimaryWebhookSubscription(ctx context.Context, sub WebhookSubscription, updatePendingAttribution bool, caller string) (*WebhookSubscription, error) {
	// Generate a unique channel identifier when the caller leaves it blank.
	if strings.TrimSpace(sub.ChannelID) == "" {
		sub.ChannelID = uuid.NewString()
	}
	// Default initial action time to now so background workers pick up new subscriptions immediately.
	if sub.NextActionAt.IsZero() {
		sub.NextActionAt = time.Now().UTC()
	}
	query := `
		INSERT INTO fused_webhook_lifecycle_subscriptions (
			webhook_id, service_id, service_version_id, bucket_id,
			auth_connection_id, user_ref, scope, status,
			channel_id, state, next_action_at,
			registering_app_family_id, registering_app_id, register_hook_entry_id, remove_hook_entry_id, cleanup_blocked_reason
		) VALUES (
			$1, $2, $3, $4,
			$5, $6, $7, 'pending',
			$8, $9::jsonb, $10,
			$11, $12, $13, $14, $15
		)
		ON CONFLICT (webhook_id, COALESCE(auth_connection_id, '00000000-0000-0000-0000-000000000000'::uuid))
		WHERE webhook_id IS NOT NULL AND status IN ('pending', 'active', 'rotating', 'renew_failed', 'reconnect_required')
		DO UPDATE SET` + primaryWebhookSubscriptionConflictUpdateSQL("$16::boolean") + `
		RETURNING ` + webhookSubscriptionColumns
	row := s.db.QueryRow(ctx, query,
		sub.WebhookID, sub.ServiceID, sub.ServiceVersionID, sub.BucketID,
		sub.AuthConnectionID, sub.UserRef, string(sub.Scope),
		sub.ChannelID, normalizeSubscriptionState(sub.State), sub.NextActionAt,
		sub.RegisteringAppFamilyID, sub.RegisteringAppID, sub.RegisterHookEntryID, sub.RemoveHookEntryID, sub.CleanupBlockedReason,
		updatePendingAttribution,
	)
	saved, err := scanWebhookSubscription(row)
	// Surface persistence failures without masking constraint errors.
	if err != nil {
		return nil, fmt.Errorf("%s: %w", caller, err)
	}
	return &saved, nil
}

// backfillConnectionWebhookSubscriptions enrolls every healthy OAuth/OIDC connection matching
// (sub.BucketID, sub.ServiceID) into pending connection-scoped subscriptions, updating unregistered
// pending app attribution only when updatePendingAttribution is true.
func (s *postgresStore) backfillConnectionWebhookSubscriptions(ctx context.Context, sub WebhookSubscription, updatePendingAttribution bool, caller string) (int64, error) {
	actionAt := sub.NextActionAt
	// Default initial action time to now so background workers claim backfilled rows immediately.
	if actionAt.IsZero() {
		actionAt = time.Now().UTC()
	}
	query := `
		INSERT INTO fused_webhook_lifecycle_subscriptions (
			webhook_id, service_id, service_version_id, bucket_id,
			auth_connection_id, user_ref, scope, status,
			channel_id, state, next_action_at,
			registering_app_family_id, registering_app_id, register_hook_entry_id, remove_hook_entry_id, cleanup_blocked_reason
		)
		SELECT
			$1, $2, $3, $4,
			conn.id, conn.end_user_ref, 'connection', 'pending',
			gen_random_uuid()::text, '{}'::jsonb, $5,
			$6, $7, $8, $9, NULL
		FROM fused_auth_connections conn
		WHERE conn.bucket_id = $4
		  AND conn.service_id = $2
		  AND conn.refresh_state <> 'reconnect_required'
		ON CONFLICT (webhook_id, COALESCE(auth_connection_id, '00000000-0000-0000-0000-000000000000'::uuid))
		WHERE webhook_id IS NOT NULL AND status IN ('pending', 'active', 'rotating', 'renew_failed', 'reconnect_required')
		DO UPDATE SET` + primaryWebhookSubscriptionConflictUpdateSQL("$10::boolean") + `
		WHERE $10::boolean
		  AND fused_webhook_lifecycle_subscriptions.status = 'pending'
		  AND fused_webhook_lifecycle_subscriptions.remote_id = ''`
	tag, err := s.db.Exec(ctx, query,
		sub.WebhookID, sub.ServiceID, sub.ServiceVersionID, sub.BucketID,
		actionAt,
		sub.RegisteringAppFamilyID, sub.RegisteringAppID, sub.RegisterHookEntryID, sub.RemoveHookEntryID,
		updatePendingAttribution,
	)
	// Report backfill query errors to the caller for logging or retry.
	if err != nil {
		return 0, fmt.Errorf("%s: %w", caller, err)
	}
	return tag.RowsAffected(), nil
}

// UpsertPendingWebhookSubscription idempotently creates a primary pending subscription row
// while preserving any existing active channel, remote identifiers, and cursor state on re-apply.
func (s *postgresStore) UpsertPendingWebhookSubscription(ctx context.Context, sub WebhookSubscription) (*WebhookSubscription, error) {
	return s.upsertPrimaryWebhookSubscription(ctx, sub, false, "UpsertPendingWebhookSubscription")
}

// BackfillConnectionWebhookSubscriptions creates pending subscription rows for every active
// OAuth/OIDC connection matching (bucket_id, service_id) that lacks a primary subscription.
func (s *postgresStore) BackfillConnectionWebhookSubscriptions(ctx context.Context, webhookID, serviceID, serviceVersionID, bucketID uuid.UUID) (int64, error) {
	return s.backfillConnectionWebhookSubscriptions(ctx, WebhookSubscription{
		WebhookID:        webhookID,
		ServiceID:        serviceID,
		ServiceVersionID: serviceVersionID,
		BucketID:         bucketID,
	}, false, "BackfillConnectionWebhookSubscriptions")
}

// ListManagedConnectionWebhooks returns all connection-scoped managed webhook registrations
// bound to the given (bucket_id, service_id) so OAuth completion hooks can enqueue subscriptions in one query.
func (s *postgresStore) ListManagedConnectionWebhooks(ctx context.Context, bucketID, serviceID uuid.UUID) ([]WorkspaceWebhook, error) {
	rows, err := s.db.Query(ctx,
		selectWorkspaceWebhookSQL+`
		WHERE managed_bucket_id = $1
		  AND service_id = $2
		  AND lifecycle_policy IS NOT NULL
		  AND managed_config IS NOT NULL
		  AND lifecycle_policy->>'scope' = 'connection'
		  AND owning_config_key NOT LIKE 'unified_app_webhook:%'
		ORDER BY label, id`,
		bucketID, serviceID,
	)
	// Fail explicitly on database errors rather than silently skipping connection subscription enrollment.
	if err != nil {
		return nil, fmt.Errorf("ListManagedConnectionWebhooks: query: %w", err)
	}
	defer rows.Close()
	var out []WorkspaceWebhook
	// Decode each matching registration row using the shared workspace webhook scanner.
	for rows.Next() {
		webhook, scanErr := scanWorkspaceWebhookRows(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("ListManagedConnectionWebhooks: scan: %w", scanErr)
		}
		out = append(out, webhook)
	}
	return out, rows.Err()
}

// DrainWebhookSubscriptionsByWebhookID transitions all non-stopped subscriptions for one webhook
// to immediate draining so background workers run remote unregister hooks cleanly.
func (s *postgresStore) DrainWebhookSubscriptionsByWebhookID(ctx context.Context, webhookID uuid.UUID, now time.Time) (int64, error) {
	tag, err := s.db.Exec(ctx, `
		UPDATE fused_webhook_lifecycle_subscriptions
		SET status = 'draining',
			drain_until = $2,
			next_action_at = $2,
			lease_owner = '',
			lease_expires_at = NULL,
			hydrate_pending = false,
			updated_at = $2
		WHERE webhook_id = $1
		  AND status <> 'stopped'`,
		webhookID, now,
	)
	// Propagate drain errors so callers know teardown scheduling did not commit.
	if err != nil {
		return 0, fmt.Errorf("DrainWebhookSubscriptionsByWebhookID: %w", err)
	}
	return tag.RowsAffected(), nil
}

// DrainWebhookSubscriptionsByConnectionID transitions all non-stopped subscriptions owned by a
// disconnected or revoked OAuth connection to immediate draining.
func (s *postgresStore) DrainWebhookSubscriptionsByConnectionID(ctx context.Context, connectionID uuid.UUID, now time.Time) (int64, error) {
	tag, err := s.db.Exec(ctx, `
		UPDATE fused_webhook_lifecycle_subscriptions
		SET status = 'draining',
			drain_until = $2,
			next_action_at = $2,
			lease_owner = '',
			lease_expires_at = NULL,
			hydrate_pending = false,
			updated_at = $2
		WHERE auth_connection_id = $1
		  AND status <> 'stopped'`,
		connectionID, now,
	)
	// Propagate drain errors so disconnect handlers can record teardown failures.
	if err != nil {
		return 0, fmt.Errorf("DrainWebhookSubscriptionsByConnectionID: %w", err)
	}
	return tag.RowsAffected(), nil
}

// MarkConnectionWebhookSubscriptionsReconnectRequired pauses keep-alive for a connection's
// primary subscriptions after OAuth refresh enters reconnect_required.
func (s *postgresStore) MarkConnectionWebhookSubscriptionsReconnectRequired(ctx context.Context, connectionID uuid.UUID, errorCode string, now time.Time) (int64, error) {
	tag, err := s.db.Exec(ctx, `
		UPDATE fused_webhook_lifecycle_subscriptions
		SET status = 'reconnect_required',
			last_error_code = $2,
			last_error_at = $3,
			lease_owner = '',
			lease_expires_at = NULL,
			updated_at = $3
		WHERE auth_connection_id = $1
		  AND status IN ('pending', 'active', 'rotating', 'renew_failed')`,
		connectionID, errorCode, now,
	)
	// Surface database errors instead of silently leaving subscriptions retrying dead tokens.
	if err != nil {
		return 0, fmt.Errorf("MarkConnectionWebhookSubscriptionsReconnectRequired: %w", err)
	}
	return tag.RowsAffected(), nil
}

// ReopenConnectionWebhookSubscriptions moves reconnect_required subscriptions back to pending
// when a user reconnects, preserving persisted cursor state so interim deltas are not lost.
func (s *postgresStore) ReopenConnectionWebhookSubscriptions(ctx context.Context, connectionID uuid.UUID, now time.Time) (int64, error) {
	tag, err := s.db.Exec(ctx, `
		UPDATE fused_webhook_lifecycle_subscriptions
		SET status = 'pending',
			next_action_at = $2,
			attempt_count = 0,
			last_error_code = '',
			lease_owner = '',
			lease_expires_at = NULL,
			updated_at = $2
		WHERE auth_connection_id = $1
		  AND status = 'reconnect_required'`,
		connectionID, now,
	)
	// Propagate errors so reconnect callers know whether paused subscriptions resumed.
	if err != nil {
		return 0, fmt.Errorf("ReopenConnectionWebhookSubscriptions: %w", err)
	}
	return tag.RowsAffected(), nil
}

// GetWebhookSubscriptionByChannel performs the O(1) ingress lookup for channel_token verification,
// matching active/rotating channels and superseded draining channels still inside their grace window.
func (s *postgresStore) GetWebhookSubscriptionByChannel(ctx context.Context, webhookID uuid.UUID, channelID string, now time.Time) (*WebhookSubscription, error) {
	row := s.db.QueryRow(ctx,
		`SELECT `+webhookSubscriptionColumns+`
		FROM fused_webhook_lifecycle_subscriptions
		WHERE webhook_id = $1
		  AND channel_id = $2
		  AND (status IN ('active', 'rotating') OR (status = 'draining' AND drain_until > $3))`,
		webhookID, channelID, now,
	)
	sub, err := scanWebhookSubscription(row)
	// Distinguish missing or expired channels cleanly so ingress can return 401 without 500.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("GetWebhookSubscriptionByChannel: %w", ErrWebhookSubscriptionNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("GetWebhookSubscriptionByChannel: %w", err)
	}
	return &sub, nil
}

// GetPrimaryWebhookSubscription loads the single primary (non-draining, non-stopped) subscription
// for a workspace webhook (nil authConnectionID) or a specific connected user.
func (s *postgresStore) GetPrimaryWebhookSubscription(ctx context.Context, webhookID uuid.UUID, authConnectionID *uuid.UUID) (*WebhookSubscription, error) {
	row := s.db.QueryRow(ctx,
		`SELECT `+webhookSubscriptionColumns+`
		FROM fused_webhook_lifecycle_subscriptions
		WHERE webhook_id = $1
		  AND COALESCE(auth_connection_id, '00000000-0000-0000-0000-000000000000'::uuid) = COALESCE($2::uuid, '00000000-0000-0000-0000-000000000000'::uuid)
		  AND status IN ('pending', 'active', 'rotating', 'renew_failed', 'reconnect_required')`,
		webhookID, authConnectionID,
	)
	sub, err := scanWebhookSubscription(row)
	// Translate pgx.ErrNoRows to the package sentinel for callers checking primary existence.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("GetPrimaryWebhookSubscription: %w", ErrWebhookSubscriptionNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("GetPrimaryWebhookSubscription: %w", err)
	}
	return &sub, nil
}

// ClaimDueWebhookSubscriptions atomically leases one bounded batch of due lifecycle subscriptions
// using FOR UPDATE SKIP LOCKED so concurrent Engine replicas never double-execute hooks.
func (s *postgresStore) ClaimDueWebhookSubscriptions(ctx context.Context, leaseOwner string, now, leaseExpiresAt time.Time, limit int) ([]WebhookSubscriptionClaim, error) {
	// Reject invalid lease owners, non-positive limits, or already-expired leases before touching SQL.
	if strings.TrimSpace(leaseOwner) == "" || limit <= 0 || !leaseExpiresAt.After(now) {
		return nil, ErrInvalidWebhookSubscriptionClaim
	}
	query := `
		WITH candidates AS (
			SELECT id
			FROM fused_webhook_lifecycle_subscriptions
			WHERE status IN ('pending', 'active', 'renew_failed', 'draining')
			  AND next_action_at <= $1
			  AND (lease_expires_at IS NULL OR lease_expires_at <= $1)
			ORDER BY next_action_at ASC, id ASC
			FOR UPDATE SKIP LOCKED
			LIMIT $4
		), claimed AS (
			UPDATE fused_webhook_lifecycle_subscriptions AS sub
			SET lease_owner = $2,
				lease_expires_at = $3,
				updated_at = $1
			FROM candidates
			WHERE sub.id = candidates.id
			RETURNING ` + prefixedWebhookSubscriptionColumns("sub") + `, sub.teardown_lifecycle_policy, sub.teardown_managed_config
		)
		SELECT ` + prefixedWebhookSubscriptionColumns("claimed") + `, ` +
		prefixedClaimWorkspaceWebhookColumns("claimed", "w", "ws") + `
		FROM claimed
		LEFT JOIN fused_workspace_webhooks w ON w.id = claimed.webhook_id
		LEFT JOIN fused_workspaces ws ON true
		ORDER BY claimed.next_action_at ASC, claimed.id ASC`
	rows, err := s.db.Query(ctx, query, now, leaseOwner, leaseExpiresAt, limit)
	// Fail explicitly on claim errors so the worker backs off instead of silently idling.
	if err != nil {
		return nil, fmt.Errorf("ClaimDueWebhookSubscriptions: query: %w", err)
	}
	defer rows.Close()
	return collectWebhookSubscriptionClaims(rows)
}

// CompleteWebhookSubscriptionRegistration commits remote registration outputs under lease CAS,
// transitioning the subscription to active and clearing its worker lease.
func (s *postgresStore) CompleteWebhookSubscriptionRegistration(ctx context.Context, id uuid.UUID, leaseOwner, remoteID, resourceID string, secretCiphertext []byte, state json.RawMessage, expiresAt *time.Time, nextActionAt, now time.Time) (bool, error) {
	// Guard against unowned completions that could overwrite another replica's work.
	if id == uuid.Nil || strings.TrimSpace(leaseOwner) == "" {
		return false, ErrInvalidWebhookSubscriptionClaim
	}
	scheduledNext := normalizeNextActionAt(nextActionAt, expiresAt, now)
	tag, err := s.db.Exec(ctx, `
		UPDATE fused_webhook_lifecycle_subscriptions
		SET status = 'active',
			remote_id = $3,
			resource_id = $4,
			secret_ciphertext = $5,
			state = $6::jsonb,
			expires_at = $7,
			next_action_at = $8,
			lease_owner = '',
			lease_expires_at = NULL,
			attempt_count = 0,
			last_error_code = '',
			last_error_at = NULL,
			updated_at = $9
		WHERE id = $1
		  AND lease_owner = $2`,
		id, leaseOwner, remoteID, resourceID, secretCiphertext,
		normalizeSubscriptionState(state), expiresAt, scheduledNext, now,
	)
	// Surface SQL errors distinctly from lost-lease CAS mismatches (RowsAffected == 0).
	if err != nil {
		return false, fmt.Errorf("CompleteWebhookSubscriptionRegistration: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// CompleteWebhookSubscriptionRenewal commits an in-place patch renewal under lease CAS,
// advancing expires_at and next_action_at while resetting failure counters.
func (s *postgresStore) CompleteWebhookSubscriptionRenewal(ctx context.Context, id uuid.UUID, leaseOwner string, expiresAt *time.Time, nextActionAt, now time.Time) (bool, error) {
	// Guard against unowned completions that could race a reclaiming replica.
	if id == uuid.Nil || strings.TrimSpace(leaseOwner) == "" {
		return false, ErrInvalidWebhookSubscriptionClaim
	}
	scheduledNext := normalizeNextActionAt(nextActionAt, expiresAt, now)
	tag, err := s.db.Exec(ctx, `
		UPDATE fused_webhook_lifecycle_subscriptions
		SET status = 'active',
			expires_at = $3,
			next_action_at = $4,
			lease_owner = '',
			lease_expires_at = NULL,
			attempt_count = 0,
			last_error_code = '',
			last_error_at = NULL,
			updated_at = $5
		WHERE id = $1
		  AND lease_owner = $2`,
		id, leaseOwner, expiresAt, scheduledNext, now,
	)
	// Surface SQL errors distinctly from lost-lease CAS mismatches.
	if err != nil {
		return false, fmt.Errorf("CompleteWebhookSubscriptionRenewal: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// RotateWebhookSubscription atomically promotes a newly registered replacement channel to active
// and transitions the leased predecessor to draining with a bounded grace window and superseded_by pointer.
func (s *postgresStore) RotateWebhookSubscription(ctx context.Context, oldID uuid.UUID, leaseOwner string, replacement WebhookSubscription, drainUntil, now time.Time) (*WebhookSubscription, bool, error) {
	// Require valid old row identity and active lease owner before starting a transaction.
	if oldID == uuid.Nil || strings.TrimSpace(leaseOwner) == "" {
		return nil, false, ErrInvalidWebhookSubscriptionClaim
	}
	// Ensure replacement always has a channel identifier even when callers omit one.
	if strings.TrimSpace(replacement.ChannelID) == "" {
		replacement.ChannelID = uuid.NewString()
	}
	scheduledNext := normalizeNextActionAt(replacement.NextActionAt, replacement.ExpiresAt, now)

	tx, err := s.db.Begin(ctx)
	// Abort cleanly if a transaction cannot be opened.
	if err != nil {
		return nil, false, fmt.Errorf("RotateWebhookSubscription: begin: %w", err)
	}
	defer tx.Rollback(ctx)

	// Transition the old row to draining FIRST so the partial unique index idx_fused_webhook_subs_primary
	// admits the active replacement row inside this same atomic transaction, capturing any pending hydration flag.
	var oldHydratePending bool
	err = tx.QueryRow(ctx, `
		UPDATE fused_webhook_lifecycle_subscriptions
		SET status = 'draining',
			drain_until = $3,
			next_action_at = $3,
			lease_owner = '',
			lease_expires_at = NULL,
			hydrate_pending = false,
			updated_at = $4
		WHERE id = $1
		  AND lease_owner = $2
		RETURNING hydrate_pending`,
		oldID, leaseOwner, drainUntil, now,
	).Scan(&oldHydratePending)
	// A missing row means the lease was lost or stolen; rollback without inserting a duplicate active channel.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("RotateWebhookSubscription: drain old: %w", err)
	}

	// Carry forward any pending hydration ping from the superseded channel onto the active replacement.
	carryHydratePending := replacement.HydratePending || oldHydratePending
	row := tx.QueryRow(ctx, `
		INSERT INTO fused_webhook_lifecycle_subscriptions (
			webhook_id, service_id, service_version_id, bucket_id,
			auth_connection_id, user_ref, scope, status,
			channel_id, remote_id, resource_id, secret_ciphertext, state,
			expires_at, next_action_at, hydrate_pending,
			registering_app_family_id, registering_app_id, register_hook_entry_id, remove_hook_entry_id,
			created_at, updated_at
		) VALUES (
			$1, $2, $3, $4,
			$5, $6, $7, 'active',
			$8, $9, $10, $11, $12::jsonb,
			$13, $14, $15,
			$16, $17, $18, $19,
			$20, $20
		)
		RETURNING `+webhookSubscriptionColumns,
		replacement.WebhookID, replacement.ServiceID, replacement.ServiceVersionID, replacement.BucketID,
		replacement.AuthConnectionID, replacement.UserRef, string(replacement.Scope),
		replacement.ChannelID, replacement.RemoteID, replacement.ResourceID, replacement.SecretCiphertext,
		normalizeSubscriptionState(replacement.State),
		replacement.ExpiresAt, scheduledNext, carryHydratePending,
		replacement.RegisteringAppFamilyID, replacement.RegisteringAppID, replacement.RegisterHookEntryID, replacement.RemoveHookEntryID,
		now,
	)
	created, err := scanWebhookSubscription(row)
	// Abort rotation if inserting the active replacement fails.
	if err != nil {
		return nil, false, fmt.Errorf("RotateWebhookSubscription: insert replacement: %w", err)
	}

	// Link the draining predecessor to its active successor so grace-window pings route hydration to the active cursor.
	if _, err := tx.Exec(ctx, `
		UPDATE fused_webhook_lifecycle_subscriptions
		SET superseded_by = $2,
			updated_at = $3
		WHERE id = $1`,
		oldID, created.ID, now,
	); err != nil {
		return nil, false, fmt.Errorf("RotateWebhookSubscription: link superseded_by: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, false, fmt.Errorf("RotateWebhookSubscription: commit: %w", err)
	}
	return &created, true, nil
}

// MarkWebhookSubscriptionStopped finalizes teardown under lease CAS and wipes secret_ciphertext.
func (s *postgresStore) MarkWebhookSubscriptionStopped(ctx context.Context, id uuid.UUID, leaseOwner string, now time.Time) (bool, error) {
	// Require an explicit lease owner before wiping secret material and finalizing teardown.
	if id == uuid.Nil || strings.TrimSpace(leaseOwner) == "" {
		return false, ErrInvalidWebhookSubscriptionClaim
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE fused_webhook_lifecycle_subscriptions
		SET status = 'stopped',
			secret_ciphertext = NULL,
			lease_owner = '',
			lease_expires_at = NULL,
			hydrate_pending = false,
			hydrate_lease_owner = '',
			hydrate_lease_expires_at = NULL,
			updated_at = $3
		WHERE id = $1
		  AND lease_owner = $2`,
		id, leaseOwner, now,
	)
	// Surface SQL failures distinctly from lost-lease CAS mismatches.
	if err != nil {
		return false, fmt.Errorf("MarkWebhookSubscriptionStopped: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// RecordWebhookSubscriptionFailure persists a classified failure status, increments attempt_count,
// schedules retry backoff, and releases the worker lease under CAS.
func (s *postgresStore) RecordWebhookSubscriptionFailure(ctx context.Context, id uuid.UUID, leaseOwner string, nextStatus WebhookSubscriptionStatus, errorCode string, nextActionAt, now time.Time) (bool, error) {
	// Guard against unowned failure updates that could overwrite a newer replica's attempt.
	if id == uuid.Nil || strings.TrimSpace(leaseOwner) == "" {
		return false, ErrInvalidWebhookSubscriptionClaim
	}
	scheduledNext := nextActionAt
	// Default missing retry timestamps to now so the NOT NULL schedule column stays valid.
	if scheduledNext.IsZero() {
		scheduledNext = now
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE fused_webhook_lifecycle_subscriptions
		SET status = $3,
			last_error_code = $4,
			last_error_at = $6,
			next_action_at = $5,
			attempt_count = attempt_count + 1,
			lease_owner = '',
			lease_expires_at = NULL,
			updated_at = $6
		WHERE id = $1
		  AND lease_owner = $2`,
		id, leaseOwner, string(nextStatus), errorCode, scheduledNext, now,
	)
	// Propagate database errors distinctly from lost-lease CAS mismatches.
	if err != nil {
		return false, fmt.Errorf("RecordWebhookSubscriptionFailure: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// RecordWebhookSubscriptionCleanupBlocked records an auth-revocation cleanup block under lease CAS,
// keeping status = draining while parking next_action_at in the far future to stop blind retries.
func (s *postgresStore) RecordWebhookSubscriptionCleanupBlocked(ctx context.Context, id uuid.UUID, leaseOwner, reason, errorCode string, now time.Time) (bool, error) {
	// Require explicit lease ownership and a non-empty block reason before pausing teardown retries.
	if id == uuid.Nil || strings.TrimSpace(leaseOwner) == "" || strings.TrimSpace(reason) == "" {
		return false, ErrInvalidWebhookSubscriptionClaim
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE fused_webhook_lifecycle_subscriptions
		SET status = 'draining',
			cleanup_blocked_reason = $3,
			last_error_code = $4,
			last_error_at = $5,
			next_action_at = $6,
			attempt_count = attempt_count + 1,
			lease_owner = '',
			lease_expires_at = NULL,
			updated_at = $5
		WHERE id = $1
		  AND lease_owner = $2`,
		id, leaseOwner, strings.TrimSpace(reason), errorCode, now, farFutureWebhookActionAt,
	)
	// Surface SQL errors distinctly from lost-lease CAS mismatches.
	if err != nil {
		return false, fmt.Errorf("RecordWebhookSubscriptionCleanupBlocked: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// RecordWebhookSubscriptionAmbiguousRegistration flags a subscription whose remote register call
// ended ambiguously and parks next_action_at in the far future so workers never blindly re-POST register.
func (s *postgresStore) RecordWebhookSubscriptionAmbiguousRegistration(ctx context.Context, id uuid.UUID, leaseOwner, errorCode string, now time.Time) (bool, error) {
	// Require explicit lease ownership before pausing registration for operator reconciliation.
	if id == uuid.Nil || strings.TrimSpace(leaseOwner) == "" {
		return false, ErrInvalidWebhookSubscriptionClaim
	}
	// Default blank error codes to a bounded sentinel so operators always see why retries paused.
	if strings.TrimSpace(errorCode) == "" {
		errorCode = "register_outcome_ambiguous"
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE fused_webhook_lifecycle_subscriptions
		SET status = 'renew_failed',
			last_error_code = $3,
			last_error_at = $4,
			next_action_at = $5,
			attempt_count = attempt_count + 1,
			lease_owner = '',
			lease_expires_at = NULL,
			updated_at = $4
		WHERE id = $1
		  AND lease_owner = $2`,
		id, leaseOwner, errorCode, now, farFutureWebhookActionAt,
	)
	// Surface SQL errors distinctly from lost-lease CAS mismatches.
	if err != nil {
		return false, fmt.Errorf("RecordWebhookSubscriptionAmbiguousRegistration: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// FlagWebhookSubscriptionHydratePending marks the active subscription needing post-ping hydration.
// When a ping arrives on a draining channel within its grace window, the flag routes to superseded_by
// so cursor advancement remains single-writer on the active replacement.
func (s *postgresStore) FlagWebhookSubscriptionHydratePending(ctx context.Context, webhookID uuid.UUID, channelID string, now time.Time) (bool, error) {
	tag, err := s.db.Exec(ctx, `
		WITH matched AS (
			SELECT COALESCE(superseded_by, id) AS target_id
			FROM fused_webhook_lifecycle_subscriptions
			WHERE webhook_id = $1
			  AND channel_id = $2
			  AND (status IN ('active', 'rotating') OR (status = 'draining' AND drain_until > $3))
		)
		UPDATE fused_webhook_lifecycle_subscriptions AS target
		SET hydrate_pending = true,
			updated_at = $3
		FROM matched
		WHERE target.id = matched.target_id
		  AND target.status IN ('active', 'rotating', 'draining')`,
		webhookID, channelID, now,
	)
	// Surface SQL errors so ingress knows whether durable hydration enqueue succeeded.
	if err != nil {
		return false, fmt.Errorf("FlagWebhookSubscriptionHydratePending: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// ClaimPendingWebhookHydrations atomically leases pending hydration rows using FOR UPDATE SKIP LOCKED,
// resetting hydrate_pending = false at claim time so mid-flight pings coalesce into one follow-up pass.
func (s *postgresStore) ClaimPendingWebhookHydrations(ctx context.Context, leaseOwner string, now, leaseExpiresAt time.Time, limit int) ([]WebhookHydrationClaim, error) {
	// Reject invalid lease parameters before querying PostgreSQL.
	if strings.TrimSpace(leaseOwner) == "" || limit <= 0 || !leaseExpiresAt.After(now) {
		return nil, ErrInvalidWebhookSubscriptionClaim
	}
	query := `
		WITH candidates AS (
			SELECT id
			FROM fused_webhook_lifecycle_subscriptions
			WHERE hydrate_pending = true
			  AND status IN ('active', 'rotating', 'draining')
			  AND (hydrate_lease_expires_at IS NULL OR hydrate_lease_expires_at <= $1)
			ORDER BY updated_at ASC, id ASC
			FOR UPDATE SKIP LOCKED
			LIMIT $4
		), claimed AS (
			UPDATE fused_webhook_lifecycle_subscriptions AS sub
			SET hydrate_pending = false,
				hydrate_lease_owner = $2,
				hydrate_lease_expires_at = $3,
				updated_at = $1
			FROM candidates
			WHERE sub.id = candidates.id
			RETURNING ` + prefixedWebhookSubscriptionColumns("sub") + `
		)
		SELECT ` + prefixedWebhookSubscriptionColumns("claimed") + `, ` +
		prefixedWorkspaceWebhookWithAccountColumns("w", "ws") + `
		FROM claimed
		JOIN fused_workspace_webhooks w ON w.id = claimed.webhook_id
		LEFT JOIN fused_workspaces ws ON true
		ORDER BY claimed.updated_at ASC, claimed.id ASC`
	rows, err := s.db.Query(ctx, query, now, leaseOwner, leaseExpiresAt, limit)
	// Surface query errors explicitly so the worker retries on the next cycle.
	if err != nil {
		return nil, fmt.Errorf("ClaimPendingWebhookHydrations: query: %w", err)
	}
	defer rows.Close()
	return collectWebhookHydrationClaims(rows)
}

// CompleteWebhookHydrationCursor commits the advanced cursor state under hydration-lease CAS,
// preserving any concurrent hydrate_pending signal raised while this pass was running.
func (s *postgresStore) CompleteWebhookHydrationCursor(ctx context.Context, id uuid.UUID, leaseOwner string, state json.RawMessage, morePages bool, now time.Time) (bool, error) {
	// Require explicit hydration lease ownership before advancing the durable cursor.
	if id == uuid.Nil || strings.TrimSpace(leaseOwner) == "" {
		return false, ErrInvalidWebhookSubscriptionClaim
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE fused_webhook_lifecycle_subscriptions
		SET state = $3::jsonb,
			hydrate_pending = hydrate_pending OR $4,
			hydrate_lease_owner = '',
			hydrate_lease_expires_at = NULL,
			updated_at = $5
		WHERE id = $1
		  AND hydrate_lease_owner = $2`,
		id, leaseOwner, normalizeSubscriptionState(state), morePages, now,
	)
	// Surface database errors distinctly from lost-lease CAS mismatches.
	if err != nil {
		return false, fmt.Errorf("CompleteWebhookHydrationCursor: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// ListWebhookSubscriptionSummaries aggregates non-secret subscription health counts and next renewal
// timestamps for a batch of workspace webhooks in one SQL query without ever reading secret_ciphertext.
func (s *postgresStore) ListWebhookSubscriptionSummaries(ctx context.Context, webhookIDs []uuid.UUID) (map[uuid.UUID]WebhookSubscriptionSummary, error) {
	// Avoid an unnecessary database round-trip when a page contains no managed webhooks.
	if len(webhookIDs) == 0 {
		return map[uuid.UUID]WebhookSubscriptionSummary{}, nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT
			webhook_id,
			COUNT(*) FILTER (WHERE status = 'active')::int AS active_count,
			COUNT(*) FILTER (WHERE status = 'pending')::int AS pending_count,
			COUNT(*) FILTER (WHERE status = 'rotating')::int AS rotating_count,
			COUNT(*) FILTER (WHERE status = 'renew_failed')::int AS renew_failed_count,
			COUNT(*) FILTER (WHERE status = 'reconnect_required')::int AS reconnect_required_count,
			COUNT(*) FILTER (WHERE status = 'draining')::int AS draining_count,
			MIN(next_action_at) FILTER (WHERE status = 'active' AND expires_at IS NOT NULL) AS next_renew_at,
			COALESCE(
				(ARRAY_AGG(last_error_code ORDER BY last_error_at DESC NULLS LAST, updated_at DESC)
				 FILTER (WHERE status <> 'stopped' AND last_error_code <> ''))[1],
				''
			) AS last_error_code
		FROM fused_webhook_lifecycle_subscriptions
		WHERE webhook_id = ANY($1::uuid[])
		GROUP BY webhook_id`,
		webhookIDs,
	)
	// Fail explicitly instead of hiding subscription health behind zeroed counters on DB error.
	if err != nil {
		return nil, fmt.Errorf("ListWebhookSubscriptionSummaries: query: %w", err)
	}
	defer rows.Close()
	summaries := make(map[uuid.UUID]WebhookSubscriptionSummary, len(webhookIDs))
	// Materialize one summary entry per webhook_id returned by the aggregate query.
	for rows.Next() {
		var webhookID uuid.UUID
		var summary WebhookSubscriptionSummary
		if err := rows.Scan(
			&webhookID,
			&summary.Active, &summary.Pending, &summary.Rotating,
			&summary.RenewFailed, &summary.ReconnectRequired, &summary.Draining,
			&summary.NextRenewAt, &summary.LastErrorCode,
		); err != nil {
			return nil, fmt.Errorf("ListWebhookSubscriptionSummaries: scan: %w", err)
		}
		summaries[webhookID] = summary
	}
	return summaries, rows.Err()
}

// prefixedClaimWorkspaceWebhookColumns coalesces webhook metadata with teardown snapshots when
// a draining subscription's parent fused_workspace_webhooks row has already been pruned.
func prefixedClaimWorkspaceWebhookColumns(subAlias, webhookAlias, workspaceAlias string) string {
	return fmt.Sprintf(`
		COALESCE(%s.id, '00000000-0000-0000-0000-000000000000'::uuid),
		COALESCE(%s.service_id, %s.service_id),
		COALESCE(%s.service_version_id, %s.service_version_id),
		COALESCE(%s.label, ''), COALESCE(%s.slug, ''),
		COALESCE(%s.auth_type, ''), COALESCE(%s.auth_location, ''), COALESCE(%s.auth_key_name, ''),
		COALESCE(%s.signature_header, ''), COALESCE(%s.verification_headers, '{}'::text[]), COALESCE(%s.event_extraction_path, ''),
		%s.signature_policy, COALESCE(%s.callback_url, ''),
		COALESCE(%s.secret_ref, ''), %s.secret_bucket_id, COALESCE(%s.owning_config_key, ''),
		COALESCE(%s.created_at, %s.created_at), COALESCE(%s.updated_at, %s.updated_at), %s.relay_config,
		COALESCE(%s.lifecycle_policy, %s.teardown_lifecycle_policy),
		COALESCE(%s.managed_config, %s.teardown_managed_config),
		COALESCE(%s.managed_bucket_id, %s.bucket_id),
		COALESCE(%s.account_id, '00000000-0000-0000-0000-000000000000'::uuid)`,
		webhookAlias,
		webhookAlias, subAlias,
		webhookAlias, subAlias,
		webhookAlias, webhookAlias,
		webhookAlias, webhookAlias, webhookAlias,
		webhookAlias, webhookAlias, webhookAlias,
		webhookAlias, webhookAlias,
		webhookAlias, webhookAlias, webhookAlias,
		webhookAlias, subAlias, webhookAlias, subAlias, webhookAlias,
		webhookAlias, subAlias,
		webhookAlias, subAlias,
		webhookAlias, subAlias,
		workspaceAlias,
	)
}

// normalizeScannedWebhookSubscription converts nullable SQL columns and empty state bytes
// into canonical Go fields shared by single-row and joined claim scanners.
func normalizeScannedWebhookSubscription(sub *WebhookSubscription, webhookID *uuid.UUID, scopeText, statusText string, stateBytes []byte) {
	// Map nullable webhook_id (orphaned draining rows after parent prune) to uuid.Nil.
	if webhookID != nil {
		sub.WebhookID = *webhookID
	}
	sub.Scope = webhooklifecycle.Scope(scopeText)
	sub.Status = WebhookSubscriptionStatus(statusText)
	// Preserve a canonical empty JSON object when PostgreSQL returns empty state bytes.
	if len(stateBytes) == 0 {
		sub.State = json.RawMessage("{}")
	} else {
		sub.State = json.RawMessage(stateBytes)
	}
}

// scanWebhookSubscription decodes one row matching webhookSubscriptionColumns into a WebhookSubscription.
func scanWebhookSubscription(row rowScanner) (WebhookSubscription, error) {
	var sub WebhookSubscription
	var webhookID *uuid.UUID
	var scopeText, statusText string
	var stateBytes []byte
	err := row.Scan(
		&sub.ID, &webhookID, &sub.ServiceID, &sub.ServiceVersionID, &sub.BucketID,
		&sub.AuthConnectionID, &sub.UserRef, &scopeText, &statusText,
		&sub.ChannelID, &sub.RemoteID, &sub.ResourceID, &sub.SecretCiphertext, &stateBytes,
		&sub.ExpiresAt, &sub.NextActionAt, &sub.LeaseOwner, &sub.LeaseExpiresAt,
		&sub.AttemptCount, &sub.LastErrorCode, &sub.LastErrorAt,
		&sub.HydratePending, &sub.HydrateLeaseOwner, &sub.HydrateLeaseExpiresAt,
		&sub.RegisteringAppFamilyID, &sub.RegisteringAppID, &sub.RegisterHookEntryID, &sub.RemoveHookEntryID, &sub.CleanupBlockedReason,
		&sub.SupersededBy, &sub.DrainUntil, &sub.CreatedAt, &sub.UpdatedAt,
	)
	// Return scan failures before normalizing decoded fields.
	if err != nil {
		return sub, err
	}
	normalizeScannedWebhookSubscription(&sub, webhookID, scopeText, statusText, stateBytes)
	return sub, nil
}

// scanWebhookClaimRow decodes a joined subscription + workspace webhook row for lifecycle or hydration claims.
func scanWebhookClaimRow(row rowScanner) (WebhookSubscription, WorkspaceWebhook, error) {
	var sub WebhookSubscription
	var webhookID *uuid.UUID
	var w WorkspaceWebhook
	var scopeText, statusText string
	var stateBytes, signaturePolicy, lifecyclePolicy, managedConfig []byte
	err := row.Scan(
		&sub.ID, &webhookID, &sub.ServiceID, &sub.ServiceVersionID, &sub.BucketID,
		&sub.AuthConnectionID, &sub.UserRef, &scopeText, &statusText,
		&sub.ChannelID, &sub.RemoteID, &sub.ResourceID, &sub.SecretCiphertext, &stateBytes,
		&sub.ExpiresAt, &sub.NextActionAt, &sub.LeaseOwner, &sub.LeaseExpiresAt,
		&sub.AttemptCount, &sub.LastErrorCode, &sub.LastErrorAt,
		&sub.HydratePending, &sub.HydrateLeaseOwner, &sub.HydrateLeaseExpiresAt,
		&sub.RegisteringAppFamilyID, &sub.RegisteringAppID, &sub.RegisterHookEntryID, &sub.RemoveHookEntryID, &sub.CleanupBlockedReason,
		&sub.SupersededBy, &sub.DrainUntil, &sub.CreatedAt, &sub.UpdatedAt,
		&w.ID, &w.ServiceID, &w.ServiceVersionID,
		&w.Label, &w.Slug,
		&w.AuthType, &w.AuthLocation, &w.AuthKeyName,
		&w.SignatureHeader, &w.VerificationHeaders, &w.EventExtractionPath,
		&signaturePolicy, &w.CallbackURL,
		&w.SecretRef, &w.SecretBucketID, &w.OwningConfigKey,
		&w.CreatedAt, &w.UpdatedAt, &w.RelayConfig,
		&lifecyclePolicy, &managedConfig, &w.ManagedBucketID,
		&w.AccountID,
	)
	// Propagate scan errors before decoding nested JSON policy columns.
	if err != nil {
		return sub, w, err
	}
	normalizeScannedWebhookSubscription(&sub, webhookID, scopeText, statusText, stateBytes)
	return sub, w, decodeWorkspaceWebhookPolicies(signaturePolicy, lifecyclePolicy, managedConfig, nil, &w)
}

// collectWebhookSubscriptionClaims reads all rows from ClaimDueWebhookSubscriptions into claim structs.
func collectWebhookSubscriptionClaims(rows pgx.Rows) ([]WebhookSubscriptionClaim, error) {
	claims := make([]WebhookSubscriptionClaim, 0)
	// Scan every leased row in claim order so workers process oldest due actions first.
	for rows.Next() {
		sub, webhook, err := scanWebhookClaimRow(rows)
		if err != nil {
			return nil, fmt.Errorf("ClaimDueWebhookSubscriptions: scan: %w", err)
		}
		claims = append(claims, WebhookSubscriptionClaim{Subscription: sub, Webhook: webhook})
	}
	return claims, rows.Err()
}

// collectWebhookHydrationClaims reads all rows from ClaimPendingWebhookHydrations into claim structs.
func collectWebhookHydrationClaims(rows pgx.Rows) ([]WebhookHydrationClaim, error) {
	claims := make([]WebhookHydrationClaim, 0)
	// Scan every leased hydration row in update order so long-waiting pings are served first.
	for rows.Next() {
		sub, webhook, err := scanWebhookClaimRow(rows)
		if err != nil {
			return nil, fmt.Errorf("ClaimPendingWebhookHydrations: scan: %w", err)
		}
		claims = append(claims, WebhookHydrationClaim{Subscription: sub, Webhook: webhook})
	}
	return claims, rows.Err()
}

// UpsertUnifiedAppManagedWebhook idempotently provisions or updates an app-owned managed
// fused_workspace_webhooks registration while preserving its immutable slug and non-empty callback URL.
func (s *postgresStore) UpsertUnifiedAppManagedWebhook(ctx context.Context, webhook WorkspaceWebhook) (*WorkspaceWebhook, error) {
	saved, err := upsertWorkspaceWebhooks(ctx, s.db, []WorkspaceWebhook{webhook})
	// Propagate ownership conflicts and database errors directly from the shared batch upsert helper.
	if err != nil {
		return nil, err
	}
	// Guard defensively against an empty return slice even though upsertWorkspaceWebhooks checks cardinality.
	if len(saved) == 0 {
		return nil, ErrWorkspaceWebhookOwnerConflict
	}
	return &saved[0], nil
}

// UpsertAppWebhookSubscription idempotently creates or reconciles a primary app-owned useWebhook
// subscription, updating hook pins only while the row is still unregistered (pending with empty remote_id)
// and preserving original registering attribution once a remote channel exists so teardown runs the registering version's remove hook.
func (s *postgresStore) UpsertAppWebhookSubscription(ctx context.Context, sub WebhookSubscription) (*WebhookSubscription, error) {
	return s.upsertPrimaryWebhookSubscription(ctx, sub, true, "UpsertAppWebhookSubscription")
}

// BackfillAppConnectionWebhookSubscriptions creates or reconciles pending connection-scoped
// useWebhook subscription rows populated with the four app attribution columns for every healthy
// OAuth/OIDC connection matching (sub.BucketID, sub.ServiceID).
func (s *postgresStore) BackfillAppConnectionWebhookSubscriptions(ctx context.Context, sub WebhookSubscription) (int64, error) {
	return s.backfillConnectionWebhookSubscriptions(ctx, sub, true, "BackfillAppConnectionWebhookSubscriptions")
}

// ListPrimaryAppWebhookSubscriptionsByFamily returns all non-draining, non-stopped subscriptions
// attributed to familyID so promotion can transition removed or incompatibly altered hooks to draining.
func (s *postgresStore) ListPrimaryAppWebhookSubscriptionsByFamily(ctx context.Context, familyID uuid.UUID) ([]WebhookSubscription, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+webhookSubscriptionColumns+`
		FROM fused_webhook_lifecycle_subscriptions
		WHERE registering_app_family_id = $1
		  AND status IN ('pending', 'active', 'rotating', 'renew_failed', 'reconnect_required')
		ORDER BY created_at ASC, id ASC`,
		familyID,
	)
	// Surface query failures so callers do not mistakenly skip draining checks.
	if err != nil {
		return nil, fmt.Errorf("ListPrimaryAppWebhookSubscriptionsByFamily: query: %w", err)
	}
	defer rows.Close()
	var out []WebhookSubscription
	// Decode each active or pending family subscription row.
	for rows.Next() {
		sub, scanErr := scanWebhookSubscription(rows)
		// Abort immediately on column scan failures rather than returning partial subscription sets.
		if scanErr != nil {
			return nil, fmt.Errorf("ListPrimaryAppWebhookSubscriptionsByFamily: scan: %w", scanErr)
		}
		out = append(out, sub)
	}
	return out, rows.Err()
}

// DrainWebhookSubscriptionByID transitions one primary subscription to immediate draining while
// preserving its original registering_app_id and remove_hook_entry_id for pinned teardown execution.
func (s *postgresStore) DrainWebhookSubscriptionByID(ctx context.Context, subscriptionID uuid.UUID, now time.Time) (bool, error) {
	tag, err := s.db.Exec(ctx, `
		UPDATE fused_webhook_lifecycle_subscriptions
		SET status = 'draining',
			drain_until = $2,
			next_action_at = $2,
			lease_owner = '',
			lease_expires_at = NULL,
			hydrate_pending = false,
			updated_at = $2
		WHERE id = $1
		  AND status NOT IN ('draining', 'stopped')`,
		subscriptionID, now,
	)
	// Propagate SQL errors so callers know whether draining transition committed.
	if err != nil {
		return false, fmt.Errorf("DrainWebhookSubscriptionByID: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// ListActivePromotedUnifiedAppsForBucketService discovers active promoted Unified App versions
// within the current workspace account whose effective runtime bucket for serviceID equals bucketID.
func (s *postgresStore) ListActivePromotedUnifiedAppsForBucketService(ctx context.Context, bucketID, serviceID uuid.UUID) ([]PromotedUnifiedAppRef, error) {
	rows, err := s.db.Query(ctx, `
		SELECT f.account_id, f.app_family_id, a.app_id
		FROM fused_app_families f
		JOIN fused_apps a
		  ON a.app_id = f.unified_active_app_id
		 AND a.app_family_id = f.app_family_id
		 AND a.account_id = f.account_id
		WHERE f.kind = 'unified_app'
		  AND f.archived_at IS NULL
		  AND f.unified_active_app_id IS NOT NULL
		  AND a.status IN ('active', 'deprecated')
		  AND (NOT EXISTS (SELECT 1 FROM fused_workspaces) OR EXISTS (
			SELECT 1 FROM fused_workspaces ws WHERE ws.account_id = f.account_id
		  ))
		  AND (
			SELECT fb.bucket_id
			FROM fused_app_family_buckets fb
			WHERE fb.app_family_id = f.app_family_id
			  AND (fb.service_id = $2 OR fb.service_id IS NULL)
			ORDER BY fb.service_id NULLS LAST
			LIMIT 1
		  ) = $1
		ORDER BY f.app_family_id ASC`,
		bucketID, serviceID,
	)
	// Surface lookup failures so OAuth connect hooks log sanitized diagnostics.
	if err != nil {
		return nil, fmt.Errorf("ListActivePromotedUnifiedAppsForBucketService: query: %w", err)
	}
	defer rows.Close()
	var out []PromotedUnifiedAppRef
	// Collect every matching active promoted Unified App identity.
	for rows.Next() {
		var ref PromotedUnifiedAppRef
		// Abort on row decode errors rather than returning incomplete promotion references.
		if err := rows.Scan(&ref.AccountID, &ref.AppFamilyID, &ref.ActiveAppID); err != nil {
			return nil, fmt.Errorf("ListActivePromotedUnifiedAppsForBucketService: scan: %w", err)
		}
		out = append(out, ref)
	}
	return out, rows.Err()
}

// UpsertUnifiedAppManagedWebhook forwards app-owned workspace webhook provisioning through cachedStore.
func (s *cachedStore) UpsertUnifiedAppManagedWebhook(ctx context.Context, webhook WorkspaceWebhook) (*WorkspaceWebhook, error) {
	delegate, ok := s.Store.(UnifiedAppWebhookProvisionStore)
	// Fail explicitly when the underlying store adapter does not support app webhook provisioning.
	if !ok {
		return nil, errors.New("unified app webhook provision store unavailable")
	}
	return delegate.UpsertUnifiedAppManagedWebhook(ctx, webhook)
}

// UpsertAppWebhookSubscription forwards app-owned subscription reconciliation through cachedStore.
func (s *cachedStore) UpsertAppWebhookSubscription(ctx context.Context, sub WebhookSubscription) (*WebhookSubscription, error) {
	delegate, ok := s.Store.(UnifiedAppWebhookProvisionStore)
	// Fail explicitly when the underlying store adapter does not support app webhook provisioning.
	if !ok {
		return nil, errors.New("unified app webhook provision store unavailable")
	}
	return delegate.UpsertAppWebhookSubscription(ctx, sub)
}

// BackfillAppConnectionWebhookSubscriptions forwards connection subscription backfill through cachedStore.
func (s *cachedStore) BackfillAppConnectionWebhookSubscriptions(ctx context.Context, sub WebhookSubscription) (int64, error) {
	delegate, ok := s.Store.(UnifiedAppWebhookProvisionStore)
	// Fail explicitly when the underlying store adapter does not support app webhook provisioning.
	if !ok {
		return 0, errors.New("unified app webhook provision store unavailable")
	}
	return delegate.BackfillAppConnectionWebhookSubscriptions(ctx, sub)
}

// ListPrimaryAppWebhookSubscriptionsByFamily forwards family subscription discovery through cachedStore.
func (s *cachedStore) ListPrimaryAppWebhookSubscriptionsByFamily(ctx context.Context, familyID uuid.UUID) ([]WebhookSubscription, error) {
	delegate, ok := s.Store.(UnifiedAppWebhookProvisionStore)
	// Fail explicitly when the underlying store adapter does not support app webhook provisioning.
	if !ok {
		return nil, errors.New("unified app webhook provision store unavailable")
	}
	return delegate.ListPrimaryAppWebhookSubscriptionsByFamily(ctx, familyID)
}

// DrainWebhookSubscriptionByID forwards single-subscription draining through cachedStore.
func (s *cachedStore) DrainWebhookSubscriptionByID(ctx context.Context, subscriptionID uuid.UUID, now time.Time) (bool, error) {
	delegate, ok := s.Store.(UnifiedAppWebhookProvisionStore)
	// Fail explicitly when the underlying store adapter does not support app webhook provisioning.
	if !ok {
		return false, errors.New("unified app webhook provision store unavailable")
	}
	return delegate.DrainWebhookSubscriptionByID(ctx, subscriptionID, now)
}

// ListActivePromotedUnifiedAppsForBucketService forwards promoted app discovery through cachedStore.
func (s *cachedStore) ListActivePromotedUnifiedAppsForBucketService(ctx context.Context, bucketID, serviceID uuid.UUID) ([]PromotedUnifiedAppRef, error) {
	delegate, ok := s.Store.(UnifiedAppWebhookProvisionStore)
	// Fail explicitly when the underlying store adapter does not support app webhook provisioning.
	if !ok {
		return nil, errors.New("unified app webhook provision store unavailable")
	}
	return delegate.ListActivePromotedUnifiedAppsForBucketService(ctx, bucketID, serviceID)
}
