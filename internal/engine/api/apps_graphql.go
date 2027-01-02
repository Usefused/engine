package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/graphql-go/graphql"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
)

var appEntryGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "AppEntry",
	Fields: graphql.Fields{
		"name":               &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"description":        &graphql.Field{Type: graphql.String},
		"idempotency":        &graphql.Field{Type: graphql.String},
		"input_optional":     &graphql.Field{Type: graphql.Boolean},
		"input_schema_json":  &graphql.Field{Type: graphql.String},
		"output_schema_json": &graphql.Field{Type: graphql.String},
	},
})

var appSummaryGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "AppSummary",
	Fields: graphql.Fields{
		"app_family_id":           &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"app_id":                  &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"name":                    &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"description":             &graphql.Field{Type: graphql.String},
		"version":                 &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"kind":                    &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"status":                  &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"created_at":              &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"target_language":         &graphql.Field{Type: graphql.String},
		"selections":              &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(appSelectionGraphQLType)))},
		"entries":                 &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(appEntryGraphQLType))), Resolve: resolveAppSummaryEntries},
		"planned_deactivation_at": &graphql.Field{Type: graphql.String},
	},
})

var appSelectionGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "AppSelection",
	Fields: graphql.Fields{
		"mcp_capabilities":   &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(importedMCPCapabilityGraphQLType)))},
		"service_id":         &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"service_version_id": &graphql.Field{Type: graphql.String},
		"schema_version":     &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"endpoint_ids":       &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(graphql.String)))},
		"operation_names":    &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(graphql.String)))},
		"webhook_ids":        &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(graphql.String)))},
		"webhook_names":      &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(graphql.String)))},
		"select_all":         &graphql.Field{Type: graphql.NewNonNull(graphql.Boolean)},
		"webhook_select_all": &graphql.Field{Type: graphql.NewNonNull(graphql.Boolean)},
		"auth_type":          &graphql.Field{Type: graphql.String},
		"auth_name":          &graphql.Field{Type: graphql.String},
		"auth_ref":           &graphql.Field{Type: graphql.String},
		"required_auth":      &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(appRequiredAuthGraphQLType)))},
		"connect_scopes":     &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(graphql.String)))},
		"injections":         &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(appInjectionGraphQLType)))},
	},
})

var appRequiredAuthGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "AppRequiredAuth",
	Fields: graphql.Fields{
		"auth_type":           &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"auth_name":           &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"basic_password_mode": &graphql.Field{Type: graphql.String},
	},
})

var appInjectionGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "AppInjection",
	Fields: graphql.Fields{
		"location": &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"name":     &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"value":    &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"mode":     &graphql.Field{Type: graphql.String},
	},
})

var appSummaryPageGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "AppSummaryPage",
	Fields: graphql.Fields{
		"items": &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(appSummaryGraphQLType)))},
		"total": &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
	},
})

var appServiceSummaryGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "AppServiceSummary",
	Fields: graphql.Fields{
		"service_id":     &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"service_slug":   &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"service_name":   &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"version":        &graphql.Field{Type: graphql.String},
		"select_all":     &graphql.Field{Type: graphql.NewNonNull(graphql.Boolean)},
		"endpoint_count": &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"webhook_count":  &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
	},
})

// appsGraphQLField lists authorized Capability App versions for the authenticated account.
func appsGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{Type: appSummaryPageGraphQLType, Args: graphql.FieldConfigArgument{
		"kind":    &graphql.ArgumentConfig{Type: graphql.String, DefaultValue: ""},
		"search":  &graphql.ArgumentConfig{Type: graphql.String, DefaultValue: ""},
		"version": &graphql.ArgumentConfig{Type: graphql.String, DefaultValue: ""},
		"limit":   &graphql.ArgumentConfig{Type: graphql.Int, DefaultValue: 20},
		"offset":  &graphql.ArgumentConfig{Type: graphql.Int, DefaultValue: 0},
	}, Resolve: func(p graphql.ResolveParams) (interface{}, error) {
		repository, actor, authorized, err := authorizedAppCatalog(p, s)
		// Enforce caller authorization before querying app catalogue rows.
		if err != nil {
			return nil, err
		}
		limit, offset := boundedAppPage(p.Args)
		items, total, err := repository.ListAuthorizedAppsByAccount(
			p.Context, actor.accountID, authorized, strings.TrimSpace(fmt.Sprint(p.Args["kind"])),
			strings.TrimSpace(fmt.Sprint(p.Args["search"])), strings.TrimSpace(fmt.Sprint(p.Args["version"])), limit, offset,
		)
		// Propagate database read errors rather than returning partial pages.
		if err != nil {
			return nil, err
		}
		return map[string]interface{}{"items": appSummaryFields(items, s), "total": total}, nil
	}}
}

