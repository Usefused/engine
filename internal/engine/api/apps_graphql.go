package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/graphql-go/graphql"
	"github.com/graphql-go/graphql/language/ast"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
)

var appSummaryGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "AppSummary",
	Fields: graphql.Fields{
		"app_family_id":                &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"app_id":                       &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"name":                         &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"description":                  &graphql.Field{Type: graphql.String},
		"fused_intelligent_classifier": &graphql.Field{Type: graphql.Boolean},
		"version":                      &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"kind":                         &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"delivery_mode":                &graphql.Field{Type: graphql.String},
		"hosted_mcp":                   &graphql.Field{Type: graphql.Boolean},
		"status":                       &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"created_at":                   &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"target_language":              &graphql.Field{Type: graphql.String},
		"generator_version":            &graphql.Field{Type: graphql.String},
		"downloads":                    &graphql.Field{Type: graphql.String},
		"readme":                       &graphql.Field{Type: graphql.String},
		"default_transport":            &graphql.Field{Type: graphql.String},
		"transport_urls":               &graphql.Field{Type: mcpTransportURLsGraphQLType},
		"stable":                       &graphql.Field{Type: graphql.Boolean},
		"stable_version_id":            &graphql.Field{Type: graphql.String},
		"selections":                   &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(appSelectionGraphQLType)))},
		"sdk_artifacts":                &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(appSDKArtifactGraphQLType)))},
		"planned_deactivation_at":      &graphql.Field{Type: graphql.String},
	},
})

var appSDKArtifactGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "AppSDKArtifact",
	Fields: graphql.Fields{
		"language":          &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"status":            &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"generator_version": &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"checksum_sha256":   &graphql.Field{Type: graphql.String},
		"size_bytes":        &graphql.Field{Type: graphql.Int},
		"failure_code":      &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"ready_at":          &graphql.Field{Type: graphql.String},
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

const (
	appOperationKindPhysical = "physical"
)

// mcpAppOperation is one exact callable name in an immutable MCP version.
type mcpAppOperation struct {
	OperationID      string
	Kind             string
	ServiceID        uuid.UUID
	ServiceVersionID uuid.UUID
}

// mcpAppOperationCatalogue binds operation discovery to one exact MCP version.
type mcpAppOperationCatalogue struct {
	AppFamilyID uuid.UUID
	AppID       uuid.UUID
	Name        string
	Version     string
	Operations  []mcpAppOperation
}

var mcpAppOperationGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "MCPAppOperation",
	Fields: graphql.Fields{
		"operation_id":       &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"kind":               &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"service_id":         &graphql.Field{Type: graphql.String},
		"service_version_id": &graphql.Field{Type: graphql.String},
	},
})

var mcpAppOperationCatalogueGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "MCPAppOperationCatalogue",
	Fields: graphql.Fields{
		"mcp_id":     &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"version_id": &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"name":       &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"version":    &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"operations": &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(mcpAppOperationGraphQLType)))},
		"total":      &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
	},
})

// appsGraphQLField lists authorized app versions and enriches selected SDK
// download counts through one optional Registry batch.
func appsGraphQLField(s store.Store, downloadClient sandbox.SDKPackageDownloadCountClient) *graphql.Field {
	return &graphql.Field{Type: appSummaryPageGraphQLType, Args: graphql.FieldConfigArgument{
		"kind":    &graphql.ArgumentConfig{Type: graphql.String, DefaultValue: ""},
		"search":  &graphql.ArgumentConfig{Type: graphql.String, DefaultValue: ""},
		"version": &graphql.ArgumentConfig{Type: graphql.String, DefaultValue: ""},
		"limit":   &graphql.ArgumentConfig{Type: graphql.Int, DefaultValue: 20},
		"offset":  &graphql.ArgumentConfig{Type: graphql.Int, DefaultValue: 0},
	}, Resolve: func(p graphql.ResolveParams) (interface{}, error) {
		repository, actor, authorized, err := authorizedAppCatalog(p, s)
		if err != nil {
			return nil, err
		}
		limit, offset := boundedAppPage(p.Args)
		items, total, err := repository.ListAuthorizedAppsByAccount(
			p.Context, actor.accountID, authorized, strings.TrimSpace(fmt.Sprint(p.Args["kind"])),
			strings.TrimSpace(fmt.Sprint(p.Args["search"])), strings.TrimSpace(fmt.Sprint(p.Args["version"])), limit, offset,
		)
		if err != nil {
			return nil, err
		}
		counts, available := appDownloadCounts(p, downloadClient, items)
		fields := appSummaryFields(requestFromContext(p.Context), items, counts, available)
		attachAppSDKArtifacts(p, s, items, fields)
		return map[string]interface{}{"items": fields, "total": total}, nil
	}}
}

