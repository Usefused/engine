package store

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/Usefused/engine/internal/shared/secretref"
	"github.com/Usefused/engine/internal/shared/signaturepolicy"
	"github.com/Usefused/engine/internal/shared/webhooklifecycle"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/robfig/cron/v3"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

const (
	bucketWebhookMaxListLimit = 1000
	triggerMaxListLimit       = 1000
	bucketWebhookSlugBytes    = 24
	bucketWebhookSlugPrefix   = "bwh_"
	maxBucketWebhookSlugLen   = 128
	maxTriggerNameLen         = 128
	maxTriggerCronLen         = 128
	maxTriggerTargetLen       = 128
)

var (
	// ErrBucketWebhookNotFound indicates no bucket webhook matches the requested identity, key, or slug.
	ErrBucketWebhookNotFound = errors.New("bucket webhook not found")
	// ErrBucketWebhookOwnerConflict indicates another config owns the target (bucket_id, service_id, name) webhook.
	ErrBucketWebhookOwnerConflict = errors.New("bucket webhook is owned by another config")
	// ErrBucketWebhookSlugConflict indicates another webhook registration already owns that ingress slug.
	ErrBucketWebhookSlugConflict = errors.New("bucket webhook slug already exists")
	// ErrBucketWebhookInvalid indicates a bucket webhook payload violated structural or security constraints.
	ErrBucketWebhookInvalid = errors.New("bucket webhook is invalid")
	// ErrBucketWebhookInUse indicates a bucket webhook cannot be deleted while referenced by triggers.
	ErrBucketWebhookInUse = errors.New("bucket webhook is referenced by existing triggers")

	// ErrTriggerNotFound indicates no decoupled trigger matches the requested UUID.
	ErrTriggerNotFound = errors.New("trigger not found")
	// ErrTriggerNameConflict indicates another trigger already owns that unique name.
	ErrTriggerNameConflict = errors.New("trigger name already exists")
	// ErrTriggerInvalid indicates a trigger payload violated kind, cron, event, or target constraints.
	ErrTriggerInvalid = errors.New("trigger is invalid")
	// ErrTriggerTokenUnauthorized indicates the bound execution token is missing, inactive, or does not grant app_slug:entry_name.
	ErrTriggerTokenUnauthorized = errors.New("trigger execution token is inactive or unauthorized for target capability")

	// triggerCronParser enforces standard 5-field cron syntax and excludes high-frequency @every descriptors.
	triggerCronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
)

// BucketWebhook is one bucket-owned named inbound provider webhook registration.
// Multiple named webhooks may coexist for the same service in one shared bucket while
// owning_config_key keeps each team's registrations isolated from cross-team overwrites or pruning.
type BucketWebhook struct {
	ID                  uuid.UUID
	BucketID            uuid.UUID
	ServiceID           uuid.UUID
	ServiceVersionID    uuid.UUID
	Name                string
	Slug                string
	AuthType            string
	AuthLocation        string
	AuthKeyName         string
	SignatureHeader     string
	VerificationHeaders []string
	EventExtractionPath string
	SignaturePolicy     *signaturepolicy.Config
	CallbackURL         string
	SecretRef           string
	OwningConfigKey     string
	RelayConfig         json.RawMessage
	LifecyclePolicy     *webhooklifecycle.Config
	ManagedConfig       *WebhookManagedConfig
	CreatedAt           time.Time
	UpdatedAt           time.Time
	// AccountID is populated by GetBucketWebhookBySlug and GetBucketWebhookByKey via the singleton fused_workspaces row for ingress NATS routing.
	AccountID uuid.UUID
}

// TriggerKind distinguishes inbound webhook-driven triggers from cron-scheduled triggers.
type TriggerKind string

const (
	// TriggerKindWebhook fires an app capability whenever a matching bucket webhook event arrives.
	TriggerKindWebhook TriggerKind = "webhook"
	// TriggerKindSchedule fires an app capability on a standard 5-field cron schedule.
	TriggerKindSchedule TriggerKind = "schedule"
)

// Valid reports whether the trigger kind is one of the two schema-admitted values.
func (k TriggerKind) Valid() bool {
	return k == TriggerKindWebhook || k == TriggerKindSchedule
}

