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
)

// UnifiedAppWebhookTarget carries only the promoted version's immutable event scope.
type UnifiedAppWebhookTarget struct {
	AccountID          uuid.UUID
	FamilyID           uuid.UUID
	AppID              uuid.UUID
	Version            string
	Attachment         string
	ScopeSchemaVersion int
	Selections         json.RawMessage
	CreatedAt          time.Time
}

// UnifiedAppWebhookStore keeps automatic execution authority and delivery reservations in Engine storage.
type UnifiedAppWebhookStore interface {
	ListUnifiedAppWebhookTargets(context.Context) ([]UnifiedAppWebhookTarget, error)
	GetUnifiedAppWebhookTarget(context.Context, uuid.UUID) (*UnifiedAppWebhookTarget, error)
	ReserveUnifiedAppWebhookExecution(context.Context, ExecutionResult) (uuid.UUID, bool, error)
	DeleteExpiredUnifiedAppWebhookDeliveries(context.Context, time.Time, int) (int64, error)
}

// The joined desired state and immutable selections are the same authorities used by SDK receivers.
const unifiedAppWebhookTargetQuery = `SELECT family.account_id, family.app_family_id, app.app_id,
	app.version, BTRIM(config.desired_state->>'webhook_attachment'), app.scope_schema_version,
	app.selections, app.created_at
	FROM fused_app_families family
	JOIN fused_apps app ON app.app_id=family.unified_active_app_id AND app.app_family_id=family.app_family_id
	JOIN fused_unified_app_bundles bundle ON bundle.app_id=app.app_id
	JOIN fused_config_states config ON config.config_key=app.config_key AND config.config_type='unified_app'
	WHERE family.kind='unified_app' AND family.archived_at IS NULL
	AND app.status IN ('active','deprecated')
	AND COALESCE(BTRIM(config.desired_state->>'webhook_attachment'),'') <> ''
	AND EXISTS (SELECT 1 FROM jsonb_array_elements(app.selections) selection
		WHERE jsonb_array_length(COALESCE(selection->'webhook_names','[]'::jsonb)) > 0
		OR selection->>'webhook_select_all'='true')`

// scanUnifiedAppWebhookTarget keeps batch discovery and per-delivery admission on identical scope fields.
func scanUnifiedAppWebhookTarget(row pgx.Row) (*UnifiedAppWebhookTarget, error) {
	var target UnifiedAppWebhookTarget
	err := row.Scan(&target.AccountID, &target.FamilyID, &target.AppID, &target.Version,
		&target.Attachment, &target.ScopeSchemaVersion, &target.Selections, &target.CreatedAt)
	return &target, err
}

// ListUnifiedAppWebhookTargets discovers eligible consumers in one set-based read without per-app config queries.
func (s *postgresStore) ListUnifiedAppWebhookTargets(ctx context.Context) ([]UnifiedAppWebhookTarget, error) {
	rows, err := s.db.Query(ctx, unifiedAppWebhookTargetQuery)
	// A failed snapshot must not retire working consumers.
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var targets []UnifiedAppWebhookTarget
	// SQL already filters eligibility; each row is a complete immutable subscription description.
	for rows.Next() {
		target, err := scanUnifiedAppWebhookTarget(rows)
		// Partial snapshots cannot safely reconcile lifecycle changes.
		if err != nil {
			return nil, err
		}
		targets = append(targets, *target)
	}
	return targets, rows.Err()
}

// GetUnifiedAppWebhookTarget rechecks promotion and deactivation before each event can acquire execution authority.
func (s *postgresStore) GetUnifiedAppWebhookTarget(ctx context.Context, familyID uuid.UUID) (*UnifiedAppWebhookTarget, error) {
	target, err := scanUnifiedAppWebhookTarget(s.db.QueryRow(ctx, unifiedAppWebhookTargetQuery+` AND family.app_family_id=$1`, familyID))
	// Removed attachments and deactivated families have no automatic execution target.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrAppRuntimeNotFound
	}
	return target, err
}

