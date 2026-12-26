package api

import (
	"context"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
	"github.com/graphql-go/graphql"
)

// webhookSubscriptionSummaryGraphQLType exposes only non-secret subscription counts, next renewal time,
// and classified error code -- never encrypted channel tokens or signing secrets.
var webhookSubscriptionSummaryGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "WebhookSubscriptionSummary",
	Fields: graphql.Fields{
		"active":             &graphql.Field{Type: graphql.Int},
		"pending":            &graphql.Field{Type: graphql.Int},
		"rotating":           &graphql.Field{Type: graphql.Int},
		"renew_failed":       &graphql.Field{Type: graphql.Int},
		"reconnect_required": &graphql.Field{Type: graphql.Int},
		"draining":           &graphql.Field{Type: graphql.Int},
		"next_renew_at":      &graphql.Field{Type: graphql.String},
		"last_error_code":    &graphql.Field{Type: graphql.String},
	},
})

// init extends WorkspaceWebhook with lifecycle_mode and non-secret subscription summary fields
// so CLI and UI webhook lists can surface managed lifecycle health without widening secret exposure.
func init() {
	workspaceWebhookGraphQLType.AddFieldConfig("lifecycle_mode", &graphql.Field{
		Type: graphql.String,
		Resolve: func(p graphql.ResolveParams) (interface{}, error) {
			source, ok := p.Source.(map[string]interface{})
			// Default legacy map projections without an explicit lifecycle_mode to manual.
			if !ok {
				return "manual", nil
			}
			if mode, exists := source["lifecycle_mode"].(string); exists && mode != "" {
				return mode, nil
			}
			return "manual", nil
		},
	})
	workspaceWebhookGraphQLType.AddFieldConfig("subscriptions", &graphql.Field{
		Type: webhookSubscriptionSummaryGraphQLType,
	})
}

var workspaceWebhookPageGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "WorkspaceWebhookPage",
	Fields: graphql.Fields{
		"total": &graphql.Field{Type: graphql.Int},
		"items": &graphql.Field{Type: graphql.NewList(workspaceWebhookGraphQLType)},
	},
})

// webhookLifecycleMode classifies one workspace webhook registration as managed, relay, or manual.
func webhookLifecycleMode(webhook store.WorkspaceWebhook) string {
	// Managed webhooks carry both a normalized lifecycle contract and resolved managed config.
	if isManagedWorkspaceWebhook(webhook) {
		return "managed"
	}
	// Relay webhooks carry a non-null relay transport document.
	rawRelay := strings.TrimSpace(string(webhook.RelayConfig))
	if rawRelay != "" && rawRelay != "null" {
		return "relay"
	}
	return "manual"
}

// isManagedWorkspaceWebhook reports whether a workspace webhook row is backed by Engine-managed lifecycle hooks.
func isManagedWorkspaceWebhook(webhook store.WorkspaceWebhook) bool {
	return webhook.LifecyclePolicy != nil && webhook.ManagedConfig != nil
}

// projectGraphQLWebhookSubscriptionSummary maps one aggregated subscription summary into GraphQL fields.
func projectGraphQLWebhookSubscriptionSummary(summary store.WebhookSubscriptionSummary) map[string]interface{} {
	var nextRenewAt interface{}
	// Format optional next_renew_at in RFC 3339 UTC; omit (null) for non-expiring or inactive webhooks.
	if summary.NextRenewAt != nil {
		nextRenewAt = summary.NextRenewAt.UTC().Format(time.RFC3339)
	}
	return map[string]interface{}{
		"active":             summary.Active,
		"pending":            summary.Pending,
		"rotating":           summary.Rotating,
		"renew_failed":       summary.RenewFailed,
		"reconnect_required": summary.ReconnectRequired,
		"draining":           summary.Draining,
		"next_renew_at":      nextRenewAt,
		"last_error_code":    summary.LastErrorCode,
	}
}

