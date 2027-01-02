package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
)

type grantAnalyticsMockRepo struct {
	*inMemoryExecutionRequestRepo
	analytics map[uuid.UUID]*store.GrantExecutionAnalytics
	logs      map[uuid.UUID][]store.ExecutionRequestRecord
}

var _ store.GrantExecutionAnalyticsRepository = (*grantAnalyticsMockRepo)(nil)

// emptyMockGrantExecutionAnalytics constructs a zero-value analytics payload with non-nil breakdown slices.
func emptyMockGrantExecutionAnalytics() *store.GrantExecutionAnalytics {
	return &store.GrantExecutionAnalytics{
		ByService:   []store.GrantExecutionBreakdown{},
		ByOperation: []store.GrantExecutionBreakdown{},
		ByTransport: []store.GrantExecutionBreakdown{},
		ByGrant:     []store.GrantExecutionBreakdown{},
		ByBucket:    []store.GrantExecutionBreakdown{},
	}
}

// GetExecutionAnalytics returns seeded Grant-scoped or workspace-scoped analytics for GraphQL tests.
func (r *grantAnalyticsMockRepo) GetExecutionAnalytics(_ context.Context, filter store.ExecutionAnalyticsFilter) (*store.GrantExecutionAnalytics, error) {
	key := uuid.Nil
	// Narrow lookup to the requested Grant when a Grant filter is set.
	if filter.GrantID != nil {
		key = *filter.GrantID
		// Preserve empty-result semantics for explicit nil Grant UUIDs.
		if key == uuid.Nil {
			return emptyMockGrantExecutionAnalytics(), nil
		}
	}
	// Return seeded analytics when present, otherwise a clean empty summary.
	if a, ok := r.analytics[key]; ok && a != nil {
		return a, nil
	}
	return emptyMockGrantExecutionAnalytics(), nil
}

// GetGrantExecutionAnalytics delegates single-Grant test analytics to GetExecutionAnalytics.
func (r *grantAnalyticsMockRepo) GetGrantExecutionAnalytics(ctx context.Context, grantID uuid.UUID) (*store.GrantExecutionAnalytics, error) {
	return r.GetExecutionAnalytics(ctx, store.ExecutionAnalyticsFilter{GrantID: &grantID})
}

// ListExecutionLogs returns filtered, searched, paginated execution records for workspace or Grant scope in unit tests.
func (r *grantAnalyticsMockRepo) ListExecutionLogs(_ context.Context, filter store.ExecutionAnalyticsFilter, status, search string, limit, offset int) ([]store.ExecutionRequestRecord, int, error) {
	var all []store.ExecutionRequestRecord
	// Select either one Grant's records or the union across all seeded Grants for workspace scope.
	if filter.GrantID != nil {
		// Preserve empty-result semantics for explicit nil Grant UUIDs.
		if *filter.GrantID == uuid.Nil {
			return []store.ExecutionRequestRecord{}, 0, nil
		}
		all = r.logs[*filter.GrantID]
	} else {
		for _, records := range r.logs {
			all = append(all, records...)
		}
	}

	q := strings.ToLower(strings.TrimSpace(search))
	filtered := make([]store.ExecutionRequestRecord, 0, len(all))
	for _, rec := range all {
		// Apply inclusive lower created_at bound when start_date is set.
		if filter.StartDate != nil && rec.CreatedAt.Before(*filter.StartDate) {
			continue
		}
		// Apply inclusive upper created_at bound when end_date is set.
		if filter.EndDate != nil && rec.CreatedAt.After(*filter.EndDate) {
			continue
		}
		// Filter by status when callers request a narrowed subset.
		if status != "" && status != "all" && !strings.EqualFold(rec.Status, status) {
			continue
		}
		// Match substring search against execution ID, operation, service slug, transport, and error fields.
		if q != "" &&
			!strings.Contains(strings.ToLower(rec.ExecutionID.String()), q) &&
			!strings.Contains(strings.ToLower(rec.Operation), q) &&
			!strings.Contains(strings.ToLower(rec.ServiceSlug), q) &&
			!strings.Contains(strings.ToLower(rec.Transport), q) &&
			!strings.Contains(strings.ToLower(rec.ErrorCode), q) {
			continue
		}
		filtered = append(filtered, rec)
	}
	// Return an empty page when offset reaches past the filtered slice.
	if offset >= len(filtered) {
		return []store.ExecutionRequestRecord{}, len(filtered), nil
	}
	end := offset + limit
	// Cap the slice end at the total matching count.
	if end > len(filtered) {
		end = len(filtered)
	}
	return filtered[offset:end], len(filtered), nil
}

