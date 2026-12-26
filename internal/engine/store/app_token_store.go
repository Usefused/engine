package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type appTokenBindingPayload struct {
	ServiceSlug string     `json:"service_slug"`
	AuthName    string     `json:"auth_name"`
	EndUserRef  string     `json:"end_user_ref"`
	ResourceID  *uuid.UUID `json:"resource_id"`
}

// CreateAppToken writes the revocable credential and retained lifecycle row in
// one transaction. A failed binding resolution therefore cannot leave either
// a usable token or misleading audit history behind.
func (s *postgresStore) CreateAppToken(ctx context.Context, issue AppTokenIssue) (*AppTokenMetadata, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.app_token.create")
	defer span.End()
	span.SetAttributes(
		attribute.String("app.family_id", issue.AppFamilyID.String()),
		attribute.String("app.token.binding_mode", string(issue.BindingMode)),
		attribute.Int("app.token.binding_count", len(issue.Bindings)),
	)
	if err := validateAppTokenIssue(issue); err != nil {
		span.SetAttributes(attribute.String("outcome", "invalid"))
		return nil, err
	}
	// Newly issued manual tokens always receive a fresh caller principal, even when
	// reusing the name of a previously revoked or expired credential.
	issue.PrincipalID = uuid.New()
	issue.RotatedFromTokenID = nil
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("create app token transaction: %w", err)
	}
	defer tx.Rollback(ctx)
	metadata, err := createAppTokenTx(ctx, tx, issue)
	if err != nil {
		span.SetAttributes(attribute.String("outcome", "failed"))
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		span.SetAttributes(attribute.String("outcome", "failed"))
		return nil, fmt.Errorf("commit app token: %w", err)
	}
	span.SetAttributes(attribute.String("outcome", "created"))
	return metadata, nil
}

func validateAppTokenIssue(issue AppTokenIssue) error {
	if issue.ID == uuid.Nil || issue.AppFamilyID == uuid.Nil {
		return errors.New("app token identity is required")
	}
	if strings.TrimSpace(issue.TokenHash) == "" || strings.TrimSpace(issue.Name) == "" {
		return errors.New("app token credential and name are required")
	}
	if !issue.BindingMode.Valid() {
		return errors.New("app token binding mode is invalid")
	}
	return validateAppTokenBindingRequests(issue.BindingMode, issue.Bindings)
}

func validateAppTokenBindingRequests(mode AppTokenBindingMode, bindings []AppTokenBindingRequest) error {
	if mode == AppTokenBindingDynamic && len(bindings) > 0 {
		return ErrAppTokenBindingInvalid
	}
	if mode == AppTokenBindingFixed && len(bindings) == 0 {
		return ErrAppTokenBindingInvalid
	}
	seen := make(map[string]struct{}, len(bindings))
	for _, binding := range bindings {
		if err := validateAppTokenBindingRequest(binding, seen); err != nil {
			return err
		}
	}
	return nil
}

func validateAppTokenBindingRequest(binding AppTokenBindingRequest, seen map[string]struct{}) error {
	serviceSlug := strings.TrimSpace(binding.ServiceSlug)
	if !validServiceSlugReference(serviceSlug) || strings.TrimSpace(binding.AuthName) == "" || strings.TrimSpace(binding.EndUserRef) == "" {
		return ErrAppTokenBindingInvalid
	}
	if binding.ResourceID != nil && *binding.ResourceID == uuid.Nil {
		return ErrAppTokenBindingInvalid
	}
	// Exact repeats can fail before opening a transaction. Qualified aliases are
	// deliberately resolved by the shared database resolver, which also detects
	// when two different spellings target the same service/auth pair.
	key := strings.ToLower(serviceSlug) + "\x00" + binding.AuthName
	if _, duplicate := seen[key]; duplicate {
		return ErrAppTokenBindingInvalid
	}
	seen[key] = struct{}{}
	return nil
}