// Trigger binds either (bucket_webhook_id, event_name) or cron_expr to an environment-agnostic
// App capability (app_slug:entry_name) executed under an explicitly attached Execution Token.
type Trigger struct {
	ID               uuid.UUID
	Name             string
	Kind             TriggerKind
	BucketWebhookID  *uuid.UUID
	EventName        string
	CronExpr         string
	EncryptedInput   string
	AppSlug          string
	EntryName        string
	ExecutionTokenID uuid.UUID
	Enabled          bool
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// BucketWebhookStore exposes direct bucket-owned webhook persistence without caching.
type BucketWebhookStore interface {
	BucketWebhooks() BucketWebhookRepository
}

// BucketWebhookRepository owns durable CRUD and ownership-isolated reconciliation for bucket webhooks.
type BucketWebhookRepository interface {
	UpsertBucketWebhook(ctx context.Context, webhook BucketWebhook) (*BucketWebhook, error)
	GetBucketWebhook(ctx context.Context, bucketID, webhookID uuid.UUID) (*BucketWebhook, error)
	GetBucketWebhookBySlug(ctx context.Context, slug string) (*BucketWebhook, error)
	GetBucketWebhookByKey(ctx context.Context, bucketID, serviceID uuid.UUID, name string) (*BucketWebhook, error)
	ListBucketWebhooks(ctx context.Context, bucketID uuid.UUID) ([]BucketWebhook, error)
	DeleteBucketWebhook(ctx context.Context, bucketID, webhookID uuid.UUID, owningConfigKey string) error
}

// BucketWebhookByIDReader resolves one bucket webhook by its global primary key UUID so
// trigger authorization middleware can verify the webhook's owning bucket fail-closed.
type BucketWebhookByIDReader interface {
	GetBucketWebhookByID(ctx context.Context, webhookID uuid.UUID) (*BucketWebhook, error)
}

// TriggerStore exposes direct decoupled trigger persistence without caching.
type TriggerStore interface {
	Triggers() TriggerRepository
}

// TriggerRepository owns durable CRUD and hot-path active webhook trigger dispatch queries.
type TriggerRepository interface {
	CreateTrigger(ctx context.Context, trigger Trigger) (*Trigger, error)
	GetTrigger(ctx context.Context, triggerID uuid.UUID) (*Trigger, error)
	ListTriggers(ctx context.Context) ([]Trigger, error)
	SetTriggerEnabled(ctx context.Context, triggerID uuid.UUID, enabled bool) (*Trigger, error)
	DeleteTrigger(ctx context.Context, triggerID uuid.UUID) error
	ListActiveWebhookTriggers(ctx context.Context, bucketWebhookID uuid.UUID, eventName string) ([]Trigger, error)
}

var _ BucketWebhookStore = (*postgresStore)(nil)
var _ BucketWebhookByIDReader = (*postgresBucketWebhooks)(nil)
var _ TriggerStore = (*postgresStore)(nil)

type postgresBucketWebhooks struct {
	db storeDatabase
}

type postgresTriggers struct {
	db storeDatabase
}

// BucketWebhooks exposes the live PostgreSQL bucket-webhook repository directly without caching.
func (s *postgresStore) BucketWebhooks() BucketWebhookRepository {
	return &postgresBucketWebhooks{db: s.db}
}

// Triggers exposes the live PostgreSQL decoupled-trigger repository directly without caching.
func (s *postgresStore) Triggers() TriggerRepository {
	return &postgresTriggers{db: s.db}
}

const bucketWebhookSelectColumns = `
	id, bucket_id, service_id, service_version_id, name, slug,
	auth_type, auth_location, auth_key_name, signature_header,
	verification_headers, event_extraction_path, signature_policy,
	callback_url, secret_ref, owning_config_key,
	relay_config, lifecycle_policy, managed_config, created_at, updated_at`

const triggerSelectColumns = `
	id, name, kind, bucket_webhook_id, event_name, cron_expr,
	encrypted_input, app_slug, entry_name, execution_token_id,
	enabled, created_at, updated_at`

// UpsertBucketWebhook creates or updates a named bucket webhook while strictly enforcing
// per-row owning_config_key isolation so one team can never overwrite another team's hook.
func (r *postgresBucketWebhooks) UpsertBucketWebhook(ctx context.Context, webhook BucketWebhook) (*BucketWebhook, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.bucket_webhook.upsert")
	defer span.End()

	normalized, sigPolicyJSON, relayConfigJSON, lifecyclePolicyJSON, managedConfigJSON, err := prepareBucketWebhookForUpsert(webhook)
	// Reject malformed slugs, secret references, or signature/lifecycle policies before touching PostgreSQL.
	if err != nil {
		span.SetAttributes(attribute.String("outcome", "invalid"))
		return nil, err
	}

	row := r.db.QueryRow(ctx, `
		INSERT INTO fused_bucket_webhooks (
			id, bucket_id, service_id, service_version_id, name, slug,
			auth_type, auth_location, auth_key_name, signature_header,
			verification_headers, event_extraction_path, signature_policy,
			callback_url, secret_ref, owning_config_key,
			relay_config, lifecycle_policy, managed_config
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9, $10,
			$11, $12, $13,
			$14, $15, $16,
			$17, $18, $19
		)
		ON CONFLICT (bucket_id, service_id, name) DO UPDATE SET
			service_version_id    = EXCLUDED.service_version_id,
			auth_type             = EXCLUDED.auth_type,
			auth_location         = EXCLUDED.auth_location,
			auth_key_name         = EXCLUDED.auth_key_name,
			signature_header      = EXCLUDED.signature_header,
			verification_headers  = EXCLUDED.verification_headers,
			event_extraction_path = EXCLUDED.event_extraction_path,
			signature_policy      = EXCLUDED.signature_policy,
			callback_url          = EXCLUDED.callback_url,
			secret_ref            = EXCLUDED.secret_ref,
			relay_config          = EXCLUDED.relay_config,
			lifecycle_policy      = EXCLUDED.lifecycle_policy,
			managed_config        = EXCLUDED.managed_config,
			updated_at            = NOW()
		WHERE fused_bucket_webhooks.owning_config_key = EXCLUDED.owning_config_key
		RETURNING `+bucketWebhookSelectColumns,
		normalized.ID, normalized.BucketID, normalized.ServiceID, normalized.ServiceVersionID,
		normalized.Name, normalized.Slug, normalized.AuthType, normalized.AuthLocation,
		normalized.AuthKeyName, normalized.SignatureHeader, nonNilStrings(normalized.VerificationHeaders),
		normalized.EventExtractionPath, sigPolicyJSON, normalized.CallbackURL,
		normalized.SecretRef, normalized.OwningConfigKey,
		relayConfigJSON, lifecyclePolicyJSON, managedConfigJSON,
	)

	stored, err := scanBucketWebhook(row, false)
	// An empty RETURNING set on UPSERT means the conflict row belongs to a different owning_config_key.
	if errors.Is(err, pgx.ErrNoRows) {
		span.SetAttributes(attribute.String("outcome", "owner_conflict"))
		return nil, ErrBucketWebhookOwnerConflict
	}
	// Translate FK, unique-slug, and CHECK constraint errors into stable domain sentinels.
	if err != nil {
		span.SetAttributes(attribute.String("outcome", "failed"))
		return nil, mapBucketWebhookPGError(err)
	}
	span.SetAttributes(attribute.String("outcome", "upserted"))
	return stored, nil
}

// GetBucketWebhook loads one bucket webhook strictly scoped to bucketID and webhookID.
func (r *postgresBucketWebhooks) GetBucketWebhook(ctx context.Context, bucketID, webhookID uuid.UUID) (*BucketWebhook, error) {
	// Reject nil identifiers before issuing a database read.
	if bucketID == uuid.Nil || webhookID == uuid.Nil {
		return nil, ErrBucketWebhookNotFound
	}
	row := r.db.QueryRow(ctx,
		`SELECT`+bucketWebhookSelectColumns+` FROM fused_bucket_webhooks WHERE bucket_id = $1 AND id = $2`,
		bucketID, webhookID,
	)
	stored, err := scanBucketWebhook(row, false)
	// Missing or cross-bucket rows collapse uniformly to ErrBucketWebhookNotFound.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrBucketWebhookNotFound
	}
	return stored, err
}

// GetBucketWebhookByID resolves one bucket webhook by primary key UUID so authorization middleware
// can determine the webhook's owning bucket_id before admitting a webhook trigger.
func (r *postgresBucketWebhooks) GetBucketWebhookByID(ctx context.Context, webhookID uuid.UUID) (*BucketWebhook, error) {
	// Reject nil UUIDs before querying PostgreSQL.
	if webhookID == uuid.Nil {
		return nil, ErrBucketWebhookNotFound
	}
	row := r.db.QueryRow(ctx,
		`SELECT`+bucketWebhookSelectColumns+` FROM fused_bucket_webhooks WHERE id = $1`,
		webhookID,
	)
	stored, err := scanBucketWebhook(row, false)
	// Map absent webhook primary keys cleanly to ErrBucketWebhookNotFound.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrBucketWebhookNotFound
	}
	return stored, err
}

