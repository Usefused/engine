package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/paginationpolicy"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// UpsertWorkspaceExecutionPolicyOverride writes the service-default row
// (override.ServiceVersionID == nil) or the version-override row
// (override.ServiceVersionID set), never both -- the two tiers are
// distinguished by which partial unique index the ON CONFLICT target matches,
// the same idiom fused_workspace_execution_policies' schema comment
// describes.
func (s *postgresStore) UpsertWorkspaceExecutionPolicyOverride(ctx context.Context, override WorkspaceExecutionPolicyOverride) (*WorkspaceExecutionPolicyOverride, error) {
	if override.ServiceID == uuid.Nil {
		return nil, errors.New("workspace execution policy override requires service_id")
	}
	rateLimit, err := json.Marshal(override.RateLimit)
	if err != nil {
		return nil, fmt.Errorf("marshal rate_limit: %w", err)
	}
	retryConfig, err := json.Marshal(override.RetryConfig)
	if err != nil {
		return nil, fmt.Errorf("marshal retry_config: %w", err)
	}
	pagination, err := json.Marshal(override.Pagination)
	if err != nil {
		return nil, fmt.Errorf("marshal pagination: %w", err)
	}
	incomingWebhookConfig, err := json.Marshal(override.IncomingWebhookConfig)
	if err != nil {
		return nil, fmt.Errorf("marshal incoming_webhook_config: %w", err)
	}
	serverVariables, err := json.Marshal(override.ServerVariables)
	// Abort before issuing SQL when server variable encoding fails.
	if err != nil {
		return nil, fmt.Errorf("marshal server_variables: %w", err)
	}
	var afterHooks []byte
	// Persist empty hook slices as SQL NULL so unset and empty after_hooks read back uniformly as nil.
	if len(override.AfterHooks) > 0 {
		afterHooks, err = json.Marshal(override.AfterHooks)
		// Abort before issuing SQL when post-call hook serialization fails.
		if err != nil {
			return nil, fmt.Errorf("marshal after_hooks: %w", err)
		}
	}

	conflictTarget := "(service_id) WHERE service_version_id IS NULL"
	// Route version-scoped overrides to the partial unique index keyed by service_version_id.
	if override.ServiceVersionID != nil {
		conflictTarget = "(service_version_id) WHERE service_version_id IS NOT NULL"
	}
	query := fmt.Sprintf(`
		INSERT INTO fused_workspace_execution_policies (
			service_id, service_version_id, rate_limit, retry_config,
			timeout_ms, pagination, event_extraction_path, incoming_webhook_config, base_url, server_variables, after_hooks
		)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
		ON CONFLICT %s DO UPDATE SET
			rate_limit = EXCLUDED.rate_limit,
			retry_config = EXCLUDED.retry_config,
			timeout_ms = EXCLUDED.timeout_ms,
			pagination = EXCLUDED.pagination,
			event_extraction_path = EXCLUDED.event_extraction_path,
			incoming_webhook_config = EXCLUDED.incoming_webhook_config,
			base_url = EXCLUDED.base_url,
			server_variables = EXCLUDED.server_variables,
			after_hooks = EXCLUDED.after_hooks,
			updated_at = NOW()
		RETURNING id, service_id, service_version_id, rate_limit, retry_config,
		          timeout_ms, pagination, event_extraction_path, incoming_webhook_config,
		          base_url, server_variables, after_hooks, created_at, updated_at`, conflictTarget)
	row := s.db.QueryRow(ctx, query, override.ServiceID, override.ServiceVersionID,
		nullableJSON(rateLimit), nullableJSON(retryConfig), override.TimeoutMs, nullableJSON(pagination),
		override.EventExtractionPath, nullableJSON(incomingWebhookConfig), override.BaseURL, nullableJSON(serverVariables), nullableJSON(afterHooks))
	return scanWorkspaceExecutionPolicyOverride(row)
}

