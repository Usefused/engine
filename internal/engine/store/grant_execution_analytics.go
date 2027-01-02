package store

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// serviceTargetExpr normalizes service, MCP, and A2A targets so @local/ prefixes and
// protocol suffixes group under one canonical service/app slug.
const serviceTargetExpr = `regexp_replace(COALESCE(NULLIF(req.service_slug, ''), NULLIF(regexp_replace(split_part(req.operation, ':', 1), '/(mcp|a2a)$', ''), ''), 'unknown'), '^@local/', '')`

// ExecutionAnalyticsFilter scopes execution analytics and log queries optionally by Execution Grant
// and an inclusive created_at timestamp window.
type ExecutionAnalyticsFilter struct {
	GrantID   *uuid.UUID
	StartDate *time.Time
	EndDate   *time.Time
}

// GrantExecutionBreakdown aggregates call volume, error counts, action-required prompts,
// and p95 latency for one service, operation, transport, Grant, or bucket dimension.
type GrantExecutionBreakdown struct {
	Key                 string
	Label               string
	TotalCalls          int
	FailedCalls         int
	ActionRequiredCalls int
	P95LatencyMs        int
}

// GrantExecutionAnalytics summarizes execution telemetry recorded across a workspace or one Execution Grant.
type GrantExecutionAnalytics struct {
	TotalCalls          int
	SuccessfulCalls     int
	FailedCalls         int
	ActionRequiredCalls int
	AverageLatencyMs    int
	P95LatencyMs        int
	ByService           []GrantExecutionBreakdown
	ByOperation         []GrantExecutionBreakdown
	ByTransport         []GrantExecutionBreakdown
	ByGrant             []GrantExecutionBreakdown
	ByBucket            []GrantExecutionBreakdown
	MostFailedService   *GrantExecutionBreakdown
}

// GrantExecutionAnalyticsRepository exposes read-only aggregate analytics and paginated
// execution logs scoped either to the entire workspace or to a single Execution Grant.
type GrantExecutionAnalyticsRepository interface {
	GetExecutionAnalytics(ctx context.Context, filter ExecutionAnalyticsFilter) (*GrantExecutionAnalytics, error)
	ListExecutionLogs(ctx context.Context, filter ExecutionAnalyticsFilter, status, search string, limit, offset int) ([]ExecutionRequestRecord, int, error)
	GetGrantExecutionAnalytics(ctx context.Context, grantID uuid.UUID) (*GrantExecutionAnalytics, error)
	ListGrantExecutionLogs(ctx context.Context, grantID uuid.UUID, status, search string, limit, offset int) ([]ExecutionRequestRecord, int, error)
}

var _ GrantExecutionAnalyticsRepository = (*postgresExecutionRequests)(nil)

// recordExecutionAnalyticsSpanScope attaches low-cardinality scope metadata to an analytics telemetry span.
func recordExecutionAnalyticsSpanScope(span trace.Span, filter ExecutionAnalyticsFilter) {
	// Tag Grant-scoped spans with the Grant UUID while keeping workspace scans free of raw timestamps.
	if filter.GrantID != nil {
		span.SetAttributes(
			attribute.String("scope", "grant"),
			attribute.String("grant.id", filter.GrantID.String()),
		)
		return
	}
	span.SetAttributes(attribute.String("scope", "workspace"))
}

// buildExecutionAnalyticsWhere builds a parameterized SQL predicate list (without leading WHERE)
// and positional arguments for optional Grant and created_at range filters on fused_execution_requests.
func buildExecutionAnalyticsWhere(alias string, filter ExecutionAnalyticsFilter) (string, []any) {
	prefix := ""
	// Qualify columns with the table alias whenever callers alias fused_execution_requests in joins.
	if alias != "" {
		prefix = alias + "."
	}
	conds := make([]string, 0, 3)
	args := make([]any, 0, 3)
	// Restrict rows to one Execution Grant when callers supply a Grant filter.
	if filter.GrantID != nil {
		args = append(args, *filter.GrantID)
		conds = append(conds, fmt.Sprintf("%sgrant_id = $%d", prefix, len(args)))
	}
	// Apply an inclusive UTC lower bound when a start timestamp is present.
	if filter.StartDate != nil {
		args = append(args, filter.StartDate.UTC())
		conds = append(conds, fmt.Sprintf("%screated_at >= $%d", prefix, len(args)))
	}
	// Apply an inclusive UTC upper bound when an end timestamp is present.
	if filter.EndDate != nil {
		args = append(args, filter.EndDate.UTC())
		conds = append(conds, fmt.Sprintf("%screated_at <= $%d", prefix, len(args)))
	}
	// Return a tautology when unbounded so callers can unconditionally append AND predicates.
	if len(conds) == 0 {
		return "TRUE", args
	}
	return strings.Join(conds, " AND "), args
}

