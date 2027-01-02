package store

import (
	"bytes"
	"context"
	"crypto/subtle"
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
	// ExecutionRequestStatusQueued indicates an async execution has been durably reserved and awaits dispatch.
	ExecutionRequestStatusQueued = "queued"
	// ExecutionRequestStatusRunning indicates an execution is actively running on an Engine replica.
	ExecutionRequestStatusRunning = "running"
	// ExecutionRequestStatusCompleted indicates an execution finished successfully with terminal output.
	ExecutionRequestStatusCompleted = "completed"
	// ExecutionRequestStatusFailed indicates an execution terminated with a classified error outcome.
	ExecutionRequestStatusFailed = "failed"
	// ExecutionRequestStatusIndeterminate indicates an execution was interrupted post-dispatch so side effects are unknown.
	ExecutionRequestStatusIndeterminate = "indeterminate"
	// ExecutionRequestStatusActionRequired indicates end-user action (such as OAuth connect/reconnect) is required before retrying.
	ExecutionRequestStatusActionRequired = "action_required"

	// ExecutionRequestKindService marks a single-step native service operation receipt.
	ExecutionRequestKindService = "service"
	// ExecutionRequestKindApp marks a Capability App execution receipt.
	ExecutionRequestKindApp = "app"

	defaultExecutionRequestTTL          = 24 * time.Hour
	defaultExecutionRequestCleanupLimit = 500
	maxExecutionRequestCleanupLimit     = 5000
	maxExecutionRequestReserveAttempts  = 3
)

var (
	// ErrExecutionRequestNotFound indicates no live authorized execution receipt matches the requested identity.
	ErrExecutionRequestNotFound = errors.New("execution request not found")
	// ErrExecutionRequestInvalid indicates an execution request record violated schema or lifecycle invariants.
	ErrExecutionRequestInvalid = errors.New("execution request is invalid")
	// ErrExecutionIdempotencyConflict indicates an Idempotency-Key was reused with a different canonical request hash.
	ErrExecutionIdempotencyConflict = errors.New("idempotency key reused with a different request")
	// ErrExecutionInProgress indicates a matching keyed execution is still queued or running on this or another replica.
	ErrExecutionInProgress = errors.New("execution with this idempotency key is already in progress")
	// ErrExecutionIndeterminate indicates a matching keyed execution reached an indeterminate fence and must not auto-retry.
	ErrExecutionIndeterminate = errors.New("execution with this idempotency key is indeterminate")
)

// ExecutionRequestStore exposes durable cross-replica execution receipts and trigger delivery
// deduplication directly against PostgreSQL without caching.
type ExecutionRequestStore interface {
	ExecutionRequests() ExecutionRequestRepository
}

// ExecutionRequestRepository owns atomic cross-replica Idempotency-Key reservations, terminal receipt
// storage, principal/scope/read-handle authorization reads, expiry cleanup, and trigger delivery fences.
type ExecutionRequestRepository interface {
	ReserveOrReplay(ctx context.Context, req ExecutionRequestRecord) (*ExecutionRequestRecord, bool, error)
	// RecordCompleted persists one already-settled execution log row (for unkeyed sync native reads and MCP tool calls)
	// without entering the idempotency reservation path.
	RecordCompleted(ctx context.Context, req ExecutionRequestRecord) error
	MarkRunning(ctx context.Context, executionID uuid.UUID) error
	Complete(ctx context.Context, executionID uuid.UUID, terminal ExecutionRequestTerminalState) (*ExecutionRequestRecord, error)
	Delete(ctx context.Context, executionID uuid.UUID) error
	ReleaseIdempotency(ctx context.Context, executionID uuid.UUID) error
	GetForPrincipal(ctx context.Context, executionID, principalID uuid.UUID, scopeFingerprint, readHandleHash string) (*ExecutionRequestRecord, error)
	GetByIDForPrincipal(ctx context.Context, executionID, principalID uuid.UUID, readHandleHash string) (*ExecutionRequestRecord, error)
	Snapshot(ctx context.Context, executionID uuid.UUID) (*ExecutionRequestRecord, error)
	CleanupExpired(ctx context.Context, limit int) (int64, error)
	ReserveTriggerDelivery(ctx context.Context, triggerID uuid.UUID, deliveryKey string, executionID uuid.UUID) (bool, error)
	ListActiveScheduleTriggers(ctx context.Context) ([]Trigger, error)
}

// ExecutionRequestRecord is the durable PostgreSQL projection for one execution receipt and idempotency fence.
// Plaintext read handles and raw Idempotency-Key values are never persisted; only SHA-256 digests are stored.
type ExecutionRequestRecord struct {
	ExecutionID        uuid.UUID
	PrincipalID        uuid.UUID
	TokenID            uuid.UUID
	ParentTokenID      *uuid.UUID
	GrantID            *uuid.UUID
	Transport          string
	ScopeFingerprint   string
	Operation          string
	OperationKind      string
	OperationVersion   string
	ServiceID          *uuid.UUID
	ServiceSlug        string
	IdempotencyKeyHash *string
	RequestHash        string
	CanonicalInput     []byte
	RequestSelector    []byte
	RequestPagination  []byte
	ReadHandleHash     string
	Status             string
	StatusCode         int
	OutputJSON         []byte
	ActionRequired     []byte
	BucketID           *uuid.UUID
	AuthConnectionID   *uuid.UUID
	ErrorCode          string
	ErrorMessage       string
	ErrorRetryable     bool
	Attempt            int
	ProviderLatencyMs  *int
	CreatedAt          time.Time
	UpdatedAt          time.Time
	CompletedAt        *time.Time
	ExpiresAt          time.Time
}

// ExecutionRequestTerminalState captures the immutable terminal outcome committed on Complete.
type ExecutionRequestTerminalState struct {
	Status           string
	StatusCode       int
	OutputJSON       []byte
	ActionRequired   []byte
	BucketID         *uuid.UUID
	AuthConnectionID *uuid.UUID
	ErrorCode         string
	ErrorMessage      string
	ErrorRetryable    bool
	ProviderLatencyMs *int
	CompletedAt       time.Time
}