// validServiceSlugReference rejects internal UUIDs and malformed provider
// qualifiers before a user-controlled value reaches workspace resolution.
func validServiceSlugReference(reference string) bool {
	if reference == "" || strings.ContainsAny(reference, " \t\r\n,") {
		return false
	}
	if _, err := uuid.Parse(reference); err == nil {
		return false
	}
	if !strings.HasPrefix(reference, "@") {
		return !strings.Contains(reference, "/")
	}
	remainder := reference[1:]
	slash := strings.IndexByte(remainder, '/')
	return slash > 0 && slash < len(remainder)-1 && !strings.Contains(remainder[slash+1:], "/")
}

func createAppTokenTx(ctx context.Context, tx pgx.Tx, issue AppTokenIssue) (*AppTokenMetadata, error) {
	// Internal callers such as OAuth token exchange pass TokenFamilyID explicitly;
	// mint a fresh principal only when none was provided.
	if issue.PrincipalID == uuid.Nil {
		issue.PrincipalID = uuid.New()
	}
	metadata, err := insertAppTokenHistory(ctx, tx, issue)
	if err != nil {
		return nil, err
	}
	if err := insertActiveAppToken(ctx, tx, issue); err != nil {
		return nil, err
	}
	if err := insertAppTokenBindings(ctx, tx, issue); err != nil {
		return nil, err
	}
	if err := auditAppTokenMutation(ctx, tx, issue, "app.token.generate", len(issue.Bindings)); err != nil {
		return nil, err
	}
	return metadata, nil
}

func insertAppTokenHistory(ctx context.Context, tx pgx.Tx, issue AppTokenIssue) (*AppTokenMetadata, error) {
	var token AppTokenMetadata
	// Active history rows intentionally retain a NULL termination reason, while
	// the secret-free metadata DTO exposes absence as its empty string value.
	err := tx.QueryRow(ctx, `
		INSERT INTO fused_app_token_history
			(id, app_family_id, principal_id, rotated_from_token_id, name, allow_all, allowed_operations, expires_at,
			 binding_mode, issued_by_subject_id, issued_by_credential_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		RETURNING id, app_family_id, principal_id, rotated_from_token_id, name, allow_all, allowed_operations, expires_at,
		          binding_mode, status, issued_by_subject_id, issued_by_credential_id,
		          terminated_at, COALESCE(termination_reason, ''), created_at
	`, issue.ID, issue.AppFamilyID, issue.PrincipalID, issue.RotatedFromTokenID, issue.Name, issue.Policy.AllowAll,
		nonNilStrings(issue.Policy.AllowedOperations), issue.Policy.ExpiresAt, issue.BindingMode,
		issue.IssuedBySubjectID, issue.IssuedByCredentialID).Scan(
		&token.ID, &token.AppFamilyID, &token.PrincipalID, &token.RotatedFromTokenID,
		&token.Name, &token.AllowAll,
		&token.AllowedOperations, &token.ExpiresAt, &token.BindingMode,
		&token.Status, &token.IssuedBySubjectID, &token.IssuedByCredentialID,
		&token.TerminatedAt, &token.TerminationReason, &token.CreatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("create app token history: %w", err)
	}
	return &token, nil
}

// insertActiveAppToken detects name conflicts atomically without replacing an
// existing credential; the caller rolls back the new history row on rejection.
func insertActiveAppToken(ctx context.Context, tx pgx.Tx, issue AppTokenIssue) error {
	// An expired temporary token is no longer a usable credential, so its name
	// may be reused. Purge the expired row first so the unique (app_family_id,
	// name) constraint only ever competes with tokens that are still live.
	if _, err := tx.Exec(ctx, `
		DELETE FROM fused_app_tokens
		WHERE app_family_id = $1 AND name = $2
		  AND expires_at IS NOT NULL AND expires_at <= NOW()
	`, issue.AppFamilyID, issue.Name); err != nil {
		return fmt.Errorf("purge expired app token: %w", err)
	}
	result, err := tx.Exec(ctx, `
		INSERT INTO fused_app_tokens
			(id, app_family_id, principal_id, token_hash, name, allow_all, allowed_operations, expires_at, binding_mode)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (app_family_id, name) DO NOTHING
	`, issue.ID, issue.AppFamilyID, issue.PrincipalID, issue.TokenHash, issue.Name, issue.Policy.AllowAll,
		nonNilStrings(issue.Policy.AllowedOperations), issue.Policy.ExpiresAt, issue.BindingMode)
	// Other database failures must not be misreported as a duplicate name.
	if err != nil {
		return fmt.Errorf("create active app token: %w", err)
	}
	// The exact unique constraint owns conflict detection, including concurrent issuance.
	if result.RowsAffected() == 0 {
		return ErrAppTokenNameConflict
	}
	return nil
}