// GetGrantExecutionAnalytics delegates single-Grant analytics to GetExecutionAnalytics.
func (r *postgresExecutionRequests) GetGrantExecutionAnalytics(ctx context.Context, grantID uuid.UUID) (*GrantExecutionAnalytics, error) {
	return r.GetExecutionAnalytics(ctx, ExecutionAnalyticsFilter{GrantID: &grantID})
}

// GetExecutionAnalytics computes call totals, latency percentiles, and multi-dimensional
// breakdowns from fused_execution_requests for either one Grant or the entire workspace.
func (r *postgresExecutionRequests) GetExecutionAnalytics(ctx context.Context, filter ExecutionAnalyticsFilter) (*GrantExecutionAnalytics, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.execution_request.analytics")
	defer span.End()
	recordExecutionAnalyticsSpanScope(span, filter)

	out := &GrantExecutionAnalytics{
		ByService:   []GrantExecutionBreakdown{},
		ByOperation: []GrantExecutionBreakdown{},
		ByTransport: []GrantExecutionBreakdown{},
		ByGrant:     []GrantExecutionBreakdown{},
		ByBucket:    []GrantExecutionBreakdown{},
	}
	// Reject explicit nil grant UUID filters early without querying PostgreSQL.
	if filter.GrantID != nil && *filter.GrantID == uuid.Nil {
		return out, nil
	}

	wherePred, args := buildExecutionAnalyticsWhere("req", filter)
	var avgMs, p95Ms float64
	err := r.db.QueryRow(ctx, `
		SELECT
			COUNT(*)::int,
			COUNT(*) FILTER (WHERE req.status = 'completed')::int,
			COUNT(*) FILTER (WHERE req.status IN ('failed', 'indeterminate'))::int,
			COUNT(*) FILTER (WHERE req.status = 'action_required')::int,
			COALESCE(AVG(GREATEST(EXTRACT(EPOCH FROM (req.completed_at - req.created_at)) * 1000.0, 0)) FILTER (WHERE req.completed_at IS NOT NULL), 0),
			COALESCE(PERCENTILE_CONT(0.95) WITHIN GROUP (ORDER BY GREATEST(EXTRACT(EPOCH FROM (req.completed_at - req.created_at)) * 1000.0, 0)) FILTER (WHERE req.completed_at IS NOT NULL), 0)
		FROM fused_execution_requests req
		WHERE `+wherePred, args...,
	).Scan(&out.TotalCalls, &out.SuccessfulCalls, &out.FailedCalls, &out.ActionRequiredCalls, &avgMs, &p95Ms)
	// Propagate storage query failures rather than fabricating zeroed analytics.
	if err != nil {
		return nil, fmt.Errorf("query execution analytics summary: %w", err)
	}
	out.AverageLatencyMs = int(math.Round(avgMs))
	out.P95LatencyMs = int(math.Round(p95Ms))

	// Skip secondary breakdown queries when no executions matched the active filter.
	if out.TotalCalls == 0 {
		return out, nil
	}

	byService, err := r.queryExecutionBreakdown(ctx, filter, "", "", serviceTargetExpr, serviceTargetExpr, "", "", 50)
	// Propagate service breakdown failures rather than returning partial analytics.
	if err != nil {
		return nil, fmt.Errorf("query execution analytics by service: %w", err)
	}
	out.ByService = byService

	// Query the top failing service only when at least one failed or indeterminate execution exists.
	if out.FailedCalls > 0 {
		mostFailed, err := r.queryExecutionBreakdown(
			ctx,
			filter,
			"",
			"",
			serviceTargetExpr,
			serviceTargetExpr,
			"COUNT(*) FILTER (WHERE req.status IN ('failed', 'indeterminate')) > 0",
			"failed_calls DESC, total_calls DESC, grp_key ASC",
			1,
		)
		// Propagate failure-highlight query errors cleanly.
		if err != nil {
			return nil, fmt.Errorf("query execution analytics most failed service: %w", err)
		}
		// Attach the single highest-failure service when a non-empty group is returned.
		if len(mostFailed) > 0 {
			out.MostFailedService = &mostFailed[0]
		}
	}

	byOperation, err := r.queryExecutionBreakdown(ctx, filter, "", "", `COALESCE(NULLIF(req.operation, ''), 'unknown')`, `COALESCE(NULLIF(req.operation, ''), 'unknown')`, "", "", 50)
	// Propagate operation breakdown failures rather than returning partial analytics.
	if err != nil {
		return nil, fmt.Errorf("query execution analytics by operation: %w", err)
	}
	out.ByOperation = byOperation

	byTransport, err := r.queryExecutionBreakdown(ctx, filter, "", "", `COALESCE(NULLIF(req.transport, ''), 'runtime')`, `COALESCE(NULLIF(req.transport, ''), 'runtime')`, "", "", 10)
	// Propagate transport breakdown failures rather than returning partial analytics.
	if err != nil {
		return nil, fmt.Errorf("query execution analytics by transport: %w", err)
	}
	out.ByTransport = byTransport

	byGrant, err := r.queryExecutionBreakdown(
		ctx,
		filter,
		"LEFT JOIN fused_execution_grants g ON g.id = req.grant_id",
		"req.grant_id IS NOT NULL",
		"req.grant_id::text",
		"COALESCE(NULLIF(g.name, ''), req.grant_id::text)",
		"",
		"",
		50,
	)
	// Propagate Grant breakdown failures rather than returning partial analytics.
	if err != nil {
		return nil, fmt.Errorf("query execution analytics by grant: %w", err)
	}
	out.ByGrant = byGrant

	byBucket, err := r.queryExecutionBreakdown(
		ctx,
		filter,
		"LEFT JOIN fused_buckets b ON b.id = req.bucket_id",
		"req.bucket_id IS NOT NULL",
		"req.bucket_id::text",
		"COALESCE(NULLIF(b.name, ''), req.bucket_id::text)",
		"",
		"",
		50,
	)
	// Propagate bucket breakdown failures rather than returning partial analytics.
	if err != nil {
		return nil, fmt.Errorf("query execution analytics by bucket: %w", err)
	}
	out.ByBucket = byBucket

	return out, nil
}