// appGraphQLField reads one exact authorized Capability App version by app_id.
func appGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{Type: appSummaryGraphQLType, Args: graphql.FieldConfigArgument{
		"app_id": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.String)},
	}, Resolve: func(p graphql.ResolveParams) (interface{}, error) {
		repository, actor, authorized, err := authorizedAppCatalog(p, s)
		// Enforce caller authorization before resolving the app version.
		if err != nil {
			return nil, err
		}
		appID, err := uuid.Parse(strings.TrimSpace(fmt.Sprint(p.Args["app_id"])))
		// Return non-disclosing not-found errors for malformed IDs.
		if err != nil {
			return nil, errors.New("app was not found")
		}
		item, err := repository.GetAuthorizedApp(p.Context, actor.accountID, appID, authorized)
		// Keep absent and unauthorized app versions indistinguishable.
		if err != nil {
			return nil, errors.New("app was not found")
		}
		return appSummaryField(*item, s), nil
	}}
}

// appVersionsGraphQLField lists all authorized immutable versions within one Capability App family.
func appVersionsGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(appSummaryGraphQLType))), Args: graphql.FieldConfigArgument{
		"app_family_id": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.String)},
	}, Resolve: func(p graphql.ResolveParams) (interface{}, error) {
		repository, actor, authorized, err := authorizedAppCatalog(p, s)
		// Enforce caller authorization before listing family versions.
		if err != nil {
			return nil, err
		}
		familyID, err := uuid.Parse(strings.TrimSpace(fmt.Sprint(p.Args["app_family_id"])))
		// Return non-disclosing not-found errors for malformed family IDs.
		if err != nil {
			return nil, errors.New("app family was not found")
		}
		items, err := repository.ListAuthorizedAppsByFamily(p.Context, actor.accountID, familyID, authorized)
		// Propagate database read failures explicitly.
		if err != nil {
			return nil, err
		}
		return appSummaryFields(items, s), nil
	}}
}

// appServicesGraphQLField returns authorized service summaries associated with one app version.
func appServicesGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(appServiceSummaryGraphQLType))), Args: graphql.FieldConfigArgument{
		"app_id": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.String)},
	}, Resolve: func(p graphql.ResolveParams) (interface{}, error) {
		repository, actor, authorized, err := authorizedAppCatalog(p, s)
		// Enforce caller authorization before reading service summaries.
		if err != nil {
			return nil, err
		}
		appID, err := uuid.Parse(strings.TrimSpace(fmt.Sprint(p.Args["app_id"])))
		// Reject malformed UUIDs without querying storage.
		if err != nil {
			return nil, errors.New("app was not found")
		}
		services, err := repository.ListAuthorizedAppServiceSummaries(p.Context, actor.accountID, appID, authorized)
		// Propagate database read failures explicitly.
		if err != nil {
			return nil, err
		}
		projected := make([]map[string]interface{}, 0, len(services))
		for _, service := range services {
			projected = append(projected, appServiceSummaryFields(service))
		}
		return projected, nil
	}}
}

// authorizedAppCatalog validates app catalog repository support and computes the caller's app.read scope.
func authorizedAppCatalog(p graphql.ResolveParams, s store.Store) (store.AppCatalogRepository, mcpGraphQLActor, accesscontrol.AuthorizedScope, error) {
	repository, ok := s.(store.AppCatalogRepository)
	// Fail closed when the configured store does not implement authorized app catalog reads.
	if !ok {
		return nil, mcpGraphQLActor{}, accesscontrol.AuthorizedScope{}, errors.New("app catalogue is unavailable")
	}
	actor, err := actorFromContext(p.Context)
	// Require an authenticated actor context.
	if err != nil {
		return nil, mcpGraphQLActor{}, accesscontrol.AuthorizedScope{}, err
	}
	authorized, err := graphQLAuthorizedScope(p.Context, accesscontrol.PermissionAppRead, accesscontrol.ResourceApp)
	return repository, actor, authorized, err
}