var _ ExecutionRequestStore = (*postgresStore)(nil)

type postgresExecutionRequests struct {
	db storeDatabase
}

// ExecutionRequests exposes the live PostgreSQL execution-request repository directly without caching.
func (s *postgresStore) ExecutionRequests() ExecutionRequestRepository {
	return &postgresExecutionRequests{db: s.db}
}

const executionRequestSelectColumns = `
	execution_id, principal_id, token_id, parent_token_id, grant_id, transport,
	scope_fingerprint, operation, operation_kind, operation_version,
	service_id, service_slug, idempotency_key_hash, request_hash,
	canonical_input, request_selector, request_pagination, read_handle_hash,
	status, status_code, output_json, action_required, bucket_id, auth_connection_id,
	error_code, error_message, error_retryable, attempt, provider_latency_ms,
	created_at, updated_at, completed_at, expires_at`

// ReserveOrReplay atomically reserves a new execution request or resolves an existing idempotency key
// across replicas, enforcing request_hash equality, active in-progress conflicts, indeterminate fences,
// and expired terminal replacement without ever evicting active or indeterminate rows.
func (r *postgresExecutionRequests) ReserveOrReplay(ctx context.Context, req ExecutionRequestRecord) (*ExecutionRequestRecord, bool, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.execution_request.reserve_or_replay")
	defer span.End()

	normalized, err := prepareExecutionRequestForReserve(req)
	// Reject malformed records before touching PostgreSQL so constraints cannot mask caller bugs.
	if err != nil {
		span.SetAttributes(attribute.String("outcome", "invalid"))
		return nil, false, err
	}

	// Unkeyed reservations (e.g. async or capability calls without Idempotency-Key) insert directly without contention.
	if normalized.IdempotencyKeyHash == nil {
		stored, insertErr := r.insertExecutionRequestDirect(ctx, normalized)
		// Map any unexpected constraint error cleanly.
		if insertErr != nil {
			span.SetAttributes(attribute.String("outcome", "failed"))
			return nil, false, mapExecutionRequestPGError(insertErr)
		}
		span.SetAttributes(attribute.String("outcome", "reserved"))
		return stored, false, nil
	}

	// Retry up to maxExecutionRequestReserveAttempts if a concurrent pre-dispatch delete or boundary expiry races our read.
	for attempt := 0; attempt < maxExecutionRequestReserveAttempts; attempt++ {
		stored, replayed, retry, txErr := r.reserveOrReplayKeyedOnce(ctx, normalized)
		// Retry cleanly when a conflicting row disappeared or expired between conflict detection and lookup.
		if retry {
			continue
		}
		// Surface conflict sentinels and infrastructure errors without masking.
		if txErr != nil {
			span.SetAttributes(attribute.String("outcome", executionRequestErrorOutcome(txErr)))
			return nil, false, txErr
		}
		// Record whether this caller won reservation or replayed a committed terminal receipt.
		if replayed {
			span.SetAttributes(attribute.String("outcome", "replayed"))
		} else {
			span.SetAttributes(attribute.String("outcome", "reserved"))
		}
		return stored, replayed, nil
	}

	span.SetAttributes(attribute.String("outcome", "in_progress"))
	return nil, false, ErrExecutionInProgress
}