// reserveUnifiedAppExecutionTx serializes execution admission against family promotion and
// deactivation, reserves the caller-supplied durable delivery fence, and persists the accepted
// ExecutionResult atomically before any provider effects begin.
func (s *postgresStore) reserveUnifiedAppExecutionTx(
	ctx context.Context,
	record ExecutionResult,
	reserveFence func(context.Context, pgx.Tx) (uuid.UUID, bool, error),
) (uuid.UUID, bool, error) {
	tx, err := s.db.Begin(ctx)
	// Without a transaction, a delivery fence could survive a failed result reservation.
	if err != nil {
		return uuid.Nil, false, err
	}
	defer tx.Rollback(ctx)
	// Locking the family serializes admission with promotion and hard deactivation.
	var activeID uuid.UUID
	err = tx.QueryRow(ctx, `SELECT unified_active_app_id FROM fused_app_families
		WHERE app_family_id=$1 AND account_id=$2 AND kind='unified_app' AND archived_at IS NULL
		FOR SHARE`, record.AppFamilyID, record.AccountID).Scan(&activeID)
	// A stale subscriber retries through the newly promoted target instead of running retired code.
	if err != nil {
		return uuid.Nil, false, err
	}
	if activeID != record.AppID {
		return uuid.Nil, false, ErrAppDeactivated
	}
	id, created, err := reserveFence(ctx, tx)
	// An existing delivery already owns its result, even after result-body retention has elapsed.
	if err != nil || !created {
		return id, false, err
	}
	writer := &postgresStore{db: workspaceTransaction{Tx: tx}, executionResultRetentionDays: s.executionResultRetentionDays}
	// Shared validation and insertion retain the normal execution-record contract.
	if err := writer.CreateExecutionResult(ctx, record); err != nil {
		return uuid.Nil, false, err
	}
	return record.ID, true, tx.Commit(ctx)
}

// ReserveUnifiedAppWebhookExecution commits the delivery fence and accepted result together before provider effects.
func (s *postgresStore) ReserveUnifiedAppWebhookExecution(ctx context.Context, record ExecutionResult) (uuid.UUID, bool, error) {
	// Automatic execution never impersonates a caller token or a rerun request.
	if record.SourceWebhookEventID == "" || record.Mode != "live" || record.AppTokenID != uuid.Nil {
		return uuid.Nil, false, ErrExecutionResultInvalid
	}
	return s.reserveUnifiedAppExecutionTx(ctx, record, func(ctx context.Context, tx pgx.Tx) (uuid.UUID, bool, error) {
		return reserveUnifiedWebhookDelivery(ctx, tx, record)
	})
}

// reserveUnifiedWebhookDelivery keeps a payload-free fence longer than the existing 30-day WEBHOOKS retention.
func reserveUnifiedWebhookDelivery(ctx context.Context, tx pgx.Tx, record ExecutionResult) (uuid.UUID, bool, error) {
	var id uuid.UUID
	err := tx.QueryRow(ctx, `INSERT INTO fused_unified_app_webhook_deliveries
		(account_id, app_family_id, event_id, execution_id, expires_at)
		VALUES ($1,$2,$3,$4,NOW()+INTERVAL '32 days')
		ON CONFLICT (app_family_id,event_id) DO NOTHING RETURNING execution_id`,
		record.AccountID, record.AppFamilyID, record.SourceWebhookEventID, record.ID).Scan(&id)
	// A successful insert reserves exactly one run across versions and Engine replicas.
	if err == nil {
		return id, true, nil
	}
	// Only the known uniqueness conflict can be treated as a previous admission.
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, err
	}
	err = tx.QueryRow(ctx, `SELECT execution_id FROM fused_unified_app_webhook_deliveries
		WHERE account_id=$1 AND app_family_id=$2 AND event_id=$3`, record.AccountID, record.AppFamilyID, record.SourceWebhookEventID).Scan(&id)
	return id, false, err
}