// GetBucketWebhookBySlug resolves one bucket webhook by its globally unique ingress slug and joins
// the singleton fused_workspaces row to populate AccountID in one indexed query.
func (r *postgresBucketWebhooks) GetBucketWebhookBySlug(ctx context.Context, slug string) (*BucketWebhook, error) {
	trimmed := strings.TrimSpace(slug)
	// Reject blank or invalid ingress slugs before querying PostgreSQL.
	if err := validateBucketWebhookSlug(trimmed); err != nil {
		return nil, ErrBucketWebhookNotFound
	}
	row := r.db.QueryRow(ctx, `
		SELECT bw.id, bw.bucket_id, bw.service_id, bw.service_version_id, bw.name, bw.slug,
		       bw.auth_type, bw.auth_location, bw.auth_key_name, bw.signature_header,
		       bw.verification_headers, bw.event_extraction_path, bw.signature_policy,
		       bw.callback_url, bw.secret_ref, bw.owning_config_key,
		       bw.relay_config, bw.lifecycle_policy, bw.managed_config, bw.created_at, bw.updated_at,
		       COALESCE(w.account_id, '00000000-0000-0000-0000-000000000000'::uuid)
		FROM fused_bucket_webhooks bw
		LEFT JOIN fused_workspaces w ON w.singleton_key = 1
		WHERE bw.slug = $1
	`, trimmed)
	stored, err := scanBucketWebhook(row, true)
	// Absent slugs return the canonical not-found error.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrBucketWebhookNotFound
	}
	return stored, err
}

// GetBucketWebhookByKey resolves one bucket webhook by its canonical (bucket_id, service_id, name) identity
// and joins the singleton fused_workspaces row so ingress routes always receive AccountID in one query.
func (r *postgresBucketWebhooks) GetBucketWebhookByKey(ctx context.Context, bucketID, serviceID uuid.UUID, name string) (*BucketWebhook, error) {
	// Reject nil relational identifiers before normalizing or querying.
	if bucketID == uuid.Nil || serviceID == uuid.Nil {
		return nil, ErrBucketWebhookNotFound
	}
	normalizedName, err := messaging.NormalizeBucketWebhookName(name)
	// Malformed names cannot match any persisted row.
	if err != nil {
		return nil, ErrBucketWebhookNotFound
	}
	row := r.db.QueryRow(ctx, `
		SELECT bw.id, bw.bucket_id, bw.service_id, bw.service_version_id, bw.name, bw.slug,
		       bw.auth_type, bw.auth_location, bw.auth_key_name, bw.signature_header,
		       bw.verification_headers, bw.event_extraction_path, bw.signature_policy,
		       bw.callback_url, bw.secret_ref, bw.owning_config_key,
		       bw.relay_config, bw.lifecycle_policy, bw.managed_config, bw.created_at, bw.updated_at,
		       COALESCE(w.account_id, '00000000-0000-0000-0000-000000000000'::uuid)
		FROM fused_bucket_webhooks bw
		LEFT JOIN fused_workspaces w ON w.singleton_key = 1
		WHERE bw.bucket_id = $1 AND bw.service_id = $2 AND bw.name = $3
	`, bucketID, serviceID, normalizedName)
	stored, err := scanBucketWebhook(row, true)
	// Absent rows map cleanly to ErrBucketWebhookNotFound.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrBucketWebhookNotFound
	}
	return stored, err
}

