package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel"
)

const (
	// DefaultAppRequestTTL is the retention period for terminal and reconciled app request rows.
	DefaultAppRequestTTL = 24 * time.Hour
	// DefaultExecutionReadHandleTTL bounds freshly issued async waiter read handles.
	DefaultExecutionReadHandleTTL = 15 * time.Minute
	// MaxAppRequestResponseBytes caps replayable JSONB payloads stored in fused_app_requests.
	MaxAppRequestResponseBytes = 16 << 20
	// maxExecutionErrorCodeBytes and maxExecutionErrorMessageBytes bound stored diagnostic text.
	maxExecutionErrorCodeBytes    = 128
	maxExecutionErrorMessageBytes = 65536
	// AppRequestReconcileAllowRetry retires an unresolved fence so the next retry reserves a fresh execution.
	AppRequestReconcileAllowRetry = "allow_retry"
	// AppRequestReconcileRecordOutcome persists an operator-confirmed replayable HTTP status and response payload.
	AppRequestReconcileRecordOutcome = "record_outcome"
	// AppRequestReconcileFailClosed pins a deterministic terminal conflict so retries never re-execute or emit 502.
	AppRequestReconcileFailClosed = "fail_closed"
	// AppRequestReconciledAllowRetryCode marks a reconciled row eligible for atomic replacement on retry.
	AppRequestReconciledAllowRetryCode = "reconciled_allow_retry"
)

