package api

import (
	"errors"
	"fmt"
	"strings"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
	"github.com/graphql-go/graphql"
)

var appFamilySummaryGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "AppFamilySummary",
	Fields: graphql.Fields{
		"app_family_id":     &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"name":              &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"kind":              &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"target_language":   &graphql.Field{Type: graphql.String},
		"version_count":     &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"latest_version":    &graphql.Field{Type: graphql.String},
		"latest_version_id": &graphql.Field{Type: graphql.String},
		"latest_status":     &graphql.Field{Type: graphql.String},
		"latest_created_at": &graphql.Field{Type: graphql.String},
		"updated_at":        &graphql.Field{Type: graphql.String},
		"archived_at":       &graphql.Field{Type: graphql.String},
	},
})

var appFamilyPageGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "AppFamilyPage",
	Fields: graphql.Fields{
		"items": &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(appFamilySummaryGraphQLType)))},
		"total": &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
	},
})

// appFamiliesGraphQLField exposes the authorized Capability App family catalogue.
func appFamiliesGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{Type: appFamilyPageGraphQLType, Args: graphql.FieldConfigArgument{
		"kind":     &graphql.ArgumentConfig{Type: graphql.String, DefaultValue: ""},
		"search":   &graphql.ArgumentConfig{Type: graphql.String, DefaultValue: ""},
		"limit":    &graphql.ArgumentConfig{Type: graphql.Int, DefaultValue: 20},
		"offset":   &graphql.ArgumentConfig{Type: graphql.Int, DefaultValue: 0},
		"archived": &graphql.ArgumentConfig{Type: graphql.Boolean, DefaultValue: false},
	}, Resolve: func(p graphql.ResolveParams) (interface{}, error) {
		_, actor, authorized, err := authorizedAppCatalog(p, s)
		// Authentication and authorization errors must precede any catalogue reads.
		if err != nil {
			return nil, err
		}
		repository, ok := s.(store.AppFamilyCatalogRepository)
		// Never substitute client-style grouping when the authoritative family projection is unavailable.
		if !ok {
			return nil, errors.New("app family catalogue is unavailable")
		}
		limit, offset := boundedAppPage(p.Args)
		archived, _ := p.Args["archived"].(bool)
		items, total, err := repository.ListAuthorizedAppFamilies(p.Context, actor.accountID, authorized,
			strings.TrimSpace(fmt.Sprint(p.Args["kind"])), strings.TrimSpace(fmt.Sprint(p.Args["search"])), archived, limit, offset)
		// A failed or incomplete database read cannot establish a successful family page.
		if err != nil {
			return nil, err
		}
		projected := make([]map[string]interface{}, 0, len(items))
		for _, item := range items {
			projected = append(projected, appFamilySummaryFields(item))
		}
		return map[string]interface{}{"items": projected, "total": total}, nil
	}}
}

// appFamilySummaryFields projects logical Capability App family identity and latest immutable version metadata.
func appFamilySummaryFields(item store.AppFamilyCatalogItem) map[string]interface{} {
	result := map[string]interface{}{
		"app_family_id": item.AppFamilyID.String(), "name": item.Name, "kind": string(item.Kind),
		"target_language": item.TargetLanguage, "version_count": item.VersionCount,
	}
	// Persisted catalogue updates also exist for families without a live version.
	if !item.UpdatedAt.IsZero() {
		result["updated_at"] = item.UpdatedAt.Format(mcpGraphQLTimeFormat)
	}
	// Archive timestamps expose deletion history without reintroducing archived families into live discovery.
	if item.ArchivedAt != nil {
		result["archived_at"] = item.ArchivedAt.Format(mcpGraphQLTimeFormat)
	}
	// A retained family can have no live version, so latest fields appear only with an exact immutable identity.
	if item.LatestAppID != uuid.Nil {
		result["latest_version"], result["latest_version_id"] = item.LatestVersion, item.LatestAppID.String()
		result["latest_status"] = string(item.LatestStatus)
		// Creation time is available for every persisted app row selected as latest.
		if item.LatestCreatedAt != nil {
			result["latest_created_at"] = item.LatestCreatedAt.Format(mcpGraphQLTimeFormat)
		}
	}
	return result
}