// ListBucketWebhooks returns all named webhook registrations owned by bucketID ordered deterministically.
func (r *postgresBucketWebhooks) ListBucketWebhooks(ctx context.Context, bucketID uuid.UUID) ([]BucketWebhook, error) {
	// Reject nil bucket IDs rather than leaking across buckets.
	if bucketID == uuid.Nil {
		return nil, ErrBucketNotFound
	}
	rows, err := r.db.Query(ctx,
		`SELECT`+bucketWebhookSelectColumns+` FROM fused_bucket_webhooks WHERE bucket_id = $1 ORDER BY service_id ASC, name ASC LIMIT $2`,
		bucketID, bucketWebhookMaxListLimit,
	)
	// Propagate storage errors directly instead of returning a deceptive empty slice.
	if err != nil {
		return nil, fmt.Errorf("list bucket webhooks: %w", err)
	}
	defer rows.Close()
	webhooks := make([]BucketWebhook, 0)
	for rows.Next() {
		item, scanErr := scanBucketWebhook(rows, false)
		// Abort on any corrupt row rather than silently dropping entries.
		if scanErr != nil {
			return nil, scanErr
		}
		webhooks = append(webhooks, *item)
	}
	// Surface iteration errors before verifying bucket existence on an empty result set.
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Distinguish an empty existing bucket from a nonexistent bucket ID to align with handler/test-double 404 semantics.
	if len(webhooks) == 0 {
		var exists bool
		existsErr := r.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM fused_buckets WHERE id = $1)`, bucketID).Scan(&exists)
		// Propagate database query errors directly instead of returning ErrBucketNotFound.
		if existsErr != nil {
			return nil, fmt.Errorf("verify bucket exists for webhook list: %w", existsErr)
		}
		// Absent buckets fail closed with ErrBucketNotFound.
		if !exists {
			return nil, ErrBucketNotFound
		}
	}
	return webhooks, nil
}

// DeleteBucketWebhook removes one webhook strictly when bucketID, webhookID, AND owning_config_key match,
// guaranteeing Team A cannot delete or prune Team B's named webhook inside a shared bucket.
func (r *postgresBucketWebhooks) DeleteBucketWebhook(ctx context.Context, bucketID, webhookID uuid.UUID, owningConfigKey string) error {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.bucket_webhook.delete")
	defer span.End()

	// Reject nil identifiers before opening a database transaction.
	if bucketID == uuid.Nil || webhookID == uuid.Nil {
		return ErrBucketWebhookNotFound
	}
	ownerKey := strings.TrimSpace(owningConfigKey)
	tx, err := r.db.Begin(ctx)
	// Lock and verify ownership atomically in one transaction to eliminate TOCTOU races.
	if err != nil {
		return fmt.Errorf("begin delete bucket webhook transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	var existingOwner string
	var existingLifecycle, existingManaged []byte
	err = tx.QueryRow(ctx, `
		SELECT owning_config_key, lifecycle_policy, managed_config
		FROM fused_bucket_webhooks
		WHERE bucket_id = $1 AND id = $2
		FOR UPDATE
	`, bucketID, webhookID).Scan(&existingOwner, &existingLifecycle, &existingManaged)
	// Missing or cross-bucket webhook IDs map uniformly to ErrBucketWebhookNotFound.
	if errors.Is(err, pgx.ErrNoRows) {
		span.SetAttributes(attribute.String("outcome", "not_found"))
		return ErrBucketWebhookNotFound
	}
	// Surface unexpected lock query errors directly before checking ownership.
	if err != nil {
		return fmt.Errorf("lock bucket webhook for delete: %w", err)
	}
	// Enforce exact per-row ownership equality so one team or unowned caller cannot prune another config's webhook.
	if existingOwner != ownerKey {
		span.SetAttributes(attribute.String("outcome", "owner_conflict"))
		return ErrBucketWebhookOwnerConflict
	}
	// Snapshot lifecycle metadata onto draining subscriptions before deleting a managed webhook so remote unregister succeeds.
	if len(existingLifecycle) > 0 || len(existingManaged) > 0 {
		if _, err := tx.Exec(ctx, `
			UPDATE fused_webhook_lifecycle_subscriptions
			SET status = 'draining',
				drain_until = NOW(),
				next_action_at = NOW(),
				lease_owner = '',
				lease_expires_at = NULL,
				hydrate_pending = false,
				teardown_lifecycle_policy = COALESCE(teardown_lifecycle_policy, $2::jsonb),
				teardown_managed_config = COALESCE(teardown_managed_config, $3::jsonb),
				updated_at = NOW()
			WHERE webhook_id = $1 AND status <> 'stopped'
		`, webhookID, nullableJSONBytes(existingLifecycle), nullableJSONBytes(existingManaged)); err != nil {
			return fmt.Errorf("drain lifecycle subscriptions before bucket webhook delete: %w", err)
		}
	}

	_, err = tx.Exec(ctx, `
		DELETE FROM fused_bucket_webhooks
		WHERE bucket_id = $1 AND id = $2 AND owning_config_key = $3
	`, bucketID, webhookID, ownerKey)
	// Map ON DELETE RESTRICT violations (active triggers referencing this webhook) to ErrBucketWebhookInUse.
	if err != nil {
		span.SetAttributes(attribute.String("outcome", "failed"))
		return mapBucketWebhookDeletePGError(err)
	}
	// Commit deletion only after ownership verification and FK enforcement succeed.
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit delete bucket webhook: %w", err)
	}
	span.SetAttributes(attribute.String("outcome", "deleted"))
	return nil
}

// CreateTrigger validates trigger invariants, verifies inside PostgreSQL that the target execution
// token (and its parent, if substitute) is active and grants app_slug:entry_name, and persists the row.
func (r *postgresTriggers) CreateTrigger(ctx context.Context, trigger Trigger) (*Trigger, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.trigger.create")
	defer span.End()

	normalized, err := normalizeAndValidateTrigger(trigger)
	// Reject malformed names, kinds, cron syntax, event names, or wildcard targets before opening a transaction.
	if err != nil {
		span.SetAttributes(attribute.String("outcome", "invalid"))
		return nil, err
	}
	// Allocate a durable UUID when the caller omitted one.
	if normalized.ID == uuid.Nil {
		normalized.ID = uuid.New()
	}

	tx, err := r.db.Begin(ctx)
	// Token authorization, webhook existence verification, and trigger insertion commit atomically.
	if err != nil {
		return nil, fmt.Errorf("begin create trigger transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	// Lock the target execution token FOR SHARE so concurrent revocation cannot slip past trigger creation.
	if err := verifyTriggerExecutionTokenTx(ctx, tx, normalized.ExecutionTokenID, normalized.AppSlug, normalized.EntryName); err != nil {
		span.SetAttributes(attribute.String("outcome", "token_unauthorized"))
		return nil, err
	}
	// Verify referenced bucket webhook exists so callers receive a precise ErrBucketWebhookNotFound.
	if normalized.Kind == TriggerKindWebhook {
		if err := verifyBucketWebhookExistsTx(ctx, tx, *normalized.BucketWebhookID); err != nil {
			span.SetAttributes(attribute.String("outcome", "webhook_not_found"))
			return nil, err
		}
	}

	row := tx.QueryRow(ctx, `
		INSERT INTO fused_triggers (
			id, name, kind, bucket_webhook_id, event_name, cron_expr,
			encrypted_input, app_slug, entry_name, execution_token_id, enabled
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9, $10, $11
		)
		RETURNING `+triggerSelectColumns,
		normalized.ID, normalized.Name, string(normalized.Kind), nullableUUIDPtr(normalized.BucketWebhookID),
		normalized.EventName, normalized.CronExpr, normalized.EncryptedInput,
		normalized.AppSlug, normalized.EntryName, normalized.ExecutionTokenID, normalized.Enabled,
	)
	stored, err := scanTrigger(row)
	// Translate unique-name and constraint failures into stable domain errors.
	if err != nil {
		span.SetAttributes(attribute.String("outcome", "failed"))
		return nil, mapTriggerPGError(err)
	}
	// Commit only after every authorization and schema invariant succeeded.
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit create trigger: %w", err)
	}
	span.SetAttributes(attribute.String("outcome", "created"))
	return stored, nil
}

// GetTrigger loads one decoupled trigger by its immutable UUID.
func (r *postgresTriggers) GetTrigger(ctx context.Context, triggerID uuid.UUID) (*Trigger, error) {
	// Reject nil IDs immediately without querying PostgreSQL.
	if triggerID == uuid.Nil {
		return nil, ErrTriggerNotFound
	}
	row := r.db.QueryRow(ctx, `SELECT`+triggerSelectColumns+` FROM fused_triggers WHERE id = $1`, triggerID)
	stored, err := scanTrigger(row)
	// Missing triggers map cleanly to ErrTriggerNotFound.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrTriggerNotFound
	}
	return stored, err
}

// ListTriggers returns bounded workspace triggers ordered newest-first.
func (r *postgresTriggers) ListTriggers(ctx context.Context) ([]Trigger, error) {
	rows, err := r.db.Query(ctx,
		`SELECT`+triggerSelectColumns+` FROM fused_triggers ORDER BY created_at DESC, id DESC LIMIT $1`,
		triggerMaxListLimit,
	)
	// Surface storage failures rather than presenting an empty trigger catalog.
	if err != nil {
		return nil, fmt.Errorf("list triggers: %w", err)
	}
	defer rows.Close()
	triggers := make([]Trigger, 0)
	for rows.Next() {
		item, scanErr := scanTrigger(rows)
		// Abort on any corrupt row rather than truncating silently.
		if scanErr != nil {
			return nil, scanErr
		}
		triggers = append(triggers, *item)
	}
	return triggers, rows.Err()
}

// SetTriggerEnabled pauses or resumes a trigger; re-enabling re-verifies that the bound
// execution token is still active and authorized for app_slug:entry_name.
func (r *postgresTriggers) SetTriggerEnabled(ctx context.Context, triggerID uuid.UUID, enabled bool) (*Trigger, error) {
	// Reject nil trigger IDs before opening a transaction.
	if triggerID == uuid.Nil {
		return nil, ErrTriggerNotFound
	}
	tx, err := r.db.Begin(ctx)
	// Re-verification on resume and state transition commit atomically.
	if err != nil {
		return nil, fmt.Errorf("begin set trigger enabled transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	var appSlug, entryName string
	var tokenID uuid.UUID
	err = tx.QueryRow(ctx, `
		SELECT app_slug, entry_name, execution_token_id
		FROM fused_triggers
		WHERE id = $1
		FOR UPDATE
	`, triggerID).Scan(&appSlug, &entryName, &tokenID)
	// Missing triggers return ErrTriggerNotFound.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrTriggerNotFound
	}
	// Propagate lock query errors before deciding whether to verify token or update.
	if err != nil {
		return nil, fmt.Errorf("lock trigger for enabled update: %w", err)
	}
	// Pausing must always remain possible, while resuming requires an active authorized execution token.
	if enabled {
		if err := verifyTriggerExecutionTokenTx(ctx, tx, tokenID, appSlug, entryName); err != nil {
			return nil, err
		}
	}

	row := tx.QueryRow(ctx, `
		UPDATE fused_triggers
		SET enabled = $2, updated_at = NOW()
		WHERE id = $1
		RETURNING `+triggerSelectColumns,
		triggerID, enabled,
	)
	updated, err := scanTrigger(row)
	// Surface update failures cleanly before commit.
	if err != nil {
		return nil, fmt.Errorf("update trigger enabled state: %w", err)
	}
	// Commit only after both optional token re-verification and state update succeed.
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit set trigger enabled: %w", err)
	}
	return updated, nil
}

// DeleteTrigger permanently removes one trigger by UUID.
func (r *postgresTriggers) DeleteTrigger(ctx context.Context, triggerID uuid.UUID) error {
	// Reject nil trigger IDs without touching PostgreSQL.
	if triggerID == uuid.Nil {
		return ErrTriggerNotFound
	}
	tag, err := r.db.Exec(ctx, `DELETE FROM fused_triggers WHERE id = $1`, triggerID)
	// Propagate database failures directly.
	if err != nil {
		return fmt.Errorf("delete trigger: %w", err)
	}
	// Report absent rows explicitly so API handlers return 404.
	if tag.RowsAffected() == 0 {
		return ErrTriggerNotFound
	}
	return nil
}

// ListActiveWebhookTriggers returns enabled webhook triggers matching (bucketWebhookID, eventName)
// whose bound execution token grants the "runtime" transport and remains unrevoked and unexpired
// alongside its parent token for depth-1 substitutes.
func (r *postgresTriggers) ListActiveWebhookTriggers(ctx context.Context, bucketWebhookID uuid.UUID, eventName string) ([]Trigger, error) {
	// Reject nil webhook IDs or malformed event names fail-closed.
	if bucketWebhookID == uuid.Nil || messaging.ValidateBucketWebhookEventName(eventName) != nil {
		return []Trigger{}, nil
	}
	rows, err := r.db.Query(ctx, `
		SELECT t.id, t.name, t.kind, t.bucket_webhook_id, t.event_name, t.cron_expr,
		       t.encrypted_input, t.app_slug, t.entry_name, t.execution_token_id,
		       t.enabled, t.created_at, t.updated_at
		FROM fused_triggers t
		JOIN fused_execution_tokens tok ON tok.id = t.execution_token_id
		LEFT JOIN fused_execution_tokens parent ON tok.parent_token_id = parent.id
		WHERE t.kind = 'webhook'
		  AND t.enabled = true
		  AND t.bucket_webhook_id = $1
		  AND t.event_name = $2
		  AND 'runtime' = ANY(tok.allowed_transports)
		  AND tok.revoked_at IS NULL
		  AND (tok.expires_at IS NULL OR tok.expires_at > NOW())
		  AND (tok.parent_token_id IS NULL OR (
		      parent.id IS NOT NULL
		      AND parent.revoked_at IS NULL
		      AND (parent.expires_at IS NULL OR parent.expires_at > NOW())
		  ))
		ORDER BY t.created_at ASC, t.id ASC
		LIMIT $3
	`, bucketWebhookID, eventName, triggerMaxListLimit)
	// Surface storage failures so callers do not silently drop webhook dispatches.
	if err != nil {
		return nil, fmt.Errorf("list active webhook triggers: %w", err)
	}
	defer rows.Close()
	triggers := make([]Trigger, 0)
	for rows.Next() {
		item, scanErr := scanTrigger(rows)
		// Abort on any corrupt trigger row.
		if scanErr != nil {
			return nil, scanErr
		}
		triggers = append(triggers, *item)
	}
	return triggers, rows.Err()
}

// verifyTriggerExecutionTokenTx locks the execution token FOR SHARE inside tx and proves it
// exists, allows the "runtime" transport, is unrevoked, is unexpired (alongside an existing active
// parent row for substitutes), and grants app_slug:entry_name.
func verifyTriggerExecutionTokenTx(ctx context.Context, tx pgx.Tx, tokenID uuid.UUID, appSlug, entryName string) error {
	var allowedOps []string
	var allowedTransports []string
	var revokedAt *time.Time
	var isExpired bool
	var parentTokenID *uuid.UUID
	var activeParentID *uuid.UUID
	var parentRevokedAt *time.Time
	var parentIsExpired *bool

	err := tx.QueryRow(ctx, `
		SELECT c.allowed_operations, c.allowed_transports, c.revoked_at,
		       (c.expires_at IS NOT NULL AND c.expires_at <= NOW()) AS is_expired,
		       c.parent_token_id,
		       p.id AS active_parent_id,
		       p.revoked_at AS parent_revoked_at,
		       (p.expires_at IS NOT NULL AND p.expires_at <= NOW()) AS parent_is_expired
		FROM fused_execution_tokens c
		LEFT JOIN fused_execution_tokens p ON c.parent_token_id = p.id
		WHERE c.id = $1
		FOR SHARE OF c
	`, tokenID).Scan(
		&allowedOps, &allowedTransports, &revokedAt, &isExpired,
		&parentTokenID, &activeParentID, &parentRevokedAt, &parentIsExpired,
	)
	// Missing tokens fail closed identically to revoked or ungranted tokens.
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrTriggerTokenUnauthorized
	}
	// Propagate unexpected database query errors directly instead of returning authorization denied.
	if err != nil {
		return fmt.Errorf("verify trigger execution token: %w", err)
	}
	// Reject revoked or expired execution tokens unconditionally.
	if revokedAt != nil || isExpired {
		return ErrTriggerTokenUnauthorized
	}
	// Depth-1 substitute tokens require an existing, unrevoked, unexpired parent row.
	if parentTokenID != nil && (activeParentID == nil || parentRevokedAt != nil || (parentIsExpired != nil && *parentIsExpired)) {
		return ErrTriggerTokenUnauthorized
	}
	// Trigger dispatch executes capabilities on the runtime surface, so MCP-only or webhooks-only tokens fail closed.
	if !tokenAllowsRuntimeTransport(allowedTransports) {
		return ErrTriggerTokenUnauthorized
	}
	// Require the token's flat-catalog allowlist to authorize the exact app_slug:entry_name capability.
	if !tokenGrantsAppEntry(allowedOps, appSlug, entryName) {
		return ErrTriggerTokenUnauthorized
	}
	return nil
}

// tokenAllowsRuntimeTransport reports whether allowedTransports explicitly grants the "runtime" transport.
func tokenAllowsRuntimeTransport(allowedTransports []string) bool {
	for _, transport := range allowedTransports {
		// Accept exact case-insensitive "runtime" transport grant only.
		if strings.EqualFold(strings.TrimSpace(transport), "runtime") {
			return true
		}
	}
	return false
}

// verifyBucketWebhookExistsTx confirms bucketWebhookID points to a live fused_bucket_webhooks row.
func verifyBucketWebhookExistsTx(ctx context.Context, tx pgx.Tx, bucketWebhookID uuid.UUID) error {
	var exists bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM fused_bucket_webhooks WHERE id = $1)`, bucketWebhookID).Scan(&exists)
	// Propagate query errors instead of masking them as missing webhooks.
	if err != nil {
		return fmt.Errorf("verify bucket webhook exists: %w", err)
	}
	// Missing bucket webhooks fail closed with ErrBucketWebhookNotFound.
	if !exists {
		return ErrBucketWebhookNotFound
	}
	return nil
}