// GetEffectiveWorkspaceExecutionPolicyOverride resolves the
// version-override-if-present-else-service-default precedence in SQL: the
// row matching serviceVersionID exactly sorts before the service-default
// (NULL) row, so ORDER BY ... LIMIT 1 picks the more specific override when
// both exist -- the same trick GetEffectiveWorkspaceProfile uses with
// layer DESC.
func (s *postgresStore) GetEffectiveWorkspaceExecutionPolicyOverride(ctx context.Context, serviceID, serviceVersionID uuid.UUID) (*WorkspaceExecutionPolicyOverride, error) {
	query := `
		SELECT id, service_id, service_version_id, rate_limit, retry_config, timeout_ms,
		       pagination, event_extraction_path, incoming_webhook_config,
		       base_url, server_variables, after_hooks, created_at, updated_at
		FROM fused_workspace_execution_policies
		WHERE service_id = $1 AND (service_version_id = $2 OR service_version_id IS NULL)
		ORDER BY service_version_id NULLS LAST
		LIMIT 1`
	override, err := scanWorkspaceExecutionPolicyOverride(s.db.QueryRow(ctx, query, serviceID, serviceVersionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return override, err
}

// queryWorkspaceExecutionPolicyOverrides loads workspace execution policy rows
// for a batch of service/version refs using the caller's join semantics.
func (s *postgresStore) queryWorkspaceExecutionPolicyOverrides(
	ctx context.Context,
	opName, query string,
	refs []WorkspaceExecutionPolicyRef,
) (map[WorkspaceExecutionPolicyRef]*WorkspaceExecutionPolicyOverride, error) {
	result := make(map[WorkspaceExecutionPolicyRef]*WorkspaceExecutionPolicyOverride, len(refs))
	// Avoid issuing an empty unnest query when no refs were requested.
	if len(refs) == 0 {
		return result, nil
	}
	serviceIDs, versionIDs := workspaceExecutionPolicyRefArrays(refs)
	rows, err := s.db.Query(ctx, query, serviceIDs, versionIDs)
	// Preserve the caller's method name on SQL query failures.
	if err != nil {
		return nil, fmt.Errorf("%s: query: %w", opName, err)
	}
	defer rows.Close()
	return collectWorkspaceExecutionPolicyOverrides(rows, result)
}

// GetEffectiveWorkspaceExecutionPolicyOverrides resolves each service/version
// ref to its version-specific override or falls back to the service-level row.
func (s *postgresStore) GetEffectiveWorkspaceExecutionPolicyOverrides(ctx context.Context, refs []WorkspaceExecutionPolicyRef) (map[WorkspaceExecutionPolicyRef]*WorkspaceExecutionPolicyOverride, error) {
	return s.queryWorkspaceExecutionPolicyOverrides(ctx, "GetEffectiveWorkspaceExecutionPolicyOverrides", `
		SELECT input.service_id, input.service_version_id,
		       policy.id, policy.service_id, policy.service_version_id,
		       policy.rate_limit, policy.retry_config, policy.timeout_ms, policy.pagination,
		       policy.event_extraction_path, policy.incoming_webhook_config,
		       policy.base_url, policy.server_variables, policy.after_hooks, policy.created_at, policy.updated_at
		FROM unnest($1::uuid[], $2::uuid[]) AS input(service_id, service_version_id)
		JOIN LATERAL (
			SELECT * FROM fused_workspace_execution_policies candidate
			WHERE candidate.service_id = input.service_id
			  AND (candidate.service_version_id = input.service_version_id OR candidate.service_version_id IS NULL)
			ORDER BY candidate.service_version_id NULLS LAST LIMIT 1
		) policy ON TRUE`, refs)
}

// GetWorkspaceExecutionPolicyOverrides loads exact service/version execution policy rows without fallback.
func (s *postgresStore) GetWorkspaceExecutionPolicyOverrides(ctx context.Context, refs []WorkspaceExecutionPolicyRef) (map[WorkspaceExecutionPolicyRef]*WorkspaceExecutionPolicyOverride, error) {
	return s.queryWorkspaceExecutionPolicyOverrides(ctx, "GetWorkspaceExecutionPolicyOverrides", `
		SELECT input.service_id, input.service_version_id,
		       policy.id, policy.service_id, policy.service_version_id,
		       policy.rate_limit, policy.retry_config, policy.timeout_ms, policy.pagination,
		       policy.event_extraction_path, policy.incoming_webhook_config,
		       policy.base_url, policy.server_variables, policy.after_hooks, policy.created_at, policy.updated_at
		FROM unnest($1::uuid[], $2::uuid[]) AS input(service_id, service_version_id)
		JOIN fused_workspace_execution_policies policy
		  ON policy.service_id = input.service_id
		 AND policy.service_version_id IS NOT DISTINCT FROM
		     NULLIF(input.service_version_id, '00000000-0000-0000-0000-000000000000'::uuid)`, refs)
}

func workspaceExecutionPolicyRefArrays(refs []WorkspaceExecutionPolicyRef) ([]uuid.UUID, []uuid.UUID) {
	serviceIDs := make([]uuid.UUID, len(refs))
	versionIDs := make([]uuid.UUID, len(refs))
	for i, ref := range refs {
		serviceIDs[i], versionIDs[i] = ref.ServiceID, ref.ServiceVersionID
	}
	return serviceIDs, versionIDs
}

type workspaceExecutionPolicyRows interface {
	Next() bool
	Scan(...any) error
	Err() error
}

// collectWorkspaceExecutionPolicyOverrides scans batched policy rows and decodes JSONB columns into the result map.
func collectWorkspaceExecutionPolicyOverrides(rows workspaceExecutionPolicyRows, result map[WorkspaceExecutionPolicyRef]*WorkspaceExecutionPolicyOverride) (map[WorkspaceExecutionPolicyRef]*WorkspaceExecutionPolicyOverride, error) {
	for rows.Next() {
		var ref WorkspaceExecutionPolicyRef
		var override WorkspaceExecutionPolicyOverride
		var rateLimit, retryConfig, pagination, incomingWebhookConfig, serverVariables, afterHooks []byte
		// Abort batch loading on column scan mismatches rather than serving partial overrides.
		if err := rows.Scan(&ref.ServiceID, &ref.ServiceVersionID, &override.ID, &override.ServiceID, &override.ServiceVersionID,
			&rateLimit, &retryConfig, &override.TimeoutMs, &pagination, &override.EventExtractionPath,
			&incomingWebhookConfig, &override.BaseURL, &serverVariables, &afterHooks, &override.CreatedAt, &override.UpdatedAt); err != nil {
			return nil, err
		}
		// Reject corrupt JSONB policy payloads fail-closed during batch decoding.
		if err := decodeWorkspaceExecutionPolicyJSON(&override, rateLimit, retryConfig, pagination, incomingWebhookConfig, serverVariables, afterHooks); err != nil {
			return nil, err
		}
		result[ref] = &override
	}
	return result, rows.Err()
}

// ResetWorkspaceExecutionPolicyOverride deletes exactly the tier identified
// by serviceVersionID (nil for the service-default row), leaving the other
// tier -- if any -- untouched.
func (s *postgresStore) ResetWorkspaceExecutionPolicyOverride(ctx context.Context, serviceID uuid.UUID, serviceVersionID *uuid.UUID) error {
	_, err := s.db.Exec(ctx, `
		DELETE FROM fused_workspace_execution_policies
		WHERE service_id = $1 AND service_version_id IS NOT DISTINCT FROM $2`,
		serviceID, serviceVersionID)
	return err
}

// nullableJSON turns json.Marshal(nilPointer)'s "null" into a true SQL NULL
// so an unset field reads back as nil instead of a stored JSON null literal.
func nullableJSON(payload []byte) []byte {
	if len(payload) == 0 || string(payload) == "null" {
		return nil
	}
	return payload
}

// scanWorkspaceExecutionPolicyOverride centralizes positional mapping shared
// by the upsert's RETURNING clause and the effective-row read.
func scanWorkspaceExecutionPolicyOverride(row interface{ Scan(...any) error }) (*WorkspaceExecutionPolicyOverride, error) {
	var override WorkspaceExecutionPolicyOverride
	var rateLimit, retryConfig, pagination, incomingWebhookConfig, serverVariables, afterHooks []byte
	err := row.Scan(&override.ID, &override.ServiceID, &override.ServiceVersionID,
		&rateLimit, &retryConfig, &override.TimeoutMs, &pagination, &override.EventExtractionPath,
		&incomingWebhookConfig, &override.BaseURL, &serverVariables, &afterHooks, &override.CreatedAt, &override.UpdatedAt)
	// Return scan errors (including pgx.ErrNoRows) untouched for caller handling.
	if err != nil {
		return nil, err
	}
	// Validate and decode stored JSONB policy documents before returning the override.
	if err := decodeWorkspaceExecutionPolicyJSON(&override, rateLimit, retryConfig, pagination, incomingWebhookConfig, serverVariables, afterHooks); err != nil {
		return nil, err
	}
	return &override, nil
}

// decodeWorkspaceExecutionPolicyJSON unmarshals nullable JSONB columns onto override while validating invariants.
func decodeWorkspaceExecutionPolicyJSON(override *WorkspaceExecutionPolicyOverride, rateLimit, retryConfig, pagination, incomingWebhookConfig, serverVariables, afterHooks []byte) error {
	// Decode optional rate_limit override when column is non-NULL.
	if err := unmarshalIfPresent(rateLimit, &override.RateLimit); err != nil {
		return fmt.Errorf("decode rate_limit: %w", err)
	}
	// Decode optional retry_config override when column is non-NULL.
	if err := unmarshalIfPresent(retryConfig, &override.RetryConfig); err != nil {
		return fmt.Errorf("decode retry_config: %w", err)
	}
	// Decode optional pagination override when column is non-NULL.
	if err := unmarshalIfPresent(pagination, &override.Pagination); err != nil {
		return fmt.Errorf("decode pagination: %w", err)
	}
	// Re-validate stored pagination contracts fail-closed before execution reads them.
	if override.Pagination != nil {
		if err := paginationpolicy.Validate((*paginationpolicy.Config)(override.Pagination)); err != nil {
			return fmt.Errorf("decode pagination: %w", err)
		}
	}
	// Decode optional incoming_webhook_config override when column is non-NULL.
	if err := unmarshalIfPresent(incomingWebhookConfig, &override.IncomingWebhookConfig); err != nil {
		return fmt.Errorf("decode incoming_webhook_config: %w", err)
	}
	// Decode optional workspace-local server_variables map when column is non-NULL.
	if len(serverVariables) > 0 {
		err := json.Unmarshal(serverVariables, &override.ServerVariables)
		// Reject corrupted JSONB server_variables maps fail-closed.
		if err != nil {
			return fmt.Errorf("decode server_variables: %w", err)
		}
	}
	// Decode and validate workspace-local after_hooks when column is non-NULL; NULL leaves AfterHooks nil.
	if len(afterHooks) > 0 {
		if err := json.Unmarshal(afterHooks, &override.AfterHooks); err != nil {
			return fmt.Errorf("decode after_hooks: %w", err)
		}
		// Normalize empty JSON arrays (or literal JSON null) to nil for canonical comparison.
		if len(override.AfterHooks) == 0 {
			override.AfterHooks = nil
		} else if err := fusedobject.ValidateAfterHookPolicies(override.AfterHooks); err != nil {
			return fmt.Errorf("decode after_hooks: %w", err)
		}
	}
	return nil
}

// unmarshalIfPresent leaves dst (a **T field) nil when the stored column was
// SQL NULL, instead of unmarshaling into a zero-value struct -- the
// distinction between "no override for this field" and "override with a
// zero-value config" matters at resolution time.
func unmarshalIfPresent[T any](payload []byte, dst **T) error {
	if len(payload) == 0 {
		return nil
	}
	var v T
	if err := json.Unmarshal(payload, &v); err != nil {
		return err
	}
	*dst = &v
	return nil
}
