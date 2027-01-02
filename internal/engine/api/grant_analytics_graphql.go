package api

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/graphql-go/graphql"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
)

var grantExecutionBreakdownGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "GrantExecutionBreakdown",
	Fields: graphql.Fields{
		"key":                   &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"label":                 &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"total_calls":           &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"failed_calls":          &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"action_required_calls": &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"p95_latency_ms":        &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
	},
})

var grantExecutionAnalyticsGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "GrantExecutionAnalytics",
	Fields: graphql.Fields{
		"total_calls":           &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"successful_calls":      &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"failed_calls":          &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"action_required_calls": &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"average_latency_ms":    &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"p95_latency_ms":        &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"by_service":            &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(grantExecutionBreakdownGraphQLType)))},
		"by_operation":          &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(grantExecutionBreakdownGraphQLType)))},
		"by_transport":          &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(grantExecutionBreakdownGraphQLType)))},
		"by_grant":              &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(grantExecutionBreakdownGraphQLType)))},
		"by_bucket":             &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(grantExecutionBreakdownGraphQLType)))},
		"most_failed_service":   &graphql.Field{Type: grantExecutionBreakdownGraphQLType},
	},
})

var grantExecutionLogPageGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "GrantExecutionLogPage",
	Fields: graphql.Fields{
		"items": &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(executionLogGraphQLType)))},
		"total": &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
	},
})

// authorizeExecutionAnalyticsRequest enforces workspace audit.read, optional Grant visibility
// (preserving existence-oracle suppression), and bounded RFC3339 time filters for analytics and logs.
func authorizeExecutionAnalyticsRequest(ctx context.Context, s store.Store, p graphql.ResolveParams) (store.ExecutionAnalyticsFilter, store.GrantExecutionAnalyticsRepository, error) {
	actor, ok := accesscontrol.ActorFromContext(ctx)
	// Require an authenticated control-plane actor before touching Grant or audit storage.
	if !ok || actor.WorkspaceID == uuid.Nil {
		return store.ExecutionAnalyticsFilter{}, nil, accesscontrol.ErrAuthenticationRequired
	}
	// Re-verify audit.read defensively inside the resolver as well as in GraphQL policy middleware.
	if err := (accesscontrol.SnapshotAuthorizer{}).CheckAll(ctx, actor, accesscontrol.Requirement{
		Permission: accesscontrol.PermissionAuditRead,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: actor.WorkspaceID},
	}); err != nil {
		return store.ExecutionAnalyticsFilter{}, nil, err
	}

	var filter store.ExecutionAnalyticsFilter
	ref := normalizeGrantRefParam(graphQLStringArg(p, "grant"))
	// Enforce Grant existence and visibility boundaries only when callers narrow to a single Grant.
	if ref != "" {
		grantStore := executionGrantStoreFrom(s)
		// Fail closed when Execution Grant persistence is unavailable.
		if grantStore == nil {
			return store.ExecutionAnalyticsFilter{}, nil, errors.New("execution grant storage is unavailable")
		}
		const errGrantAnalyticsForbidden = "forbidden: you do not have permission to view analytics for this execution grant"
		grant, err := grantStore.GetExecutionGrant(ctx, ref)
		// Map missing Grants while suppressing existence oracles for non-workspace Grant readers.
		if errors.Is(err, store.ErrExecutionGrantNotFound) {
			// Suppress Grant name/UUID existence oracles for callers lacking workspace Grant visibility.
			if !actorHasWorkspaceGrantRead(ctx, actor) {
				return store.ExecutionAnalyticsFilter{}, nil, errors.New(errGrantAnalyticsForbidden)
			}
			return store.ExecutionAnalyticsFilter{}, nil, errors.New("execution grant not found")
		}
		// Surface unexpected Grant storage failures cleanly without exposing SQL diagnostics.
		if err != nil {
			slog.ErrorContext(ctx, "failed to load execution grant for analytics", slog.String("error_code", "grant_analytics_grant_load_failed"))
			return store.ExecutionAnalyticsFilter{}, nil, errors.New("failed to load execution grant")
		}
		visible, err := actorCanViewGrant(ctx, s, actor, *grant)
		// Fail closed when Grant visibility authorization cannot be evaluated.
		if err != nil {
			slog.ErrorContext(ctx, "failed to verify grant visibility for analytics", slog.String("error_code", "grant_analytics_visibility_failed"))
			return store.ExecutionAnalyticsFilter{}, nil, errors.New("failed to authorize execution grant visibility")
		}
		// Enforce the exact same Grant visibility boundary as executionGrant / executionGrantApprovals.
		if !visible {
			return store.ExecutionAnalyticsFilter{}, nil, errors.New(errGrantAnalyticsForbidden)
		}
		grantID := grant.ID
		filter.GrantID = &grantID
	}

	startDate, err := parseOptionalRFC3339(strings.TrimSpace(graphQLStringArg(p, "start_date")))
	// Reject malformed start_date timestamps before querying storage.
	if err != nil {
		return store.ExecutionAnalyticsFilter{}, nil, errors.New("invalid start_date")
	}
	endDate, err := parseOptionalRFC3339(strings.TrimSpace(graphQLStringArg(p, "end_date")))
	// Reject malformed end_date timestamps before querying storage.
	if err != nil {
		return store.ExecutionAnalyticsFilter{}, nil, errors.New("invalid end_date")
	}
	// Enforce chronological ordering and a 90-day reporting scan ceiling whenever a start bound is given.
	if startDate != nil && endDate != nil {
		// Reject empty or reversed windows that can never match valid rows.
		if !startDate.Before(*endDate) {
			return store.ExecutionAnalyticsFilter{}, nil, errors.New("start_date must be before end_date")
		}
		// Bound caller-selected scans to 90 days to protect PostgreSQL analytics performance.
		if endDate.Sub(*startDate) > 90*24*time.Hour {
			return store.ExecutionAnalyticsFilter{}, nil, errors.New("activity range cannot exceed 90 days")
		}
	} else if startDate != nil {
		// Cap open-ended start_date windows against the current UTC clock (allowing 1 day of clock skew).
		if time.Now().UTC().Sub(*startDate) > 91*24*time.Hour {
			return store.ExecutionAnalyticsFilter{}, nil, errors.New("activity range cannot exceed 90 days")
		}
	}
	filter.StartDate = startDate
	filter.EndDate = endDate

	repo := executionRequestRepoFrom(s)
	analyticsRepo, ok := repo.(store.GrantExecutionAnalyticsRepository)
	// Fail closed when execution request analytics storage is unavailable.
	if !ok || analyticsRepo == nil {
		return store.ExecutionAnalyticsFilter{}, nil, errors.New("grant analytics storage is unavailable")
	}
	return filter, analyticsRepo, nil
}