// tokenGrantsAppEntry reports whether allowedOperations grants "<app_slug>:<entry_name>"
// either directly or via an explicit "<app_slug>:*" target wildcard.
func tokenGrantsAppEntry(allowedOperations []string, appSlug, entryName string) bool {
	normApp := strings.ToLower(strings.TrimSpace(appSlug))
	normEntry := strings.TrimSpace(entryName)
	// Empty targets or wildcard entry names can never satisfy a concrete trigger capability check.
	if normApp == "" || normEntry == "" || normEntry == "*" {
		return false
	}
	exact := normApp + ":" + normEntry
	wildcard := normApp + ":*"
	for _, rawOp := range allowedOperations {
		target, activity, ok := strings.Cut(strings.TrimSpace(rawOp), ":")
		// Skip malformed entries defensively so corrupt allowlists never widen authority.
		if !ok {
			continue
		}
		candidate := strings.ToLower(target) + ":" + activity
		// Match exact capability or target-scoped wildcard without allowing global wildcards.
		if candidate == exact || candidate == wildcard {
			return true
		}
	}
	return false
}

// prepareBucketWebhookForUpsert validates, normalizes, and encodes one BucketWebhook for persistence.
func prepareBucketWebhookForUpsert(webhook BucketWebhook) (BucketWebhook, []byte, []byte, []byte, []byte, error) {
	// Require concrete bucket, service, and service version identities before writing.
	if webhook.BucketID == uuid.Nil || webhook.ServiceID == uuid.Nil || webhook.ServiceVersionID == uuid.Nil {
		return BucketWebhook{}, nil, nil, nil, nil, fmt.Errorf("%w: bucket_id, service_id, and service_version_id are required", ErrBucketWebhookInvalid)
	}
	normalizedName, err := messaging.NormalizeBucketWebhookName(webhook.Name)
	// Reject webhook names containing dots, wildcards, or whitespace that could break NATS isolation.
	if err != nil {
		return BucketWebhook{}, nil, nil, nil, nil, fmt.Errorf("%w: invalid webhook name", ErrBucketWebhookInvalid)
	}
	webhook.Name = normalizedName

	// Auto-generate an opaque CSPRNG ingress slug when omitted; otherwise validate caller-supplied slug strictly.
	if webhook.Slug == "" {
		slug, genErr := generateBucketWebhookSlug()
		// Abort persistence if system entropy cannot generate an unguessable slug.
		if genErr != nil {
			return BucketWebhook{}, nil, nil, nil, nil, fmt.Errorf("generate bucket webhook slug: %w", genErr)
		}
		webhook.Slug = slug
	} else if err := validateBucketWebhookSlug(webhook.Slug); err != nil {
		// Reject path separators, wildcards, or oversized explicit slugs before inserting.
		return BucketWebhook{}, nil, nil, nil, nil, fmt.Errorf("%w: invalid webhook slug", ErrBucketWebhookInvalid)
	}

	// Reject control characters across denormalized verification metadata fields.
	if err := validateBucketWebhookMetadata(webhook); err != nil {
		return BucketWebhook{}, nil, nil, nil, nil, err
	}

	// Validate optional secret_ref strictly as a symbolic ${bucket...secret...} reference, never a literal secret.
	webhook.SecretRef = strings.TrimSpace(webhook.SecretRef)
	if webhook.SecretRef != "" {
		parsedRef, refErr := secretref.Parse(webhook.SecretRef)
		// Reject literal secret strings or env-value references so only bucket secrets can back webhook verification.
		if refErr != nil || parsedRef.Kind != secretref.KindSecret {
			return BucketWebhook{}, nil, nil, nil, nil, fmt.Errorf("%w: secret_ref must reference a bucket secret", ErrBucketWebhookInvalid)
		}
	}

	// Validate structured signature policy when present and serialize for JSONB storage.
	var sigPolicyJSON []byte
	if webhook.SignaturePolicy != nil {
		// Enforce bounded signature policy schema rules before encoding to JSONB.
		if err := signaturepolicy.Validate(webhook.SignaturePolicy); err != nil {
			return BucketWebhook{}, nil, nil, nil, nil, fmt.Errorf("%w: invalid signature_policy", ErrBucketWebhookInvalid)
		}
		raw, marshalErr := json.Marshal(webhook.SignaturePolicy)
		// Abort before SQL execution if policy serialization fails.
		if marshalErr != nil {
			return BucketWebhook{}, nil, nil, nil, nil, fmt.Errorf("%w: encode signature_policy", ErrBucketWebhookInvalid)
		}
		sigPolicyJSON = raw
	}

	// Validate optional relay_config JSON when present so corrupt payloads never enter persistence.
	var relayConfigJSON []byte
	if trimmedRelay := strings.TrimSpace(string(webhook.RelayConfig)); trimmedRelay != "" && trimmedRelay != "null" {
		if !json.Valid([]byte(trimmedRelay)) {
			return BucketWebhook{}, nil, nil, nil, nil, fmt.Errorf("%w: invalid relay_config", ErrBucketWebhookInvalid)
		}
		relayConfigJSON = []byte(trimmedRelay)
	}

	// Validate optional managed lifecycle policy and managed config atomically.
	var lifecyclePolicyJSON, managedConfigJSON []byte
	if webhook.LifecyclePolicy != nil {
		cloned := *webhook.LifecyclePolicy
		// Enforce closed lifecycle schema invariants before persisting managed subscriptions.
		if err := webhooklifecycle.NormalizeAndValidate(&cloned); err != nil {
			return BucketWebhook{}, nil, nil, nil, nil, fmt.Errorf("%w: invalid lifecycle_policy", ErrBucketWebhookInvalid)
		}
		raw, marshalErr := json.Marshal(&cloned)
		if marshalErr != nil {
			return BucketWebhook{}, nil, nil, nil, nil, fmt.Errorf("%w: encode lifecycle_policy", ErrBucketWebhookInvalid)
		}
		lifecyclePolicyJSON = raw
	}
	if webhook.ManagedConfig != nil {
		// Managed config requires an accompanying lifecycle policy so workers never lack hook contracts.
		if webhook.LifecyclePolicy == nil {
			return BucketWebhook{}, nil, nil, nil, nil, fmt.Errorf("%w: managed_config requires lifecycle_policy", ErrBucketWebhookInvalid)
		}
		raw, marshalErr := json.Marshal(webhook.ManagedConfig)
		if marshalErr != nil {
			return BucketWebhook{}, nil, nil, nil, nil, fmt.Errorf("%w: encode managed_config", ErrBucketWebhookInvalid)
		}
		managedConfigJSON = raw
	}

	// Assign a durable UUID when the caller omitted one.
	if webhook.ID == uuid.Nil {
		webhook.ID = uuid.New()
	}
	webhook.OwningConfigKey = strings.TrimSpace(webhook.OwningConfigKey)
	return webhook, sigPolicyJSON, relayConfigJSON, lifecyclePolicyJSON, managedConfigJSON, nil
}