var insertAppTokenBindingsSQL = `
	WITH requested AS (
		SELECT binding.service_slug AS key, binding.auth_name,
		       binding.end_user_ref, binding.resource_id
		FROM jsonb_to_recordset($2::jsonb) AS binding(
			service_slug text, auth_name text, end_user_ref text, resource_id uuid)
	), service_refs AS (` + workspaceServiceResolutionSQL(`requested input`, false) + `
	), resolved AS (
		SELECT $1::uuid AS token_id, service_ref.service_id, input.auth_name,
		       connection.id AS auth_connection_id, resource.id AS resource_id
		FROM requested input
		JOIN fused_app_tokens token ON token.id = $1
		JOIN fused_app_family_buckets family_bucket ON family_bucket.app_family_id = token.app_family_id
		JOIN service_refs service_ref ON service_ref.key = input.key
		JOIN fused_auth_connections connection
		  ON connection.bucket_id = family_bucket.bucket_id
		 AND connection.service_id = service_ref.service_id
		 AND connection.end_user_ref = input.end_user_ref
		 AND connection.auth_name = input.auth_name
		LEFT JOIN fused_connection_resources resource
		  ON resource.id = input.resource_id
		 AND resource.connection_id = connection.id
		 AND resource.is_active
		WHERE input.resource_id IS NULL OR resource.id IS NOT NULL
	), resolved_counts AS (
		SELECT resolved.*,
		       COUNT(*) OVER (PARTITION BY token_id, service_id, auth_name) AS pair_count
		FROM resolved
	), persisted AS (
		INSERT INTO fused_app_token_bindings
			(token_id, service_id, auth_name, auth_connection_id, resource_id)
		SELECT token_id, service_id, auth_name, auth_connection_id, resource_id
		FROM resolved_counts WHERE pair_count = 1
		RETURNING 1
	)
	SELECT (SELECT COUNT(*) FROM requested), (SELECT COUNT(*) FROM persisted)`

func insertAppTokenBindings(ctx context.Context, tx pgx.Tx, issue AppTokenIssue) error {
	if len(issue.Bindings) == 0 {
		return nil
	}
	payload, err := marshalAppTokenBindings(issue.Bindings)
	if err != nil {
		return err
	}
	var requested, inserted int
	err = tx.QueryRow(ctx, insertAppTokenBindingsSQL, issue.ID, payload).Scan(&requested, &inserted)
	if err != nil {
		return fmt.Errorf("create app token bindings: %w", err)
	}
	if requested != len(issue.Bindings) || inserted != requested {
		return ErrAppTokenBindingInvalid
	}
	return nil
}

func marshalAppTokenBindings(bindings []AppTokenBindingRequest) ([]byte, error) {
	payload := make([]appTokenBindingPayload, len(bindings))
	for index, binding := range bindings {
		payload[index] = appTokenBindingPayload(binding)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode app token bindings: %w", err)
	}
	return encoded, nil
}

