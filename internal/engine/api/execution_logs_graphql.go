package api

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
	"github.com/graphql-go/graphql"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

// executionLogGraphQLType exposes metadata and attribution for one runtime or MCP execution
// without returning raw request inputs or response outputs.
var executionLogGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "ExecutionLog",
	Fields: graphql.Fields{
		"execution_id":       &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"operation":          &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"kind":               &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"version":            &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"transport":          &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"service_id":         &graphql.Field{Type: graphql.String},
		"service_slug":       &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"status":             &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"status_code":        &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"attempt":            &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"principal_id":       &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"grant_id":           &graphql.Field{Type: graphql.String},
		"grant_name":         &graphql.Field{Type: graphql.String},
		"token_id":           &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"parent_token_id":    &graphql.Field{Type: graphql.String},
		"bucket_id":          &graphql.Field{Type: graphql.String},
		"bucket_name":        &graphql.Field{Type: graphql.String},
		"auth_connection_id": &graphql.Field{Type: graphql.String},
		"error_code":              &graphql.Field{Type: graphql.String},
		"error_message":           &graphql.Field{Type: graphql.String},
		"error_retryable":         &graphql.Field{Type: graphql.NewNonNull(graphql.Boolean)},
		"action_required_type":    &graphql.Field{Type: graphql.String},
		"action_required_reason":  &graphql.Field{Type: graphql.String},
		"action_required_service": &graphql.Field{Type: graphql.String},
		"has_input":               &graphql.Field{Type: graphql.NewNonNull(graphql.Boolean)},
		"has_output":         &graphql.Field{Type: graphql.NewNonNull(graphql.Boolean)},
		"created_at":         &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"completed_at":       &graphql.Field{Type: graphql.String},
		"latency_ms":         &graphql.Field{Type: graphql.Int},
		"provider_latency_ms": &graphql.Field{Type: graphql.Int},
		"engine_latency_ms":   &graphql.Field{Type: graphql.Int},
	},
})

// executionLogPayloadGraphQLType exposes raw persisted input, output, selector, and pagination
// JSON for one execution strictly to callers holding execution.payload.read.
var executionLogPayloadGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "ExecutionLogPayload",
	Fields: graphql.Fields{
		"execution_id":    &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"input_json":      &graphql.Field{Type: graphql.String},
		"output_json":     &graphql.Field{Type: graphql.String},
		"selector_json":   &graphql.Field{Type: graphql.String},
		"pagination_json": &graphql.Field{Type: graphql.String},
	},
})

// executionLogGraphQLField resolves metadata and attribution for one execution_id under audit.read.
func executionLogGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{
		Type: executionLogGraphQLType,
		Args: graphql.FieldConfigArgument{
			"execution_id": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.ID)},
		},
		Resolve: func(p graphql.ResolveParams) (interface{}, error) {
			ctx, span := otel.Tracer("engine").Start(p.Context, "engine.graphql.execution_log.get")
			defer span.End()

			actor, ok := accesscontrol.ActorFromContext(ctx)
			// Execution log metadata reads require an authenticated control-plane actor.
			if !ok || actor.WorkspaceID == uuid.Nil {
				return nil, accesscontrol.ErrAuthenticationRequired
			}
			// Re-verify audit.read defensively inside the resolver as well as in GraphQL policy middleware.
			if err := (accesscontrol.SnapshotAuthorizer{}).CheckAll(ctx, actor, accesscontrol.Requirement{
				Permission: accesscontrol.PermissionAuditRead,
				Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: actor.WorkspaceID},
			}); err != nil {
				return nil, err
			}

			executionID, err := parseExecutionLogIDArg(p.Args["execution_id"])
			// Reject malformed or nil execution IDs cleanly before querying storage.
			if err != nil {
				return nil, err
			}
			span.SetAttributes(attribute.String("execution.id", executionID.String()))

			repo := executionRequestRepoFrom(s)
			// Fail closed when durable execution-request storage is unavailable.
			if repo == nil {
				return nil, errors.New("execution log storage is unavailable")
			}
			rec, err := repo.Snapshot(ctx, executionID)
			// Missing or expired executions return GraphQL null rather than a 500 error.
			if errors.Is(err, store.ErrExecutionRequestNotFound) {
				return nil, nil
			}
			// Surface unexpected storage errors cleanly without leaking internal SQL details.
			if err != nil {
				slog.ErrorContext(ctx, "failed to load execution log via GraphQL", slog.String("error_code", "execution_log_get_failed"))
				return nil, errors.New("failed to load execution log")
			}
			return projectExecutionLogGraphQL(ctx, s, *rec), nil
		},
	}
}