// setGraphQLAnalyticsSpanScope tags GraphQL analytics spans with Grant or workspace scope
// without exposing raw caller-selected timestamps as high-cardinality attributes.
func setGraphQLAnalyticsSpanScope(span trace.Span, filter store.ExecutionAnalyticsFilter) {
	// Include grant.id only when the query was scoped to a single Execution Grant.
	if filter.GrantID != nil {
		span.SetAttributes(
			attribute.String("scope", "grant"),
			attribute.String("grant.id", filter.GrantID.String()),
		)
		return
	}
	span.SetAttributes(attribute.String("scope", "workspace"))
}

// projectGrantBreakdownItemGraphQL converts one store breakdown row into a GraphQL wire object.
func projectGrantBreakdownItemGraphQL(row store.GrantExecutionBreakdown) map[string]any {
	return map[string]any{
		"key":                   row.Key,
		"label":                 row.Label,
		"total_calls":           row.TotalCalls,
		"failed_calls":          row.FailedCalls,
		"action_required_calls": row.ActionRequiredCalls,
		"p95_latency_ms":        row.P95LatencyMs,
	}
}

// projectGrantBreakdownGraphQL converts store breakdown rows into GraphQL wire objects.
func projectGrantBreakdownGraphQL(rows []store.GrantExecutionBreakdown) []map[string]any {
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out = append(out, projectGrantBreakdownItemGraphQL(row))
	}
	return out
}

// projectOptionalGrantBreakdownGraphQL maps a nullable breakdown pointer into a GraphQL object or untyped nil.
func projectOptionalGrantBreakdownGraphQL(row *store.GrantExecutionBreakdown) any {
	// Return untyped nil so graphql-go serializes missing highlights as JSON null rather than an empty object.
	if row == nil {
		return nil
	}
	return projectGrantBreakdownItemGraphQL(*row)
}