// DeleteExpiredUnifiedAppWebhookDeliveries bounds retention work independently of sensitive result bodies.
func (s *postgresStore) DeleteExpiredUnifiedAppWebhookDeliveries(ctx context.Context, before time.Time, limit int) (int64, error) {
	// Bounded batches prevent a reconnecting worker from monopolizing storage.
	if limit < 1 || limit > 1000 {
		return 0, ErrExecutionResultInvalid
	}
	tag, err := s.db.Exec(ctx, `DELETE FROM fused_unified_app_webhook_deliveries WHERE (app_family_id,event_id) IN
		(SELECT app_family_id,event_id FROM fused_unified_app_webhook_deliveries WHERE expires_at<$1
		ORDER BY expires_at LIMIT $2 FOR UPDATE SKIP LOCKED)`, before, limit)
	return tag.RowsAffected(), err
}

// ListUnifiedAppWebhookTargets bypasses caches so consumer reconciliation follows authoritative traffic state.
func (s *cachedStore) ListUnifiedAppWebhookTargets(ctx context.Context) ([]UnifiedAppWebhookTarget, error) {
	repository, ok := s.Store.(UnifiedAppWebhookStore)
	// A partial store must not manufacture an empty successful snapshot.
	if !ok {
		return nil, errors.New("unified app webhook store unavailable")
	}
	return repository.ListUnifiedAppWebhookTargets(ctx)
}

// GetUnifiedAppWebhookTarget prevents cached version state from admitting webhook work after promotion.
func (s *cachedStore) GetUnifiedAppWebhookTarget(ctx context.Context, familyID uuid.UUID) (*UnifiedAppWebhookTarget, error) {
	repository, ok := s.Store.(UnifiedAppWebhookStore)
	// Delivery requires the same authoritative repository as reconciliation.
	if !ok {
		return nil, errors.New("unified app webhook store unavailable")
	}
	return repository.GetUnifiedAppWebhookTarget(ctx, familyID)
}

// ReserveUnifiedAppWebhookExecution delegates atomic deduplication to the database shared by Engine replicas.
func (s *cachedStore) ReserveUnifiedAppWebhookExecution(ctx context.Context, record ExecutionResult) (uuid.UUID, bool, error) {
	repository, ok := s.Store.(UnifiedAppWebhookStore)
	// A cache cannot establish durable ownership of an event.
	if !ok {
		return uuid.Nil, false, errors.New("unified app webhook store unavailable")
	}
	return repository.ReserveUnifiedAppWebhookExecution(ctx, record)
}

// DeleteExpiredUnifiedAppWebhookDeliveries keeps lightweight delivery fences off the runtime cache path.
func (s *cachedStore) DeleteExpiredUnifiedAppWebhookDeliveries(ctx context.Context, before time.Time, limit int) (int64, error) {
	repository, ok := s.Store.(UnifiedAppWebhookStore)
	// Unsupported persistence cannot claim successful retention cleanup.
	if !ok {
		return 0, errors.New("unified app webhook store unavailable")
	}
	return repository.DeleteExpiredUnifiedAppWebhookDeliveries(ctx, before, limit)
}

// UnifiedAppTrigger is one materialized Manifest v2 trigger row persisted in fused_unified_app_triggers.
type UnifiedAppTrigger struct {
	AppID            uuid.UUID
	TriggerID        string
	AccountID        uuid.UUID
	AppFamilyID      uuid.UUID
	Kind             string
	ServiceID        *uuid.UUID
	ServiceVersionID *uuid.UUID
	EventName        string
	Scope            string
	HandlerEntryID   string
	OperationIDs     []string
	CreatedAt        time.Time
}

// UnifiedAppTriggerTarget pairs a promoted v2 app version with its materialized event triggers
// so webhook delivery routes to every matching handler without requiring legacy webhook_attachment.
type UnifiedAppTriggerTarget struct {
	AccountID  uuid.UUID
	FamilyID   uuid.UUID
	AppID      uuid.UUID
	Version    string
	Attachment string
	Triggers   []UnifiedAppTrigger
	CreatedAt  time.Time
}

