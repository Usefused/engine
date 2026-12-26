package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/paginationpolicy"
	"github.com/google/uuid"
)

// UpsertWorkspaceExecutionPolicyOverride writes the service-default row
// (override.ServiceVersionID == nil) or the version-override row
// (override.ServiceVersionID set), never both -- the two tiers are
// distinguished by which partial unique index the ON CONFLICT target matches,
// the same idiom fused_workspace_execution_policies' schema comment
// describes.
func (s *postgresStore) UpsertWorkspaceExecutionPolicyOverride(ctx context.Context, override WorkspaceExecutionPolicyOverride) (*WorkspaceExecutionPolicyOverride, error) {
	// Reject nil service IDs before touching SQL because the partial unique
	// indexes scope both policy tiers to a specific service.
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
	if err != nil {
		return nil, fmt.Errorf("marshal server_variables: %w", err)
	}
	defaultHeadersParam, err := nullableDefaultHeadersParam(override.DefaultHeaders)
	if err != nil {
		return nil, fmt.Errorf("marshal default_headers: %w", err)
	}

	// Select the partial unique index matching the target tier so service-default
	// and version-override rows never conflict with one another.
	conflictTarget := "(service_id) WHERE service_version_id IS NULL"
	if override.ServiceVersionID != nil {
		conflictTarget = "(service_version_id) WHERE service_version_id IS NOT NULL"
	}
	query := fmt.Sprintf(`
		INSERT INTO fused_workspace_execution_policies (
			service_id, service_version_id, rate_limit, retry_config,
			timeout_ms, pagination, event_extraction_path, incoming_webhook_config,
			base_url, server_variables, default_headers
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
			default_headers = EXCLUDED.default_headers,
			updated_at = NOW()
		RETURNING id, service_id, service_version_id, rate_limit, retry_config,
		          timeout_ms, pagination, event_extraction_path, incoming_webhook_config,
		          base_url, server_variables, default_headers, created_at, updated_at`, conflictTarget)
	row := s.db.QueryRow(ctx, query, override.ServiceID, override.ServiceVersionID,
		nullableJSON(rateLimit), nullableJSON(retryConfig), override.TimeoutMs, nullableJSON(pagination),
		override.EventExtractionPath, nullableJSON(incomingWebhookConfig), override.BaseURL, nullableJSON(serverVariables),
		defaultHeadersParam)
	return scanWorkspaceExecutionPolicyOverride(row)
}