// reserveOrReplayKeyedOnce executes one transactional delete-expired + insert-or-inspect cycle for a keyed request.
func (r *postgresExecutionRequests) reserveOrReplayKeyedOnce(
	ctx context.Context,
	req ExecutionRequestRecord,
) (record *ExecutionRequestRecord, replayed bool, retry bool, err error) {
	tx, err := r.db.Begin(ctx)
	// Expiry eviction and atomic reservation must commit together in one PostgreSQL transaction.
	if err != nil {
		return nil, false, false, fmt.Errorf("begin reserve execution request transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	idemHash := *req.IdempotencyKeyHash
	// Reclaim ONLY expired completed/failed rows for this scoped key; never evict queued, running, or indeterminate fences.
	if _, err := tx.Exec(ctx, `
		DELETE FROM fused_execution_requests
		WHERE principal_id = $1
		  AND scope_fingerprint = $2
		  AND operation = $3
		  AND idempotency_key_hash = $4
		  AND status IN ('completed', 'failed')
		  AND expires_at <= NOW()
	`, req.PrincipalID, req.ScopeFingerprint, req.Operation, idemHash); err != nil {
		return nil, false, false, fmt.Errorf("evict expired execution request: %w", err)
	}

	// Attempt atomic reservation under the partial unique idempotency index.
	row := tx.QueryRow(ctx, `
		INSERT INTO fused_execution_requests (
			execution_id, principal_id, token_id, parent_token_id, grant_id, transport,
			scope_fingerprint, operation, operation_kind, operation_version,
			service_id, service_slug, idempotency_key_hash, request_hash,
			canonical_input, request_selector, request_pagination, read_handle_hash,
			status, status_code, attempt, expires_at
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9, $10,
			$11, $12, $13, $14,
			$15, $16, $17, $18,
			$19, $20, $21, $22
		)
		ON CONFLICT (principal_id, scope_fingerprint, operation, idempotency_key_hash)
		WHERE idempotency_key_hash IS NOT NULL
		DO NOTHING
		RETURNING `+executionRequestSelectColumns,
		req.ExecutionID, req.PrincipalID, req.TokenID, nullableUUIDPtr(req.ParentTokenID), nullableUUIDPtr(req.GrantID), req.Transport,
		req.ScopeFingerprint, req.Operation, req.OperationKind, req.OperationVersion,
		nullableUUIDPtr(req.ServiceID), req.ServiceSlug, idemHash, req.RequestHash,
		req.CanonicalInput, nullableJSONBytes(req.RequestSelector), nullableJSONBytes(req.RequestPagination), req.ReadHandleHash,
		req.Status, req.StatusCode, req.Attempt, req.ExpiresAt,
	)

	inserted, scanErr := scanExecutionRequest(row)
	// Winner commits and returns replayed=false immediately.
	if scanErr == nil {
		// Commit only after the reservation row is materialized cleanly.
		if commitErr := tx.Commit(ctx); commitErr != nil {
			return nil, false, false, fmt.Errorf("commit reserve execution request: %w", commitErr)
		}
		return inserted, false, false, nil
	}
	// Propagate non-conflict SQL failures immediately.
	if !errors.Is(scanErr, pgx.ErrNoRows) {
		return nil, false, false, mapExecutionRequestPGError(scanErr)
	}

	// Conflict occurred: inspect the winning row alongside database NOW() under READ COMMITTED.
	existing, dbNow, lookupErr := selectConflictingExecutionRequestTx(ctx, tx, req.PrincipalID, req.ScopeFingerprint, req.Operation, idemHash)
	// If the winner deleted or released its pre-dispatch reservation concurrently, retry reservation cleanly.
	if errors.Is(lookupErr, pgx.ErrNoRows) {
		return nil, false, true, nil
	}
	// Propagate unexpected read failures directly.
	if lookupErr != nil {
		return nil, false, false, fmt.Errorf("inspect conflicting execution request: %w", lookupErr)
	}

	// If a terminal completed/failed row crossed its expiry right between DELETE and SELECT, retry once to replace it.
	if isExpirableExecutionRequestStatus(existing.Status) && !existing.ExpiresAt.After(dbNow) {
		return nil, false, true, nil
	}

	// Reject payload, operation-version, selector, or pagination mismatches fail-closed with 409 conflict.
	if subtle.ConstantTimeCompare([]byte(existing.RequestHash), []byte(req.RequestHash)) != 1 {
		return nil, false, false, ErrExecutionIdempotencyConflict
	}

	// Classify the matching existing record strictly by its durable lifecycle state.
	switch existing.Status {
	case ExecutionRequestStatusQueued, ExecutionRequestStatusRunning:
		return nil, false, false, ErrExecutionInProgress
	case ExecutionRequestStatusIndeterminate:
		return nil, false, false, ErrExecutionIndeterminate
	case ExecutionRequestStatusCompleted, ExecutionRequestStatusFailed:
		return existing, true, false, nil
	default:
		// Fail closed on any unexpected stored status.
		return nil, false, false, ErrExecutionRequestInvalid
	}
}

// insertExecutionRequestDirect persists a non-idempotency-keyed execution request row directly.
func (r *postgresExecutionRequests) insertExecutionRequestDirect(ctx context.Context, req ExecutionRequestRecord) (*ExecutionRequestRecord, error) {
	row := r.db.QueryRow(ctx, `
		INSERT INTO fused_execution_requests (
			execution_id, principal_id, token_id, parent_token_id, grant_id, transport,
			scope_fingerprint, operation, operation_kind, operation_version,
			service_id, service_slug, idempotency_key_hash, request_hash,
			canonical_input, request_selector, request_pagination, read_handle_hash,
			status, status_code, attempt, expires_at
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9, $10,
			$11, $12, NULL, $13,
			$14, $15, $16, $17,
			$18, $19, $20, $21
		)
		RETURNING `+executionRequestSelectColumns,
		req.ExecutionID, req.PrincipalID, req.TokenID, nullableUUIDPtr(req.ParentTokenID), nullableUUIDPtr(req.GrantID), req.Transport,
		req.ScopeFingerprint, req.Operation, req.OperationKind, req.OperationVersion,
		nullableUUIDPtr(req.ServiceID), req.ServiceSlug, req.RequestHash,
		req.CanonicalInput, nullableJSONBytes(req.RequestSelector), nullableJSONBytes(req.RequestPagination), req.ReadHandleHash,
		req.Status, req.StatusCode, req.Attempt, req.ExpiresAt,
	)
	return scanExecutionRequest(row)
}

// RecordCompleted inserts an already-settled execution log record (used by unkeyed sync native reads and MCP calls)
// without taking an idempotency reservation or overwriting an existing execution_id.
func (r *postgresExecutionRequests) RecordCompleted(ctx context.Context, req ExecutionRequestRecord) error {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.execution_request.record_completed")
	defer span.End()

	normalized, err := prepareExecutionRequestForCompleted(req)
	// Reject malformed records before touching PostgreSQL so constraints cannot mask caller bugs.
	if err != nil {
		span.SetAttributes(attribute.String("outcome", "invalid"))
		return err
	}
	_, execErr := r.db.Exec(ctx, `
		INSERT INTO fused_execution_requests (
			execution_id, principal_id, token_id, parent_token_id, grant_id, transport,
			scope_fingerprint, operation, operation_kind, operation_version,
			service_id, service_slug, idempotency_key_hash, request_hash,
			canonical_input, request_selector, request_pagination, read_handle_hash,
			status, status_code, output_json, action_required, bucket_id, auth_connection_id,
			error_code, error_message, error_retryable, attempt, provider_latency_ms,
			created_at, updated_at, completed_at, expires_at
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9, $10,
			$11, $12, NULL, $13,
			$14, $15, $16, $17,
			$18, $19, $20, $21, $22, $23,
			$24, $25, $26, $27, $28,
			$29, $30, $31, $32
		)
		ON CONFLICT (execution_id) DO NOTHING
	`,
		normalized.ExecutionID, normalized.PrincipalID, normalized.TokenID, nullableUUIDPtr(normalized.ParentTokenID), nullableUUIDPtr(normalized.GrantID), normalized.Transport,
		normalized.ScopeFingerprint, normalized.Operation, normalized.OperationKind, normalized.OperationVersion,
		nullableUUIDPtr(normalized.ServiceID), normalized.ServiceSlug, normalized.RequestHash,
		normalized.CanonicalInput, nullableJSONBytes(normalized.RequestSelector), nullableJSONBytes(normalized.RequestPagination), normalized.ReadHandleHash,
		normalized.Status, normalized.StatusCode, nullableBytes(normalized.OutputJSON), nullableJSONBytes(normalized.ActionRequired), nullableUUIDPtr(normalized.BucketID), nullableUUIDPtr(normalized.AuthConnectionID),
		nullableString(normalized.ErrorCode), nullableString(normalized.ErrorMessage), normalized.ErrorRetryable, normalized.Attempt, normalized.ProviderLatencyMs,
		normalized.CreatedAt, normalized.UpdatedAt, normalized.CompletedAt, normalized.ExpiresAt,
	)
	// Surface PostgreSQL write errors cleanly without masking transient failures.
	if execErr != nil {
		span.SetAttributes(attribute.String("outcome", "failed"))
		return mapExecutionRequestPGError(execErr)
	}
	span.SetAttributes(attribute.String("outcome", "recorded"))
	return nil
}

// MarkRunning promotes a queued async execution request into the active running state without altering terminal rows.
func (r *postgresExecutionRequests) MarkRunning(ctx context.Context, executionID uuid.UUID) error {
	// Reject nil IDs immediately without issuing a wasted database write.
	if executionID == uuid.Nil {
		return ErrExecutionRequestNotFound
	}
	_, err := r.db.Exec(ctx, `
		UPDATE fused_execution_requests
		SET status = 'running', updated_at = NOW()
		WHERE execution_id = $1
		  AND status = 'queued'
	`, executionID)
	// Surface storage failures directly to callers for diagnostics.
	if err != nil {
		return fmt.Errorf("mark execution request running: %w", err)
	}
	return nil
}

// Complete atomically transitions a queued or running execution request into its permanent terminal
// outcome (completed, failed, or indeterminate), preventing any overwrite of an already-settled row.
func (r *postgresExecutionRequests) Complete(
	ctx context.Context,
	executionID uuid.UUID,
	terminal ExecutionRequestTerminalState,
) (*ExecutionRequestRecord, error) {
	// Require a valid execution ID and terminal lifecycle status before updating PostgreSQL.
	if executionID == uuid.Nil || !isTerminalExecutionRequestStatus(terminal.Status) {
		return nil, ErrExecutionRequestInvalid
	}
	completedAt := terminal.CompletedAt.UTC()
	// Default zero completion timestamps to current UTC wall clock.
	if completedAt.IsZero() {
		completedAt = time.Now().UTC()
	}
	statusCode := terminal.StatusCode
	// Default omitted terminal status codes to 200 on success or 502 on failure/indeterminate.
	if statusCode <= 0 {
		if terminal.Status == ExecutionRequestStatusCompleted {
			statusCode = 200
		} else {
			statusCode = 502
		}
	}

	row := r.db.QueryRow(ctx, `
		UPDATE fused_execution_requests
		SET status = $2,
		    status_code = $3,
		    output_json = $4,
		    action_required = $5,
		    bucket_id = $6,
		    auth_connection_id = $7,
		    error_code = $8,
		    error_message = $9,
		    error_retryable = $10,
		    provider_latency_ms = $11,
		    completed_at = $12,
		    updated_at = NOW()
		WHERE execution_id = $1
		  AND status IN ('queued', 'running')
		RETURNING `+executionRequestSelectColumns,
		executionID,
		terminal.Status,
		statusCode,
		nullableBytes(terminal.OutputJSON),
		nullableJSONBytes(terminal.ActionRequired),
		nullableUUIDPtr(terminal.BucketID),
		nullableUUIDPtr(terminal.AuthConnectionID),
		nullableString(terminal.ErrorCode),
		nullableString(terminal.ErrorMessage),
		terminal.ErrorRetryable,
		terminal.ProviderLatencyMs,
		completedAt,
	)
	updated, err := scanExecutionRequest(row)
	// Missing or already-terminal rows report ErrExecutionRequestNotFound rather than overwriting settled receipts.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrExecutionRequestNotFound
	}
	// Surface unexpected database write failures directly.
	if err != nil {
		return nil, fmt.Errorf("complete execution request: %w", err)
	}
	return updated, nil
}

// Delete removes a pre-dispatch reservation strictly while it is still queued or running,
// guaranteeing completed, failed, and indeterminate fences can never be accidentally deleted.
func (r *postgresExecutionRequests) Delete(ctx context.Context, executionID uuid.UUID) error {
	// Ignore nil UUID deletions cleanly.
	if executionID == uuid.Nil {
		return nil
	}
	_, err := r.db.Exec(ctx, `
		DELETE FROM fused_execution_requests
		WHERE execution_id = $1
		  AND status IN ('queued', 'running')
	`, executionID)
	// Propagate database failures directly.
	if err != nil {
		return fmt.Errorf("delete pre-dispatch execution request: %w", err)
	}
	return nil
}

// ReleaseIdempotency detaches idempotency_key_hash on a pre-dispatch async failure while keeping
// the row intact for receipt inspection, strictly guarded to queued/running rows so settled fences stay locked.
func (r *postgresExecutionRequests) ReleaseIdempotency(ctx context.Context, executionID uuid.UUID) error {
	// Ignore nil UUID calls cleanly.
	if executionID == uuid.Nil {
		return nil
	}
	_, err := r.db.Exec(ctx, `
		UPDATE fused_execution_requests
		SET idempotency_key_hash = NULL,
		    updated_at = NOW()
		WHERE execution_id = $1
		  AND status IN ('queued', 'running')
	`, executionID)
	// Surface storage failures directly.
	if err != nil {
		return fmt.Errorf("release execution request idempotency key: %w", err)
	}
	return nil
}

// GetForPrincipal loads one unexpired execution receipt strictly matching executionID, principalID,
// constant-time scopeFingerprint, and constant-time readHandleHash.
func (r *postgresExecutionRequests) GetForPrincipal(
	ctx context.Context,
	executionID, principalID uuid.UUID,
	scopeFingerprint, readHandleHash string,
) (*ExecutionRequestRecord, error) {
	// Require every ownership and cryptographic verifier parameter fail-closed before querying PostgreSQL.
	if executionID == uuid.Nil || principalID == uuid.Nil || strings.TrimSpace(scopeFingerprint) == "" || strings.TrimSpace(readHandleHash) == "" {
		return nil, ErrExecutionRequestNotFound
	}
	rec, err := r.GetByIDForPrincipal(ctx, executionID, principalID, readHandleHash)
	// Collapse absent, expired, or handle-mismatched records uniformly to ErrExecutionRequestNotFound.
	if err != nil {
		return nil, err
	}
	// Verify bucket and fixed-binding scope fingerprint in constant time to prevent cross-user/cross-bucket reads.
	if subtle.ConstantTimeCompare([]byte(rec.ScopeFingerprint), []byte(scopeFingerprint)) != 1 {
		return nil, ErrExecutionRequestNotFound
	}
	return rec, nil
}

// GetByIDForPrincipal loads one unexpired execution receipt matching executionID, principalID,
// and constant-time readHandleHash so callers can recompute and verify scopeFingerprint from operation metadata.
func (r *postgresExecutionRequests) GetByIDForPrincipal(
	ctx context.Context,
	executionID, principalID uuid.UUID,
	readHandleHash string,
) (*ExecutionRequestRecord, error) {
	// Reject nil IDs or blank read-handle digests fail-closed without querying PostgreSQL.
	if executionID == uuid.Nil || principalID == uuid.Nil || strings.TrimSpace(readHandleHash) == "" {
		return nil, ErrExecutionRequestNotFound
	}
	row := r.db.QueryRow(ctx, `
		SELECT `+executionRequestSelectColumns+`
		FROM fused_execution_requests
		WHERE execution_id = $1
		  AND principal_id = $2
		  AND expires_at > NOW()
	`, executionID, principalID)
	rec, err := scanExecutionRequest(row)
	// Absent, foreign-principal, or expired receipts all return uniform ErrExecutionRequestNotFound.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrExecutionRequestNotFound
	}
	// Propagate unexpected database read errors directly.
	if err != nil {
		return nil, fmt.Errorf("get execution request for principal: %w", err)
	}
	// Require constant-time SHA-256 read-handle verification before returning the receipt.
	if rec.ReadHandleHash == "" || subtle.ConstantTimeCompare([]byte(rec.ReadHandleHash), []byte(readHandleHash)) != 1 {
		return nil, ErrExecutionRequestNotFound
	}
	return rec, nil
}