// UnifiedAppTriggerStore manages materialized Manifest v2 trigger discovery and per-handler
// delivery deduplication separately from legacy single-handler webhook attachments.
type UnifiedAppTriggerStore interface {
	ListUnifiedAppTriggerTargets(context.Context) ([]UnifiedAppTriggerTarget, error)
	GetUnifiedAppTriggerTarget(context.Context, uuid.UUID) (*UnifiedAppTriggerTarget, error)
	ReserveUnifiedAppTriggerExecution(ctx context.Context, triggerID string, sourceRegistrationID uuid.UUID, record ExecutionResult) (uuid.UUID, bool, error)
	DeleteExpiredUnifiedAppTriggerDeliveries(ctx context.Context, before time.Time, limit int) (int64, error)
}

var _ UnifiedAppTriggerStore = (*postgresStore)(nil)

// triggerManifestProjection reads only the Manifest v2 fields required to materialize trigger rows.
type triggerManifestProjection struct {
	Services []struct {
		LocalID          string `json:"localId"`
		ServiceID        string `json:"serviceId"`
		ServiceVersionID string `json:"serviceVersionId"`
	} `json:"services"`
	Triggers []struct {
		ID             string   `json:"id"`
		Kind           string   `json:"kind"`
		SourceRef      string   `json:"sourceRef"`
		EventName      string   `json:"eventName"`
		Scope          string   `json:"scope"`
		HandlerEntryID string   `json:"handlerEntryId"`
		OperationIDs   []string `json:"operationIds"`
	} `json:"triggers"`
}

