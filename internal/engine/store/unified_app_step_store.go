package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var (
	// ErrUnifiedAppStepNotFound indicates no checkpoint exists for the given run/entry/ordinal.
	ErrUnifiedAppStepNotFound = errors.New("unified app step not found")
	// ErrUnifiedAppStepTransition indicates an invalid step state change (e.g. overwriting unresolved or succeeded).
	ErrUnifiedAppStepTransition = errors.New("unified app step transition is invalid")
	// ErrUnifiedAppStepKeyRequired indicates encrypted step response bytes were read without a master key.
	ErrUnifiedAppStepKeyRequired = errors.New("master key is required to decrypt unified app step response")
)

// UnifiedAppStep mirrors one durable outbound call checkpoint in fused_unified_app_steps.
// Keyed by (app_id, run_id, entry_id, call_ordinal) with caller_principal_id so explicit
// token rotation survives step replay while app_token_id remains audit-only.
type UnifiedAppStep struct {
	AppID                  uuid.UUID
	RunID                  uuid.UUID
	EntryID                string
	CallOrdinal            int
	AccountID              uuid.UUID
	CallerPrincipalID      uuid.UUID
	AppTokenID             *uuid.UUID
	ServiceID              uuid.UUID
	ServiceVersionID       uuid.UUID
	EndpointID             uuid.UUID
	RequestFingerprint     string
	ProviderIdempotencyKey *string
	Status                 string
	Attempt                int
	ResponseStatus         *int
	MediaFamily            string
	Response               json.RawMessage
	ErrorCode              string
	ErrorMessage           string
	CreatedAt              time.Time
	CompletedAt            *time.Time
}

// UnifiedAppStepStore persists encrypted per-step outbound call checkpoints for recovery.
type UnifiedAppStepStore interface {
	ReserveUnifiedAppStep(ctx context.Context, step UnifiedAppStep, masterKey []byte) (*UnifiedAppStep, bool, error)
	GetUnifiedAppStep(ctx context.Context, appID, runID uuid.UUID, entryID string, callOrdinal int, masterKey []byte) (*UnifiedAppStep, error)
	CompleteUnifiedAppStep(ctx context.Context, appID, runID uuid.UUID, entryID string, callOrdinal int, status string, responseStatus int, mediaFamily string, response json.RawMessage, errorCode, errorMessage string, masterKey []byte) error
	MarkUnifiedAppStepUnresolved(ctx context.Context, appID, runID uuid.UUID, entryID string, callOrdinal int, errorCode, errorMessage string) error
	ListUnifiedAppSteps(ctx context.Context, appID, runID uuid.UUID, entryID string) ([]UnifiedAppStep, error)
}

const unifiedAppStepColumns = `app_id, run_id, entry_id, call_ordinal, account_id,
	caller_principal_id, app_token_id, service_id, service_version_id, endpoint_id,
	request_fingerprint, provider_idempotency_key, status, attempt, response_status,
	media_family, encrypted_dek, encrypted_response, error_code, error_message,
	created_at, completed_at`