// appGraphQLField reads one exact authorized app and its optional durable SDK
// download count without changing lifecycle ownership.
func appGraphQLField(s store.Store, downloadClient sandbox.SDKPackageDownloadCountClient) *graphql.Field {
	return &graphql.Field{Type: appSummaryGraphQLType, Args: graphql.FieldConfigArgument{
		"app_id": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.String)},
	}, Resolve: func(p graphql.ResolveParams) (interface{}, error) {
		repository, actor, authorized, err := authorizedAppCatalog(p, s)
		if err != nil {
			return nil, err
		}
		appID, err := uuid.Parse(strings.TrimSpace(fmt.Sprint(p.Args["app_id"])))
		if err != nil {
			return nil, errors.New("app was not found")
		}
		item, err := repository.GetAuthorizedApp(p.Context, actor.accountID, appID, authorized)
		if err != nil {
			return nil, errors.New("app was not found")
		}
		counts, available := appDownloadCounts(p, downloadClient, []store.AppCatalogItem{*item})
		field := appSummaryField(requestFromContext(p.Context), *item, counts, available)
		attachAppSDKArtifacts(p, s, []store.AppCatalogItem{*item}, []map[string]interface{}{field})
		return field, nil
	}}
}

// appVersionsGraphQLField lists one authorized family and batches any selected
// SDK download counts across its immutable app versions.
func appVersionsGraphQLField(s store.Store, downloadClient sandbox.SDKPackageDownloadCountClient) *graphql.Field {
	return &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(appSummaryGraphQLType))), Args: graphql.FieldConfigArgument{
		"app_family_id": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.String)},
	}, Resolve: func(p graphql.ResolveParams) (interface{}, error) {
		repository, actor, authorized, err := authorizedAppCatalog(p, s)
		if err != nil {
			return nil, err
		}
		familyID, err := uuid.Parse(strings.TrimSpace(fmt.Sprint(p.Args["app_family_id"])))
		if err != nil {
			return nil, errors.New("app family was not found")
		}
		items, err := repository.ListAuthorizedAppsByFamily(p.Context, actor.accountID, familyID, authorized)
		if err != nil {
			return nil, err
		}
		counts, available := appDownloadCounts(p, downloadClient, items)
		fields := appSummaryFields(requestFromContext(p.Context), items, counts, available)
		attachAppSDKArtifacts(p, s, items, fields)
		return fields, nil
	}}
}

func appServicesGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(appServiceSummaryGraphQLType))), Args: graphql.FieldConfigArgument{
		"app_id": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.String)},
	}, Resolve: func(p graphql.ResolveParams) (interface{}, error) {
		repository, actor, authorized, err := authorizedAppCatalog(p, s)
		if err != nil {
			return nil, err
		}
		appID, err := uuid.Parse(strings.TrimSpace(fmt.Sprint(p.Args["app_id"])))
		if err != nil {
			return nil, errors.New("app was not found")
		}
		services, err := repository.ListAuthorizedAppServiceSummaries(p.Context, actor.accountID, appID, authorized)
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

// mcpAppOperationsGraphQLField lists the complete callable catalogue for one authorized immutable MCP version.
func mcpAppOperationsGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{Type: mcpAppOperationCatalogueGraphQLType, Args: graphql.FieldConfigArgument{
		"app_id": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.String)},
	}, Resolve: func(p graphql.ResolveParams) (interface{}, error) {
		repository, actor, authorized, err := authorizedAppCatalog(p, s)
		// Authorization failures must stop before any app-scoped contract data is read.
		if err != nil {
			return nil, err
		}
		appID, err := uuid.Parse(strings.TrimSpace(fmt.Sprint(p.Args["app_id"])))
		// Malformed and inaccessible identities remain indistinguishable at the public boundary.
		if err != nil {
			return nil, errors.New("MCP server was not found")
		}
		item, err := repository.GetAuthorizedApp(p.Context, actor.accountID, appID, authorized)
		// Exact app authorization is authoritative even when another version in the family is visible.
		if err != nil || item == nil || (item.Kind != store.AppKindMCP && !item.HostedMCP) {
			return nil, errors.New("MCP server was not found")
		}
		catalogue, err := loadMCPAppOperationCatalogue(p.Context, s, *item)
		// A partial physical catalogue must never be presented as the complete allowlist.
		if err != nil {
			return nil, err
		}
		return mcpAppOperationCatalogueFields(catalogue), nil
	}}
}

// loadMCPAppOperationCatalogue resolves Unified App public exports from their verified
// Manifest v2 bundle or physical selections for MCP/SDK apps via one bounded set-based read.
func loadMCPAppOperationCatalogue(ctx context.Context, source any, item store.AppCatalogItem) (mcpAppOperationCatalogue, error) {
	// Unified Apps must expose strictly their verified public exports, never raw app.Selections.
	if item.Kind == store.AppKindUnifiedApp {
		return loadUnifiedAppMCPCatalogue(ctx, source, item)
	}
	endpointStore, ok := source.(store.ServiceContractEndpointSelectionBatchStore)
	// Registry fallback or per-selection reads would make exact-version discovery mutable and N+1.
	if !ok {
		return mcpAppOperationCatalogue{}, errors.New("MCP operation catalogue is unavailable")
	}
	selections, err := mcpEndpointSelections(item.Selections)
	// Incomplete persisted identities cannot safely select an immutable service contract snapshot.
	if err != nil {
		return mcpAppOperationCatalogue{}, err
	}
	matches, err := endpointStore.ListServiceContractEndpointsForSelections(ctx, selections, nil)
	// One failed batch invalidates the complete physical catalogue.
	if err != nil {
		return mcpAppOperationCatalogue{}, fmt.Errorf("list MCP physical operations: %w", err)
	}
	operations, err := mergeMCPAppOperations(item.Selections, matches)
	// Duplicate operation IDs make execute routing ambiguous and therefore cannot be advertised as allowed.
	if err != nil {
		return mcpAppOperationCatalogue{}, err
	}
	return mcpAppOperationCatalogue{AppFamilyID: item.AppFamilyID, AppID: item.AppID, Name: item.Name, Version: item.Version, Operations: operations}, nil
}