// executionLogPayloadGraphQLField resolves raw request input and response output JSON for one
// execution_id strictly when the caller holds both audit.read and execution.payload.read.
func executionLogPayloadGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{
		Type: executionLogPayloadGraphQLType,
		Args: graphql.FieldConfigArgument{
			"execution_id": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.ID)},
		},
		Resolve: func(p graphql.ResolveParams) (interface{}, error) {
			ctx, span := otel.Tracer("engine").Start(p.Context, "engine.graphql.execution_log.payload")
			defer span.End()

			actor, ok := accesscontrol.ActorFromContext(ctx)
			// Payload reveal requires an authenticated control-plane actor.
			if !ok || actor.WorkspaceID == uuid.Nil {
				return nil, accesscontrol.ErrAuthenticationRequired
			}
			// Enforce both audit.read and explicit execution.payload.read fail-closed at workspace scope.
			if err := (accesscontrol.SnapshotAuthorizer{}).CheckAll(ctx, actor,
				accesscontrol.Requirement{
					Permission: accesscontrol.PermissionAuditRead,
					Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: actor.WorkspaceID},
				},
				accesscontrol.Requirement{
					Permission: accesscontrol.PermissionExecutionPayloadRead,
					Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: actor.WorkspaceID},
				},
			); err != nil {
				return nil, err
			}

			executionID, err := parseExecutionLogIDArg(p.Args["execution_id"])
			// Reject malformed or nil execution IDs cleanly before querying storage.
			if err != nil {
				return nil, err
			}
			span.SetAttributes(
				attribute.String("execution.id", executionID.String()),
				attribute.Bool("execution.payload_revealed", true),
			)

			repo := executionRequestRepoFrom(s)
			// Fail closed when durable execution-request storage is unavailable.
			if repo == nil {
				return nil, errors.New("execution log storage is unavailable")
			}
			rec, err := repo.Snapshot(ctx, executionID)
			// Missing or expired executions return GraphQL null rather than an existence error.
			if errors.Is(err, store.ErrExecutionRequestNotFound) {
				return nil, nil
			}
			// Surface unexpected storage failures without leaking SQL diagnostics.
			if err != nil {
				slog.ErrorContext(ctx, "failed to load execution log payload via GraphQL", slog.String("error_code", "execution_log_payload_failed"))
				return nil, errors.New("failed to load execution log payload")
			}

			slog.InfoContext(ctx, "Execution log payload revealed",
				slog.String("execution_id", executionID.String()),
				slog.String("subject_id", actor.SubjectID.String()),
				slog.String("operation", rec.Operation),
			)
			return projectExecutionLogPayloadGraphQL(*rec), nil
		},
	}
}

// executionRequestRepoFrom unwraps an ExecutionRequestRepository when the configured store supports it.
func executionRequestRepoFrom(s store.Store) store.ExecutionRequestRepository {
	// Return nil cleanly when store is nil or does not expose durable execution requests.
	if s == nil {
		return nil
	}
	reqStore, ok := s.(store.ExecutionRequestStore)
	if !ok {
		return nil
	}
	return reqStore.ExecutionRequests()
}

// parseExecutionLogIDArg validates a GraphQL execution_id argument as a non-nil UUID.
func parseExecutionLogIDArg(raw any) (uuid.UUID, error) {
	str, _ := raw.(string)
	parsed, err := uuid.Parse(strings.TrimSpace(str))
	// Reject non-UUID or nil execution identifiers before touching storage.
	if err != nil || parsed == uuid.Nil {
		return uuid.Nil, errors.New("execution_id must be a valid UUID")
	}
	return parsed, nil
}