// MaterializeUnifiedAppTriggersTx parses Manifest v2 triggers and inserts them into
// fused_unified_app_triggers atomically inside the bundle apply transaction.
func MaterializeUnifiedAppTriggersTx(ctx context.Context, tx pgx.Tx, appID, accountID, familyID uuid.UUID, manifestRaw json.RawMessage) error {
	trimmed := strings.TrimSpace(string(manifestRaw))
	// Skip empty manifests cleanly so legacy or triggerless bundles keep applying unchanged.
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var manifest triggerManifestProjection
	if err := json.Unmarshal([]byte(trimmed), &manifest); err != nil {
		return fmt.Errorf("materialize unified app triggers: decode manifest: %w", err)
	}
	// Avoid write round-trips when the manifest declares no triggers.
	if len(manifest.Triggers) == 0 {
		return nil
	}
	type serviceIdentity struct {
		serviceID        *uuid.UUID
		serviceVersionID *uuid.UUID
	}
	servicesByLocal := make(map[string]serviceIdentity, len(manifest.Services))
	for _, svc := range manifest.Services {
		localID := strings.TrimSpace(svc.LocalID)
		if localID == "" {
			continue
		}
		var entry serviceIdentity
		if rawID := strings.TrimSpace(svc.ServiceID); rawID != "" {
			parsed, err := uuid.Parse(rawID)
			// Fail closed on malformed service IDs so triggers cannot bind to wrong identities.
			if err != nil {
				return fmt.Errorf("materialize unified app triggers: invalid serviceId for %q: %w", localID, err)
			}
			entry.serviceID = &parsed
		}
		if rawVer := strings.TrimSpace(svc.ServiceVersionID); rawVer != "" {
			parsed, err := uuid.Parse(rawVer)
			if err != nil {
				return fmt.Errorf("materialize unified app triggers: invalid serviceVersionId for %q: %w", localID, err)
			}
			entry.serviceVersionID = &parsed
		}
		servicesByLocal[localID] = entry
	}
	for _, trg := range manifest.Triggers {
		triggerID := strings.TrimSpace(trg.ID)
		handlerID := strings.TrimSpace(trg.HandlerEntryID)
		// Every materialized trigger must uniquely identify itself and a handler entry.
		if triggerID == "" || handlerID == "" {
			return fmt.Errorf("materialize unified app triggers: trigger id and handlerEntryId are required")
		}
		kind := strings.TrimSpace(trg.Kind)
		// Default omitted trigger kinds to event triggers to match Manifest v2 conventions.
		if kind == "" {
			kind = "event"
		}
		var serviceID, serviceVersionID *uuid.UUID
		sourceRef := strings.TrimSpace(trg.SourceRef)
		// Resolve event trigger sourceRef against manifest.services so routing pins immutable IDs.
		svc, ok := servicesByLocal[sourceRef]
		if ok {
			serviceID = svc.serviceID
			serviceVersionID = svc.serviceVersionID
		} else if kind == "event" {
			// Fail closed for event triggers with an unresolved sourceRef so triggers never become unroutable.
			return fmt.Errorf("materialize unified app triggers: event trigger %q references unknown service %q", triggerID, sourceRef)
		}
		opIDs := trg.OperationIDs
		// Normalize nil slices to empty JSON arrays so jsonb columns never store SQL null.
		if opIDs == nil {
			opIDs = []string{}
		}
		opIDsJSON, err := json.Marshal(opIDs)
		if err != nil {
			return fmt.Errorf("materialize unified app triggers: encode operationIds: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO fused_unified_app_triggers (
				app_id, trigger_id, account_id, app_family_id, kind,
				service_id, service_version_id, event_name, scope,
				handler_entry_id, operation_ids
			) VALUES (
				$1, $2, $3, $4, $5,
				$6, $7, $8, $9,
				$10, $11::jsonb
			)
			ON CONFLICT (app_id, trigger_id) DO UPDATE SET
				account_id = EXCLUDED.account_id,
				app_family_id = EXCLUDED.app_family_id,
				kind = EXCLUDED.kind,
				service_id = EXCLUDED.service_id,
				service_version_id = EXCLUDED.service_version_id,
				event_name = EXCLUDED.event_name,
				scope = EXCLUDED.scope,
				handler_entry_id = EXCLUDED.handler_entry_id,
				operation_ids = EXCLUDED.operation_ids`,
			appID, triggerID, accountID, familyID, kind,
			serviceID, serviceVersionID, strings.TrimSpace(trg.EventName), strings.TrimSpace(trg.Scope),
			handlerID, opIDsJSON,
		); err != nil {
			return fmt.Errorf("materialize unified app triggers: insert %q: %w", triggerID, err)
		}
	}
	return nil
}

// unifiedAppTriggerTargetQuery discovers promoted v2 apps carrying materialized event triggers
// without requiring legacy webhook_attachment configuration.
const unifiedAppTriggerTargetQuery = `SELECT
		family.account_id, family.app_family_id, app.app_id, app.version,
		COALESCE(BTRIM(config.desired_state->>'webhook_attachment'), ''), app.created_at,
		trg.trigger_id, trg.kind, trg.service_id, trg.service_version_id,
		trg.event_name, trg.scope, trg.handler_entry_id, trg.operation_ids, trg.created_at
	FROM fused_app_families family
	JOIN fused_apps app ON app.app_id = family.unified_active_app_id AND app.app_family_id = family.app_family_id
	JOIN fused_unified_app_bundles bundle ON bundle.app_id = app.app_id
	JOIN fused_unified_app_triggers trg ON trg.app_id = app.app_id AND trg.kind = 'event'
	LEFT JOIN fused_config_states config ON config.config_key = app.config_key AND config.config_type = 'unified_app'
	WHERE family.kind = 'unified_app'
	  AND family.archived_at IS NULL
	  AND app.status IN ('active', 'deprecated')`

// collectUnifiedAppTriggerTargets groups flat joined rows into one target per promoted app family.
func collectUnifiedAppTriggerTargets(rows pgx.Rows) ([]UnifiedAppTriggerTarget, error) {
	var targets []UnifiedAppTriggerTarget
	indexByFamily := make(map[uuid.UUID]int)
	for rows.Next() {
		var accountID, familyID, appID uuid.UUID
		var version, attachment string
		var appCreatedAt time.Time
		var trg UnifiedAppTrigger
		var opIDsBytes []byte
		if err := rows.Scan(
			&accountID, &familyID, &appID, &version,
			&attachment, &appCreatedAt,
			&trg.TriggerID, &trg.Kind, &trg.ServiceID, &trg.ServiceVersionID,
			&trg.EventName, &trg.Scope, &trg.HandlerEntryID, &opIDsBytes, &trg.CreatedAt,
		); err != nil {
			return nil, err
		}
		trg.AppID = appID
		trg.AccountID = accountID
		trg.AppFamilyID = familyID
		if len(opIDsBytes) > 0 {
			if err := json.Unmarshal(opIDsBytes, &trg.OperationIDs); err != nil {
				return nil, fmt.Errorf("decode trigger operationIds for %q: %w", trg.TriggerID, err)
			}
		}
		idx, exists := indexByFamily[familyID]
		// Initialize a new family target on first trigger row encountered for that family.
		if !exists {
			idx = len(targets)
			indexByFamily[familyID] = idx
			targets = append(targets, UnifiedAppTriggerTarget{
				AccountID:  accountID,
				FamilyID:   familyID,
				AppID:      appID,
				Version:    version,
				Attachment: attachment,
				CreatedAt:  appCreatedAt,
			})
		}
		targets[idx].Triggers = append(targets[idx].Triggers, trg)
	}
	return targets, rows.Err()
}

// ListUnifiedAppTriggerTargets returns all promoted v2 apps that have materialized event triggers.
func (s *postgresStore) ListUnifiedAppTriggerTargets(ctx context.Context) ([]UnifiedAppTriggerTarget, error) {
	rows, err := s.db.Query(ctx, unifiedAppTriggerTargetQuery+` ORDER BY family.app_family_id, trg.trigger_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectUnifiedAppTriggerTargets(rows)
}

// GetUnifiedAppTriggerTarget loads the promoted v2 app's materialized event triggers for one family.
func (s *postgresStore) GetUnifiedAppTriggerTarget(ctx context.Context, familyID uuid.UUID) (*UnifiedAppTriggerTarget, error) {
	rows, err := s.db.Query(ctx, unifiedAppTriggerTargetQuery+` AND family.app_family_id = $1 ORDER BY trg.trigger_id`, familyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	targets, err := collectUnifiedAppTriggerTargets(rows)
	if err != nil {
		return nil, err
	}
	// Missing rows mean the family has no promoted v2 event triggers.
	if len(targets) == 0 {
		return nil, ErrAppRuntimeNotFound
	}
	return &targets[0], nil
}

// ReserveUnifiedAppTriggerExecution atomically reserves (app_family_id, trigger_id, source_registration_id, event_id)
// and creates the accepted ExecutionResult so redelivery across promotion runs strictly once per trigger
// while two independent triggers for the same event each run once.
func (s *postgresStore) ReserveUnifiedAppTriggerExecution(ctx context.Context, triggerID string, sourceRegistrationID uuid.UUID, record ExecutionResult) (uuid.UUID, bool, error) {
	// Automatic trigger execution requires stable provenance and never impersonates a caller token.
	if strings.TrimSpace(triggerID) == "" || sourceRegistrationID == uuid.Nil || record.SourceWebhookEventID == "" || record.Mode != "live" || record.AppTokenID != uuid.Nil {
		return uuid.Nil, false, ErrExecutionResultInvalid
	}
	return s.reserveUnifiedAppExecutionTx(ctx, record, func(ctx context.Context, tx pgx.Tx) (uuid.UUID, bool, error) {
		var existingID uuid.UUID
		err := tx.QueryRow(ctx, `INSERT INTO fused_unified_app_trigger_deliveries
			(account_id, app_family_id, trigger_id, source_registration_id, event_id, execution_id, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, NOW() + INTERVAL '32 days')
			ON CONFLICT (app_family_id, trigger_id, source_registration_id, event_id) DO NOTHING
			RETURNING execution_id`,
			record.AccountID, record.AppFamilyID, triggerID, sourceRegistrationID, record.SourceWebhookEventID, record.ID,
		).Scan(&existingID)
		// A conflict means this exact trigger already owns execution for this event across all versions.
		if errors.Is(err, pgx.ErrNoRows) {
			err = tx.QueryRow(ctx, `SELECT execution_id FROM fused_unified_app_trigger_deliveries
				WHERE account_id = $1 AND app_family_id = $2 AND trigger_id = $3 AND source_registration_id = $4 AND event_id = $5`,
				record.AccountID, record.AppFamilyID, triggerID, sourceRegistrationID, record.SourceWebhookEventID,
			).Scan(&existingID)
			return existingID, false, err
		}
		if err != nil {
			return uuid.Nil, false, err
		}
		return existingID, true, nil
	})
}

// DeleteExpiredUnifiedAppTriggerDeliveries bounds retention cleanup independently of result bodies.
func (s *postgresStore) DeleteExpiredUnifiedAppTriggerDeliveries(ctx context.Context, before time.Time, limit int) (int64, error) {
	// Keep cleanup batches bounded so background reconciliation never monopolizes database I/O.
	if limit < 1 || limit > 1000 {
		return 0, ErrExecutionResultInvalid
	}
	tag, err := s.db.Exec(ctx, `DELETE FROM fused_unified_app_trigger_deliveries
		WHERE (app_family_id, trigger_id, source_registration_id, event_id) IN (
			SELECT app_family_id, trigger_id, source_registration_id, event_id
			FROM fused_unified_app_trigger_deliveries
			WHERE expires_at < $1
			ORDER BY expires_at
			LIMIT $2
			FOR UPDATE SKIP LOCKED
		)`, before, limit)
	return tag.RowsAffected(), err
}

// ListUnifiedAppTriggerTargets bypasses caches so discovery reflects authoritative trigger rows.
func (s *cachedStore) ListUnifiedAppTriggerTargets(ctx context.Context) ([]UnifiedAppTriggerTarget, error) {
	repository, ok := s.Store.(UnifiedAppTriggerStore)
	// A partial store must not manufacture an empty successful trigger snapshot.
	if !ok {
		return nil, errors.New("unified app trigger store unavailable")
	}
	return repository.ListUnifiedAppTriggerTargets(ctx)
}

// GetUnifiedAppTriggerTarget bypasses caches so per-event routing always checks current promotion.
func (s *cachedStore) GetUnifiedAppTriggerTarget(ctx context.Context, familyID uuid.UUID) (*UnifiedAppTriggerTarget, error) {
	repository, ok := s.Store.(UnifiedAppTriggerStore)
	// Per-event routing requires the same authoritative repository as discovery.
	if !ok {
		return nil, errors.New("unified app trigger store unavailable")
	}
	return repository.GetUnifiedAppTriggerTarget(ctx, familyID)
}

// ReserveUnifiedAppTriggerExecution delegates atomic per-trigger deduplication directly to Postgres.
func (s *cachedStore) ReserveUnifiedAppTriggerExecution(ctx context.Context, triggerID string, sourceRegistrationID uuid.UUID, record ExecutionResult) (uuid.UUID, bool, error) {
	repository, ok := s.Store.(UnifiedAppTriggerStore)
	// A cache cannot establish durable per-trigger ownership of an event.
	if !ok {
		return uuid.Nil, false, errors.New("unified app trigger store unavailable")
	}
	return repository.ReserveUnifiedAppTriggerExecution(ctx, triggerID, sourceRegistrationID, record)
}

// DeleteExpiredUnifiedAppTriggerDeliveries delegates expired fence pruning directly to Postgres.
func (s *cachedStore) DeleteExpiredUnifiedAppTriggerDeliveries(ctx context.Context, before time.Time, limit int) (int64, error) {
	repository, ok := s.Store.(UnifiedAppTriggerStore)
	// Unsupported persistence cannot claim successful trigger fence cleanup.
	if !ok {
		return 0, errors.New("unified app trigger store unavailable")
	}
	return repository.DeleteExpiredUnifiedAppTriggerDeliveries(ctx, before, limit)
}