// loadUnifiedAppMCPCatalogue projects only verified Manifest v2 public exports
// so GraphQL callers never observe private service operations in app.Selections.
func loadUnifiedAppMCPCatalogue(ctx context.Context, source any, item store.AppCatalogItem) (mcpAppOperationCatalogue, error) {
	bundleStore, ok := source.(store.UnifiedAppBundleStore)
	// Fail closed when immutable bundle storage is unavailable instead of falling back to selections.
	if !ok {
		return mcpAppOperationCatalogue{}, errors.New("MCP operation catalogue is unavailable")
	}
	appStore, ok := source.(interface {
		GetApp(context.Context, uuid.UUID) (*store.App, error)
	})
	// Fail closed when the immutable app record cannot be fetched to verify source hash and bundle digest.
	if !ok {
		return mcpAppOperationCatalogue{}, errors.New("MCP operation catalogue is unavailable")
	}
	app, err := appStore.GetApp(ctx, item.AppID)
	// Refuse to advertise exports when the exact version identity cannot be confirmed.
	if err != nil || app == nil {
		return mcpAppOperationCatalogue{}, errors.New("MCP operation catalogue is unavailable")
	}
	manifest, err := verifiedUnifiedAppOpenAPIManifest(ctx, bundleStore, app)
	// Reject missing, tampered, or structurally invalid Manifest v2 bundles before exposing exports.
	if err != nil {
		return mcpAppOperationCatalogue{}, errors.New("MCP operation catalogue is unavailable")
	}
	entriesByID := indexEntriesByID(manifest.Entries)
	exportPaths := sortedMapKeys(manifest.Exports)
	operations := make([]mcpAppOperation, 0, len(exportPaths))
	for _, exportPath := range exportPaths {
		entry, found := entriesByID[manifest.Exports[exportPath]]
		// Validated manifests guarantee export targets exist; reject corrupt bundles cleanly.
		if !found {
			return mcpAppOperationCatalogue{}, errors.New("MCP operation catalogue is invalid")
		}
		operations = append(operations, mcpAppOperation{
			OperationID: exportPath,
			Kind:        entry.Kind,
		})
	}
	return mcpAppOperationCatalogue{
		AppFamilyID: item.AppFamilyID,
		AppID:       item.AppID,
		Name:        item.Name,
		Version:     item.Version,
		Operations:  operations,
	}, nil
}

// mcpEndpointSelections converts immutable public selections into the narrow store batch contract.
func mcpEndpointSelections(selections []models.SDKSelection) ([]store.ServiceContractEndpointSelection, error) {
	requests := make([]store.ServiceContractEndpointSelection, len(selections))
	// Every persisted service selection contributes exactly one row to the set-based snapshot request.
	for index, selection := range selections {
		// New app versions must carry exact v3 service and version identities before any catalogue read.
		if selection.SchemaVersion != models.AppSelectionSchemaVersion || selection.ServiceID == uuid.Nil || selection.ServiceVersionID == uuid.Nil {
			return nil, errors.New("MCP app selection is incomplete")
		}
		requests[index] = store.ServiceContractEndpointSelection{
			SelectionIndex: index, ServiceID: selection.ServiceID, ServiceVersionID: selection.ServiceVersionID,
			SelectAll: selection.SelectAll, EndpointIDs: selection.EndpointIDs, OperationNames: selection.OperationNames,
		}
	}
	return requests, nil
}

// mergeMCPAppOperations creates a deterministic collision-free physical catalogue.
func mergeMCPAppOperations(selections []models.SDKSelection, matches []store.ServiceContractEndpointMatch) ([]mcpAppOperation, error) {
	operations := make([]mcpAppOperation, 0, len(matches))
	seen := make(map[string]struct{}, len(matches))
	// Physical rows inherit exact service provenance from their originating immutable selection.
	for _, match := range matches {
		// A store row outside the submitted selection batch indicates corrupt catalogue identity.
		if match.SelectionIndex < 0 || match.SelectionIndex >= len(selections) {
			return nil, errors.New("MCP physical operation selection is invalid")
		}
		selection := selections[match.SelectionIndex]
		operation := mcpAppOperation{OperationID: match.Endpoint.Name, Kind: appOperationKindPhysical, ServiceID: selection.ServiceID, ServiceVersionID: selection.ServiceVersionID}
		if err := appendUniqueMCPAppOperation(&operations, seen, operation); err != nil {
			return nil, err
		}
	}
	// Imported native grants belong in the token picker alongside callable tools.
	for _, selection := range selections {
		for _, item := range models.ImportedMCPCapabilities(selection) {
			operation := mcpAppOperation{OperationID: item.OperationID, Kind: "mcp_" + item.Kind, ServiceID: selection.ServiceID, ServiceVersionID: selection.ServiceVersionID}
			// A physical operation cannot shadow an imported grant in the shared execute namespace.
			if err := appendUniqueMCPAppOperation(&operations, seen, operation); err != nil {
				return nil, err
			}
		}
	}
	sort.Slice(operations, func(left, right int) bool {
		// Operation ID is the public invocation key; kind is only a deterministic tie-breaker for corrupt duplicate input.
		if operations[left].OperationID == operations[right].OperationID {
			return operations[left].Kind < operations[right].Kind
		}
		return operations[left].OperationID < operations[right].OperationID
	})
	return operations, nil
}