// boundedAppPage clamps pagination parameters to safe defaults and ceilings.
func boundedAppPage(args map[string]interface{}) (int, int) {
	limit, _ := args["limit"].(int)
	// Clamp limit to [1, 100] with a default of 20.
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	offset, _ := args["offset"].(int)
	// Reject negative offsets by resetting to zero.
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

// appSummaryFields projects a stable GraphQL row for every Engine-owned Capability App version.
func appSummaryFields(items []store.AppCatalogItem, s store.Store) []map[string]interface{} {
	projected := make([]map[string]interface{}, 0, len(items))
	for _, item := range items {
		projected = append(projected, appSummaryField(item, s))
	}
	return projected
}

// appSummaryField projects one immutable Capability App version and wires lazy bundle-manifest resolution for entries.
func appSummaryField(item store.AppCatalogItem, s store.Store) map[string]interface{} {
	planned := ""
	// Render planned deactivation timestamp only when deprecation scheduled one.
	if item.PlannedDeactivationAt != nil {
		planned = item.PlannedDeactivationAt.Format(mcpGraphQLTimeFormat)
	}
	row := map[string]interface{}{
		"app_family_id": item.AppFamilyID.String(), "app_id": item.AppID.String(),
		"name": item.Name, "description": item.Description, "version": item.Version,
		"kind": string(item.Kind), "status": string(item.Status), "created_at": item.CreatedAt.Format(mcpGraphQLTimeFormat),
		"target_language": item.TargetLanguage, "selections": appSelectionFields(item), "planned_deactivation_at": planned,
	}
	// Attach optional bundle lookup handle so `entries` hits storage only when selected in the GraphQL document.
	if bundleStore, ok := s.(store.UnifiedAppBundleStore); ok {
		row["_bundle_store"] = bundleStore
	}
	return row
}

// encodeOptionalSchemaJSON serializes an optional JSON Schema map into a compact JSON string, or "" when absent.
func encodeOptionalSchemaJSON(schema map[string]any) (string, error) {
	// Keep omitted schemas empty rather than emitting "null" or "{}" placeholders.
	if len(schema) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(schema)
	// Propagate unexpected serialization errors rather than truncating schema contracts.
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// resolveAppSummaryEntries lazily loads and projects public `useFunction` entries from a Fused App's sealed bundle manifest.
func resolveAppSummaryEntries(p graphql.ResolveParams) (interface{}, error) {
	empty := []map[string]interface{}{}
	sourceMap, ok := p.Source.(map[string]interface{})
	// Guard against unexpected parent GraphQL source objects defensively.
	if !ok || sourceMap == nil {
		return empty, nil
	}
	kind := strings.TrimSpace(fmt.Sprint(sourceMap["kind"]))
	// Only unified_app versions carry compiled capability bundle manifests.
	if kind != string(store.AppKindUnifiedApp) {
		return empty, nil
	}
	bundleStore, ok := sourceMap["_bundle_store"].(store.UnifiedAppBundleStore)
	// Return an empty list cleanly when in-memory test doubles omit UnifiedAppBundleStore.
	if !ok || bundleStore == nil {
		return empty, nil
	}
	rawAppID, _ := sourceMap["app_id"].(string)
	appID, err := uuid.Parse(strings.TrimSpace(rawAppID))
	// Invalid version UUIDs cannot resolve a stored bundle.
	if err != nil {
		return empty, nil
	}
	bundle, err := bundleStore.GetUnifiedAppBundle(p.Context, appID)
	// Versions without a persisted bundle return zero entries without failing list/detail reads.
	if errors.Is(err, store.ErrUnifiedAppBundleNotFound) || bundle == nil {
		return empty, nil
	}
	// Propagate underlying storage failures rather than masking database outages as empty apps.
	if err != nil {
		return nil, err
	}
	entries, err := sandbox.ParsePublicCapabilityManifest(bundle.Manifest)
	// Malformed manifests fail closed so callers never trust corrupt contract metadata.
	if err != nil {
		return nil, err
	}
	projected := make([]map[string]interface{}, 0, len(entries))
	for _, entry := range entries {
		inputJSON, err := encodeOptionalSchemaJSON(entry.InputSchema)
		// Abort if an entry's input schema cannot be serialized cleanly.
		if err != nil {
			return nil, err
		}
		outputJSON, err := encodeOptionalSchemaJSON(entry.OutputSchema)
		// Abort if an entry's output schema cannot be serialized cleanly.
		if err != nil {
			return nil, err
		}
		row := map[string]interface{}{
			"name":               entry.Name,
			"description":        entry.Description,
			"idempotency":        entry.Idempotency,
			"input_schema_json":  inputJSON,
			"output_schema_json": outputJSON,
		}
		// Preserve explicit nil vs boolean input_optional semantics on the GraphQL wire.
		if entry.InputOptional != nil {
			row["input_optional"] = *entry.InputOptional
		}
		projected = append(projected, row)
	}
	return projected, nil
}

// optionalUUIDString keeps absent lifecycle pointers explicit without exposing
// the all-zero storage sentinel through GraphQL.
func optionalUUIDString(id uuid.UUID) string {
	// Zero represents a family with no promoted route after hard deactivation.
	if id == uuid.Nil {
		return ""
	}
	return id.String()
}

// appSelectionFields projects immutable public app policy while keeping internal credential-source IDs private.
func appSelectionFields(item store.AppCatalogItem) []map[string]interface{} {
	selections := make([]map[string]interface{}, 0, len(item.Selections))
	for _, selection := range item.Selections {
		endpointIDs := make([]string, 0, len(selection.EndpointIDs))
		for _, id := range selection.EndpointIDs {
			endpointIDs = append(endpointIDs, id.String())
		}
		webhookIDs := make([]string, 0, len(selection.WebhookIDs))
		for _, id := range selection.WebhookIDs {
			webhookIDs = append(webhookIDs, id.String())
		}
		serviceVersionID := ""
		// A missing version is retained as empty diagnostic data rather than fabricated from current Registry state.
		if selection.ServiceVersionID != uuid.Nil {
			serviceVersionID = selection.ServiceVersionID.String()
		}
		selections = append(selections, map[string]interface{}{
			"service_id": selection.ServiceID.String(), "service_version_id": serviceVersionID,
			"schema_version":   selection.SchemaVersion,
			"mcp_capabilities": importedMCPCapabilityFields(selection),
			"endpoint_ids":     endpointIDs, "operation_names": nonNilStrings(selection.OperationNames),
			"webhook_ids": webhookIDs, "webhook_names": nonNilStrings(selection.WebhookNames),
			"select_all": selection.SelectAll, "webhook_select_all": selection.WebhookSelectAll,
			"auth_type": selection.AuthType, "auth_name": selection.AuthName, "auth_ref": selection.AuthRef,
			"required_auth":  appRequiredAuthFields(selection.RequiredAuth),
			"connect_scopes": nonNilStrings(selection.ConnectScopes), "injections": appInjectionFields(selection.Injections),
		})
	}
	return selections
}

// appRequiredAuthFields projects required auth metadata for GraphQL serialization.
func appRequiredAuthFields(items []models.SDKRequiredAuth) []map[string]interface{} {
	projected := make([]map[string]interface{}, 0, len(items))
	for _, item := range items {
		projected = append(projected, map[string]interface{}{
			"auth_type": item.AuthType, "auth_name": item.AuthName,
			"basic_password_mode": string(item.BasicPasswordMode),
		})
	}
	return projected
}

// nonNilStrings normalizes nil slices to empty JSON arrays.
func nonNilStrings(items []string) []string {
	// Ensure GraphQL non-null list fields never receive nil slices.
	if items == nil {
		return []string{}
	}
	return items
}

// appInjectionFields projects request-injection rules for GraphQL serialization.
func appInjectionFields(items []models.SDKInjectionConfig) []map[string]interface{} {
	projected := make([]map[string]interface{}, 0, len(items))
	for _, item := range items {
		projected = append(projected, map[string]interface{}{
			"location": item.Location, "name": item.Name, "value": item.Value, "mode": item.Mode,
		})
	}
	return projected
}

// appServiceSummaryFields projects one app-service association summary.
func appServiceSummaryFields(service store.AppServiceSummary) map[string]interface{} {
	return map[string]interface{}{
		"service_id": service.ServiceID.String(), "service_slug": service.ServiceSlug,
		"service_name": service.ServiceName, "version": service.Version,
		"select_all": service.SelectAll, "endpoint_count": service.EndpointCount,
		"webhook_count": service.WebhookCount,
	}
}

var importedMCPCapabilityGraphQLType = graphql.NewObject(graphql.ObjectConfig{Name: "ImportedMCPCapability", Fields: graphql.Fields{
	"kind":         &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
	"name":         &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
	"operation_id": &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
}})

// importedMCPCapabilityFields exposes only reviewed names, never connection credentials or provider headers.
func importedMCPCapabilityFields(selection models.SDKSelection) []map[string]interface{} {
	result := []map[string]interface{}{}
	for _, item := range models.ImportedMCPCapabilities(selection) {
		result = append(result, map[string]interface{}{"kind": item.Kind, "name": item.Name, "operation_id": item.OperationID})
	}
	return result
}