// scanUnifiedAppStep decodes a step row and decrypts encrypted_response when
// ciphertext is present. Callers that only need metadata (ListUnifiedAppSteps)
// pass requireDecrypt=false with a nil masterKey; Get/Reserve pass requireDecrypt=true
// so ciphertext can never be silently dropped when masterKey is missing.
func scanUnifiedAppStep(row pgx.Row, masterKey []byte, requireDecrypt bool) (*UnifiedAppStep, error) {
	var step UnifiedAppStep
	var wrappedDEK, encryptedResp []byte
	err := row.Scan(
		&step.AppID, &step.RunID, &step.EntryID, &step.CallOrdinal, &step.AccountID,
		&step.CallerPrincipalID, &step.AppTokenID, &step.ServiceID, &step.ServiceVersionID, &step.EndpointID,
		&step.RequestFingerprint, &step.ProviderIdempotencyKey, &step.Status, &step.Attempt, &step.ResponseStatus,
		&step.MediaFamily, &wrappedDEK, &encryptedResp, &step.ErrorCode, &step.ErrorMessage,
		&step.CreatedAt, &step.CompletedAt,
	)
	if err != nil {
		return nil, err
	}
	// Decrypt payload when ciphertext exists; fail closed on missing key for replay callers.
	if len(wrappedDEK) > 0 && len(encryptedResp) > 0 {
		if len(masterKey) == 0 {
			if requireDecrypt {
				return nil, ErrUnifiedAppStepKeyRequired
			}
			// Metadata-only callers (ListUnifiedAppSteps) intentionally omit masterKey and payload.
			return &step, nil
		}
		plain, decErr := openReplayEvidence(string(wrappedDEK), string(encryptedResp), masterKey)
		if decErr != nil {
			return nil, decErr
		}
		step.Response = plain
	}
	return &step, nil
}

// validateNewUnifiedAppStep enforces required identifiers and canonical fingerprint format.
func validateNewUnifiedAppStep(step UnifiedAppStep) error {
	for _, id := range []uuid.UUID{step.AppID, step.RunID, step.AccountID, step.CallerPrincipalID, step.ServiceID, step.ServiceVersionID, step.EndpointID} {
		// Every checkpoint row must pin full app, run, caller, and physical endpoint ownership.
		if id == uuid.Nil {
			return ErrExecutionResultInvalid
		}
	}
	// Negative ordinals, empty entry IDs, or non-SHA-256 fingerprints cannot key deterministic replay.
	if step.EntryID == "" || step.CallOrdinal < 0 || !validExecutionReadHash(step.RequestFingerprint) {
		return ErrExecutionResultInvalid
	}
	return nil
}

// ReserveUnifiedAppStep atomically reserves (app_id, run_id, entry_id, call_ordinal).
// Existing pending, succeeded, failed, or unresolved rows are returned untouched so
// lease expiry never auto-releases an unresolved write step.
func (s *postgresStore) ReserveUnifiedAppStep(ctx context.Context, step UnifiedAppStep, masterKey []byte) (*UnifiedAppStep, bool, error) {
	// Validate identity and fingerprint invariants before touching persistent checkpoint state.
	if err := validateNewUnifiedAppStep(step); err != nil {
		return nil, false, err
	}
	attempt := step.Attempt
	// Attempt numbering is 1-based for new reservations.
	if attempt < 1 {
		attempt = 1
	}
	inserted, err := scanUnifiedAppStep(s.db.QueryRow(ctx, `
		INSERT INTO fused_unified_app_steps (
			app_id, run_id, entry_id, call_ordinal, account_id,
			caller_principal_id, app_token_id, service_id, service_version_id, endpoint_id,
			request_fingerprint, provider_idempotency_key, status, attempt
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,'pending',$13)
		ON CONFLICT (app_id, run_id, entry_id, call_ordinal) DO NOTHING
		RETURNING `+unifiedAppStepColumns,
		step.AppID, step.RunID, step.EntryID, step.CallOrdinal, step.AccountID,
		step.CallerPrincipalID, step.AppTokenID, step.ServiceID, step.ServiceVersionID, step.EndpointID,
		step.RequestFingerprint, step.ProviderIdempotencyKey, attempt,
	), masterKey, true)
	// On conflict, return the authoritative existing step (never overwriting unresolved/terminal state).
	if errors.Is(err, pgx.ErrNoRows) {
		existing, readErr := s.GetUnifiedAppStep(ctx, step.AppID, step.RunID, step.EntryID, step.CallOrdinal, masterKey)
		if readErr != nil {
			return nil, false, readErr
		}
		return existing, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return inserted, true, nil
}

// GetUnifiedAppStep reads and decrypts one checkpoint row by its exact primary key.
func (s *postgresStore) GetUnifiedAppStep(ctx context.Context, appID, runID uuid.UUID, entryID string, callOrdinal int, masterKey []byte) (*UnifiedAppStep, error) {
	step, err := scanUnifiedAppStep(s.db.QueryRow(ctx, `
		SELECT `+unifiedAppStepColumns+` FROM fused_unified_app_steps
		WHERE app_id=$1 AND run_id=$2 AND entry_id=$3 AND call_ordinal=$4`,
		appID, runID, entryID, callOrdinal,
	), masterKey, true)
	// Normalize absence to ErrUnifiedAppStepNotFound so callers can distinguish missing checkpoints.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrUnifiedAppStepNotFound
	}
	return step, err
}