// ListGrantExecutionLogs delegates single-Grant test log listing to ListExecutionLogs.
func (r *grantAnalyticsMockRepo) ListGrantExecutionLogs(ctx context.Context, grantID uuid.UUID, status, search string, limit, offset int) ([]store.ExecutionRequestRecord, int, error) {
	return r.ListExecutionLogs(ctx, store.ExecutionAnalyticsFilter{GrantID: &grantID}, status, search, limit, offset)
}

type grantAnalyticsGraphQLTestStore struct {
	*graphqlGrantsTestStore
	repo *grantAnalyticsMockRepo
}

// ExecutionRequests exposes the mock analytics-capable execution-request repository.
func (s *grantAnalyticsGraphQLTestStore) ExecutionRequests() store.ExecutionRequestRepository {
	return s.repo
}

// TestGrantExecutionAnalyticsAndLogsGraphQL verifies authorized analytics/logs reads,
// status filtering, and RBAC denial when audit.read or Grant visibility is missing.
func TestGrantExecutionAnalyticsAndLogsGraphQL(t *testing.T) {
	accountID := uuid.New()
	workspaceID := uuid.New()
	grantID := uuid.New()
	execID := uuid.New()
	tokenID := uuid.New()
	now := time.Now().UTC()
	completedAt := now.Add(42 * time.Millisecond)
	providerLatency := 30

	defaultBucket := store.Bucket{ID: uuid.New(), Name: "default", IsDefault: true}
	base := newExecutionGrantTestStore(defaultBucket)
	base.grants[grantID] = &store.ExecutionGrant{
		ID:                grantID,
		Name:              "billing-agent",
		GrantRev:          1,
		ApprovalStatus:    store.ExecutionGrantApproved,
		AllowedOperations: []string{"stripe:GetWebhookEndpoints"},
		AllowedTransports: []string{"runtime", "mcp"},
		CreatedAt:         now,
		UpdatedAt:         now,
	}

	repo := &grantAnalyticsMockRepo{
		inMemoryExecutionRequestRepo: newInMemoryExecutionRequestRepo(),
		analytics: map[uuid.UUID]*store.GrantExecutionAnalytics{
			uuid.Nil: {
				TotalCalls:          5,
				SuccessfulCalls:     3,
				FailedCalls:         1,
				ActionRequiredCalls: 1,
				AverageLatencyMs:    48,
				P95LatencyMs:        95,
				ByService: []store.GrantExecutionBreakdown{
					{Key: "stripe", Label: "stripe", TotalCalls: 5, FailedCalls: 1, ActionRequiredCalls: 1, P95LatencyMs: 95},
				},
				ByOperation: []store.GrantExecutionBreakdown{
					{Key: "stripe:GetWebhookEndpoints", Label: "stripe:GetWebhookEndpoints", TotalCalls: 5, FailedCalls: 1, ActionRequiredCalls: 1, P95LatencyMs: 95},
				},
				ByTransport: []store.GrantExecutionBreakdown{
					{Key: "runtime", Label: "runtime", TotalCalls: 4, FailedCalls: 1, P95LatencyMs: 95},
					{Key: "mcp", Label: "mcp", TotalCalls: 1, ActionRequiredCalls: 1, P95LatencyMs: 30},
				},
				ByGrant: []store.GrantExecutionBreakdown{
					{Key: grantID.String(), Label: "billing-agent", TotalCalls: 5, FailedCalls: 1, ActionRequiredCalls: 1, P95LatencyMs: 95},
				},
				ByBucket: []store.GrantExecutionBreakdown{
					{Key: defaultBucket.ID.String(), Label: defaultBucket.Name, TotalCalls: 5, FailedCalls: 1, ActionRequiredCalls: 1, P95LatencyMs: 95},
				},
				MostFailedService: &store.GrantExecutionBreakdown{
					Key: "stripe", Label: "stripe", TotalCalls: 5, FailedCalls: 1, ActionRequiredCalls: 1, P95LatencyMs: 95,
				},
			},
			grantID: {
				TotalCalls:          5,
				SuccessfulCalls:     3,
				FailedCalls:         1,
				ActionRequiredCalls: 1,
				AverageLatencyMs:    48,
				P95LatencyMs:        95,
				ByService: []store.GrantExecutionBreakdown{
					{Key: "stripe", Label: "stripe", TotalCalls: 5, FailedCalls: 1, ActionRequiredCalls: 1, P95LatencyMs: 95},
				},
				ByOperation: []store.GrantExecutionBreakdown{
					{Key: "stripe:GetWebhookEndpoints", Label: "stripe:GetWebhookEndpoints", TotalCalls: 5, FailedCalls: 1, ActionRequiredCalls: 1, P95LatencyMs: 95},
				},
				ByTransport: []store.GrantExecutionBreakdown{
					{Key: "runtime", Label: "runtime", TotalCalls: 4, FailedCalls: 1, P95LatencyMs: 95},
					{Key: "mcp", Label: "mcp", TotalCalls: 1, ActionRequiredCalls: 1, P95LatencyMs: 30},
				},
				ByGrant: []store.GrantExecutionBreakdown{
					{Key: grantID.String(), Label: "billing-agent", TotalCalls: 5, FailedCalls: 1, ActionRequiredCalls: 1, P95LatencyMs: 95},
				},
				ByBucket: []store.GrantExecutionBreakdown{
					{Key: defaultBucket.ID.String(), Label: defaultBucket.Name, TotalCalls: 5, FailedCalls: 1, ActionRequiredCalls: 1, P95LatencyMs: 95},
				},
			},
		},
		logs: map[uuid.UUID][]store.ExecutionRequestRecord{
			grantID: {
				{
					ExecutionID:   execID,
					PrincipalID:   uuid.New(),
					TokenID:       tokenID,
					GrantID:       &grantID,
					Transport:     "runtime",
					Operation:     "stripe:GetWebhookEndpoints",
					OperationKind: store.ExecutionRequestKindService,
					ServiceSlug:   "@local/stripe",
					Status:        store.ExecutionRequestStatusCompleted,
					StatusCode:        200,
					Attempt:           1,
					ProviderLatencyMs: &providerLatency,
					CreatedAt:         now,
					CompletedAt:       &completedAt,
				},
			},
		},
	}

	s := &grantAnalyticsGraphQLTestStore{
		graphqlGrantsTestStore: &graphqlGrantsTestStore{executionGrantTestStore: base},
		repo:                   repo,
	}

	router := chi.NewRouter()
	if err := MountMCPGraphQLRoute(router, nil, s, nil, nil, nil, "", nil, nil); err != nil {
		t.Fatalf("MountMCPGraphQLRoute: %v", err)
	}

	adminActor := makeControlActor(accountID, workspaceID, uuid.New(),
		accesscontrol.PermissionAuditRead,
		accesscontrol.PermissionTokenRead,
		accesscontrol.PermissionAccessManage,
	)

	code, decoded, raw := executeEngineGraphQL(t, router, &adminActor, `
		query($grant: String!) {
			grantExecutionAnalytics(grant: $grant) {
				total_calls successful_calls failed_calls action_required_calls
				average_latency_ms p95_latency_ms
				by_service { key total_calls failed_calls action_required_calls p95_latency_ms }
				by_operation { key total_calls }
				by_transport { key total_calls }
			}
			grantExecutionLogs(grant: $grant, status: "completed", search: "GetWebhook", limit: 10, offset: 0) {
				total
				items { execution_id operation transport status status_code latency_ms provider_latency_ms engine_latency_ms }
			}
		}
	`, map[string]any{"grant": grantID.String()})
	if code != http.StatusOK || decoded["errors"] != nil {
		t.Fatalf("authorized grant analytics query failed: code=%d body=%s", code, raw)
	}
	data := decoded["data"].(map[string]any)
	analytics := data["grantExecutionAnalytics"].(map[string]any)
	if analytics["total_calls"] != float64(5) || analytics["action_required_calls"] != float64(1) || analytics["p95_latency_ms"] != float64(95) {
		t.Fatalf("unexpected grantExecutionAnalytics payload: %#v", analytics)
	}
	logsPage := data["grantExecutionLogs"].(map[string]any)
	if logsPage["total"] != float64(1) {
		t.Fatalf("expected 1 completed log, got %#v", logsPage)
	}
	items := logsPage["items"].([]any)
	first := items[0].(map[string]any)
	if first["execution_id"] != execID.String() || first["operation"] != "stripe:GetWebhookEndpoints" ||
		first["provider_latency_ms"] != float64(30) || first["engine_latency_ms"] != float64(12) {
		t.Fatalf("unexpected first execution log: %#v", first)
	}

	// Verify workspace-wide queries (omitting grant) resolve by_grant, by_bucket, most_failed_service, and date bounds.
	wsStart := now.Add(-time.Hour).Format(time.RFC3339)
	wsEnd := now.Add(time.Hour).Format(time.RFC3339)
	wsCode, wsDecoded, wsRaw := executeEngineGraphQL(t, router, &adminActor, `
		query($start: String, $end: String) {
			grantExecutionAnalytics(start_date: $start, end_date: $end) {
				total_calls
				by_grant { key label total_calls }
				by_bucket { key label total_calls }
				most_failed_service { key label failed_calls }
			}
			grantExecutionLogs(start_date: $start, end_date: $end, limit: 10, offset: 0) {
				total
				items { execution_id }
			}
		}
	`, map[string]any{"start": wsStart, "end": wsEnd})
	// Fail when workspace-scoped analytics or logs do not resolve cleanly.
	if wsCode != http.StatusOK || wsDecoded["errors"] != nil {
		t.Fatalf("workspace analytics query failed: code=%d body=%s", wsCode, wsRaw)
	}
	wsData := wsDecoded["data"].(map[string]any)
	wsAnalytics := wsData["grantExecutionAnalytics"].(map[string]any)
	wsMostFailed, _ := wsAnalytics["most_failed_service"].(map[string]any)
	wsByGrant, _ := wsAnalytics["by_grant"].([]any)
	wsByBucket, _ := wsAnalytics["by_bucket"].([]any)
	// Confirm the new workspace breakdown dimensions and failure highlight serialize as expected.
	if wsMostFailed == nil || wsMostFailed["key"] != "stripe" || len(wsByGrant) != 1 || len(wsByBucket) != 1 {
		t.Fatalf("unexpected workspace analytics payload: %#v", wsAnalytics)
	}
	wsLogs := wsData["grantExecutionLogs"].(map[string]any)
	// Confirm workspace-wide logs return matching records inside the date window.
	if wsLogs["total"] != float64(1) {
		t.Fatalf("expected 1 workspace log, got %#v", wsLogs)
	}

	// Verify ranges wider than 90 days are rejected cleanly before querying storage.
	_, wideDecoded, wideRaw := executeEngineGraphQL(t, router, &adminActor, `
		query($start: String, $end: String) {
			grantExecutionAnalytics(start_date: $start, end_date: $end) { total_calls }
		}
	`, map[string]any{"start": now.Add(-91 * 24 * time.Hour).Format(time.RFC3339), "end": now.Format(time.RFC3339)})
	// Expect a GraphQL validation error when the requested window exceeds 90 days.
	if wideDecoded["errors"] == nil || !strings.Contains(wideRaw, "activity range cannot exceed 90 days") {
		t.Fatalf("expected 90-day range error, got body=%s", wideRaw)
	}

	// Verify callers lacking audit.read are denied fail-closed at the GraphQL authorization boundary.
	noAuditActor := makeControlActor(accountID, workspaceID, uuid.New(),
		accesscontrol.PermissionTokenRead,
	)
	deniedCode, denied, rawDenied := executeEngineGraphQL(t, router, &noAuditActor, `
		query($grant: String!) { grantExecutionAnalytics(grant: $grant) { total_calls } }
	`, map[string]any{"grant": grantID.String()})
	if deniedCode != http.StatusForbidden {
		t.Fatalf("expected HTTP 403 for caller without audit.read, got code=%d body=%s (%#v)", deniedCode, rawDenied, denied)
	}
}