// queryExecutionBreakdown aggregates per-group counts and p95 latency using caller-supplied
// static SQL join, predicate, grouping, HAVING, and ordering expressions.
func (r *postgresExecutionRequests) queryExecutionBreakdown(
	ctx context.Context,
	filter ExecutionAnalyticsFilter,
	extraJoin, extraPred, keyExpr, labelExpr, havingClause, orderBy string,
	limit int,
) ([]GrantExecutionBreakdown, error) {
	wherePred, args := buildExecutionAnalyticsWhere("req", filter)
	// Narrow rows further when a breakdown dimension requires non-null foreign keys.
	if extraPred != "" {
		wherePred += " AND " + extraPred
	}
	// Default to descending call volume with deterministic key tie-breaking when orderBy is omitted.
	if orderBy == "" {
		orderBy = "total_calls DESC, grp_key ASC"
	}
	havingSQL := ""
	// Apply post-aggregation filtering only when callers specify a HAVING clause.
	if havingClause != "" {
		havingSQL = "\n\t\tHAVING " + havingClause
	}
	args = append(args, limit)
	query := `
		SELECT
			` + keyExpr + ` AS grp_key,
			` + labelExpr + ` AS grp_label,
			COUNT(*)::int AS total_calls,
			COUNT(*) FILTER (WHERE req.status IN ('failed', 'indeterminate'))::int AS failed_calls,
			COUNT(*) FILTER (WHERE req.status = 'action_required')::int AS action_required_calls,
			COALESCE(PERCENTILE_CONT(0.95) WITHIN GROUP (ORDER BY GREATEST(EXTRACT(EPOCH FROM (req.completed_at - req.created_at)) * 1000.0, 0)) FILTER (WHERE req.completed_at IS NOT NULL), 0)
		FROM fused_execution_requests req
		` + extraJoin + `
		WHERE ` + wherePred + `
		GROUP BY grp_key, grp_label` + havingSQL + `
		ORDER BY ` + orderBy + fmt.Sprintf("\n\t\tLIMIT $%d", len(args))

	rows, err := r.db.Query(ctx, query, args...)
	// Surface query execution failures immediately without iterating nil rows.
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]GrantExecutionBreakdown, 0)
	for rows.Next() {
		var item GrantExecutionBreakdown
		var p95 float64
		// Abort scanning on column mismatch so partial breakdown items are never exposed.
		if err := rows.Scan(&item.Key, &item.Label, &item.TotalCalls, &item.FailedCalls, &item.ActionRequiredCalls, &p95); err != nil {
			return nil, err
		}
		item.P95LatencyMs = int(math.Round(p95))
		items = append(items, item)
	}
	return items, rows.Err()
}