// CompleteUnifiedAppStep seals an encrypted response payload and transitions a pending
// step to succeeded or failed. Unresolved and already-terminal rows remain immutable.
func (s *postgresStore) CompleteUnifiedAppStep(ctx context.Context, appID, runID uuid.UUID, entryID string, callOrdinal int, status string, responseStatus int, mediaFamily string, response json.RawMessage, errorCode, errorMessage string, masterKey []byte) error {
	// Only definite terminal outcomes may complete a pending checkpoint.
	if status != "succeeded" && status != "failed" {
		return ErrExecutionResultInvalid
	}
	var wrappedDEK, encryptedResp []byte
	// Encrypt non-empty provider payloads using the Engine's existing DEK envelope helper.
	if len(response) > 0 {
		wrapped, cipher, err := sealReplayEvidence(response, masterKey)
		if err != nil {
			return err
		}
		wrappedDEK = []byte(wrapped)
		encryptedResp = []byte(cipher)
	}
	statusArg := optionalPositiveInt(responseStatus)
	errorCode, errorMessage = boundExecutionError(errorCode, errorMessage)
	tag, err := s.db.Exec(ctx, `
		UPDATE fused_unified_app_steps
		SET status=$5, response_status=$6, media_family=$7,
		    encrypted_dek=$8, encrypted_response=$9,
		    error_code=$10, error_message=$11,
		    completed_at=NOW()
		WHERE app_id=$1 AND run_id=$2 AND entry_id=$3 AND call_ordinal=$4
		  AND status='pending'`,
		appID, runID, entryID, callOrdinal,
		status, statusArg, mediaFamily,
		wrappedDEK, encryptedResp,
		errorCode, errorMessage,
	)
	if err != nil {
		return err
	}
	// Reject overwrites of unresolved or already-completed checkpoints.
	if tag.RowsAffected() != 1 {
		return ErrUnifiedAppStepTransition
	}
	return nil
}

// MarkUnifiedAppStepUnresolved pins a pending step whose provider outcome is unknown.
// Lease expiry and automatic cleanup never release an unresolved step.
func (s *postgresStore) MarkUnifiedAppStepUnresolved(ctx context.Context, appID, runID uuid.UUID, entryID string, callOrdinal int, errorCode, errorMessage string) error {
	errorCode, errorMessage = boundExecutionError(errorCode, errorMessage)
	tag, err := s.db.Exec(ctx, `
		UPDATE fused_unified_app_steps
		SET status='unresolved', error_code=$5, error_message=$6
		WHERE app_id=$1 AND run_id=$2 AND entry_id=$3 AND call_ordinal=$4
		  AND status='pending'`,
		appID, runID, entryID, callOrdinal, errorCode, errorMessage,
	)
	if err != nil {
		return err
	}
	// Reject transitions off already-completed or already-unresolved rows to keep step state monotonic.
	if tag.RowsAffected() != 1 {
		return ErrUnifiedAppStepTransition
	}
	return nil
}