// Snapshot loads one execution receipt by executionID for internal post-wait async response projection.
func (r *postgresExecutionRequests) Snapshot(ctx context.Context, executionID uuid.UUID) (*ExecutionRequestRecord, error) {
	// Reject nil execution IDs immediately.
	if executionID == uuid.Nil {
		return nil, ErrExecutionRequestNotFound
	}
	row := r.db.QueryRow(ctx, `
		SELECT `+executionRequestSelectColumns+`
		FROM fused_execution_requests
		WHERE execution_id = $1
	`, executionID)
	rec, err := scanExecutionRequest(row)
	// Missing receipts map cleanly to ErrExecutionRequestNotFound.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrExecutionRequestNotFound
	}
	// Surface unexpected snapshot query errors directly.
	if err != nil {
		return nil, fmt.Errorf("snapshot execution request: %w", err)
	}
	return rec, nil
}

// CleanupExpired deletes a bounded batch of expired terminal completed/failed rows while
// strictly preserving all active (queued/running) and indeterminate side-effect fences.
func (r *postgresExecutionRequests) CleanupExpired(ctx context.Context, limit int) (int64, error) {
	// Clamp cleanup batch size to a safe positive window to protect database latency.
	if limit <= 0 {
		limit = defaultExecutionRequestCleanupLimit
	}
	// Cap oversized operator batch limits to keep delete locks bounded.
	if limit > maxExecutionRequestCleanupLimit {
		limit = maxExecutionRequestCleanupLimit
	}
	tag, err := r.db.Exec(ctx, `
		WITH doomed AS (
			SELECT execution_id
			FROM fused_execution_requests
			WHERE status IN ('completed', 'failed')
			  AND expires_at <= NOW()
			ORDER BY expires_at ASC
			LIMIT $1
		)
		DELETE FROM fused_execution_requests
		WHERE execution_id IN (SELECT execution_id FROM doomed)
	`, limit)
	// Propagate database cleanup errors directly.
	if err != nil {
		return 0, fmt.Errorf("cleanup expired execution requests: %w", err)
	}
	return tag.RowsAffected(), nil
}