// validateBucketWebhookMetadata checks optional callback URL, secret_ref, and header fields for injection hazards.
func validateBucketWebhookMetadata(webhook BucketWebhook) error {
	// Reject control bytes across protocol snapshot fields and secret_ref before trimming whitespace.
	for _, field := range []string{
		webhook.AuthType, webhook.AuthLocation, webhook.AuthKeyName,
		webhook.SignatureHeader, webhook.EventExtractionPath, webhook.SecretRef, webhook.OwningConfigKey,
	} {
		// Reject CR/LF/NUL bytes that could smuggle headers, corrupt secret lookups, or break structured logs.
		if containsControlChars(field) {
			return fmt.Errorf("%w: metadata field contains control characters", ErrBucketWebhookInvalid)
		}
	}
	for _, header := range webhook.VerificationHeaders {
		// Reject blank or CRLF-bearing verification header names.
		if strings.TrimSpace(header) == "" || containsControlChars(header) {
			return fmt.Errorf("%w: invalid verification header", ErrBucketWebhookInvalid)
		}
	}
	// Validate callback_url strictly as HTTP(S) without embedded credentials when supplied.
	if strings.TrimSpace(webhook.CallbackURL) != "" {
		parsedURL, err := url.Parse(strings.TrimSpace(webhook.CallbackURL))
		if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" || parsedURL.User != nil {
			return fmt.Errorf("%w: invalid callback_url", ErrBucketWebhookInvalid)
		}
	}
	return nil
}