// appendUniqueMCPAppOperation rejects blank or ambiguous public invocation identities.
func appendUniqueMCPAppOperation(operations *[]mcpAppOperation, seen map[string]struct{}, operation mcpAppOperation) error {
	operation.OperationID = strings.TrimSpace(operation.OperationID)
	// Blank names cannot be invoked and must not enter an advertised allowlist.
	if operation.OperationID == "" {
		return errors.New("MCP operation ID is empty")
	}
	_, duplicate := seen[operation.OperationID]
	// Physical/Unified name collisions are runtime-ambiguous and must fail the complete read closed.
	if duplicate {
		return fmt.Errorf("MCP operation ID %q is duplicated", operation.OperationID)
	}
	seen[operation.OperationID] = struct{}{}
	*operations = append(*operations, operation)
	return nil
}

// mcpAppOperationCatalogueFields projects public operation identities without private Unified mappings.
func mcpAppOperationCatalogueFields(catalogue mcpAppOperationCatalogue) map[string]interface{} {
	operations := make([]map[string]interface{}, 0, len(catalogue.Operations))
	// Projection deliberately treats Unified and physical provenance differently at the public boundary.
	for _, operation := range catalogue.Operations {
		serviceID, serviceVersionID := "", ""
		// Physical rows retain exact service provenance while Unified rows intentionally expose no private targets.
		if operation.Kind == appOperationKindPhysical || strings.HasPrefix(operation.Kind, "mcp_") {
			serviceID, serviceVersionID = operation.ServiceID.String(), operation.ServiceVersionID.String()
		}
		operations = append(operations, map[string]interface{}{
			"operation_id": operation.OperationID, "kind": operation.Kind,
			"service_id": serviceID, "service_version_id": serviceVersionID,
		})
	}
	return map[string]interface{}{
		"mcp_id": catalogue.AppFamilyID.String(), "version_id": catalogue.AppID.String(),
		"name": catalogue.Name, "version": catalogue.Version, "operations": operations, "total": len(operations),
	}
}

func authorizedAppCatalog(p graphql.ResolveParams, s store.Store) (store.AppCatalogRepository, mcpGraphQLActor, accesscontrol.AuthorizedScope, error) {
	repository, ok := s.(store.AppCatalogRepository)
	if !ok {
		return nil, mcpGraphQLActor{}, accesscontrol.AuthorizedScope{}, errors.New("app catalogue is unavailable")
	}
	actor, err := actorFromContext(p.Context)
	if err != nil {
		return nil, mcpGraphQLActor{}, accesscontrol.AuthorizedScope{}, err
	}
	authorized, err := graphQLAuthorizedScope(p.Context, accesscontrol.PermissionAppRead, accesscontrol.ResourceApp)
	return repository, actor, authorized, err
}