// ListAppTokens counts physical usage once while session activity remains independently aggregated.
func (s *postgresStore) ListAppTokens(ctx context.Context, appFamilyID uuid.UUID) ([]AppTokenMetadata, error) {
	// Active history has no termination reason by design; normalize that NULL
	// at the SQL projection boundary so every metadata scan uses one wire shape.
	rows, err := s.db.Query(ctx, `
		WITH family_tokens AS (
			SELECT id FROM fused_app_token_history WHERE app_family_id = $1
		), execution_usage AS (
			SELECT event.app_token_id AS token_id, COUNT(*) AS use_count,
			       MAX(event.started_at) AS last_used_at
			FROM fused_engine_execution_events event
			JOIN family_tokens token ON token.id = event.app_token_id
			WHERE event.execution_kind = 'physical'
			GROUP BY event.app_token_id
		), session_usage AS (
			SELECT session.app_token_id AS token_id, COUNT(*) AS session_count,
			       MAX(session.last_activity_at) AS last_used_at
			FROM fused_mcp_sessions session
			JOIN family_tokens token ON token.id = session.app_token_id
			GROUP BY session.app_token_id
		)
		SELECT history.id, history.app_family_id, history.principal_id, history.rotated_from_token_id,
		       history.name, history.allow_all,
		       history.allowed_operations, history.expires_at, history.binding_mode,
		       CASE WHEN history.status = 'active' AND history.expires_at <= NOW()
		            THEN 'expired' ELSE history.status END,
		       history.issued_by_subject_id, history.issued_by_credential_id,
		       GREATEST(active.last_used_at, execution_usage.last_used_at, session_usage.last_used_at),
		       COALESCE(execution_usage.use_count, 0), COALESCE(session_usage.session_count, 0),
		       CASE WHEN history.status = 'active' AND history.expires_at <= NOW()
		            THEN history.expires_at ELSE history.terminated_at END,
		       CASE WHEN history.status = 'active' AND history.expires_at <= NOW()
		            THEN 'expired' ELSE COALESCE(history.termination_reason, '') END,
		       history.created_at
		FROM fused_app_token_history history
		LEFT JOIN fused_app_tokens active ON active.id = history.id
		LEFT JOIN execution_usage ON execution_usage.token_id = history.id
		LEFT JOIN session_usage ON session_usage.token_id = history.id
		WHERE history.app_family_id = $1
		ORDER BY history.created_at DESC
		LIMIT $2
	`, appFamilyID, appFamilyCollectionLimit)
	if err != nil {
		return nil, fmt.Errorf("list app tokens: %w", err)
	}
	defer rows.Close()
	return scanAppTokenMetadataRows(rows)
}

func scanAppTokenMetadataRows(rows pgx.Rows) ([]AppTokenMetadata, error) {
	tokens := make([]AppTokenMetadata, 0)
	for rows.Next() {
		var token AppTokenMetadata
		if err := rows.Scan(
			&token.ID, &token.AppFamilyID, &token.PrincipalID, &token.RotatedFromTokenID,
			&token.Name, &token.AllowAll,
			&token.AllowedOperations, &token.ExpiresAt, &token.BindingMode,
			&token.Status, &token.IssuedBySubjectID, &token.IssuedByCredentialID,
			&token.LastUsedAt, &token.ExecutionCount, &token.SessionCount,
			&token.TerminatedAt, &token.TerminationReason,
			&token.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan app token: %w", err)
		}
		tokens = append(tokens, token)
	}
	return tokens, rows.Err()
}

func (s *postgresStore) RevokeAppToken(ctx context.Context, appFamilyID uuid.UUID, name string) (*AppTokenRevocation, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.app_token.revoke")
	defer span.End()
	span.SetAttributes(attribute.String("app.family_id", appFamilyID.String()))
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("revoke app token transaction: %w", err)
	}
	defer tx.Rollback(ctx)
	revocation, err := revokeAppTokenTx(ctx, tx, appFamilyID, name)
	if err != nil {
		span.SetAttributes(attribute.String("outcome", "failed"))
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		span.SetAttributes(attribute.String("outcome", "failed"))
		return nil, fmt.Errorf("commit app token revocation: %w", err)
	}
	span.SetAttributes(attribute.String("outcome", "revoked"))
	return revocation, nil
}

