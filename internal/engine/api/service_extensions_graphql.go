package api

import (
	"errors"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/graphql-go/graphql"
)

// publishedServiceGraphQLType projects an immutable fused_published_services record over /engine/graphql.
var publishedServiceGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "PublishedService",
	Fields: graphql.Fields{
		"service_ref":               &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"version":                   &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"owner_team_id":             &graphql.Field{Type: graphql.String},
		"owner_subject_id":          &graphql.Field{Type: graphql.String},
		"parent_service_id":         &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"parent_service_version_id": &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"default_headers":           &graphql.Field{Type: engineJSONType},
		"dynamic_headers":           &graphql.Field{Type: engineJSONType},
		"auth_policy":               &graphql.Field{Type: engineJSONType},
		"retry_config":              &graphql.Field{Type: engineJSONType},
		"timeout_ms":                &graphql.Field{Type: graphql.Int},
		"cache_policy":              &graphql.Field{Type: engineJSONType},
		"operation_policies":        &graphql.Field{Type: engineJSONType},
		"source_hash":               &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"created_at":                &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
	},
})

// publishedServicesGraphQLField exposes published service catalogue listing over Engine GraphQL
// (replacing any REST GET /services/published control route).
func publishedServicesGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(publishedServiceGraphQLType))),
		Args: graphql.FieldConfigArgument{
			"service_ref": &graphql.ArgumentConfig{Type: graphql.String, DefaultValue: ""},
		},
		Resolve: func(p graphql.ResolveParams) (interface{}, error) {
			// Require an authenticated workspace actor before querying published service metadata.
			if _, ok := accesscontrol.ActorFromContext(p.Context); !ok {
				return nil, accesscontrol.ErrAuthenticationRequired
			}
			repo, ok := s.(store.ServiceExtensionStore)
			// Fail explicitly when the backing store omits published-service support.
			if !ok {
				return nil, errors.New("service extension storage is unavailable")
			}
			serviceRef, _ := p.Args["service_ref"].(string)
			items, err := repo.ListPublishedServices(p.Context, strings.TrimSpace(serviceRef))
			// Sanitize storage errors so internal database diagnostics never leak to GraphQL callers.
			if err != nil {
				return nil, errors.New("failed to list published services")
			}
			out := make([]map[string]any, 0, len(items))
			for i := range items {
				out = append(out, projectGraphQLPublishedService(items[i]))
			}
			return out, nil
		},
	}
}

// publishedServiceGraphQLField resolves one published service by service_ref and optional exact
// SemVer or compatible range constraint (e.g. "1.0.0", "^1.0.0", "1.x", or omitted for latest).
func publishedServiceGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{
		Type: publishedServiceGraphQLType,
		Args: graphql.FieldConfigArgument{
			"service_ref": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.String)},
			"version":     &graphql.ArgumentConfig{Type: graphql.String, DefaultValue: ""},
		},
		Resolve: func(p graphql.ResolveParams) (interface{}, error) {
			// Require an authenticated workspace actor before querying published service metadata.
			if _, ok := accesscontrol.ActorFromContext(p.Context); !ok {
				return nil, accesscontrol.ErrAuthenticationRequired
			}
			repo, ok := s.(store.ServiceExtensionStore)
			// Fail explicitly when the backing store omits published-service support.
			if !ok {
				return nil, errors.New("service extension storage is unavailable")
			}
			rawRef, _ := p.Args["service_ref"].(string)
			serviceRef := strings.TrimSpace(rawRef)
			// Reject blank service_ref values fail-closed.
			if serviceRef == "" {
				return nil, errors.New("service_ref is required")
			}
			constraint, _ := p.Args["version"].(string)
			item, err := repo.ResolveLatestCompatiblePublishedService(p.Context, serviceRef, strings.TrimSpace(constraint))
			// Map missing releases cleanly to GraphQL null rather than raising an error.
			if errors.Is(err, store.ErrPublishedServiceNotFound) {
				return nil, nil
			}
			// Preserve caller-actionable constraint syntax errors while keeping storage internals opaque.
			if errors.Is(err, store.ErrInvalidPublishedService) {
				return nil, err
			}
			if err != nil {
				return nil, errors.New("failed to load published service")
			}
			return projectGraphQLPublishedService(*item), nil
		},
	}
}

// projectGraphQLPublishedService converts one store.PublishedService into its GraphQL wire map.
func projectGraphQLPublishedService(svc store.PublishedService) map[string]any {
	var ownerTeamID any
	// Format optional owner_team_id UUID only when set.
	if svc.OwnerTeamID != nil {
		ownerTeamID = svc.OwnerTeamID.String()
	}
	var ownerSubjectID any
	// Format optional owner_subject_id UUID only when set.
	if svc.OwnerSubjectID != nil {
		ownerSubjectID = svc.OwnerSubjectID.String()
	}
	var timeoutMs any
	// Format optional timeout_ms integer only when set.
	if svc.TimeoutMs != nil {
		timeoutMs = *svc.TimeoutMs
	}
	var createdAt string
	// Emit canonical RFC3339 timestamps when non-zero.
	if !svc.CreatedAt.IsZero() {
		createdAt = svc.CreatedAt.UTC().Format(time.RFC3339)
	}
	return map[string]any{
		"service_ref":               svc.ServiceRef,
		"version":                   svc.Version,
		"owner_team_id":             ownerTeamID,
		"owner_subject_id":          ownerSubjectID,
		"parent_service_id":         svc.ParentServiceID.String(),
		"parent_service_version_id": svc.ParentServiceVersionID.String(),
		"default_headers":           svc.DefaultHeaders,
		"dynamic_headers":           svc.DynamicHeaders,
		"auth_policy":               svc.AuthPolicy,
		"retry_config":              svc.RetryConfig,
		"timeout_ms":                timeoutMs,
		"cache_policy":              svc.CachePolicy,
		"operation_policies":        svc.OperationPolicies,
		"source_hash":               svc.SourceHash,
		"created_at":                createdAt,
	}
}