func boundedAppPage(args map[string]interface{}) (int, int) {
	limit, _ := args["limit"].(int)
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	offset, _ := args["offset"].(int)
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

// appSummaryFields projects a stable GraphQL row for every Engine-owned app.
func appSummaryFields(r *http.Request, items []store.AppCatalogItem, counts map[uuid.UUID]int64, countsAvailable bool) []map[string]interface{} {
	projected := make([]map[string]interface{}, 0, len(items))
	for _, item := range items {
		projected = append(projected, appSummaryField(r, item, counts, countsAvailable))
	}
	return projected
}

// appSummaryField keeps Registry analytics nullable while preserving exact
// decimal counts beyond JavaScript's safe integer range.
func appSummaryField(r *http.Request, item store.AppCatalogItem, counts map[uuid.UUID]int64, countsAvailable bool) map[string]interface{} {
	planned := ""
	if item.PlannedDeactivationAt != nil {
		planned = item.PlannedDeactivationAt.Format(mcpGraphQLTimeFormat)
	}
	fields := map[string]interface{}{
		"app_family_id": item.AppFamilyID.String(), "app_id": item.AppID.String(),
		"name": item.Name, "description": item.Description, "fused_intelligent_classifier": item.FusedIntelligentClassifier, "version": item.Version,
		"kind": item.Kind, "delivery_mode": item.DeliveryMode, "hosted_mcp": item.HostedMCP, "status": item.Status, "created_at": item.CreatedAt.Format(mcpGraphQLTimeFormat),
		"target_language": item.TargetLanguage, "generator_version": item.GeneratorVersion,
		"readme": item.Readme, "selections": appSelectionFields(item), "sdk_artifacts": []map[string]interface{}{}, "planned_deactivation_at": planned,
	}
	if item.Kind == store.AppKindSDK && countsAvailable {
		fields["downloads"] = strconv.FormatInt(counts[item.AppID], 10)
	}
	// Combined SDK versions expose the same Engine-owned MCP transport projection.
	if item.Kind == store.AppKindMCP || item.HostedMCP {
		// Transport discovery belongs to Engine projection so reverse-proxy
		// origins and legacy compatibility never drift across CLI and UI clients.
		transportURLs := mcpTransportURLsForApp(r, item.AppFamilyID, item.AppID, item.StableAppID)
		fields["default_transport"] = mcpDefaultTransport
		fields["transport_urls"] = mcpTransportURLsGraphQLValue(transportURLs)
		fields["stable"] = item.StableAppID == item.AppID
		fields["stable_version_id"] = optionalUUIDString(item.StableAppID)
	}
	return fields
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

// appDownloadCounts performs one exact Registry batch only when the caller
// selected downloads; Registry outages leave that nullable field unavailable
// without hiding Engine-owned app lifecycle state.
func appDownloadCounts(p graphql.ResolveParams, client sandbox.SDKPackageDownloadCountClient, items []store.AppCatalogItem) (map[uuid.UUID]int64, bool) {
	if client == nil || !appFieldRequested(p.Info, "downloads") {
		return nil, false
	}
	appIDs := sdkAppIDs(items)
	if len(appIDs) == 0 {
		return map[uuid.UUID]int64{}, true
	}
	counts, err := client.FetchSDKPackageDownloadCounts(p.Context, appIDs)
	if err != nil {
		slog.WarnContext(p.Context, "SDK package download counts unavailable", slog.String("failure_code", "registry_count_failed"))
		return nil, false
	}
	return counts, true
}

// attachAppSDKArtifacts enriches projected app summaries with per-language v2 SDK artifacts in one batched query when requested.
func attachAppSDKArtifacts(p graphql.ResolveParams, s store.Store, items []store.AppCatalogItem, fields []map[string]interface{}) {
	artStore, ok := s.(store.AppSDKArtifactStore)
	// Skip database queries when the store lacks artifact persistence or the query omitted sdk_artifacts.
	if !ok || !appFieldRequested(p.Info, "sdk_artifacts") {
		return
	}
	unifiedIDs := make([]uuid.UUID, 0, len(items))
	for _, item := range items {
		// Only hosted unified_app versions track multi-language v2 artifacts.
		if item.Kind == store.AppKindUnifiedApp {
			unifiedIDs = append(unifiedIDs, item.AppID)
		}
	}
	// Avoid issuing an empty batch query when the page contains no unified apps.
	if len(unifiedIDs) == 0 {
		return
	}
	byAppID, err := artStore.ListAppSDKArtifactsByAppIDs(p.Context, unifiedIDs)
	if err != nil {
		slog.WarnContext(p.Context, "failed to load app SDK artifacts for GraphQL", slog.Any("error", err))
		return
	}
	for i, item := range items {
		// Leave non-unified rows untouched so legacy SDK/MCP projections remain unchanged.
		if item.Kind != store.AppKindUnifiedApp {
			continue
		}
		artifacts := byAppID[item.AppID]
		projected := make([]map[string]interface{}, 0, len(artifacts))
		for _, a := range artifacts {
			entry := map[string]interface{}{
				"language":          a.TargetLanguage,
				"status":            a.Status,
				"generator_version": a.GeneratorVersion,
				"failure_code":      a.FailureCode,
			}
			// Preserve nullability for checksum, size, and ready_at on non-ready rows.
			if a.ChecksumSHA256 != nil {
				entry["checksum_sha256"] = *a.ChecksumSHA256
			}
			if a.SizeBytes != nil {
				entry["size_bytes"] = int(*a.SizeBytes)
			}
			if a.ReadyAt != nil {
				entry["ready_at"] = a.ReadyAt.Format(mcpGraphQLTimeFormat)
			}
			projected = append(projected, entry)
		}
		fields[i]["sdk_artifacts"] = projected
	}
}

// sdkAppIDs keeps MCP identities outside Registry's SDK package analytics
// boundary while preserving the requested catalogue order.
func sdkAppIDs(items []store.AppCatalogItem) []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(items))
	for _, item := range items {
		if item.Kind == store.AppKindSDK {
			ids = append(ids, item.AppID)
		}
	}
	return ids
}