// grantExecutionAnalyticsGraphQLField resolves aggregate execution analytics for a workspace or one Execution Grant.
func grantExecutionAnalyticsGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(grantExecutionAnalyticsGraphQLType),
		Args: graphql.FieldConfigArgument{
			"grant":      &graphql.ArgumentConfig{Type: graphql.String},
			"start_date": &graphql.ArgumentConfig{Type: graphql.String},
			"end_date":   &graphql.ArgumentConfig{Type: graphql.String},
		},
		Resolve: func(p graphql.ResolveParams) (interface{}, error) {
			ctx, span := otel.Tracer("engine").Start(p.Context, "engine.graphql.grant_execution_analytics.get")
			defer span.End()

			filter, analyticsRepo, err := authorizeExecutionAnalyticsRequest(ctx, s, p)
			// Abort immediately on authorization or filter validation failures.
			if err != nil {
				return nil, err
			}
			setGraphQLAnalyticsSpanScope(span, filter)

			summary, err := analyticsRepo.GetExecutionAnalytics(ctx, filter)
			// Surface unexpected storage errors cleanly without exposing raw SQL details.
			if err != nil {
				slog.ErrorContext(ctx, "failed to load grant execution analytics", slog.String("error_code", "grant_analytics_query_failed"))
				return nil, errors.New("failed to load grant execution analytics")
			}
			return map[string]any{
				"total_calls":           summary.TotalCalls,
				"successful_calls":      summary.SuccessfulCalls,
				"failed_calls":          summary.FailedCalls,
				"action_required_calls": summary.ActionRequiredCalls,
				"average_latency_ms":    summary.AverageLatencyMs,
				"p95_latency_ms":        summary.P95LatencyMs,
				"by_service":            projectGrantBreakdownGraphQL(summary.ByService),
				"by_operation":          projectGrantBreakdownGraphQL(summary.ByOperation),
				"by_transport":          projectGrantBreakdownGraphQL(summary.ByTransport),
				"by_grant":              projectGrantBreakdownGraphQL(summary.ByGrant),
				"by_bucket":             projectGrantBreakdownGraphQL(summary.ByBucket),
				"most_failed_service":   projectOptionalGrantBreakdownGraphQL(summary.MostFailedService),
			}, nil
		},
	}
}

// grantExecutionLogsGraphQLField resolves paginated metadata-only execution logs for a workspace or one Execution Grant.
func grantExecutionLogsGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(grantExecutionLogPageGraphQLType),
		Args: graphql.FieldConfigArgument{
			"grant":      &graphql.ArgumentConfig{Type: graphql.String},
			"start_date": &graphql.ArgumentConfig{Type: graphql.String},
			"end_date":   &graphql.ArgumentConfig{Type: graphql.String},
			"status":     &graphql.ArgumentConfig{Type: graphql.String, DefaultValue: ""},
			"search":     &graphql.ArgumentConfig{Type: graphql.String, DefaultValue: ""},
			"limit":      &graphql.ArgumentConfig{Type: graphql.Int, DefaultValue: 10},
			"offset":     &graphql.ArgumentConfig{Type: graphql.Int, DefaultValue: 0},
		},
		Resolve: func(p graphql.ResolveParams) (interface{}, error) {
			ctx, span := otel.Tracer("engine").Start(p.Context, "engine.graphql.grant_execution_logs.list")
			defer span.End()

			filter, analyticsRepo, err := authorizeExecutionAnalyticsRequest(ctx, s, p)
			// Abort immediately on authorization or filter validation failures.
			if err != nil {
				return nil, err
			}
			setGraphQLAnalyticsSpanScope(span, filter)

			status, _ := p.Args["status"].(string)
			search, _ := p.Args["search"].(string)
			limit, _ := p.Args["limit"].(int)
			offset, _ := p.Args["offset"].(int)
			// Clamp limit and offset defensively at the GraphQL boundary.
			if limit <= 0 || limit > 100 {
				limit = 10
			}
			// Guard against negative pagination offsets.
			if offset < 0 {
				offset = 0
			}

			records, total, err := analyticsRepo.ListExecutionLogs(ctx, filter, strings.TrimSpace(status), strings.TrimSpace(search), limit, offset)
			// Surface unexpected storage errors cleanly without exposing raw SQL details.
			if err != nil {
				slog.ErrorContext(ctx, "failed to load grant execution logs", slog.String("error_code", "grant_logs_query_failed"))
				return nil, errors.New("failed to load grant execution logs")
			}
			items := make([]map[string]any, 0, len(records))
			for _, rec := range records {
				items = append(items, projectExecutionLogGraphQL(ctx, s, rec))
			}
			return map[string]any{
				"items": items,
				"total": total,
			}, nil
		},
	}
}