// generateBucketWebhookSlug draws CSPRNG bytes to produce an unguessable URL-safe ingress slug.
func generateBucketWebhookSlug() (string, error) {
	raw := make([]byte, bucketWebhookSlugBytes)
	// Never mint a predictable slug when system entropy fails.
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return bucketWebhookSlugPrefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

// validateBucketWebhookSlug ensures an ingress URL slug is bounded and strictly URL-path-safe.
func validateBucketWebhookSlug(slug string) error {
	// Reject empty or oversized ingress slugs.
	if len(slug) == 0 || len(slug) > maxBucketWebhookSlugLen {
		return errors.New("invalid slug length")
	}
	for i := 0; i < len(slug); i++ {
		c := slug[i]
		// Permit only ASCII letters, digits, '-', and '_' so slugs cannot smuggle path separators or wildcards.
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return errors.New("invalid slug character")
		}
	}
	return nil
}

// normalizeAndValidateTrigger enforces structural, kind-specific, cron, event, and target invariants.
func normalizeAndValidateTrigger(trigger Trigger) (Trigger, error) {
	trigger.Name = strings.TrimSpace(trigger.Name)
	// Require a non-empty bounded trigger name without control bytes.
	if trigger.Name == "" || len(trigger.Name) > maxTriggerNameLen || containsControlChars(trigger.Name) {
		return Trigger{}, fmt.Errorf("%w: invalid trigger name", ErrTriggerInvalid)
	}
	// Reject unrecognized trigger kinds fail-closed.
	if !trigger.Kind.Valid() {
		return Trigger{}, fmt.Errorf("%w: invalid trigger kind", ErrTriggerInvalid)
	}
	// Require an explicit non-nil execution token UUID.
	if trigger.ExecutionTokenID == uuid.Nil {
		return Trigger{}, fmt.Errorf("%w: execution_token_id is required", ErrTriggerInvalid)
	}

	trigger.AppSlug = strings.ToLower(strings.TrimSpace(trigger.AppSlug))
	trigger.EntryName = strings.TrimSpace(trigger.EntryName)
	// Require a valid concrete app_slug and non-wildcard entry_name.
	if !isValidTriggerAppSlug(trigger.AppSlug) || !isValidTriggerEntryName(trigger.EntryName) {
		return Trigger{}, fmt.Errorf("%w: invalid app_slug or entry_name", ErrTriggerInvalid)
	}

	// Enforce mutually exclusive kind-specific fields matching the SQL CHECK constraints.
	switch trigger.Kind {
	case TriggerKindWebhook:
		// Webhook triggers require a non-nil bucket_webhook_id.
		if trigger.BucketWebhookID == nil || *trigger.BucketWebhookID == uuid.Nil {
			return Trigger{}, fmt.Errorf("%w: webhook trigger requires bucket_webhook_id", ErrTriggerInvalid)
		}
		// Reject cron schedules on webhook triggers to preserve mutually exclusive trigger kinds.
		if strings.TrimSpace(trigger.CronExpr) != "" {
			return Trigger{}, fmt.Errorf("%w: webhook trigger cannot specify cron_expr", ErrTriggerInvalid)
		}
		// Require a concrete multi-segment event name without wildcards or NATS injection chars.
		if err := messaging.ValidateBucketWebhookEventName(trigger.EventName); err != nil {
			return Trigger{}, fmt.Errorf("%w: webhook trigger requires valid event_name", ErrTriggerInvalid)
		}
		trigger.CronExpr = ""
	case TriggerKindSchedule:
		// Scheduled triggers must not carry webhook bindings or event filters.
		if trigger.BucketWebhookID != nil || strings.TrimSpace(trigger.EventName) != "" {
			return Trigger{}, fmt.Errorf("%w: schedule trigger cannot specify bucket_webhook_id or event_name", ErrTriggerInvalid)
		}
		trigger.CronExpr = strings.TrimSpace(trigger.CronExpr)
		// Require a bounded, control-char-free cron expression before parsing.
		if trigger.CronExpr == "" || len(trigger.CronExpr) > maxTriggerCronLen || containsControlChars(trigger.CronExpr) {
			return Trigger{}, fmt.Errorf("%w: schedule trigger requires cron_expr", ErrTriggerInvalid)
		}
		// Validate strict 5-field cron syntax so unparseable schedules never reach persistence.
		if _, err := triggerCronParser.Parse(trigger.CronExpr); err != nil {
			return Trigger{}, fmt.Errorf("%w: invalid cron_expr", ErrTriggerInvalid)
		}
		trigger.EventName = ""
	}
	return trigger, nil
}

// isValidTriggerAppSlug validates lowercase flat-catalog app slugs without wildcards or colons.
func isValidTriggerAppSlug(s string) bool {
	// Reject empty or oversized app slugs.
	if len(s) == 0 || len(s) > maxTriggerTargetLen {
		return false
	}
	// Require an ASCII lowercase alphanumeric leading byte.
	if !((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= '0' && s[0] <= '9')) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		// Restrict remaining bytes to canonical catalog target slug characters.
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

// isValidTriggerEntryName validates a concrete non-wildcard App entry function name.
func isValidTriggerEntryName(s string) bool {
	// Reject empty, wildcard, or oversized entry names.
	if len(s) == 0 || len(s) > maxTriggerTargetLen || s == "*" {
		return false
	}
	// Require an ASCII alphanumeric leading byte.
	if !((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= '0' && s[0] <= '9')) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		// Permit standard flat-catalog activity characters while excluding wildcards and colons.
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '/') {
			return false
		}
	}
	return true
}