// boundUTF8Bytes truncates s to at most maxBytes without splitting a multi-byte UTF-8 rune.
func boundUTF8Bytes(s string, maxBytes int) string {
	// Strings already within the byte ceiling need no adjustment.
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	// Step back until end sits on a rune boundary so PostgreSQL never rejects invalid UTF-8.
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

// boundExecutionError truncates diagnostic error code and message on UTF-8 rune boundaries.
func boundExecutionError(code, msg string) (string, string) {
	return boundUTF8Bytes(code, maxExecutionErrorCodeBytes), boundUTF8Bytes(msg, maxExecutionErrorMessageBytes)
}

// optionalPositiveInt converts a positive HTTP status code to a nullable pointer for SQL storage.
func optionalPositiveInt(status int) *int {
	// Zero or negative values indicate no HTTP status was observed and must persist as SQL NULL.
	if status <= 0 {
		return nil
	}
	return &status
}

// ceilTTLSeconds converts a positive duration to whole seconds without truncating sub-second TTLs to 0.
func ceilTTLSeconds(ttl time.Duration) int {
	secs := int(ttl.Seconds())
	// Round positive sub-second durations up to 1s so callers never receive an already-expired TTL.
	if ttl > 0 && secs < 1 {
		return 1
	}
	return secs
}

var (
	// ErrAppRequestNotFound indicates no matching durable request record exists in scope.
	ErrAppRequestNotFound = errors.New("app request not found")
	// ErrAppRequestConflict indicates an invalid transition or duplicate reservation identity.
	ErrAppRequestConflict = errors.New("app request conflict")
	// ErrAppRequestNotUnresolved indicates operator reconciliation requires an unresolved request.
	ErrAppRequestNotUnresolved = errors.New("app request is not unresolved")
	// ErrExecutionReadHandleNotFound indicates a read handle is missing, expired, or bound to another principal.
	ErrExecutionReadHandleNotFound = errors.New("execution read handle not found")
	// ErrAppVersionActiveWork blocks deactivation while active or unresolved durable work references an app version.
	ErrAppVersionActiveWork = errors.New("app version has active or unresolved work")
	// ErrAppRequestResponseTooLarge rejects replay payloads exceeding MaxAppRequestResponseBytes.
	ErrAppRequestResponseTooLarge = errors.New("app request response exceeds maximum size")
)

// AppRequest mirrors one durable row in fused_app_requests.
type AppRequest struct {
	ID                    uuid.UUID       `json:"id"`
	AccountID             uuid.UUID       `json:"accountId"`
	AppFamilyID           uuid.UUID       `json:"appFamilyId"`
	PublicOperation       string          `json:"publicOperation"`
	CallerPrincipalID     uuid.UUID       `json:"callerPrincipalId"`
	IdempotencyKeyHash    string          `json:"-"`
	RequestFingerprint    string          `json:"-"`
	OriginalAppID         uuid.UUID       `json:"originalAppId"`
	OriginalAppVersion    string          `json:"originalAppVersion"`
	OriginalEntryID       string          `json:"originalEntryId"`
	OriginalSchemaDigest  string          `json:"originalSchemaDigest"`
	AuthScopeJSON         json.RawMessage `json:"-"`
	ExecutionKind         string          `json:"executionKind"`
	ExecutionID           *uuid.UUID      `json:"executionId,omitempty"`
	Status                string          `json:"status"`
	ResponseStatus        *int            `json:"responseStatus,omitempty"`
	ResponseBody          json.RawMessage `json:"responseBody,omitempty"`
	ErrorCode             string          `json:"errorCode,omitempty"`
	ErrorMessage          string          `json:"errorMessage,omitempty"`
	ReconciledBySubjectID *uuid.UUID      `json:"reconciledBySubjectId,omitempty"`
	ReconciledAt          *time.Time      `json:"reconciledAt,omitempty"`
	ReconciliationAuditID *uuid.UUID      `json:"reconciliationAuditId,omitempty"`
	ReconciliationNote    *string         `json:"reconciliationNote,omitempty"`
	CreatedAt             time.Time       `json:"createdAt"`
	UpdatedAt             time.Time       `json:"updatedAt"`
	CompletedAt           *time.Time      `json:"completedAt,omitempty"`
	ExpiresAt             *time.Time      `json:"expiresAt,omitempty"`
}

// AppRequestIdentity uniquely scopes idempotent app requests across accounts,
// families, public operations, caller principals, and key digests.
type AppRequestIdentity struct {
	AccountID          uuid.UUID
	AppFamilyID        uuid.UUID
	PublicOperation    string
	CallerPrincipalID  uuid.UUID
	IdempotencyKeyHash string
}

// AppRequestReconcileParams carries operator identity, explicit reconciliation disposition,
// optional synthetic replay outcome, and audit metadata for resolving an unresolved request fence.
type AppRequestReconcileParams struct {
	AccountID      uuid.UUID
	AppFamilyID    uuid.UUID
	RequestID      uuid.UUID
	SubjectID      uuid.UUID
	CredentialID   uuid.UUID
	Note           string
	Disposition    string
	ResponseStatus *int
	ResponseBody   json.RawMessage
	ErrorCode      string
	ErrorMessage   string
	TraceID        string
}

// AppRequestDefaultBucketAuthorizer checks live owner bucket.use authority for an app family's
// effective default bucket on idempotency replay so revoking default-bucket access denies replay.
type AppRequestDefaultBucketAuthorizer interface {
	AuthorizeAppFamilyEffectiveBucket(ctx context.Context, accountID, appFamilyID, bucketID uuid.UUID) (bool, error)
}

// ExecutionReadHandle mirrors one short-lived principal-bound row in fused_execution_read_handles.
type ExecutionReadHandle struct {
	ID                uuid.UUID
	AccountID         uuid.UUID
	AppFamilyID       uuid.UUID
	ExecutionID       uuid.UUID
	CallerPrincipalID uuid.UUID
	HandleHash        string
	CreatedAt         time.Time
	ExpiresAt         time.Time
}

// AppRequestStore exposes durable request admission, waiter read handles, and reconciliation.
type AppRequestStore interface {
	ReserveAppRequest(ctx context.Context, req AppRequest, result *ExecutionResult) (*AppRequest, bool, error)
	GetAppRequestByIdentity(ctx context.Context, id AppRequestIdentity) (*AppRequest, error)
	GetAppRequestByID(ctx context.Context, accountID, appFamilyID, requestID uuid.UUID) (*AppRequest, error)
	MarkAppRequestRunning(ctx context.Context, id uuid.UUID) error
	CompleteAppRequest(ctx context.Context, id uuid.UUID, status string, responseStatus int, responseBody json.RawMessage, errorCode, errorMessage string, ttl time.Duration) error
	MarkAppRequestUnresolved(ctx context.Context, id uuid.UUID, errorCode, errorMessage string) error
	ReconcileAppRequest(ctx context.Context, params AppRequestReconcileParams) (*AppRequest, error)
	IssueExecutionReadHandle(ctx context.Context, accountID, appFamilyID, executionID, principalID uuid.UUID, handleHash string, ttl time.Duration) error
	LookupExecutionReadHandle(ctx context.Context, accountID, appFamilyID, executionID, principalID uuid.UUID, handleHash string) (*ExecutionReadHandle, error)
	DeleteExpiredAppRequests(ctx context.Context, before time.Time, limit int) (int64, error)
	DeleteExpiredExecutionReadHandles(ctx context.Context, before time.Time, limit int) (int64, error)
}

const appRequestColumns = `id, account_id, app_family_id, public_operation, caller_principal_id,
	idempotency_key_hash, request_fingerprint, original_app_id, original_app_version,
	original_entry_id, original_schema_digest, auth_scope_json, execution_kind,
	execution_id, status, response_status, response_body, error_code, error_message,
	reconciled_by_subject_id, reconciled_at, reconciliation_audit_id, reconciliation_note,
	created_at, updated_at, completed_at, expires_at`

// scanAppRequest decodes one fused_app_requests row using the canonical column projection.
func scanAppRequest(row pgx.Row) (*AppRequest, error) {
	var rec AppRequest
	var authScope, respBody []byte
	err := row.Scan(
		&rec.ID, &rec.AccountID, &rec.AppFamilyID, &rec.PublicOperation, &rec.CallerPrincipalID,
		&rec.IdempotencyKeyHash, &rec.RequestFingerprint, &rec.OriginalAppID, &rec.OriginalAppVersion,
		&rec.OriginalEntryID, &rec.OriginalSchemaDigest, &authScope, &rec.ExecutionKind,
		&rec.ExecutionID, &rec.Status, &rec.ResponseStatus, &respBody, &rec.ErrorCode, &rec.ErrorMessage,
		&rec.ReconciledBySubjectID, &rec.ReconciledAt, &rec.ReconciliationAuditID, &rec.ReconciliationNote,
		&rec.CreatedAt, &rec.UpdatedAt, &rec.CompletedAt, &rec.ExpiresAt,
	)
	// Return raw scan errors so callers distinguish pgx.ErrNoRows from outages.
	if err != nil {
		return nil, err
	}
	rec.AuthScopeJSON = authScope
	rec.ResponseBody = respBody
	return &rec, nil
}

// validateNewAppRequest guards required identifiers and SHA-256 hex invariants before SQL.
func validateNewAppRequest(req AppRequest) error {
	for _, id := range []uuid.UUID{req.AccountID, req.AppFamilyID, req.CallerPrincipalID, req.OriginalAppID} {
		// Every durable fence must bind tenant, family, principal, and originating version.
		if id == uuid.Nil {
			return ErrExecutionResultInvalid
		}
	}
	// Reject empty or oversized public operation names before writing indexable request metadata.
	if req.PublicOperation == "" || len(req.PublicOperation) > 512 {
		return ErrExecutionResultInvalid
	}
	// Idempotency key hashes and request fingerprints must be canonical lowercase SHA-256 hex.
	if !validExecutionReadHash(req.IdempotencyKeyHash) || !validExecutionReadHash(req.RequestFingerprint) {
		return ErrExecutionResultInvalid
	}
	// Only supported execution entry kinds may own a durable request fence.
	if req.ExecutionKind != "function" && req.ExecutionKind != "native" {
		return ErrExecutionResultInvalid
	}
	// Auth scope metadata is mandatory so retries can always verify originating routing authority.
	if len(req.AuthScopeJSON) == 0 {
		return ErrExecutionResultInvalid
	}
	return nil
}

// ReserveAppRequest atomically inserts a new request fence (and optional initial
// fused_unified_app_results row for function entries) in one transaction and commits
// before returning so losers hold neither an open transaction nor worker capacity.
func (s *postgresStore) ReserveAppRequest(ctx context.Context, req AppRequest, result *ExecutionResult) (*AppRequest, bool, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.app_request.reserve")
	defer span.End()
	// Reject malformed request identities before acquiring a DB transaction.
	if err := validateNewAppRequest(req); err != nil {
		return nil, false, err
	}
	// Default empty reservation IDs to a fresh UUID so RETURNING always yields a durable primary key.
	if req.ID == uuid.Nil {
		req.ID = uuid.New()
	}
	// Ensure function entries carry a matching initial execution ID when reserving together.
	if result != nil {
		if req.ExecutionID == nil {
			id := result.ID
			req.ExecutionID = &id
		} else if *req.ExecutionID != result.ID {
			// Reject mismatched fence/result links so a request can never point at another execution row.
			return nil, false, ErrExecutionResultInvalid
		}
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Atomically retire any already-expired terminal row or an allow_retry reconciled row
	// for this exact identity before attempting reservation so reuse never waits for background sweeps.
	if _, err := tx.Exec(ctx, `
		DELETE FROM fused_app_requests
		WHERE account_id=$1 AND app_family_id=$2 AND public_operation=$3
		  AND caller_principal_id=$4 AND idempotency_key_hash=$5
		  AND (
			  (expires_at IS NOT NULL AND expires_at <= NOW())
			  OR (status = 'reconciled' AND error_code = $6 AND response_body IS NULL)
		  )`,
		req.AccountID, req.AppFamilyID, req.PublicOperation, req.CallerPrincipalID, req.IdempotencyKeyHash,
		AppRequestReconciledAllowRetryCode,
	); err != nil {
		return nil, false, err
	}

	inserted, err := scanAppRequest(tx.QueryRow(ctx, `
		INSERT INTO fused_app_requests (
			id, account_id, app_family_id, public_operation, caller_principal_id,
			idempotency_key_hash, request_fingerprint, original_app_id, original_app_version,
			original_entry_id, original_schema_digest, auth_scope_json, execution_kind,
			execution_id, status, expires_at
		) VALUES (
			$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12::jsonb,$13,$14,'queued',NULL
		)
		ON CONFLICT (account_id, app_family_id, public_operation, caller_principal_id, idempotency_key_hash) DO NOTHING
		RETURNING `+appRequestColumns,
		req.ID, req.AccountID, req.AppFamilyID, req.PublicOperation, req.CallerPrincipalID,
		req.IdempotencyKeyHash, req.RequestFingerprint, req.OriginalAppID, req.OriginalAppVersion,
		req.OriginalEntryID, req.OriginalSchemaDigest, req.AuthScopeJSON, req.ExecutionKind,
		req.ExecutionID,
	))
	// Conflict means another request already owns the fence; read and close tx immediately.
	if errors.Is(err, pgx.ErrNoRows) {
		existing, readErr := scanAppRequest(tx.QueryRow(ctx, `
			SELECT `+appRequestColumns+` FROM fused_app_requests
			WHERE account_id=$1 AND app_family_id=$2 AND public_operation=$3
			  AND caller_principal_id=$4 AND idempotency_key_hash=$5`,
			req.AccountID, req.AppFamilyID, req.PublicOperation, req.CallerPrincipalID, req.IdempotencyKeyHash,
		))
		// Fail closed on any DB error rather than pretending no request exists.
		if readErr != nil {
			return nil, false, readErr
		}
		return existing, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	// Admit the initial execution result row atomically inside the same transaction for function entries.
	if result != nil {
		writer := &postgresStore{db: workspaceTransaction{Tx: tx}, executionResultRetentionDays: s.executionResultRetentionDays}
		if err := writer.CreateExecutionResult(ctx, *result); err != nil {
			return nil, false, err
		}
	}
	// Commit before caller acquires worker or provider capacity.
	if err := tx.Commit(ctx); err != nil {
		return nil, false, err
	}
	return inserted, true, nil
}

// GetAppRequestByIdentity performs an authoritative lookup by idempotency scope,
// excluding rows whose retention TTL has already elapsed or whose fence was retired for retry.
func (s *postgresStore) GetAppRequestByIdentity(ctx context.Context, id AppRequestIdentity) (*AppRequest, error) {
	// Reject malformed key digests without touching the database.
	if !validExecutionReadHash(id.IdempotencyKeyHash) {
		return nil, ErrAppRequestNotFound
	}
	rec, err := scanAppRequest(s.db.QueryRow(ctx, `
		SELECT `+appRequestColumns+` FROM fused_app_requests
		WHERE account_id=$1 AND app_family_id=$2 AND public_operation=$3
		  AND caller_principal_id=$4 AND idempotency_key_hash=$5
		  AND (expires_at IS NULL OR expires_at > NOW())
		  AND NOT (status = 'reconciled' AND error_code = $6 AND response_body IS NULL)`,
		id.AccountID, id.AppFamilyID, id.PublicOperation, id.CallerPrincipalID, id.IdempotencyKeyHash,
		AppRequestReconciledAllowRetryCode,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrAppRequestNotFound
	}
	return rec, err
}

// GetAppRequestByID loads one durable request row scoped to account and family.
func (s *postgresStore) GetAppRequestByID(ctx context.Context, accountID, appFamilyID, requestID uuid.UUID) (*AppRequest, error) {
	rec, err := scanAppRequest(s.db.QueryRow(ctx, `
		SELECT `+appRequestColumns+` FROM fused_app_requests
		WHERE id=$1 AND account_id=$2 AND app_family_id=$3`,
		requestID, accountID, appFamilyID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrAppRequestNotFound
	}
	return rec, err
}

// MarkAppRequestRunning transitions a queued request fence to running once dispatch begins.
func (s *postgresStore) MarkAppRequestRunning(ctx context.Context, id uuid.UUID) error {
	tag, err := s.db.Exec(ctx, `
		UPDATE fused_app_requests
		SET status='running', updated_at=NOW()
		WHERE id=$1 AND status='queued'`, id)
	if err != nil {
		return err
	}
	// Reject invalid state transitions so terminal or unresolved fences are never restarted.
	if tag.RowsAffected() != 1 {
		return ErrAppRequestConflict
	}
	return nil
}

// CompleteAppRequest persists the terminal validated response or error with an explicit expiry.
func (s *postgresStore) CompleteAppRequest(ctx context.Context, id uuid.UUID, status string, responseStatus int, responseBody json.RawMessage, errorCode, errorMessage string, ttl time.Duration) error {
	// Only known terminal outcomes may acquire a retention TTL.
	if status != "succeeded" && status != "failed" {
		return ErrExecutionResultInvalid
	}
	// Fail closed before writing unbounded JSONB payloads into PostgreSQL.
	if len(responseBody) > MaxAppRequestResponseBytes {
		return ErrAppRequestResponseTooLarge
	}
	// Default missing or non-positive TTLs to the standard retention window.
	if ttl <= 0 {
		ttl = DefaultAppRequestTTL
	}
	errorCode, errorMessage = boundExecutionError(errorCode, errorMessage)
	var bodyArg []byte
	// Store empty payloads as SQL NULL rather than invalid empty JSONB text.
	if len(responseBody) > 0 {
		bodyArg = responseBody
	}
	statusArg := optionalPositiveInt(responseStatus)
	tag, err := s.db.Exec(ctx, `
		UPDATE fused_app_requests
		SET status=$2, response_status=$3, response_body=$4::jsonb,
		    error_code=$5, error_message=$6,
		    completed_at=NOW(), updated_at=NOW(),
		    expires_at=NOW()+make_interval(secs=>$7)
		WHERE id=$1 AND status IN ('queued','running')`,
		id, status, statusArg, bodyArg, errorCode, errorMessage, ceilTTLSeconds(ttl))
	if err != nil {
		return err
	}
	// Reject overwrites of terminal or unresolved fences so outcomes stay immutable.
	if tag.RowsAffected() != 1 {
		return ErrAppRequestConflict
	}
	return nil
}

// MarkAppRequestUnresolved pins an unknown-outcome fence with expires_at=NULL so
// neither retention cleanup nor retries can release it without operator reconciliation.
func (s *postgresStore) MarkAppRequestUnresolved(ctx context.Context, id uuid.UUID, errorCode, errorMessage string) error {
	errorCode, errorMessage = boundExecutionError(errorCode, errorMessage)
	tag, err := s.db.Exec(ctx, `
		UPDATE fused_app_requests
		SET status='unresolved', error_code=$2, error_message=$3,
		    expires_at=NULL, updated_at=NOW()
		WHERE id=$1 AND status IN ('queued','running')`,
		id, errorCode, errorMessage)
	if err != nil {
		return err
	}
	// Reject invalid transitions so already-terminal or reconciled rows cannot regress to unresolved.
	if tag.RowsAffected() != 1 {
		return ErrAppRequestConflict
	}
	return nil
}

// resolveAppRequestReconciliation validates and normalizes operator reconciliation disposition
// and outcome columns before opening a database transaction.
func resolveAppRequestReconciliation(params AppRequestReconcileParams) (disposition string, respStatus *int, respBody []byte, errCode, errMsg string, err error) {
	trimmedBody := bytes.TrimSpace(params.ResponseBody)
	// Reject oversized replay payloads before touching PostgreSQL JSONB columns.
	if len(trimmedBody) > MaxAppRequestResponseBytes {
		return "", nil, nil, "", "", ErrAppRequestResponseTooLarge
	}
	// Require syntactically valid JSON whenever a replay body is supplied.
	if len(trimmedBody) > 0 && !json.Valid(trimmedBody) {
		return "", nil, nil, "", "", ErrExecutionResultInvalid
	}
	disposition = strings.ToLower(strings.TrimSpace(params.Disposition))
	// Infer record_outcome when an explicit status/body is supplied without a disposition label,
	// and default plain note-only reconciliations to allow_retry so retries never crash with 502.
	if disposition == "" {
		if params.ResponseStatus != nil || len(trimmedBody) > 0 {
			disposition = AppRequestReconcileRecordOutcome
		} else {
			disposition = AppRequestReconcileAllowRetry
		}
	}
	switch disposition {
	case AppRequestReconcileAllowRetry:
		// Contradictory synthetic response fields are rejected when releasing a fence for retry.
		if params.ResponseStatus != nil || len(trimmedBody) > 0 {
			return "", nil, nil, "", "", ErrExecutionResultInvalid
		}
		errCode, errMsg = boundExecutionError(AppRequestReconciledAllowRetryCode, "")
		return disposition, nil, nil, errCode, errMsg, nil
	case AppRequestReconcileRecordOutcome:
		status := 0
		// Carry forward caller-provided HTTP status and validate standard HTTP bounds.
		if params.ResponseStatus != nil {
			status = *params.ResponseStatus
			if status < 200 || status > 599 {
				return "", nil, nil, "", "", ErrExecutionResultInvalid
			}
		} else if len(trimmedBody) > 0 {
			// Default body-bearing outcomes to HTTP 200 when status was omitted.
			status = 200
		} else {
			// Recording an outcome requires at least a response body or an explicit HTTP status.
			return "", nil, nil, "", "", ErrExecutionResultInvalid
		}
		// Require a JSON payload on 2xx/3xx recorded outcomes so replay always emits a valid body.
		if status < 400 && len(trimmedBody) == 0 {
			return "", nil, nil, "", "", ErrExecutionResultInvalid
		}
		code := strings.TrimSpace(params.ErrorCode)
		msg := strings.TrimSpace(params.ErrorMessage)
		// Supply deterministic error diagnostics for >=400 recorded outcomes when omitted.
		if status >= 400 && code == "" {
			code = "request_reconciled_failed"
		}
		if status >= 400 && msg == "" {
			msg = strings.TrimSpace(params.Note)
			if msg == "" {
				msg = "request failed per operator reconciliation"
			}
		}
		errCode, errMsg = boundExecutionError(code, msg)
		var bodyOut []byte
		if len(trimmedBody) > 0 {
			bodyOut = append([]byte(nil), trimmedBody...)
		}
		return disposition, optionalPositiveInt(status), bodyOut, errCode, errMsg, nil
	case AppRequestReconcileFailClosed:
		status := 409
		// Permit an explicit 4xx status override when closing a fence permanently.
		if params.ResponseStatus != nil {
			if *params.ResponseStatus < 400 || *params.ResponseStatus > 499 {
				return "", nil, nil, "", "", ErrExecutionResultInvalid
			}
			status = *params.ResponseStatus
		}
		code := strings.TrimSpace(params.ErrorCode)
		if code == "" {
			code = "idempotency_reconciled_closed"
		}
		msg := strings.TrimSpace(params.ErrorMessage)
		if msg == "" {
			msg = "request fence was closed by operator reconciliation"
		}
		errCode, errMsg = boundExecutionError(code, msg)
		var bodyOut []byte
		if len(trimmedBody) > 0 {
			bodyOut = append([]byte(nil), trimmedBody...)
		}
		return disposition, optionalPositiveInt(status), bodyOut, errCode, errMsg, nil
	default:
		return "", nil, nil, "", "", ErrExecutionResultInvalid
	}
}

// ReconcileAppRequest performs audited operator reconciliation on an unresolved request,
// atomically writing a fused_audit_events row and recording the validated disposition
// with expires_at = completed_at + 24h.
func (s *postgresStore) ReconcileAppRequest(ctx context.Context, params AppRequestReconcileParams) (*AppRequest, error) {
	// Require explicit actor identity before modifying a write fence.
	if params.RequestID == uuid.Nil || params.AccountID == uuid.Nil || params.AppFamilyID == uuid.Nil || params.SubjectID == uuid.Nil {
		return nil, ErrExecutionResultInvalid
	}
	disposition, respStatus, respBody, errCode, errMsg, err := resolveAppRequestReconciliation(params)
	// Reject invalid dispositions or malformed synthetic replay outcomes before opening a transaction.
	if err != nil {
		return nil, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	current, err := scanAppRequest(tx.QueryRow(ctx, `
		SELECT `+appRequestColumns+` FROM fused_app_requests
		WHERE id=$1 AND account_id=$2 AND app_family_id=$3
		FOR UPDATE`,
		params.RequestID, params.AccountID, params.AppFamilyID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrAppRequestNotFound
	}
	if err != nil {
		return nil, err
	}
	// Only unresolved requests may transition to reconciled; terminal or active rows stay protected.
	if current.Status != "unresolved" {
		return nil, ErrAppRequestNotUnresolved
	}
	// Pass the generic PermissionAppManage template because appPermissionForAudit expands
	// it by family kind (yielding app.unified_app.manage for Unified App families).
	permission, err := appPermissionForAudit(ctx, tx, params.AppFamilyID, accesscontrol.PermissionAppManage)
	if err != nil {
		return nil, err
	}
	var auditID uuid.UUID
	note := boundUTF8Bytes(params.Note, 2048)
	err = tx.QueryRow(ctx, `
		INSERT INTO fused_audit_events (
			actor_subject_id, actor_credential_id, action, permission,
			resource_type, resource_id, trace_id, outcome, metadata
		) VALUES (
			$1, $2, 'app.request.reconcile', $3,
			'app', $4, $5, 'succeeded',
			jsonb_build_object(
				'request_id', $6::text,
				'previous_status', $7::text,
				'disposition', $8::text,
				'note_present', $9::bool
			)
		)
		RETURNING id`,
		nullableUUID(params.SubjectID), nullableUUID(params.CredentialID), permission,
		params.AppFamilyID, params.TraceID, params.RequestID.String(), current.Status, disposition, note != "",
	).Scan(&auditID)
	// Audit durability is mandatory; abort reconciliation if the audit row fails.
	if err != nil {
		return nil, fmt.Errorf("audit app request reconcile: %w", err)
	}
	updated, err := scanAppRequest(tx.QueryRow(ctx, `
		UPDATE fused_app_requests
		SET status='reconciled',
		    response_status=$5,
		    response_body=$6::jsonb,
		    error_code=$7,
		    error_message=$8,
		    reconciled_by_subject_id=$2,
		    reconciled_at=NOW(),
		    reconciliation_audit_id=$3,
		    reconciliation_note=NULLIF($4,''),
		    completed_at=COALESCE(completed_at, NOW()),
		    expires_at=COALESCE(completed_at, NOW())+INTERVAL '24 hours',
		    updated_at=NOW()
		WHERE id=$1 AND status='unresolved'
		RETURNING `+appRequestColumns,
		params.RequestID, params.SubjectID, auditID, note, respStatus, respBody, errCode, errMsg,
	))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return updated, nil
}

// IssueExecutionReadHandle persists a short-lived handle digest bound to one execution and principal.
func (s *postgresStore) IssueExecutionReadHandle(ctx context.Context, accountID, appFamilyID, executionID, principalID uuid.UUID, handleHash string, ttl time.Duration) error {
	// Require full ownership scope and a canonical SHA-256 handle digest before creating a read grant.
	if accountID == uuid.Nil || appFamilyID == uuid.Nil || executionID == uuid.Nil || principalID == uuid.Nil || !validExecutionReadHash(handleHash) {
		return ErrExecutionResultInvalid
	}
	// Apply the default handle lifetime when callers omit an explicit TTL.
	if ttl <= 0 {
		ttl = DefaultExecutionReadHandleTTL
	}
	_, err := s.db.Exec(ctx, `
		INSERT INTO fused_execution_read_handles (
			account_id, app_family_id, execution_id, caller_principal_id, handle_hash, expires_at
		) VALUES ($1,$2,$3,$4,$5,NOW()+make_interval(secs=>$6))`,
		accountID, appFamilyID, executionID, principalID, handleHash, ceilTTLSeconds(ttl))
	return err
}

// LookupExecutionReadHandle returns a live unexpired handle matching the exact principal and execution.
func (s *postgresStore) LookupExecutionReadHandle(ctx context.Context, accountID, appFamilyID, executionID, principalID uuid.UUID, handleHash string) (*ExecutionReadHandle, error) {
	// Reject malformed handle digests or nil principals before querying so invalid lookups return not-found without touching the database.
	if !validExecutionReadHash(handleHash) || principalID == uuid.Nil {
		return nil, ErrExecutionReadHandleNotFound
	}
	var h ExecutionReadHandle
	err := s.db.QueryRow(ctx, `
		SELECT id, account_id, app_family_id, execution_id, caller_principal_id, handle_hash, created_at, expires_at
		FROM fused_execution_read_handles
		WHERE account_id=$1 AND app_family_id=$2 AND execution_id=$3
		  AND caller_principal_id=$4 AND handle_hash=$5 AND expires_at>NOW()`,
		accountID, appFamilyID, executionID, principalID, handleHash,
	).Scan(&h.ID, &h.AccountID, &h.AppFamilyID, &h.ExecutionID, &h.CallerPrincipalID, &h.HandleHash, &h.CreatedAt, &h.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrExecutionReadHandleNotFound
	}
	return &h, err
}

// DeleteExpiredAppRequests sweeps only terminal/reconciled request rows past their expiry.
func (s *postgresStore) DeleteExpiredAppRequests(ctx context.Context, before time.Time, limit int) (int64, error) {
	// Bound each deletion pass so housekeeping never monopolizes table locks.
	if limit < 1 || limit > 1000 {
		return 0, ErrExecutionResultInvalid
	}
	tag, err := s.db.Exec(ctx, `DELETE FROM fused_app_requests WHERE id IN (
		SELECT id FROM fused_app_requests
		WHERE status IN ('succeeded','failed','reconciled')
		  AND expires_at IS NOT NULL AND expires_at < LEAST($1, NOW())
		ORDER BY expires_at, id LIMIT $2
	)`, before, limit)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// DeleteExpiredExecutionReadHandles removes expired principal-bound read handles in bounded batches.
func (s *postgresStore) DeleteExpiredExecutionReadHandles(ctx context.Context, before time.Time, limit int) (int64, error) {
	// Bound each deletion pass so handle expiry stays predictable under load.
	if limit < 1 || limit > 1000 {
		return 0, ErrExecutionResultInvalid
	}
	tag, err := s.db.Exec(ctx, `DELETE FROM fused_execution_read_handles WHERE id IN (
		SELECT id FROM fused_execution_read_handles
		WHERE expires_at < LEAST($1, NOW())
		ORDER BY expires_at, id LIMIT $2
	)`, before, limit)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// appRequestDelegate resolves the underlying durable AppRequestStore through cachedStore.
func (s *cachedStore) appRequestDelegate() (AppRequestStore, error) {
	repo, ok := s.Store.(AppRequestStore)
	// Fail closed when the wrapped store lacks durable app-request persistence so fencing cannot degrade to a no-op.
	if !ok {
		return nil, errors.New("app request store unavailable")
	}
	return repo, nil
}

// ReserveAppRequest delegates atomic request fencing directly to PostgreSQL.
func (s *cachedStore) ReserveAppRequest(ctx context.Context, req AppRequest, result *ExecutionResult) (*AppRequest, bool, error) {
	repo, err := s.appRequestDelegate()
	if err != nil {
		return nil, false, err
	}
	return repo.ReserveAppRequest(ctx, req, result)
}

// GetAppRequestByIdentity bypasses caches so retries observe authoritative fence state.
func (s *cachedStore) GetAppRequestByIdentity(ctx context.Context, id AppRequestIdentity) (*AppRequest, error) {
	repo, err := s.appRequestDelegate()
	if err != nil {
		return nil, err
	}
	return repo.GetAppRequestByIdentity(ctx, id)
}

// GetAppRequestByID bypasses caches for operator reconciliation reads.
func (s *cachedStore) GetAppRequestByID(ctx context.Context, accountID, appFamilyID, requestID uuid.UUID) (*AppRequest, error) {
	repo, err := s.appRequestDelegate()
	if err != nil {
		return nil, err
	}
	return repo.GetAppRequestByID(ctx, accountID, appFamilyID, requestID)
}

// MarkAppRequestRunning delegates the queued-to-running fence transition to PostgreSQL.
func (s *cachedStore) MarkAppRequestRunning(ctx context.Context, id uuid.UUID) error {
	repo, err := s.appRequestDelegate()
	if err != nil {
		return err
	}
	return repo.MarkAppRequestRunning(ctx, id)
}

// CompleteAppRequest delegates terminal response persistence to PostgreSQL.
func (s *cachedStore) CompleteAppRequest(ctx context.Context, id uuid.UUID, status string, responseStatus int, responseBody json.RawMessage, errorCode, errorMessage string, ttl time.Duration) error {
	repo, err := s.appRequestDelegate()
	if err != nil {
		return err
	}
	return repo.CompleteAppRequest(ctx, id, status, responseStatus, responseBody, errorCode, errorMessage, ttl)
}

// MarkAppRequestUnresolved delegates unresolved fence pinning to PostgreSQL.
func (s *cachedStore) MarkAppRequestUnresolved(ctx context.Context, id uuid.UUID, errorCode, errorMessage string) error {
	repo, err := s.appRequestDelegate()
	if err != nil {
		return err
	}
	return repo.MarkAppRequestUnresolved(ctx, id, errorCode, errorMessage)
}

// ReconcileAppRequest delegates audited reconciliation directly to PostgreSQL.
func (s *cachedStore) ReconcileAppRequest(ctx context.Context, params AppRequestReconcileParams) (*AppRequest, error) {
	repo, err := s.appRequestDelegate()
	if err != nil {
		return nil, err
	}
	return repo.ReconcileAppRequest(ctx, params)
}

// IssueExecutionReadHandle delegates principal-bound handle creation directly to PostgreSQL.
func (s *cachedStore) IssueExecutionReadHandle(ctx context.Context, accountID, appFamilyID, executionID, principalID uuid.UUID, handleHash string, ttl time.Duration) error {
	repo, err := s.appRequestDelegate()
	if err != nil {
		return err
	}
	return repo.IssueExecutionReadHandle(ctx, accountID, appFamilyID, executionID, principalID, handleHash, ttl)
}

// LookupExecutionReadHandle delegates live handle verification directly to PostgreSQL.
func (s *cachedStore) LookupExecutionReadHandle(ctx context.Context, accountID, appFamilyID, executionID, principalID uuid.UUID, handleHash string) (*ExecutionReadHandle, error) {
	repo, err := s.appRequestDelegate()
	if err != nil {
		return nil, err
	}
	return repo.LookupExecutionReadHandle(ctx, accountID, appFamilyID, executionID, principalID, handleHash)
}

// DeleteExpiredAppRequests delegates bounded request expiry cleanup to PostgreSQL.
func (s *cachedStore) DeleteExpiredAppRequests(ctx context.Context, before time.Time, limit int) (int64, error) {
	repo, err := s.appRequestDelegate()
	if err != nil {
		return 0, err
	}
	return repo.DeleteExpiredAppRequests(ctx, before, limit)
}

// DeleteExpiredExecutionReadHandles delegates bounded handle expiry cleanup to PostgreSQL.
func (s *cachedStore) DeleteExpiredExecutionReadHandles(ctx context.Context, before time.Time, limit int) (int64, error) {
	repo, err := s.appRequestDelegate()
	if err != nil {
		return 0, err
	}
	return repo.DeleteExpiredExecutionReadHandles(ctx, before, limit)
}

const appFamilyEffectiveBucketAuthSQL = `
WITH family_bucket AS (
	SELECT family.owner_subject_id, family.owner_team_id, workspace.id AS workspace_id
	FROM fused_app_families family
	JOIN fused_buckets bucket ON bucket.id = $3
	LEFT JOIN fused_workspaces workspace ON workspace.account_id = family.account_id AND workspace.singleton_key = 1
	WHERE family.account_id = $1 AND family.app_family_id = $2 AND family.archived_at IS NULL
), principals(subject_type, subject_id) AS (
	SELECT 'subject'::text, subject.id FROM family_bucket fb JOIN fused_subjects subject ON subject.id = fb.owner_subject_id AND subject.status = 'active'
	UNION
	SELECT 'team'::text, membership.team_id FROM family_bucket fb
	JOIN fused_subjects subject ON subject.id = fb.owner_subject_id AND subject.status = 'active'
	JOIN fused_team_memberships membership ON membership.member_subject_id = subject.id
	JOIN fused_teams team ON team.id = membership.team_id AND team.status = 'active'
	UNION
	SELECT 'team'::text, team.id FROM family_bucket fb JOIN fused_teams team ON team.id = fb.owner_team_id AND team.status = 'active'
	UNION
	SELECT 'workspace'::text, fb.workspace_id FROM family_bucket fb WHERE fb.workspace_id IS NOT NULL AND (
		EXISTS (SELECT 1 FROM fused_subjects subject WHERE subject.id = fb.owner_subject_id AND subject.status = 'active') OR
		EXISTS (SELECT 1 FROM fused_teams team WHERE team.id = fb.owner_team_id AND team.status = 'active')
	)
)
SELECT EXISTS (
	SELECT 1 FROM family_bucket fb
	WHERE fb.workspace_id IS NULL
	   OR EXISTS (
		   SELECT 1 FROM principals principal
		   JOIN fused_role_bindings binding ON binding.subject_type = principal.subject_type AND binding.subject_id = principal.subject_id
		   JOIN fused_roles role ON role.id = binding.role_id AND role.scope_type = binding.resource_type
		   JOIN fused_role_permissions permission ON permission.role_id = role.id AND permission.permission = 'bucket.use'
		   WHERE (binding.resource_type = 'bucket' AND binding.resource_id = $3)
		      OR (binding.resource_type = 'workspace' AND binding.resource_id = fb.workspace_id)
	   )
)`

// AuthorizeAppFamilyEffectiveBucket verifies that the app family's active owner currently holds
// live bucket.use permission on bucketID (and that both family and bucket remain active).
func (s *postgresStore) AuthorizeAppFamilyEffectiveBucket(ctx context.Context, accountID, appFamilyID, bucketID uuid.UUID) (bool, error) {
	// Reject nil UUIDs immediately without issuing a database query.
	if accountID == uuid.Nil || appFamilyID == uuid.Nil || bucketID == uuid.Nil {
		return false, nil
	}
	var allowed bool
	err := s.db.QueryRow(ctx, appFamilyEffectiveBucketAuthSQL, accountID, appFamilyID, bucketID).Scan(&allowed)
	return allowed, err
}

// AuthorizeAppFamilyEffectiveBucket delegates uncached live owner bucket.use checks directly to PostgreSQL.
func (s *cachedStore) AuthorizeAppFamilyEffectiveBucket(ctx context.Context, accountID, appFamilyID, bucketID uuid.UUID) (bool, error) {
	repo, ok := s.Store.(AppRequestDefaultBucketAuthorizer)
	// Fail closed when wrapped storage cannot verify live default-bucket authority.
	if !ok {
		return false, errors.New("app family effective bucket authorization unavailable")
	}
	return repo.AuthorizeAppFamilyEffectiveBucket(ctx, accountID, appFamilyID, bucketID)
}

var _ AppRequestStore = (*postgresStore)(nil)
var _ AppRequestStore = (*cachedStore)(nil)
var _ AppRequestDefaultBucketAuthorizer = (*postgresStore)(nil)
var _ AppRequestDefaultBucketAuthorizer = (*cachedStore)(nil)