// ListGrantExecutionLogs delegates single-Grant execution log pagination to ListExecutionLogs.
func (r *postgresExecutionRequests) ListGrantExecutionLogs(ctx context.Context, grantID uuid.UUID, status, search string, limit, offset int) ([]ExecutionRequestRecord, int, error) {
	return r.ListExecutionLogs(ctx, ExecutionAnalyticsFilter{GrantID: &grantID}, status, search, limit, offset)
}

// ListExecutionLogs returns one reverse-chronological page of execution receipts scoped by
// ExecutionAnalyticsFilter, with optional status filtering and case-insensitive substring search
// across execution ID, operation, service, transport, error fields, and Execution Grant name.
func (r *postgresExecutionRequests) ListExecutionLogs(ctx context.Context, filter ExecutionAnalyticsFilter, status, search string, limit, offset int) ([]ExecutionRequestRecord, int, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.store.execution_request.logs")
	defer span.End()
	recordExecutionAnalyticsSpanScope(span, filter)

	// Return empty results immediately when callers filter explicitly by a nil grant UUID.
	if filter.GrantID != nil && *filter.GrantID == uuid.Nil {
		return []ExecutionRequestRecord{}, 0, nil
	}
	// Clamp pagination bounds defensively so callers cannot request unbounded scans.
	if limit <= 0 || limit > 100 {
		limit = 10
	}
	// Prevent negative pagination offsets from causing SQL errors.
	if offset < 0 {
		offset = 0
	}

	wherePred, args := buildExecutionAnalyticsWhere("req", filter)
	normalizedStatus := strings.ToLower(strings.TrimSpace(status))
	// Map logical UI filter tabs onto canonical persisted execution_requests statuses.
	switch normalizedStatus {
	case "", "all":
	case "completed", "success":
		wherePred += " AND req.status = 'completed'"
	case "failed":
		wherePred += " AND req.status IN ('failed', 'indeterminate')"
	case "action_required":
		wherePred += " AND req.status = 'action_required'"
	default:
		args = append(args, normalizedStatus)
		wherePred += fmt.Sprintf(" AND req.status = $%d", len(args))
	}

	trimmedSearch := strings.TrimSpace(search)
	// Match substring queries across execution identity, operation/service, transport, error diagnostics, and Grant name.
	if trimmedSearch != "" {
		args = append(args, "%"+trimmedSearch+"%")
		argPos := len(args)
		wherePred += fmt.Sprintf(
			" AND (req.execution_id::text ILIKE $%d OR req.operation ILIKE $%d OR req.service_slug ILIKE $%d OR req.transport ILIKE $%d OR COALESCE(req.error_code, '') ILIKE $%d OR COALESCE(req.error_message, '') ILIKE $%d OR EXISTS (SELECT 1 FROM fused_execution_grants g WHERE g.id = req.grant_id AND g.name ILIKE $%d))",
			argPos, argPos, argPos, argPos, argPos, argPos, argPos,
		)
	}

	var total int
	// Count all matching executions first so callers receive an accurate pagination total.
	if err := r.db.QueryRow(ctx, "SELECT COUNT(*)::int FROM fused_execution_requests req WHERE "+wherePred, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count execution logs: %w", err)
	}
	// Skip the row query when no matching executions exist.
	if total == 0 {
		return []ExecutionRequestRecord{}, 0, nil
	}

	args = append(args, limit, offset)
	query := `SELECT ` + executionRequestSelectColumns + `
		FROM fused_execution_requests req WHERE ` + wherePred + fmt.Sprintf(" ORDER BY req.created_at DESC, req.execution_id DESC LIMIT $%d OFFSET $%d", len(args)-1, len(args))
	rows, err := r.db.Query(ctx, query, args...)
	// Surface storage query failures cleanly without attempting to read nil rows.
	if err != nil {
		return nil, 0, fmt.Errorf("list execution logs: %w", err)
	}
	defer rows.Close()

	items := make([]ExecutionRequestRecord, 0, limit)
	for rows.Next() {
		rec, err := scanExecutionRequest(rows)
		// Abort scanning on row decode errors so corrupt partial pages are never returned.
		if err != nil {
			return nil, 0, fmt.Errorf("scan execution log: %w", err)
		}
		items = append(items, *rec)
	}
	return items, total, rows.Err()
}