// appFieldRequested recognizes aliases, inline fragments, and named fragments so GraphQL never
// creates unrequested database or Registry dependencies.
func appFieldRequested(info graphql.ResolveInfo, fieldName string) bool {
	for _, field := range info.FieldASTs {
		if appSelectionSetRequestsField(field.SelectionSet, info.Fragments, map[string]bool{}, fieldName) {
			return true
		}
	}
	return false
}

// appSelectionSetRequestsField walks one validated selection tree without
// allowing fragment cycles to create unbounded work.
func appSelectionSetRequestsField(selectionSet *ast.SelectionSet, fragments map[string]ast.Definition, visiting map[string]bool, fieldName string) bool {
	if selectionSet == nil {
		return false
	}
	for _, selection := range selectionSet.Selections {
		if appSelectionRequestsField(selection, fragments, visiting, fieldName) {
			return true
		}
	}
	return false
}

// appSelectionRequestsField evaluates one field or fragment edge for fieldName.
func appSelectionRequestsField(selection ast.Selection, fragments map[string]ast.Definition, visiting map[string]bool, fieldName string) bool {
	switch selected := selection.(type) {
	case *ast.Field:
		return selected.Name.Value == fieldName || appSelectionSetRequestsField(selected.SelectionSet, fragments, visiting, fieldName)
	case *ast.InlineFragment:
		return appSelectionSetRequestsField(selected.SelectionSet, fragments, visiting, fieldName)
	case *ast.FragmentSpread:
		return appFragmentRequestsField(selected, fragments, visiting, fieldName)
	default:
		return false
	}
}

// appFragmentRequestsField resolves each named fragment at most once on the active recursion path.
func appFragmentRequestsField(spread *ast.FragmentSpread, fragments map[string]ast.Definition, visiting map[string]bool, fieldName string) bool {
	name := spread.Name.Value
	fragment, ok := fragments[name].(*ast.FragmentDefinition)
	if !ok || visiting[name] {
		return false
	}
	visiting[name] = true
	defer delete(visiting, name)
	return appSelectionSetRequestsField(fragment.SelectionSet, fragments, visiting, fieldName)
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

func nonNilStrings(items []string) []string {
	if items == nil {
		return []string{}
	}
	return items
}

func appInjectionFields(items []models.SDKInjectionConfig) []map[string]interface{} {
	projected := make([]map[string]interface{}, 0, len(items))
	for _, item := range items {
		projected = append(projected, map[string]interface{}{
			"location": item.Location, "name": item.Name, "value": item.Value, "mode": item.Mode,
		})
	}
	return projected
}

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