// ListUnifiedAppSteps returns step metadata ordered by call_ordinal without decrypting payloads.
func (s *postgresStore) ListUnifiedAppSteps(ctx context.Context, appID, runID uuid.UUID, entryID string) ([]UnifiedAppStep, error) {
	rows, err := s.db.Query(ctx, `
		SELECT `+unifiedAppStepColumns+` FROM fused_unified_app_steps
		WHERE app_id=$1 AND run_id=$2 AND entry_id=$3
		ORDER BY call_ordinal ASC`,
		appID, runID, entryID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	steps := make([]UnifiedAppStep, 0)
	for rows.Next() {
		// Pass requireDecrypt=false because metadata listings intentionally omit response payloads.
		step, err := scanUnifiedAppStep(rows, nil, false)
		if err != nil {
			return nil, err
		}
		steps = append(steps, *step)
	}
	return steps, rows.Err()
}

// unifiedAppStepDelegate resolves the underlying durable UnifiedAppStepStore through cachedStore.
func (s *cachedStore) unifiedAppStepDelegate() (UnifiedAppStepStore, error) {
	repo, ok := s.Store.(UnifiedAppStepStore)
	// Fail closed when the wrapped store lacks durable step persistence so recovery records cannot be silently dropped.
	if !ok {
		return nil, errors.New("unified app step store unavailable")
	}
	return repo, nil
}

// ReserveUnifiedAppStep delegates atomic step reservation directly to PostgreSQL.
func (s *cachedStore) ReserveUnifiedAppStep(ctx context.Context, step UnifiedAppStep, masterKey []byte) (*UnifiedAppStep, bool, error) {
	repo, err := s.unifiedAppStepDelegate()
	if err != nil {
		return nil, false, err
	}
	return repo.ReserveUnifiedAppStep(ctx, step, masterKey)
}

// GetUnifiedAppStep delegates step lookup and decryption directly to PostgreSQL.
func (s *cachedStore) GetUnifiedAppStep(ctx context.Context, appID, runID uuid.UUID, entryID string, callOrdinal int, masterKey []byte) (*UnifiedAppStep, error) {
	repo, err := s.unifiedAppStepDelegate()
	if err != nil {
		return nil, err
	}
	return repo.GetUnifiedAppStep(ctx, appID, runID, entryID, callOrdinal, masterKey)
}

// CompleteUnifiedAppStep delegates encrypted step completion directly to PostgreSQL.
func (s *cachedStore) CompleteUnifiedAppStep(ctx context.Context, appID, runID uuid.UUID, entryID string, callOrdinal int, status string, responseStatus int, mediaFamily string, response json.RawMessage, errorCode, errorMessage string, masterKey []byte) error {
	repo, err := s.unifiedAppStepDelegate()
	if err != nil {
		return err
	}
	return repo.CompleteUnifiedAppStep(ctx, appID, runID, entryID, callOrdinal, status, responseStatus, mediaFamily, response, errorCode, errorMessage, masterKey)
}

// MarkUnifiedAppStepUnresolved delegates unresolved step pinning directly to PostgreSQL.
func (s *cachedStore) MarkUnifiedAppStepUnresolved(ctx context.Context, appID, runID uuid.UUID, entryID string, callOrdinal int, errorCode, errorMessage string) error {
	repo, err := s.unifiedAppStepDelegate()
	if err != nil {
		return err
	}
	return repo.MarkUnifiedAppStepUnresolved(ctx, appID, runID, entryID, callOrdinal, errorCode, errorMessage)
}

// ListUnifiedAppSteps delegates ordered step listing directly to PostgreSQL.
func (s *cachedStore) ListUnifiedAppSteps(ctx context.Context, appID, runID uuid.UUID, entryID string) ([]UnifiedAppStep, error) {
	repo, err := s.unifiedAppStepDelegate()
	if err != nil {
		return nil, err
	}
	return repo.ListUnifiedAppSteps(ctx, appID, runID, entryID)
}

var _ UnifiedAppStepStore = (*postgresStore)(nil)
var _ UnifiedAppStepStore = (*cachedStore)(nil)