// revokeAppTokenTx retires a manual credential or its complete OAuth refresh grant atomically.
func revokeAppTokenTx(ctx context.Context, tx pgx.Tx, appFamilyID uuid.UUID, name string) (*AppTokenRevocation, error) {
	// A renewable access token must not reappear after the user revokes it here.
	if err := revokeOAuthForAppToken(ctx, tx, appFamilyID, name); err != nil {
		return nil, err
	}
	actor, _ := accesscontrol.ActorFromContext(ctx)
	var revocation AppTokenRevocation
	// Lock the active row by family and name before retiring it through the shared termination CTE.
	err := tx.QueryRow(ctx, `
		SELECT id, app_family_id FROM fused_app_tokens
		WHERE app_family_id = $1 AND name = $2 FOR UPDATE
	`, appFamilyID, name).Scan(&revocation.TokenID, &revocation.AppFamilyID)
	// Missing rows indicate the token was never created or already terminated.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrAppTokenNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lock app token for revocation: %w", err)
	}
	revokedAt, err := terminateAppTokenTx(ctx, tx, revocation.TokenID, "revoked", optionalUUIDPointer(actor.SubjectID), optionalUUIDPointer(actor.CredentialID))
	if err != nil {
		return nil, err
	}
	revocation.RevokedAt = revokedAt
	issue := AppTokenIssue{
		ID: revocation.TokenID, AppFamilyID: revocation.AppFamilyID,
		IssuedBySubjectID:    optionalUUIDPointer(actor.SubjectID),
		IssuedByCredentialID: optionalUUIDPointer(actor.CredentialID),
	}
	if err := auditAppTokenMutation(ctx, tx, issue, "app.token.revoke", 0); err != nil {
		return nil, err
	}
	return &revocation, nil
}

func optionalUUIDPointer(value uuid.UUID) *uuid.UUID {
	if value == uuid.Nil {
		return nil
	}
	return &value
}