// containsControlChars reports whether s includes ASCII control characters (including CR, LF, NUL).
func containsControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		// Reject any control byte below 0x20 or DEL (0x7f).
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// decodeBucketWebhookPolicies decodes optional JSONB signature, lifecycle, and managed policy columns onto bw.
func decodeBucketWebhookPolicies(sigPolicyRaw, lifecyclePolicyRaw, managedConfigRaw []byte, bw *BucketWebhook) error {
	// Decode non-null JSONB signature_policy payload strictly.
	if len(sigPolicyRaw) > 0 && string(sigPolicyRaw) != "null" {
		var policy signaturepolicy.Config
		if err := json.Unmarshal(sigPolicyRaw, &policy); err != nil {
			return fmt.Errorf("decode bucket webhook signature_policy: %w", err)
		}
		bw.SignaturePolicy = &policy
	}
	// Decode non-null JSONB lifecycle_policy payload strictly.
	if len(lifecyclePolicyRaw) > 0 && string(lifecyclePolicyRaw) != "null" {
		var policy webhooklifecycle.Config
		if err := json.Unmarshal(lifecyclePolicyRaw, &policy); err != nil {
			return fmt.Errorf("decode bucket webhook lifecycle_policy: %w", err)
		}
		bw.LifecyclePolicy = &policy
	}
	// Decode non-null JSONB managed_config payload strictly.
	if len(managedConfigRaw) > 0 && string(managedConfigRaw) != "null" {
		var cfg WebhookManagedConfig
		if err := json.Unmarshal(managedConfigRaw, &cfg); err != nil {
			return fmt.Errorf("decode bucket webhook managed_config: %w", err)
		}
		bw.ManagedConfig = &cfg
	}
	return nil
}

// rowScanner abstracts pgx.Row and pgx.Rows so row decoders stay shared across single-row and list queries.
type rowScanner interface {
	Scan(dest ...any) error
}

// scanBucketWebhook decodes one fused_bucket_webhooks row with optional trailing account_id.
func scanBucketWebhook(scanner rowScanner, withAccount bool) (*BucketWebhook, error) {
	var bw BucketWebhook
	var sigPolicyRaw, lifecyclePolicyRaw, managedConfigRaw []byte
	var err error
	// Select destination list based on whether the query joined fused_workspaces.account_id.
	if withAccount {
		err = scanner.Scan(
			&bw.ID, &bw.BucketID, &bw.ServiceID, &bw.ServiceVersionID, &bw.Name, &bw.Slug,
			&bw.AuthType, &bw.AuthLocation, &bw.AuthKeyName, &bw.SignatureHeader,
			&bw.VerificationHeaders, &bw.EventExtractionPath, &sigPolicyRaw,
			&bw.CallbackURL, &bw.SecretRef, &bw.OwningConfigKey,
			&bw.RelayConfig, &lifecyclePolicyRaw, &managedConfigRaw, &bw.CreatedAt, &bw.UpdatedAt,
			&bw.AccountID,
		)
	} else {
		err = scanner.Scan(
			&bw.ID, &bw.BucketID, &bw.ServiceID, &bw.ServiceVersionID, &bw.Name, &bw.Slug,
			&bw.AuthType, &bw.AuthLocation, &bw.AuthKeyName, &bw.SignatureHeader,
			&bw.VerificationHeaders, &bw.EventExtractionPath, &sigPolicyRaw,
			&bw.CallbackURL, &bw.SecretRef, &bw.OwningConfigKey,
			&bw.RelayConfig, &lifecyclePolicyRaw, &managedConfigRaw, &bw.CreatedAt, &bw.UpdatedAt,
		)
	}
	// Propagate pgx.ErrNoRows and scan errors directly to the caller.
	if err != nil {
		return nil, err
	}
	// Normalize nil string slices so callers observe consistent empty slices.
	if bw.VerificationHeaders == nil {
		bw.VerificationHeaders = []string{}
	}
	if err := decodeBucketWebhookPolicies(sigPolicyRaw, lifecyclePolicyRaw, managedConfigRaw, &bw); err != nil {
		return nil, err
	}
	return &bw, nil
}

// scanTrigger decodes one fused_triggers row into a Trigger domain struct.
func scanTrigger(scanner rowScanner) (*Trigger, error) {
	var tr Trigger
	var kind string
	err := scanner.Scan(
		&tr.ID, &tr.Name, &kind, &tr.BucketWebhookID, &tr.EventName, &tr.CronExpr,
		&tr.EncryptedInput, &tr.AppSlug, &tr.EntryName, &tr.ExecutionTokenID,
		&tr.Enabled, &tr.CreatedAt, &tr.UpdatedAt,
	)
	// Propagate pgx.ErrNoRows and scan errors directly to the caller.
	if err != nil {
		return nil, err
	}
	tr.Kind = TriggerKind(kind)
	return &tr, nil
}

// mapBucketWebhookPGError translates PostgreSQL integrity violations on upsert into stable domain errors.
func mapBucketWebhookPGError(err error) error {
	var pgErr *pgconn.PgError
	// Pass non-PostgreSQL transport failures through unchanged.
	if !errors.As(err, &pgErr) {
		return err
	}
	// Translate SQLSTATE integrity codes into stable bucket webhook domain errors.
	switch pgErr.Code {
	case "23503":
		return ErrBucketNotFound
	case "23505":
		return ErrBucketWebhookSlugConflict
	case "23514":
		return ErrBucketWebhookInvalid
	default:
		return err
	}
}

// mapBucketWebhookDeletePGError translates ON DELETE RESTRICT trigger foreign-key violations on delete.
func mapBucketWebhookDeletePGError(err error) error {
	var pgErr *pgconn.PgError
	// Pass non-PostgreSQL transport errors through unchanged.
	if !errors.As(err, &pgErr) {
		return err
	}
	// Code 23503 on DELETE indicates one or more triggers still reference this bucket webhook.
	if pgErr.Code == "23503" {
		return ErrBucketWebhookInUse
	}
	return err
}

// mapTriggerPGError translates PostgreSQL integrity violations on trigger writes into domain sentinels.
func mapTriggerPGError(err error) error {
	var pgErr *pgconn.PgError
	// Pass non-PostgreSQL transport failures through unchanged.
	if !errors.As(err, &pgErr) {
		return err
	}
	// Translate SQLSTATE integrity codes into stable trigger domain errors.
	switch pgErr.Code {
	case "23505":
		return ErrTriggerNameConflict
	case "23503":
		// Missing execution token FK maps to token unauthorized rather than generic invalid input.
		if strings.Contains(pgErr.ConstraintName, "execution_token") {
			return ErrTriggerTokenUnauthorized
		}
		// Missing bucket webhook FK maps explicitly to ErrBucketWebhookNotFound.
		if strings.Contains(pgErr.ConstraintName, "bucket_webhook") {
			return ErrBucketWebhookNotFound
		}
		return ErrTriggerInvalid
	case "23514":
		return ErrTriggerInvalid
	default:
		return err
	}
}