// GetEffectiveWorkspaceExecutionPolicyOverride fetches both the service-default
// row (service_version_id IS NULL) and the version-override row
// (service_version_id = $2) and field-merges them so unset version fields
// inherit from service defaults and DefaultHeaders merge key-by-key.
func (s *postgresStore) GetEffectiveWorkspaceExecutionPolicyOverride(ctx context.Context, serviceID, serviceVersionID uuid.UUID) (*WorkspaceExecutionPolicyOverride, error) {
	query := `
		SELECT id, service_id, service_version_id, rate_limit, retry_config, timeout_ms,
		       pagination, event_extraction_path, incoming_webhook_config,
		       base_url, server_variables, default_headers, created_at, updated_at
		FROM fused_workspace_execution_policies
		WHERE service_id = $1 AND (service_version_id = $2 OR service_version_id IS NULL)
		ORDER BY service_version_id NULLS FIRST`
	rows, err := s.db.Query(ctx, query, serviceID, serviceVersionID)
	if err != nil {
		return nil, fmt.Errorf("GetEffectiveWorkspaceExecutionPolicyOverride: query: %w", err)
	}
	defer rows.Close()
	var serviceDefault, versionOverride *WorkspaceExecutionPolicyOverride
	for rows.Next() {
		override, err := scanWorkspaceExecutionPolicyOverride(rows)
		if err != nil {
			return nil, err
		}
		// Classify each tier explicitly rather than relying solely on SQL ordering.
		if override.ServiceVersionID == nil {
			serviceDefault = override
		} else {
			versionOverride = override
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return mergeWorkspaceExecutionPolicyTiers(serviceDefault, versionOverride), nil
}

// queryWorkspaceExecutionPolicyOverrides loads workspace execution policy rows
// for a batch of service/version refs using the caller's join semantics.
func (s *postgresStore) queryWorkspaceExecutionPolicyOverrides(
	ctx context.Context,
	opName, query string,
	refs []WorkspaceExecutionPolicyRef,
	mergeTiers bool,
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
	// Effective batch reads merge service-default and version tiers field-by-field;
	// exact reads return each matching row verbatim.
	if mergeTiers {
		return collectMergedWorkspaceExecutionPolicyOverrides(rows, result)
	}
	return collectWorkspaceExecutionPolicyOverrides(rows, result)
}

// GetEffectiveWorkspaceExecutionPolicyOverrides resolves each service/version
// ref by field-merging the service-default row with any version-specific row.
func (s *postgresStore) GetEffectiveWorkspaceExecutionPolicyOverrides(ctx context.Context, refs []WorkspaceExecutionPolicyRef) (map[WorkspaceExecutionPolicyRef]*WorkspaceExecutionPolicyOverride, error) {
	return s.queryWorkspaceExecutionPolicyOverrides(ctx, "GetEffectiveWorkspaceExecutionPolicyOverrides", `
		SELECT input.service_id, input.service_version_id,
		       policy.id, policy.service_id, policy.service_version_id,
		       policy.rate_limit, policy.retry_config, policy.timeout_ms, policy.pagination,
		       policy.event_extraction_path, policy.incoming_webhook_config,
		       policy.base_url, policy.server_variables, policy.default_headers,
		       policy.created_at, policy.updated_at
		FROM unnest($1::uuid[], $2::uuid[]) AS input(service_id, service_version_id)
		JOIN fused_workspace_execution_policies policy
		  ON policy.service_id = input.service_id
		 AND (policy.service_version_id = input.service_version_id OR policy.service_version_id IS NULL)
		ORDER BY input.service_id, input.service_version_id, policy.service_version_id NULLS FIRST`, refs, true)
}

// GetWorkspaceExecutionPolicyOverrides loads exact service/version execution policy rows without fallback.
func (s *postgresStore) GetWorkspaceExecutionPolicyOverrides(ctx context.Context, refs []WorkspaceExecutionPolicyRef) (map[WorkspaceExecutionPolicyRef]*WorkspaceExecutionPolicyOverride, error) {
	return s.queryWorkspaceExecutionPolicyOverrides(ctx, "GetWorkspaceExecutionPolicyOverrides", `
		SELECT input.service_id, input.service_version_id,
		       policy.id, policy.service_id, policy.service_version_id,
		       policy.rate_limit, policy.retry_config, policy.timeout_ms, policy.pagination,
		       policy.event_extraction_path, policy.incoming_webhook_config,
		       policy.base_url, policy.server_variables, policy.default_headers,
		       policy.created_at, policy.updated_at
		FROM unnest($1::uuid[], $2::uuid[]) AS input(service_id, service_version_id)
		JOIN fused_workspace_execution_policies policy
		  ON policy.service_id = input.service_id
		 AND policy.service_version_id IS NOT DISTINCT FROM
		     NULLIF(input.service_version_id, '00000000-0000-0000-0000-000000000000'::uuid)`, refs, false)
}

// workspaceExecutionPolicyRefArrays splits service/version ref structs into
// parallel UUID slices aligned for PostgreSQL unnest($1::uuid[], $2::uuid[]).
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

// collectWorkspaceExecutionPolicyOverrides scans exact batch rows without tier merging.
func collectWorkspaceExecutionPolicyOverrides(rows workspaceExecutionPolicyRows, result map[WorkspaceExecutionPolicyRef]*WorkspaceExecutionPolicyOverride) (map[WorkspaceExecutionPolicyRef]*WorkspaceExecutionPolicyOverride, error) {
	for rows.Next() {
		ref, override, err := scanRefWorkspaceExecutionPolicyOverride(rows)
		if err != nil {
			return nil, err
		}
		result[ref] = override
	}
	return result, rows.Err()
}

// collectMergedWorkspaceExecutionPolicyOverrides accumulates both policy tiers
// per ref and field-merges service defaults under version overrides.
func collectMergedWorkspaceExecutionPolicyOverrides(rows workspaceExecutionPolicyRows, result map[WorkspaceExecutionPolicyRef]*WorkspaceExecutionPolicyOverride) (map[WorkspaceExecutionPolicyRef]*WorkspaceExecutionPolicyOverride, error) {
	type tierPair struct {
		serviceDefault  *WorkspaceExecutionPolicyOverride
		versionOverride *WorkspaceExecutionPolicyOverride
	}
	tiers := make(map[WorkspaceExecutionPolicyRef]tierPair)
	for rows.Next() {
		ref, override, err := scanRefWorkspaceExecutionPolicyOverride(rows)
		if err != nil {
			return nil, err
		}
		pair := tiers[ref]
		// Separate base vs version tier explicitly so row order cannot invert precedence.
		if override.ServiceVersionID == nil {
			pair.serviceDefault = override
		} else {
			pair.versionOverride = override
		}
		tiers[ref] = pair
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for ref, pair := range tiers {
		result[ref] = mergeWorkspaceExecutionPolicyTiers(pair.serviceDefault, pair.versionOverride)
	}
	return result, nil
}

// scanRefWorkspaceExecutionPolicyOverride reads one batch row along with its requested ref key.
func scanRefWorkspaceExecutionPolicyOverride(row interface{ Scan(...any) error }) (WorkspaceExecutionPolicyRef, *WorkspaceExecutionPolicyOverride, error) {
	var ref WorkspaceExecutionPolicyRef
	override, err := scanWorkspaceExecutionPolicyOverrideWithPrefix(row, &ref.ServiceID, &ref.ServiceVersionID)
	// Return the partial ref alongside nil override when scanning or decoding fails.
	if err != nil {
		return ref, nil, err
	}
	return ref, override, nil
}

// mergeWorkspaceExecutionPolicyTiers overlays non-nil version-tier fields onto
// the service-default tier and merges DefaultHeaders key-by-key case-insensitively.
func mergeWorkspaceExecutionPolicyTiers(serviceDefault, versionOverride *WorkspaceExecutionPolicyOverride) *WorkspaceExecutionPolicyOverride {
	// Return whichever tier exists directly when only one tier is populated.
	if serviceDefault == nil {
		return versionOverride
	}
	if versionOverride == nil {
		return serviceDefault
	}
	merged := *serviceDefault
	merged.ID = versionOverride.ID
	merged.ServiceID = versionOverride.ServiceID
	merged.ServiceVersionID = versionOverride.ServiceVersionID
	merged.CreatedAt = versionOverride.CreatedAt
	// Surface the latest modification timestamp across both contributing tiers.
	if versionOverride.UpdatedAt.After(merged.UpdatedAt) {
		merged.UpdatedAt = versionOverride.UpdatedAt
	}
	// Each non-nil version field overrides only that field, leaving unset fields inherited.
	if versionOverride.RateLimit != nil {
		merged.RateLimit = versionOverride.RateLimit
	}
	if versionOverride.RetryConfig != nil {
		merged.RetryConfig = versionOverride.RetryConfig
	}
	if versionOverride.TimeoutMs != nil {
		merged.TimeoutMs = versionOverride.TimeoutMs
	}
	if versionOverride.Pagination != nil {
		merged.Pagination = versionOverride.Pagination
	}
	if versionOverride.EventExtractionPath != nil {
		merged.EventExtractionPath = versionOverride.EventExtractionPath
	}
	if versionOverride.IncomingWebhookConfig != nil {
		merged.IncomingWebhookConfig = versionOverride.IncomingWebhookConfig
	}
	if versionOverride.BaseURL != nil {
		merged.BaseURL = versionOverride.BaseURL
	}
	if versionOverride.ServerVariables != nil {
		merged.ServerVariables = versionOverride.ServerVariables
	}
	merged.DefaultHeaders = models.DefaultHeaders(models.MergeDefaultHeaders(serviceDefault.DefaultHeaders, versionOverride.DefaultHeaders))
	return &merged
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

// nullableDefaultHeadersParam passes untyped nil for a nil map so SQL stores
// NULL instead of models.DefaultHeaders.Value()'s JSON "null", while an empty
// non-nil map marshals to "{}" and remains distinguishable on read-back.
func nullableDefaultHeadersParam(headers models.DefaultHeaders) (any, error) {
	if headers == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(headers)
	if err != nil {
		return nil, err
	}
	return encoded, nil
}

// scanWorkspaceExecutionPolicyOverride centralizes positional mapping shared
// by the upsert's RETURNING clause and the effective-row read.
func scanWorkspaceExecutionPolicyOverride(row interface{ Scan(...any) error }) (*WorkspaceExecutionPolicyOverride, error) {
	return scanWorkspaceExecutionPolicyOverrideWithPrefix(row)
}

// scanWorkspaceExecutionPolicyOverrideWithPrefix scans optional leading key
// destinations before the shared policy column sequence and decodes JSONB fields.
func scanWorkspaceExecutionPolicyOverrideWithPrefix(row interface{ Scan(...any) error }, prefix ...any) (*WorkspaceExecutionPolicyOverride, error) {
	var override WorkspaceExecutionPolicyOverride
	var rateLimit, retryConfig, pagination, incomingWebhookConfig, serverVariables, defaultHeaders []byte
	dest := make([]any, 0, len(prefix)+14)
	dest = append(dest, prefix...)
	dest = append(dest, &override.ID, &override.ServiceID, &override.ServiceVersionID,
		&rateLimit, &retryConfig, &override.TimeoutMs, &pagination, &override.EventExtractionPath,
		&incomingWebhookConfig, &override.BaseURL, &serverVariables, &defaultHeaders, &override.CreatedAt, &override.UpdatedAt)
	// Return early on scan errors before attempting to decode unpopulated JSONB buffers.
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	// Reject malformed stored JSONB or invalid pagination configs before returning the row.
	if err := decodeWorkspaceExecutionPolicyJSON(&override, rateLimit, retryConfig, pagination, incomingWebhookConfig, serverVariables, defaultHeaders); err != nil {
		return nil, err
	}
	return &override, nil
}

// decodeWorkspaceExecutionPolicyJSON unmarshals nullable JSONB policy columns
// into override, validating pagination configs and preserving SQL NULL vs {}.
func decodeWorkspaceExecutionPolicyJSON(override *WorkspaceExecutionPolicyOverride, rateLimit, retryConfig, pagination, incomingWebhookConfig, serverVariables, defaultHeaders []byte) error {
	if err := unmarshalIfPresent(rateLimit, &override.RateLimit); err != nil {
		return fmt.Errorf("decode rate_limit: %w", err)
	}
	if err := unmarshalIfPresent(retryConfig, &override.RetryConfig); err != nil {
		return fmt.Errorf("decode retry_config: %w", err)
	}
	if err := unmarshalIfPresent(pagination, &override.Pagination); err != nil {
		return fmt.Errorf("decode pagination: %w", err)
	}
	// Reject invalid persisted pagination configs on read so malformed or stale rows fail closed before execution.
	if override.Pagination != nil {
		if err := paginationpolicy.Validate((*paginationpolicy.Config)(override.Pagination)); err != nil {
			return fmt.Errorf("decode pagination: %w", err)
		}
	}
	if err := unmarshalIfPresent(incomingWebhookConfig, &override.IncomingWebhookConfig); err != nil {
		return fmt.Errorf("decode incoming_webhook_config: %w", err)
	}
	// Leave ServerVariables nil when the column is SQL NULL so unset overrides stay distinct from explicit empty {}.
	if len(serverVariables) > 0 {
		err := json.Unmarshal(serverVariables, &override.ServerVariables)
		if err != nil {
			return fmt.Errorf("decode server_variables: %w", err)
		}
	}
	// Preserve SQL NULL as nil while decoding explicit empty {} as a non-nil empty map.
	if len(defaultHeaders) > 0 {
		if err := json.Unmarshal(defaultHeaders, &override.DefaultHeaders); err != nil {
			return fmt.Errorf("decode default_headers: %w", err)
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