func auditAppTokenMutation(ctx context.Context, tx pgx.Tx, issue AppTokenIssue, action string, bindingCount int) error {
	permission, err := appPermissionForAudit(ctx, tx, issue.AppFamilyID, accesscontrol.PermissionAppTokensManage)
	// Audit must identify the actual app type before persisting the mutation.
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO fused_audit_events (
			actor_subject_id, actor_credential_id, action, permission,
			resource_type, resource_id, trace_id, outcome, metadata)
		VALUES ($1, $2, $3, $4, 'app', $5, $6, 'succeeded',
		        jsonb_build_object('binding_count', $7::int, 'changed', true))
	`, issue.IssuedBySubjectID, issue.IssuedByCredentialID, action,
		permission, issue.AppFamilyID,
		trace.SpanFromContext(ctx).SpanContext().TraceID().String(), bindingCount)
	if err != nil {
		return fmt.Errorf("audit app token mutation: %w", err)
	}
	return nil
}

func (s *postgresStore) GetAppTokenBinding(ctx context.Context, tokenID, serviceID uuid.UUID, authName string) (*AppTokenBinding, error) {
	var binding AppTokenBinding
	err := s.db.QueryRow(ctx, `
		SELECT binding.token_id, binding.service_id, binding.auth_name,
		       binding.auth_connection_id, binding.resource_id
		FROM fused_app_token_bindings binding
		JOIN fused_app_tokens token ON token.id = binding.token_id
		WHERE binding.token_id = $1 AND binding.service_id = $2 AND binding.auth_name = $3
		  AND (token.expires_at IS NULL OR token.expires_at > NOW())
	`, tokenID, serviceID, authName).Scan(
		&binding.TokenID, &binding.ServiceID, &binding.AuthName,
		&binding.AuthConnectionID, &binding.ResourceID,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get app token binding: %w", err)
	}
	return &binding, nil
}

// ExpireAppTokens deletes credential-bearing rows in bounded keyset batches
// while retaining lifecycle evidence. The database chooses expired rows; Go
// never loads a broad token set merely to filter it by time.
func (s *postgresStore) ExpireAppTokens(ctx context.Context, limit int) (int, error) {
	if limit < 1 || limit > appFamilyCollectionLimit {
		return 0, errors.New("app token expiry limit is out of range")
	}
	var expiredCount int
	err := s.db.QueryRow(ctx, `
		WITH expired AS (
			SELECT id FROM fused_app_tokens
			WHERE expires_at <= NOW() ORDER BY expires_at, id
			LIMIT $1 FOR UPDATE SKIP LOCKED
		), retained AS (
			UPDATE fused_app_token_history history
			SET status = 'expired', terminated_at = history.expires_at,
			    termination_reason = 'expired'
			FROM expired WHERE history.id = expired.id
		), deleted AS (
			DELETE FROM fused_app_tokens active USING expired
			WHERE active.id = expired.id RETURNING active.id
		)
		SELECT COUNT(*) FROM deleted
	`, limit).Scan(&expiredCount)
	if err != nil {
		return 0, fmt.Errorf("expire app tokens: %w", err)
	}
	return expiredCount, nil
}

// rotatableAppToken snapshots an active token and its runtime pointers before deletion frees its name slot.
type rotatableAppToken struct {
	id                     uuid.UUID
	appFamilyID            uuid.UUID
	principalID            uuid.UUID
	policy                 AppTokenPolicy
	bindingMode            AppTokenBindingMode
	oauthTokenID           *uuid.UUID
	runtimeAppID           *uuid.UUID
	runtimeClientID        *uuid.UUID
	runtimeDefaultBucketID *uuid.UUID
}

// RotateAppToken atomically replaces an active manual token with a new credential
// carrying forward its caller principal, policy, and fixed connection bindings.
func (s *postgresStore) RotateAppToken(ctx context.Context, req AppTokenRotateRequest) (*AppTokenRotation, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.app_token.rotate")
	defer span.End()
	span.SetAttributes(attribute.String("app.family_id", req.AppFamilyID.String()))
	// Reject incomplete identifiers before opening a database transaction.
	if err := validateAppTokenRotateRequest(&req); err != nil {
		span.SetAttributes(attribute.String("outcome", "invalid"))
		return nil, err
	}
	tx, err := s.db.Begin(ctx)
	// Transaction initialization failures must not report a rotation outcome.
	if err != nil {
		return nil, fmt.Errorf("rotate app token transaction: %w", err)
	}
	defer tx.Rollback(ctx)
	rotation, err := rotateAppTokenTx(ctx, tx, req)
	// Roll back so the old credential remains untouched on any failure or name conflict.
	if err != nil {
		span.SetAttributes(attribute.String("outcome", "failed"))
		return nil, err
	}
	// Commit makes the termination and replacement simultaneously visible.
	if err := tx.Commit(ctx); err != nil {
		span.SetAttributes(attribute.String("outcome", "failed"))
		return nil, fmt.Errorf("commit app token rotation: %w", err)
	}
	span.SetAttributes(attribute.String("outcome", "rotated"))
	return rotation, nil
}

// validateAppTokenRotateRequest normalizes the optional replacement name and checks required identifiers.
func validateAppTokenRotateRequest(req *AppTokenRotateRequest) error {
	req.CurrentName = strings.TrimSpace(req.CurrentName)
	req.NewName = strings.TrimSpace(req.NewName)
	// Default to rotating in place under the existing token label when no replacement name is supplied.
	if req.NewName == "" {
		req.NewName = req.CurrentName
	}
	// Scope, target name, and replacement credential identity are all mandatory.
	if req.AccountID == uuid.Nil || req.AppFamilyID == uuid.Nil || req.NewID == uuid.Nil {
		return errors.New("app token rotation identity is required")
	}
	// Empty credential hashes or names cannot produce a usable replacement token.
	if req.CurrentName == "" || strings.TrimSpace(req.NewTokenHash) == "" {
		return errors.New("app token rotation credential and name are required")
	}
	return nil
}

// rotateAppTokenTx executes the full read-terminate-insert-copy-audit sequence inside one transaction.
func rotateAppTokenTx(ctx context.Context, tx pgx.Tx, req AppTokenRotateRequest) (*AppTokenRotation, error) {
	oldToken, err := loadRotatableAppToken(ctx, tx, req.AccountID, req.AppFamilyID, req.CurrentName)
	// Abort before mutating history if the target is missing, expired, archived, or cross-account.
	if err != nil {
		return nil, err
	}
	// OAuth-backed MCP tokens rotate exclusively through RFC 6749 refresh rotation.
	if oldToken.oauthTokenID != nil {
		return nil, ErrAppTokenNotRotatable
	}
	// Snapshot fixed bindings before deleting the old active row triggers cascade removal.
	bindings, err := loadAppTokenBindingRows(ctx, tx, oldToken.id)
	if err != nil {
		return nil, err
	}
	rotatedFrom := oldToken.id
	issue := AppTokenIssue{
		ID:                   req.NewID,
		AppFamilyID:          oldToken.appFamilyID,
		PrincipalID:          oldToken.principalID,
		RotatedFromTokenID:   &rotatedFrom,
		TokenHash:            req.NewTokenHash,
		Name:                 req.NewName,
		Policy:               oldToken.policy,
		BindingMode:          oldToken.bindingMode,
		IssuedBySubjectID:    req.IssuedBySubjectID,
		IssuedByCredentialID: req.IssuedByCredentialID,
	}
	newMeta, err := insertAppTokenHistory(ctx, tx, issue)
	if err != nil {
		return nil, err
	}
	rotatedAt, err := markAppTokenRotated(ctx, tx, oldToken.id, req.IssuedBySubjectID, req.IssuedByCredentialID)
	if err != nil {
		return nil, err
	}
	// Delete the old active row before inserting so in-place rotation can reuse the same name.
	if err := insertActiveAppToken(ctx, tx, issue); err != nil {
		return nil, err
	}
	// Preserve runtime client/app/bucket pointers when rotating a runtime-scoped token.
	if err := copyAppTokenRuntimeColumns(ctx, tx, oldToken, issue.ID); err != nil {
		return nil, err
	}
	if err := copyAppTokenBindings(ctx, tx, issue.ID, bindings); err != nil {
		return nil, err
	}
	if err := auditAppTokenMutation(ctx, tx, issue, "app.token.rotate", len(bindings)); err != nil {
		return nil, err
	}
	return &AppTokenRotation{
		OldToken: AppTokenRevocation{
			TokenID:     oldToken.id,
			AppFamilyID: oldToken.appFamilyID,
			RevokedAt:   rotatedAt,
		},
		NewToken: newMeta,
	}, nil
}

// loadRotatableAppToken locks one active, non-expired token matching account, family, and name.
func loadRotatableAppToken(ctx context.Context, tx pgx.Tx, accountID, appFamilyID uuid.UUID, name string) (*rotatableAppToken, error) {
	var token rotatableAppToken
	err := tx.QueryRow(ctx, `
		SELECT t.id, t.app_family_id, t.principal_id,
		       t.allow_all, t.allowed_operations, t.expires_at, t.binding_mode,
		       t.oauth_token_id, t.runtime_app_id, t.runtime_client_id, t.runtime_default_bucket_id
		FROM fused_app_tokens t
		JOIN fused_app_families f
		  ON f.app_family_id = t.app_family_id
		WHERE f.account_id = $1
		  AND f.archived_at IS NULL
		  AND t.app_family_id = $2
		  AND t.name = $3
		  AND (t.expires_at IS NULL OR t.expires_at > NOW())
		FOR UPDATE OF t
	`, accountID, appFamilyID, name).Scan(
		&token.id, &token.appFamilyID, &token.principalID,
		&token.policy.AllowAll, &token.policy.AllowedOperations, &token.policy.ExpiresAt, &token.bindingMode,
		&token.oauthTokenID, &token.runtimeAppID, &token.runtimeClientID, &token.runtimeDefaultBucketID,
	)
	// Missing, expired, archived, and cross-account targets collapse to not found.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrAppTokenNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("load rotatable app token: %w", err)
	}
	return &token, nil
}

// loadAppTokenBindingRows reads exact resolved connection bindings before rotation deletes the parent row.
func loadAppTokenBindingRows(ctx context.Context, tx pgx.Tx, tokenID uuid.UUID) ([]AppTokenBinding, error) {
	rows, err := tx.Query(ctx, `
		SELECT token_id, service_id, auth_name, auth_connection_id, resource_id
		FROM fused_app_token_bindings
		WHERE token_id = $1
		ORDER BY service_id, auth_name
	`, tokenID)
	if err != nil {
		return nil, fmt.Errorf("load app token bindings for rotation: %w", err)
	}
	defer rows.Close()
	bindings := make([]AppTokenBinding, 0)
	for rows.Next() {
		var binding AppTokenBinding
		if err := rows.Scan(&binding.TokenID, &binding.ServiceID, &binding.AuthName, &binding.AuthConnectionID, &binding.ResourceID); err != nil {
			return nil, fmt.Errorf("scan app token binding for rotation: %w", err)
		}
		bindings = append(bindings, binding)
	}
	return bindings, rows.Err()
}

// terminateAppTokenTx atomically records the terminal history reason and deletes the active row
// so manual revocation and rotation enforce one retirement invariant.
func terminateAppTokenTx(ctx context.Context, tx pgx.Tx, tokenID uuid.UUID, reason string, actorSubjectID, actorCredentialID *uuid.UUID) (time.Time, error) {
	// Restrict callers to the terminal reasons permitted by fused_app_token_history.
	if reason != "revoked" && reason != "rotated" {
		return time.Time{}, fmt.Errorf("invalid app token termination reason: %q", reason)
	}
	var terminatedAt time.Time
	err := tx.QueryRow(ctx, `
		WITH retained AS (
			UPDATE fused_app_token_history
			SET status = 'revoked', terminated_at = clock_timestamp(),
			    termination_reason = $2, terminated_by_subject_id = $3,
			    terminated_by_credential_id = $4
			WHERE id = $1
			RETURNING terminated_at
		), deleted AS (
			DELETE FROM fused_app_tokens
			WHERE id = $1
			RETURNING id
		)
		SELECT retained.terminated_at
		FROM retained
		WHERE EXISTS (SELECT 1 FROM deleted)
	`, tokenID, reason, actorSubjectID, actorCredentialID).Scan(&terminatedAt)
	// A missing active row means the token was concurrently revoked or expired.
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, ErrAppTokenNotFound
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("terminate app token (%s): %w", reason, err)
	}
	return terminatedAt, nil
}

// markAppTokenRotated retires the previous active token and records its termination reason as 'rotated'.
func markAppTokenRotated(ctx context.Context, tx pgx.Tx, tokenID uuid.UUID, actorSubjectID, actorCredentialID *uuid.UUID) (time.Time, error) {
	return terminateAppTokenTx(ctx, tx, tokenID, "rotated", actorSubjectID, actorCredentialID)
}

// copyAppTokenRuntimeColumns preserves optional runtime scope columns on the rotated active row.
func copyAppTokenRuntimeColumns(ctx context.Context, tx pgx.Tx, oldToken *rotatableAppToken, newTokenID uuid.UUID) error {
	// Skip the extra write for ordinary tokens carrying no runtime scope pointers.
	if oldToken.runtimeAppID == nil && oldToken.runtimeClientID == nil && oldToken.runtimeDefaultBucketID == nil {
		return nil
	}
	_, err := tx.Exec(ctx, `
		UPDATE fused_app_tokens
		SET runtime_app_id = $2, runtime_client_id = $3, runtime_default_bucket_id = $4
		WHERE id = $1
	`, newTokenID, oldToken.runtimeAppID, oldToken.runtimeClientID, oldToken.runtimeDefaultBucketID)
	if err != nil {
		return fmt.Errorf("copy app token runtime columns: %w", err)
	}
	return nil
}

// copyAppTokenBindings attaches the exact previously resolved connection bindings to the replacement token.
func copyAppTokenBindings(ctx context.Context, tx pgx.Tx, newTokenID uuid.UUID, bindings []AppTokenBinding) error {
	// Dynamic tokens carry no fixed bindings to reattach.
	if len(bindings) == 0 {
		return nil
	}
	for _, binding := range bindings {
		_, err := tx.Exec(ctx, `
			INSERT INTO fused_app_token_bindings
				(token_id, service_id, auth_name, auth_connection_id, resource_id)
			VALUES ($1, $2, $3, $4, $5)
		`, newTokenID, binding.ServiceID, binding.AuthName, binding.AuthConnectionID, binding.ResourceID)
		if err != nil {
			return fmt.Errorf("copy app token binding: %w", err)
		}
	}
	return nil
}