// projectExecutionLogGraphQL maps a persisted ExecutionRequestRecord into the secret-free ExecutionLog DTO,
// opportunistically resolving human-readable bucket and grant names when available.
func projectExecutionLogGraphQL(ctx context.Context, s store.Store, rec store.ExecutionRequestRecord) map[string]interface{} {
	var bucketName any
	// Resolve human-readable bucket name opportunistically without failing the log lookup if deleted.
	if s != nil && rec.BucketID != nil && *rec.BucketID != uuid.Nil {
		if bucket, err := s.GetBucket(ctx, *rec.BucketID); err == nil && bucket != nil && bucket.Name != "" {
			bucketName = bucket.Name
		}
	}
	var grantName any
	// Resolve human-readable Execution Grant name opportunistically without failing the log lookup if deleted.
	if rec.GrantID != nil && *rec.GrantID != uuid.Nil {
		if grantStore := executionGrantStoreFrom(s); grantStore != nil {
			if grant, err := grantStore.GetExecutionGrant(ctx, rec.GrantID.String()); err == nil && grant != nil && grant.Name != "" {
				grantName = grant.Name
			}
		}
	}

	var completedAt any
	var latencyMS any
	var providerLatencyMS any
	var engineLatencyMS any
	// Compute wall-clock execution duration only when a completion timestamp was recorded.
	if rec.CompletedAt != nil && !rec.CompletedAt.IsZero() {
		completed := rec.CompletedAt.UTC()
		completedAt = completed.Format(time.RFC3339Nano)
		elapsed := completed.Sub(rec.CreatedAt.UTC()).Milliseconds()
		// Clamp negative clock-skew deltas to zero so latency is never negative.
		if elapsed < 0 {
			elapsed = 0
		}
		totalMs := int(elapsed)
		latencyMS = totalMs
		// Derive Engine overhead strictly when upstream provider round-trip time was measured.
		if rec.ProviderLatencyMs != nil {
			provMs := *rec.ProviderLatencyMs
			// Clamp negative or clock-skewed provider latency inside [0, totalMs].
			if provMs < 0 {
				provMs = 0
			}
			if provMs > totalMs {
				provMs = totalMs
			}
			providerLatencyMS = provMs
			engineLatencyMS = totalMs - provMs
		}
	} else if rec.ProviderLatencyMs != nil {
		// Preserve measured provider latency even if completion timestamp was omitted.
		provMs := *rec.ProviderLatencyMs
		if provMs < 0 {
			provMs = 0
		}
		providerLatencyMS = provMs
	}

	transport := strings.TrimSpace(rec.Transport)
	// Default legacy rows written before transport tagging to runtime.
	if transport == "" {
		transport = "runtime"
	}

	var errCode any
	// Expose structured error code only when present.
	if strings.TrimSpace(rec.ErrorCode) != "" {
		errCode = rec.ErrorCode
	}
	var errMessage any
	// Expose bounded error message only when present.
	if strings.TrimSpace(rec.ErrorMessage) != "" {
		errMessage = rec.ErrorMessage
	}

	var actionType, actionReason, actionService any
	// Surface secret-free action_required summary (omitting one-time OAuth URLs) so auditors know why execution paused.
	if action := unmarshalOptionalActionRequired(rec.ActionRequired); action != nil {
		actionType = action.Type
		actionReason = action.Reason
		actionService = action.Service
	}

	return map[string]interface{}{
		"execution_id":            rec.ExecutionID.String(),
		"operation":               rec.Operation,
		"kind":                    rec.OperationKind,
		"version":                 rec.OperationVersion,
		"transport":               transport,
		"service_id":              optionalUUIDPtrGraphQLValue(rec.ServiceID),
		"service_slug":            rec.ServiceSlug,
		"status":                  rec.Status,
		"status_code":             rec.StatusCode,
		"attempt":                 rec.Attempt,
		"principal_id":            rec.PrincipalID.String(),
		"grant_id":                optionalUUIDPtrGraphQLValue(rec.GrantID),
		"grant_name":              grantName,
		"token_id":                rec.TokenID.String(),
		"parent_token_id":         optionalUUIDPtrGraphQLValue(rec.ParentTokenID),
		"bucket_id":               optionalUUIDPtrGraphQLValue(rec.BucketID),
		"bucket_name":             bucketName,
		"auth_connection_id":      optionalUUIDPtrGraphQLValue(rec.AuthConnectionID),
		"error_code":              errCode,
		"error_message":           errMessage,
		"error_retryable":         rec.ErrorRetryable,
		"action_required_type":    actionType,
		"action_required_reason":  actionReason,
		"action_required_service": actionService,
		"has_input":               len(rec.CanonicalInput) > 0,
		"has_output":              len(rec.OutputJSON) > 0,
		"created_at":              rec.CreatedAt.UTC().Format(time.RFC3339Nano),
		"completed_at":            completedAt,
		"latency_ms":              latencyMS,
		"provider_latency_ms":     providerLatencyMS,
		"engine_latency_ms":       engineLatencyMS,
	}
}

// projectExecutionLogPayloadGraphQL maps persisted raw payload bytes into nullable JSON strings.
func projectExecutionLogPayloadGraphQL(rec store.ExecutionRequestRecord) map[string]interface{} {
	return map[string]interface{}{
		"execution_id":    rec.ExecutionID.String(),
		"input_json":      optionalRawJSONString(rec.CanonicalInput),
		"output_json":     optionalRawJSONString(rec.OutputJSON),
		"selector_json":   optionalRawJSONString(rec.RequestSelector),
		"pagination_json": optionalRawJSONString(rec.RequestPagination),
	}
}

// optionalRawJSONString converts non-empty JSON bytes into a GraphQL string or nil when absent.
func optionalRawJSONString(raw []byte) any {
	// Return GraphQL null when no payload bytes were persisted.
	if len(raw) == 0 {
		return nil
	}
	return string(raw)
}