// ReserveTriggerDelivery atomically claims (triggerID, deliveryKey) inside fused_trigger_deliveries
// so multiple Engine replicas dispatch each webhook delivery or cron occurrence strictly at most once.
func (r *postgresExecutionRequests) ReserveTriggerDelivery(
	ctx context.Context,
	triggerID uuid.UUID,
	deliveryKey string,
	executionID uuid.UUID,
) (bool, error) {
	trimmedKey := strings.TrimSpace(deliveryKey)
	// Reject nil identifiers or blank delivery keys fail-closed before touching PostgreSQL.
	if triggerID == uuid.Nil || trimmedKey == "" || executionID == uuid.Nil {
		return false, ErrExecutionRequestInvalid
	}
	tag, err := r.db.Exec(ctx, `
		INSERT INTO fused_trigger_deliveries (trigger_id, delivery_key, execution_id)
		VALUES ($1, $2, $3)
		ON CONFLICT (trigger_id, delivery_key) DO NOTHING
	`, triggerID, trimmedKey, executionID)
	// Translate missing trigger FK violations cleanly into ErrTriggerNotFound.
	if err != nil {
		var pgErr *pgconn.PgError
		// Foreign-key violation indicates the referenced trigger was deleted concurrently.
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			return false, ErrTriggerNotFound
		}
		return false, fmt.Errorf("reserve trigger delivery: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// ListActiveScheduleTriggers returns enabled schedule triggers whose bound execution token grants
// the "runtime" transport and remains unrevoked and unexpired alongside its parent token if substitute.
func (r *postgresExecutionRequests) ListActiveScheduleTriggers(ctx context.Context) ([]Trigger, error) {
	rows, err := r.db.Query(ctx, `
		SELECT t.id, t.name, t.kind, t.bucket_webhook_id, t.event_name, t.cron_expr,
		       t.encrypted_input, t.app_slug, t.entry_name, t.execution_token_id,
		       t.enabled, t.created_at, t.updated_at
		FROM fused_triggers t
		JOIN fused_execution_tokens tok ON tok.id = t.execution_token_id
		LEFT JOIN fused_execution_tokens parent ON tok.parent_token_id = parent.id
		WHERE t.kind = 'schedule'
		  AND t.enabled = true
		  AND 'runtime' = ANY(tok.allowed_transports)
		  AND tok.revoked_at IS NULL
		  AND (tok.expires_at IS NULL OR tok.expires_at > NOW())
		  AND (tok.parent_token_id IS NULL OR (
		      parent.id IS NOT NULL
		      AND parent.revoked_at IS NULL
		      AND (parent.expires_at IS NULL OR parent.expires_at > NOW())
		  ))
		ORDER BY t.created_at ASC, t.id ASC
		LIMIT $1
	`, triggerMaxListLimit)
	// Propagate query failures directly rather than hiding due scheduled triggers.
	if err != nil {
		return nil, fmt.Errorf("list active schedule triggers: %w", err)
	}
	defer rows.Close()
	triggers := make([]Trigger, 0)
	for rows.Next() {
		item, scanErr := scanTrigger(rows)
		// Abort on any corrupt trigger row instead of returning a partial schedule scan.
		if scanErr != nil {
			return nil, scanErr
		}
		triggers = append(triggers, *item)
	}
	return triggers, rows.Err()
}

// selectConflictingExecutionRequestTx reads the row occupying the partial idempotency unique index
// together with PostgreSQL NOW() so expiry boundary decisions never depend on Engine clock skew.
func selectConflictingExecutionRequestTx(
	ctx context.Context,
	tx pgx.Tx,
	principalID uuid.UUID,
	scopeFingerprint, operation, idempotencyKeyHash string,
) (*ExecutionRequestRecord, time.Time, error) {
	row := tx.QueryRow(ctx, `
		SELECT `+executionRequestSelectColumns+`, NOW()
		FROM fused_execution_requests
		WHERE principal_id = $1
		  AND scope_fingerprint = $2
		  AND operation = $3
		  AND idempotency_key_hash = $4
	`, principalID, scopeFingerprint, operation, idempotencyKeyHash)
	return scanExecutionRequestWithNow(row)
}

// prepareExecutionRequestForReserve validates required fields and applies safe defaults before SQL insertion.
func prepareExecutionRequestForReserve(req ExecutionRequestRecord) (ExecutionRequestRecord, error) {
	// Allocate a durable execution UUID if the caller omitted one.
	if req.ExecutionID == uuid.Nil {
		req.ExecutionID = uuid.New()
	}
	// Require concrete principal and token ownership identities.
	if req.PrincipalID == uuid.Nil || req.TokenID == uuid.Nil {
		return ExecutionRequestRecord{}, fmt.Errorf("%w: principal_id and token_id are required", ErrExecutionRequestInvalid)
	}
	req.ScopeFingerprint = strings.TrimSpace(req.ScopeFingerprint)
	req.Operation = strings.TrimSpace(req.Operation)
	req.RequestHash = strings.TrimSpace(req.RequestHash)
	req.ReadHandleHash = strings.TrimSpace(req.ReadHandleHash)
	// Require non-blank operation names and exact 64-lowercase-hex SHA-256 digests mirroring schema CHECKs.
	if req.Operation == "" || !isLowerHex64(req.ScopeFingerprint) || !isLowerHex64(req.RequestHash) || !isLowerHex64(req.ReadHandleHash) {
		return ExecutionRequestRecord{}, fmt.Errorf("%w: operation and 64-hex SHA-256 scope_fingerprint, request_hash, and read_handle_hash are required", ErrExecutionRequestInvalid)
	}
	// Enforce the exact schema CHECK values for operation_kind.
	if req.OperationKind != ExecutionRequestKindService && req.OperationKind != ExecutionRequestKindApp {
		return ExecutionRequestRecord{}, fmt.Errorf("%w: operation_kind must be 'service' or 'app'", ErrExecutionRequestInvalid)
	}
	// Default blank transport labels to runtime so every log row records its ingress path.
	req.Transport = normalizeExecutionRequestTransport(req.Transport)
	// Default empty initial reservation status to running.
	if req.Status == "" {
		req.Status = ExecutionRequestStatusRunning
	}
	// Reject terminal statuses on initial reservation so settled states are only written by Complete.
	if req.Status != ExecutionRequestStatusQueued && req.Status != ExecutionRequestStatusRunning {
		return ExecutionRequestRecord{}, fmt.Errorf("%w: initial status must be 'queued' or 'running'", ErrExecutionRequestInvalid)
	}
	// Normalize optional idempotency hash pointer so blank strings become SQL NULL and non-empty values are 64-hex SHA-256.
	if req.IdempotencyKeyHash != nil {
		trimmed := strings.TrimSpace(*req.IdempotencyKeyHash)
		// Empty hashes must never enter the partial unique index.
		if trimmed == "" {
			req.IdempotencyKeyHash = nil
		} else if !isLowerHex64(trimmed) {
			// Reject plaintext or malformed idempotency digests before reaching PostgreSQL CHECK constraints.
			return ExecutionRequestRecord{}, fmt.Errorf("%w: idempotency_key_hash must be 64 lowercase hex characters", ErrExecutionRequestInvalid)
		} else {
			req.IdempotencyKeyHash = &trimmed
		}
	}
	// Default empty canonical input bytes to the canonical empty JSON object.
	if len(req.CanonicalInput) == 0 {
		req.CanonicalInput = []byte("{}")
	}
	// Enforce positive attempt counters matching the schema CHECK constraint.
	if req.Attempt < 1 {
		req.Attempt = 1
	}
	// Default omitted initial status_code to HTTP 200.
	if req.StatusCode <= 0 {
		req.StatusCode = 200
	}
	// Apply the default 24-hour receipt retention window when callers omit ExpiresAt.
	if req.ExpiresAt.IsZero() {
		req.ExpiresAt = time.Now().UTC().Add(defaultExecutionRequestTTL)
	} else {
		req.ExpiresAt = req.ExpiresAt.UTC()
	}
	return req, nil
}

// prepareExecutionRequestForCompleted validates and normalizes a settled execution log record before insertion.
func prepareExecutionRequestForCompleted(req ExecutionRequestRecord) (ExecutionRequestRecord, error) {
	// Allocate a durable execution UUID if the caller omitted one.
	if req.ExecutionID == uuid.Nil {
		req.ExecutionID = uuid.New()
	}
	// Require concrete principal and token ownership identities.
	if req.PrincipalID == uuid.Nil || req.TokenID == uuid.Nil {
		return ExecutionRequestRecord{}, fmt.Errorf("%w: principal_id and token_id are required", ErrExecutionRequestInvalid)
	}
	req.Transport = normalizeExecutionRequestTransport(req.Transport)
	req.ScopeFingerprint = strings.TrimSpace(req.ScopeFingerprint)
	req.Operation = strings.TrimSpace(req.Operation)
	req.RequestHash = strings.TrimSpace(req.RequestHash)
	req.ReadHandleHash = strings.TrimSpace(req.ReadHandleHash)
	// Require non-blank operation names and exact 64-lowercase-hex SHA-256 digests mirroring schema CHECKs.
	if req.Operation == "" || !isLowerHex64(req.ScopeFingerprint) || !isLowerHex64(req.RequestHash) || !isLowerHex64(req.ReadHandleHash) {
		return ExecutionRequestRecord{}, fmt.Errorf("%w: operation and 64-hex SHA-256 scope_fingerprint, request_hash, and read_handle_hash are required", ErrExecutionRequestInvalid)
	}
	// Enforce the exact schema CHECK values for operation_kind.
	if req.OperationKind != ExecutionRequestKindService && req.OperationKind != ExecutionRequestKindApp {
		return ExecutionRequestRecord{}, fmt.Errorf("%w: operation_kind must be 'service' or 'app'", ErrExecutionRequestInvalid)
	}
	// Require a settled terminal status on direct completed-log writes.
	if !isTerminalExecutionRequestStatus(req.Status) {
		return ExecutionRequestRecord{}, fmt.Errorf("%w: completed execution record must carry a terminal status", ErrExecutionRequestInvalid)
	}
	// Default empty canonical input bytes to the canonical empty JSON object.
	if len(req.CanonicalInput) == 0 {
		req.CanonicalInput = []byte("{}")
	}
	// Enforce positive attempt counters matching the schema CHECK constraint.
	if req.Attempt < 1 {
		req.Attempt = 1
	}
	// Default omitted terminal status codes to 200 on success or 502 on failure/indeterminate.
	if req.StatusCode <= 0 {
		if req.Status == ExecutionRequestStatusCompleted {
			req.StatusCode = 200
		} else {
			req.StatusCode = 502
		}
	}
	now := time.Now().UTC()
	// Default zero creation timestamps to current UTC wall clock.
	if req.CreatedAt.IsZero() {
		req.CreatedAt = now
	} else {
		req.CreatedAt = req.CreatedAt.UTC()
	}
	// Default zero update timestamps to current UTC wall clock.
	if req.UpdatedAt.IsZero() {
		req.UpdatedAt = now
	} else {
		req.UpdatedAt = req.UpdatedAt.UTC()
	}
	// Populate completion timestamp when callers omit one on a terminal log row.
	if req.CompletedAt == nil || req.CompletedAt.IsZero() {
		completedAt := now
		req.CompletedAt = &completedAt
	} else {
		completedAt := req.CompletedAt.UTC()
		req.CompletedAt = &completedAt
	}
	// Apply the default 24-hour retention window when callers omit ExpiresAt.
	if req.ExpiresAt.IsZero() {
		req.ExpiresAt = now.Add(defaultExecutionRequestTTL)
	} else {
		req.ExpiresAt = req.ExpiresAt.UTC()
	}
	return req, nil
}

// normalizeExecutionRequestTransport canonicalizes the ingress transport label with a safe runtime default.
func normalizeExecutionRequestTransport(transport string) string {
	trimmed := strings.ToLower(strings.TrimSpace(transport))
	// Preserve known ingress transport names and fall back to runtime when omitted.
	if trimmed == "" {
		return "runtime"
	}
	return trimmed
}

// isLowerHex64 reports whether s is an exact 64-character lowercase SHA-256 hexadecimal digest.
func isLowerHex64(s string) bool {
	// Reject digests shorter or longer than 32 bytes hex-encoded.
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		// Reject uppercase hex, whitespace, or non-hex bytes matching PostgreSQL's ^[0-9a-f]{64}$ CHECK.
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// isTerminalExecutionRequestStatus reports whether status is one of the permanent terminal states.
func isTerminalExecutionRequestStatus(status string) bool {
	// Completed, failed, indeterminate, and action_required represent settled terminal execution states.
	switch status {
	case ExecutionRequestStatusCompleted, ExecutionRequestStatusFailed, ExecutionRequestStatusIndeterminate, ExecutionRequestStatusActionRequired:
		return true
	default:
		return false
	}
}

// isExpirableExecutionRequestStatus reports whether status is safe to evict after expires_at passes.
func isExpirableExecutionRequestStatus(status string) bool {
	// Active queued/running work and indeterminate fences must never be auto-evicted on expiry.
	return status == ExecutionRequestStatusCompleted || status == ExecutionRequestStatusFailed || status == ExecutionRequestStatusActionRequired
}

// executionRequestErrorOutcome maps reservation errors to bounded secret-free OTEL span attribute values.
func executionRequestErrorOutcome(err error) string {
	// Emit stable low-cardinality outcome labels for tracing without exposing payloads or keys.
	switch {
	case errors.Is(err, ErrExecutionIdempotencyConflict):
		return "idempotency_conflict"
	case errors.Is(err, ErrExecutionInProgress):
		return "in_progress"
	case errors.Is(err, ErrExecutionIndeterminate):
		return "indeterminate"
	case errors.Is(err, ErrExecutionRequestInvalid):
		return "invalid"
	default:
		return "failed"
	}
}

// scanExecutionRequest decodes one fused_execution_requests row into an ExecutionRequestRecord.
func scanExecutionRequest(scanner rowScanner) (*ExecutionRequestRecord, error) {
	var rec ExecutionRequestRecord
	var errorCode, errorMessage *string
	err := scanner.Scan(
		&rec.ExecutionID, &rec.PrincipalID, &rec.TokenID, &rec.ParentTokenID, &rec.GrantID, &rec.Transport,
		&rec.ScopeFingerprint, &rec.Operation, &rec.OperationKind, &rec.OperationVersion,
		&rec.ServiceID, &rec.ServiceSlug, &rec.IdempotencyKeyHash, &rec.RequestHash,
		&rec.CanonicalInput, &rec.RequestSelector, &rec.RequestPagination, &rec.ReadHandleHash,
		&rec.Status, &rec.StatusCode, &rec.OutputJSON, &rec.ActionRequired, &rec.BucketID, &rec.AuthConnectionID,
		&errorCode, &errorMessage, &rec.ErrorRetryable, &rec.Attempt, &rec.ProviderLatencyMs,
		&rec.CreatedAt, &rec.UpdatedAt, &rec.CompletedAt, &rec.ExpiresAt,
	)
	// Propagate pgx.ErrNoRows and scan errors directly to callers.
	if err != nil {
		return nil, err
	}
	// Unpack nullable error code cleanly when present.
	if errorCode != nil {
		rec.ErrorCode = *errorCode
	}
	// Unpack nullable error message cleanly when present.
	if errorMessage != nil {
		rec.ErrorMessage = *errorMessage
	}
	return &rec, nil
}

// scanExecutionRequestWithNow decodes one fused_execution_requests row plus PostgreSQL NOW().
func scanExecutionRequestWithNow(scanner rowScanner) (*ExecutionRequestRecord, time.Time, error) {
	var rec ExecutionRequestRecord
	var errorCode, errorMessage *string
	var dbNow time.Time
	err := scanner.Scan(
		&rec.ExecutionID, &rec.PrincipalID, &rec.TokenID, &rec.ParentTokenID, &rec.GrantID, &rec.Transport,
		&rec.ScopeFingerprint, &rec.Operation, &rec.OperationKind, &rec.OperationVersion,
		&rec.ServiceID, &rec.ServiceSlug, &rec.IdempotencyKeyHash, &rec.RequestHash,
		&rec.CanonicalInput, &rec.RequestSelector, &rec.RequestPagination, &rec.ReadHandleHash,
		&rec.Status, &rec.StatusCode, &rec.OutputJSON, &rec.ActionRequired, &rec.BucketID, &rec.AuthConnectionID,
		&errorCode, &errorMessage, &rec.ErrorRetryable, &rec.Attempt, &rec.ProviderLatencyMs,
		&rec.CreatedAt, &rec.UpdatedAt, &rec.CompletedAt, &rec.ExpiresAt,
		&dbNow,
	)
	// Propagate pgx.ErrNoRows and scan errors directly.
	if err != nil {
		return nil, time.Time{}, err
	}
	// Unpack nullable error code cleanly when present.
	if errorCode != nil {
		rec.ErrorCode = *errorCode
	}
	// Unpack nullable error message cleanly when present.
	if errorMessage != nil {
		rec.ErrorMessage = *errorMessage
	}
	return &rec, dbNow, nil
}

// mapExecutionRequestPGError translates PostgreSQL integrity errors into domain execution-request sentinels.
func mapExecutionRequestPGError(err error) error {
	var pgErr *pgconn.PgError
	// Pass non-PostgreSQL transport failures through unchanged.
	if !errors.As(err, &pgErr) {
		return err
	}
	// Translate check and unique constraint violations into stable domain errors.
	switch pgErr.Code {
	case "23514":
		return ErrExecutionRequestInvalid
	case "23505":
		return ErrExecutionInProgress
	default:
		return err
	}
}

// nullableJSONBytes converts empty or literal JSON null slices into SQL NULL for optional JSONB columns.
func nullableJSONBytes(raw []byte) any {
	trimmed := bytes.TrimSpace(raw)
	// Store SQL NULL when no selector or pagination payload was supplied.
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	return trimmed
}

// nullableBytes converts empty byte slices into SQL NULL for optional bytea columns.
func nullableBytes(raw []byte) any {
	// Store SQL NULL when no terminal output bytes exist.
	if len(raw) == 0 {
		return nil
	}
	return raw
}

// nullableString converts blank strings into SQL NULL for optional text columns.
func nullableString(s string) any {
	// Store SQL NULL when no error code or message was produced.
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}