// workspaceWebhookPageGraphQLField serves local ingress registrations without catalogue or per-service fan-out.
func workspaceWebhookPageGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{
		Type: workspaceWebhookPageGraphQLType,
		Args: graphql.FieldConfigArgument{
			"limit":      &graphql.ArgumentConfig{Type: graphql.Int},
			"offset":     &graphql.ArgumentConfig{Type: graphql.Int},
			"service_id": &graphql.ArgumentConfig{Type: graphql.String},
			"search":     &graphql.ArgumentConfig{Type: graphql.String},
		},
		// Bound database latency and retain the same service-read scope as individual registration queries.
		Resolve: func(p graphql.ResolveParams) (interface{}, error) {
			ctx, cancel := context.WithTimeout(p.Context, 10*time.Second)
			defer cancel()
			scope, err := graphQLAuthorizedScope(ctx, accesscontrol.PermissionServiceRead, accesscontrol.ResourceService)
			// Never query registration metadata before the actor's resource boundary is known.
			if err != nil {
				return nil, err
			}
			serviceID, err := optionalGraphQLUUIDArg(p, "service_id")
			// Reject malformed filters before querying; the filter never replaces the authorized scope.
			if err != nil {
				return nil, err
			}
			search, _ := p.Args["search"].(string)
			filter := store.WorkspaceWebhookFilter{ServiceID: serviceID, Search: strings.TrimSpace(search)}
			limit, offset := bucketPageArgs(p)
			rows, total, err := s.ListAuthorizedWorkspaceWebhookPage(ctx, scope, filter, limit, offset)
			// Fail the page explicitly instead of showing a success-shaped empty result.
			if err != nil {
				return nil, err
			}
			summaries, err := loadPageWebhookSubscriptionSummaries(ctx, s, rows)
			// Propagate subscription summary lookup failures rather than showing false zero counts.
			if err != nil {
				return nil, err
			}
			items := make([]map[string]interface{}, 0, len(rows))
			// Reuse URL and credential-metadata projection so batch reads do not widen disclosure.
			for _, row := range rows {
				item := projectGraphQLWorkspaceWebhooks([]store.WorkspaceWebhook{row.WorkspaceWebhook}, ctx)[0]
				item["service_id"], item["service_name"], item["service_ref"] = row.ServiceID.String(), row.ServiceName, row.ServiceRef
				item["lifecycle_mode"] = webhookLifecycleMode(row.WorkspaceWebhook)
				// Only managed webhooks populate the subscription health summary; manual/relay stay null.
				if isManagedWorkspaceWebhook(row.WorkspaceWebhook) {
					item["subscriptions"] = projectGraphQLWebhookSubscriptionSummary(summaries[row.ID])
				}
				items = append(items, item)
			}
			return map[string]interface{}{"items": items, "total": total}, nil
		},
	}
}

// loadPageWebhookSubscriptionSummaries fetches non-secret subscription counts for all managed rows on the page in one batched query.
func loadPageWebhookSubscriptionSummaries(ctx context.Context, s store.Store, rows []store.WorkspaceWebhookListing) (map[uuid.UUID]store.WebhookSubscriptionSummary, error) {
	managedIDs := make([]uuid.UUID, 0, len(rows))
	for _, row := range rows {
		// Skip manual and relay rows so pages without managed webhooks incur zero extra SQL queries.
		if isManagedWorkspaceWebhook(row.WorkspaceWebhook) && row.ID != uuid.Nil {
			managedIDs = append(managedIDs, row.ID)
		}
	}
	// Avoid invoking the subscription store when no managed webhooks appear on this page.
	if len(managedIDs) == 0 {
		return map[uuid.UUID]store.WebhookSubscriptionSummary{}, nil
	}
	subStore, ok := s.(store.WebhookSubscriptionStore)
	// Test doubles without subscription storage return empty zero-count summaries safely.
	if !ok {
		return map[uuid.UUID]store.WebhookSubscriptionSummary{}, nil
	}
	return subStore.ListWebhookSubscriptionSummaries(ctx, managedIDs)
}
