package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/google/uuid"
	"github.com/graphql-go/graphql"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

const (
	// maxProjectSyncTypeDepth bounds recursive schema rendering so pathological contracts cannot blow stack or memory.
	maxProjectSyncTypeDepth = 6
	// maxProjectSyncRefs caps one GraphQL sync lookup to keep per-request DB load predictable.
	maxProjectSyncRefs = 200
)

var tsIdentifierPattern = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)

var projectServiceContractInputType = graphql.NewInputObject(graphql.InputObjectConfig{
	Name: "ProjectServiceContractInput",
	Fields: graphql.InputObjectConfigFieldMap{
		"ref":     &graphql.InputObjectFieldConfig{Type: graphql.NewNonNull(graphql.String)},
		"version": &graphql.InputObjectFieldConfig{Type: graphql.String},
	},
})

var projectServiceOperationContractType = graphql.NewObject(graphql.ObjectConfig{
	Name: "ProjectServiceOperationContract",
	Fields: graphql.Fields{
		"operation_id":         &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"stable_operation_key": &graphql.Field{Type: graphql.String},
		"description":          &graphql.Field{Type: graphql.String},
		"input_type":           &graphql.Field{Type: graphql.String},
		"output_type":          &graphql.Field{Type: graphql.String},
	},
})

var projectServiceEventContractType = graphql.NewObject(graphql.ObjectConfig{
	Name: "ProjectServiceEventContract",
	Fields: graphql.Fields{
		"name":         &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"description":  &graphql.Field{Type: graphql.String},
		"payload_type": &graphql.Field{Type: graphql.String},
	},
})

var projectServiceContractType = graphql.NewObject(graphql.ObjectConfig{
	Name: "ProjectServiceContract",
	Fields: graphql.Fields{
		"service_id":         &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"slug":               &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"name":               &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"version":            &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"service_version_id": &graphql.Field{Type: graphql.String},
		"published_default":  &graphql.Field{Type: graphql.NewNonNull(graphql.Boolean)},
		"operations":         &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(projectServiceOperationContractType)))},
		"events":             &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(projectServiceEventContractType)))},
	},
})

var projectAppContractInputType = graphql.NewInputObject(graphql.InputObjectConfig{
	Name: "ProjectAppContractInput",
	Fields: graphql.InputObjectConfigFieldMap{
		"name":    &graphql.InputObjectFieldConfig{Type: graphql.NewNonNull(graphql.String)},
		"version": &graphql.InputObjectFieldConfig{Type: graphql.String},
		"team":    &graphql.InputObjectFieldConfig{Type: graphql.String},
	},
})

var projectAppExportContractType = graphql.NewObject(graphql.ObjectConfig{
	Name: "ProjectAppExportContract",
	Fields: graphql.Fields{
		"export_path": &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"description": &graphql.Field{Type: graphql.String},
		"input_type":  &graphql.Field{Type: graphql.String},
		"output_type": &graphql.Field{Type: graphql.String},
	},
})

var projectAppContractType = graphql.NewObject(graphql.ObjectConfig{
	Name: "ProjectAppContract",
	Fields: graphql.Fields{
		"app_family_id": &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"app_id":        &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"name":          &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"version":       &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"team":          &graphql.Field{Type: graphql.String},
		"exports":       &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(projectAppExportContractType)))},
	},
})

type projectServiceContractRefArg struct {
	Ref     string
	Version string
}

type projectAppContractRefArg struct {
	Name    string
	Version string
	Team    string
}

// projectServiceContractsGraphQLField resolves visible, activated workspace service versions
// (including published defaults in fused_published_services) for fused-cli sync.
func projectServiceContractsGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(projectServiceContractType))),
		Args: graphql.FieldConfigArgument{
			"refs": &graphql.ArgumentConfig{
				Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(projectServiceContractInputType))),
			},
		},
		Resolve: func(p graphql.ResolveParams) (interface{}, error) {
			ctx, span := otel.Tracer("engine").Start(p.Context, "engine.graphql.project_service_contracts")
			defer span.End()
			actor, err := actorFromContext(ctx)
			// Require an authenticated workspace actor before reading any service catalog state.
			if err != nil {
				return nil, err
			}
			span.SetAttributes(attribute.String("account_id", actor.accountID.String()))
			authorized, err := graphQLAuthorizedScope(ctx, accesscontrol.PermissionServiceRead, accesscontrol.ResourceService)
			// Deny callers lacking service.read scope before querying workspace services.
			if err != nil {
				return nil, err
			}
			refs, err := parseProjectServiceContractRefs(p.Args["refs"])
			// Reject invalid or oversized ref arguments before issuing any workspace queries.
			if err != nil {
				return nil, err
			}
			// Return early for empty requests or callers whose scoped grant matches no services.
			if len(refs) == 0 || (!authorized.All && len(authorized.IDs) == 0) {
				return []map[string]any{}, nil
			}
			return resolveProjectServiceContracts(ctx, s, authorized, refs)
		},
	}
}

// projectAppContractsGraphQLField resolves public-export-only contracts of visible, promoted
// Manifest v2 Unified Apps for fused-cli sync without exposing private entries or credentials.
func projectAppContractsGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(projectAppContractType))),
		Args: graphql.FieldConfigArgument{
			"refs": &graphql.ArgumentConfig{
				Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(projectAppContractInputType))),
			},
		},
		Resolve: func(p graphql.ResolveParams) (interface{}, error) {
			ctx, span := otel.Tracer("engine").Start(p.Context, "engine.graphql.project_app_contracts")
			defer span.End()
			actor, err := actorFromContext(ctx)
			// Require an authenticated workspace actor before reading any app family catalog state.
			if err != nil {
				return nil, err
			}
			span.SetAttributes(attribute.String("account_id", actor.accountID.String()))
			// Scope strictly to app.unified_app.read so callers holding unified_app grants without sdk/mcp grants still resolve permitted apps.
			authorized, err := graphQLAuthorizedScope(ctx, accesscontrol.AppPermission(store.AppKindUnifiedApp.String(), accesscontrol.PermissionAppRead), accesscontrol.ResourceApp)
			// Deny callers lacking app.read scope before inspecting promoted apps.
			if err != nil {
				return nil, err
			}
			refs, err := parseProjectAppContractRefs(p.Args["refs"])
			// Reject invalid or oversized ref arguments before listing app families.
			if err != nil {
				return nil, err
			}
			// Return early for empty requests or callers whose scoped grant matches no app families.
			if len(refs) == 0 || (!authorized.All && len(authorized.IDs) == 0) {
				return []map[string]any{}, nil
			}
			return resolveProjectAppContracts(ctx, s, actor.accountID, authorized, refs)
		},
	}
}

// parseProjectSyncRefSlice decodes, bounds, and validates a list of GraphQL sync ref input objects.
func parseProjectSyncRefSlice[T any](raw any, parse func(index int, obj map[string]any) (T, error)) ([]T, error) {
	items, ok := raw.([]any)
	// Reject malformed non-list input values before allocating lookup buffers.
	if !ok {
		return nil, errors.New("refs must be a list")
	}
	// Bound per-request ref count to keep sync lookups predictable.
	if len(items) > maxProjectSyncRefs {
		return nil, fmt.Errorf("refs exceeds maximum of %d items", maxProjectSyncRefs)
	}
	refs := make([]T, 0, len(items))
	for i, item := range items {
		m, ok := item.(map[string]any)
		// Every element must be an input object before field-level validation runs.
		if !ok {
			return nil, fmt.Errorf("refs[%d] must be an object", i)
		}
		parsed, err := parse(i, m)
		// Propagate element-scoped validation errors without extra wrapping.
		if err != nil {
			return nil, err
		}
		refs = append(refs, parsed)
	}
	return refs, nil
}

// parseProjectServiceContractRefs decodes and bounds GraphQL service contract lookup inputs.
func parseProjectServiceContractRefs(raw any) ([]projectServiceContractRefArg, error) {
	return parseProjectSyncRefSlice(raw, func(i int, m map[string]any) (projectServiceContractRefArg, error) {
		ref := strings.TrimSpace(stringField(m, "ref"))
		// Require a non-empty service reference so lookups cannot match blank slugs.
		if ref == "" {
			return projectServiceContractRefArg{}, fmt.Errorf("refs[%d].ref is required", i)
		}
		return projectServiceContractRefArg{
			Ref:     ref,
			Version: strings.TrimSpace(stringField(m, "version")),
		}, nil
	})
}

// parseProjectAppContractRefs decodes and bounds GraphQL app contract lookup inputs.
func parseProjectAppContractRefs(raw any) ([]projectAppContractRefArg, error) {
	return parseProjectSyncRefSlice(raw, func(i int, m map[string]any) (projectAppContractRefArg, error) {
		name := strings.TrimSpace(stringField(m, "name"))
		// Require a non-empty app name so lookups cannot match blank family identifiers.
		if name == "" {
			return projectAppContractRefArg{}, fmt.Errorf("refs[%d].name is required", i)
		}
		return projectAppContractRefArg{
			Name:    name,
			Version: strings.TrimSpace(stringField(m, "version")),
			Team:    strings.TrimSpace(stringField(m, "team")),
		}, nil
	})
}

// stringField safely extracts a string value from a decoded GraphQL input object map.
func stringField(m map[string]any, key string) string {
	val, ok := m[key]
	// Treat nil or missing optional fields as empty strings.
	if !ok || val == nil {
		return ""
	}
	s, ok := val.(string)
	// Ignore unexpected non-string values rather than panicking on type assertion.
	if !ok {
		return ""
	}
	return s
}

// resolveProjectServiceContracts matches requested service refs strictly against visible, activated
// workspace service versions (preferring compatible entries in fused_published_services).
func resolveProjectServiceContracts(
	ctx context.Context,
	s store.Store,
	authorized accesscontrol.AuthorizedScope,
	refs []projectServiceContractRefArg,
) ([]map[string]any, error) {
	services, err := s.ListAuthorizedWorkspaceServices(ctx, authorized, nil)
	// Propagate catalog read failures instead of reporting services as absent.
	if err != nil {
		return nil, fmt.Errorf("list authorized workspace services: %w", err)
	}
	// No visible activated services means zero contracts may be returned.
	if len(services) == 0 {
		return []map[string]any{}, nil
	}
	authorizedSvcByID := make(map[uuid.UUID]store.WorkspaceService, len(services))
	serviceIDs := make([]uuid.UUID, 0, len(services))
	for _, svc := range services {
		// Keep one entry per service ID for deterministic metadata and RBAC membership checks.
		if _, seen := authorizedSvcByID[svc.ServiceID]; !seen {
			authorizedSvcByID[svc.ServiceID] = svc
			serviceIDs = append(serviceIDs, svc.ServiceID)
		}
	}
	versionsByService, err := s.ListWorkspaceServiceVersionsForServices(ctx, serviceIDs)
	// Fail closed rather than matching against an incomplete activated version set.
	if err != nil {
		return nil, fmt.Errorf("list workspace service versions: %w", err)
	}
	refKeys := make([]string, 0, len(refs))
	for _, r := range refs {
		refKeys = append(refKeys, r.Ref)
	}
	resolvedIDs, err := s.ResolveWorkspaceServiceIDsByKeys(ctx, refKeys)
	// Surface key resolution errors instead of silently omitting matching services.
	if err != nil {
		return nil, fmt.Errorf("resolve workspace service keys: %w", err)
	}
	extRepo, _ := s.(store.ServiceExtensionStore)
	endpointRepo, _ := s.(store.ServiceContractEndpointSelectionBatchStore)
	webhookRepo, _ := s.(store.ServiceContractWebhookSelectionBatchStore)

	results := make([]map[string]any, 0, len(refs))
	for _, ref := range refs {
		svc, versionID, versionLabel, slug, publishedDefault, matched, err := matchProjectServiceContract(
			ctx, extRepo, authorizedSvcByID, versionsByService, resolvedIDs, ref,
		)
		// Abort on backend failures so callers do not cache partial sync results.
		if err != nil {
			return nil, err
		}
		// Omit missing, disabled, unactivated, unauthorized, or version-incompatible services.
		if !matched {
			continue
		}
		ops, err := loadProjectServiceOperations(ctx, endpointRepo, svc.ServiceID, versionID)
		// Abort rather than emitting an operation-less contract when loading fails.
		if err != nil {
			return nil, err
		}
		events, err := loadProjectServiceEvents(ctx, webhookRepo, svc.ServiceID, versionID)
		// Abort rather than emitting an event-less contract when loading fails.
		if err != nil {
			return nil, err
		}
		// Fall back to the workspace service slug when no published ref alias was returned.
		if slug == "" {
			slug = svc.ServiceSlug
		}
		// Preserve the caller's lookup ref as a last resort for legacy rows lacking a slug.
		if slug == "" {
			slug = ref.Ref
		}
		results = append(results, map[string]any{
			"service_id":         svc.ServiceID.String(),
			"slug":               slug,
			"name":               svc.ServiceName,
			"version":            versionLabel,
			"service_version_id": versionID.String(),
			"published_default":  publishedDefault,
			"operations":         ops,
			"events":             events,
		})
	}
	return results, nil
}

// matchProjectServiceContract resolves one service ref, checking published defaults first while
// requiring the parent service and version to be visible and activated in the caller's workspace.
func matchProjectServiceContract(
	ctx context.Context,
	extRepo store.ServiceExtensionStore,
	authorizedSvcByID map[uuid.UUID]store.WorkspaceService,
	versionsByService map[uuid.UUID][]store.WorkspaceServiceVersion,
	resolvedIDs map[string]uuid.UUID,
	ref projectServiceContractRefArg,
) (store.WorkspaceService, uuid.UUID, string, string, bool, bool, error) {
	// Prefer compatible published service defaults when the extension repository is available.
	if extRepo != nil {
		published, err := extRepo.ResolveLatestCompatiblePublishedService(ctx, ref.Ref, ref.Version)
		// Treat missing or invalid published refs as a miss so resolution can fall back to workspace activations.
		if err != nil && !errors.Is(err, store.ErrPublishedServiceNotFound) && !errors.Is(err, store.ErrInvalidPublishedService) {
			return store.WorkspaceService{}, uuid.Nil, "", "", false, false, fmt.Errorf("resolve published service %q: %w", ref.Ref, err)
		}
		// Verify the published default's parent service and version are visible and activated before exposing it.
		if published != nil {
			svc, visible := authorizedSvcByID[published.ParentServiceID]
			if visible && activationVersionExistsByUUID(versionsByService[published.ParentServiceID], published.ParentServiceVersionID) {
				return svc, published.ParentServiceVersionID, published.Version, published.ServiceRef, true, true, nil
			}
		}
	}
	serviceID := resolvedIDs[ref.Ref]
	// Never expose services outside the caller's authorized active workspace scope.
	if serviceID == uuid.Nil {
		return store.WorkspaceService{}, uuid.Nil, "", "", false, false, nil
	}
	svc, visible := authorizedSvcByID[serviceID]
	// Omit resolved service IDs that are not present in the caller's authorized active workspace set.
	if !visible {
		return store.WorkspaceService{}, uuid.Nil, "", "", false, false, nil
	}
	ver, found := selectCompatibleServiceVersion(svc, versionsByService[serviceID], ref.Version)
	// Omit services with no activated version satisfying the requested constraint.
	if !found {
		return store.WorkspaceService{}, uuid.Nil, "", "", false, false, nil
	}
	return svc, ver.ServiceVersionID, ver.Version, svc.ServiceSlug, false, true, nil
}

// selectCompatibleServiceVersion picks the activated workspace service version matching constraint,
// delegating SemVer matching to majorVersionCompatible and defaulting to the service's active version.
func selectCompatibleServiceVersion(svc store.WorkspaceService, versions []store.WorkspaceServiceVersion, constraint string) (store.WorkspaceServiceVersion, bool) {
	// Empty constraint selects the workspace service's active default version when available.
	if constraint == "" {
		// Prefer the service's explicit active version pointer over arbitrary slice ordering.
		if svc.ServiceVersionID != uuid.Nil {
			return store.WorkspaceServiceVersion{ServiceID: svc.ServiceID, ServiceVersionID: svc.ServiceVersionID, Version: svc.Version}, true
		}
		// Fall back to the first activated version row when the service header omits ServiceVersionID.
		if len(versions) > 0 && versions[0].ServiceVersionID != uuid.Nil {
			return versions[0], true
		}
		return store.WorkspaceServiceVersion{}, false
	}
	for _, v := range versions {
		// Accept exact label matches (including non-SemVer workspace labels) immediately.
		if strings.EqualFold(strings.TrimSpace(v.Version), constraint) {
			return v, true
		}
		// Reuse shared SemVer constraint matching for caret/major/exact SemVer ranges.
		if majorVersionCompatible(v.Version, constraint) {
			return v, true
		}
	}
	return store.WorkspaceServiceVersion{}, false
}

// loadProjectServiceOperations loads immutable endpoint contracts for one activated service version.
func loadProjectServiceOperations(ctx context.Context, repo store.ServiceContractEndpointSelectionBatchStore, serviceID, versionID uuid.UUID) ([]map[string]any, error) {
	// Return an empty slice cleanly when endpoint contract lookup is unavailable in minimal test stores.
	if repo == nil {
		return []map[string]any{}, nil
	}
	matches, err := repo.ListServiceContractEndpointsForSelections(ctx, []store.ServiceContractEndpointSelection{{
		SelectionIndex:   0,
		ServiceID:        serviceID,
		ServiceVersionID: versionID,
		SelectAll:        true,
	}}, nil)
	// Return an empty operation list when an activated version has no persisted contract snapshot yet.
	if errors.Is(err, store.ErrServiceContractSnapshotNotFound) {
		return []map[string]any{}, nil
	}
	// Propagate storage errors so callers do not mistake outages for empty operation lists.
	if err != nil {
		return nil, fmt.Errorf("load service contract operations: %w", err)
	}
	ops := make([]map[string]any, 0, len(matches))
	for _, m := range matches {
		ep := m.Endpoint
		ops = append(ops, map[string]any{
			"operation_id":         ep.Name,
			"stable_operation_key": endpointStableKey(ep),
			"description":          ep.Description,
			"input_type":           renderEndpointInputType(ep),
			"output_type":          renderEndpointOutputType(ep),
		})
	}
	sort.Slice(ops, func(i, j int) bool {
		return ops[i]["operation_id"].(string) < ops[j]["operation_id"].(string)
	})
	return ops, nil
}

// loadProjectServiceEvents loads immutable inbound webhook event contracts for one activated service version.
func loadProjectServiceEvents(ctx context.Context, repo store.ServiceContractWebhookSelectionBatchStore, serviceID, versionID uuid.UUID) ([]map[string]any, error) {
	// Return an empty slice cleanly when webhook contract lookup is unavailable in minimal test stores.
	if repo == nil {
		return []map[string]any{}, nil
	}
	matches, err := repo.ListServiceContractWebhooksForSelections(ctx, []store.ServiceContractWebhookSelection{{
		SelectionIndex:   0,
		ServiceID:        serviceID,
		ServiceVersionID: versionID,
		SelectAll:        true,
	}})
	// Return an empty event list when an activated version has no persisted webhook snapshot yet.
	if errors.Is(err, store.ErrServiceContractSnapshotNotFound) {
		return []map[string]any{}, nil
	}
	// Propagate storage errors so callers do not mistake outages for empty event lists.
	if err != nil {
		return nil, fmt.Errorf("load service contract events: %w", err)
	}
	events := make([]map[string]any, 0, len(matches))
	for _, m := range matches {
		wh := m.Webhook
		events = append(events, map[string]any{
			"name":         wh.Name,
			"description":  wh.Description,
			"payload_type": renderWebhookPayloadType(wh),
		})
	}
	sort.Slice(events, func(i, j int) bool {
		return events[i]["name"].(string) < events[j]["name"].(string)
	})
	return events, nil
}

// resolveProjectAppContracts resolves visible, promoted Manifest v2 Unified Apps returning ONLY
// public exports from manifest.Exports (never private entries, code, pins, or credentials).
func resolveProjectAppContracts(
	ctx context.Context,
	s store.Store,
	accountID uuid.UUID,
	authorized accesscontrol.AuthorizedScope,
	refs []projectAppContractRefArg,
) ([]map[string]any, error) {
	promoRepo, okPromo := s.(store.UnifiedAppPromotionStore)
	bundleRepo, okBundle := s.(store.UnifiedAppBundleStore)
	// Return empty cleanly when promotion or bundle storage is unavailable in minimal test stores.
	if !okPromo || !okBundle {
		return []map[string]any{}, nil
	}
	// Paginate across all live unified_app families so workspaces with >500 families are not silently truncated.
	const familyPageSize = 500
	var families []store.AppFamily
	for offset := 0; ; offset += familyPageSize {
		page, total, err := s.ListAppFamilies(ctx, accountID, store.AppKindUnifiedApp.String(), familyPageSize, offset)
		// Abort on backend failures so callers never receive partial app contract results.
		if err != nil {
			return nil, fmt.Errorf("list app families: %w", err)
		}
		// Stop cleanly on an empty page to guard against stale total counts.
		if len(page) == 0 {
			break
		}
		families = append(families, page...)
		// Avoid an extra round trip once every matching family has been loaded.
		if offset+len(page) >= total {
			break
		}
	}
	allowedIDs := make(map[uuid.UUID]struct{}, len(authorized.IDs))
	for _, id := range authorized.IDs {
		allowedIDs[id] = struct{}{}
	}
	teamSlugs := loadTeamSlugMap(ctx, s)
	visible := make([]store.AppFamily, 0, len(families))
	for _, f := range families {
		// Exclude archived families from active cross-app sync contracts.
		if f.ArchivedAt != nil {
			continue
		}
		// Restrict scoped callers to explicitly granted app family IDs.
		if !authorized.All {
			if _, ok := allowedIDs[f.AppFamilyID]; !ok {
				continue
			}
		}
		visible = append(visible, f)
	}
	results := make([]map[string]any, 0, len(refs))
	for _, ref := range refs {
		family, teamSlug, found := findMatchingVisibleAppFamily(visible, teamSlugs, ref)
		// Omit unfound, archived, unauthorized, or team-mismatched families.
		if !found {
			continue
		}
		activeAppID, err := promoRepo.UnifiedAppTrafficTarget(ctx, family.AppFamilyID)
		// Only promoted active versions expose cross-app contracts.
		if err != nil || activeAppID == uuid.Nil {
			continue
		}
		bundle, err := bundleRepo.GetUnifiedAppBundle(ctx, activeAppID)
		// Skip families whose active bundle cannot be loaded rather than returning partial metadata.
		if err != nil || bundle == nil {
			continue
		}
		manifest, err := ParseUnifiedAppManifestV2(bundle.Manifest)
		// Strictly require valid Manifest v2 bundles so legacy v1 apps never leak unvalidated shapes.
		if err != nil {
			continue
		}
		// Enforce optional SemVer constraint using the shared constraint matcher.
		if ref.Version != "" && !majorVersionCompatible(manifest.App.Version, ref.Version) {
			continue
		}
		results = append(results, map[string]any{
			"app_family_id": family.AppFamilyID.String(),
			"app_id":        activeAppID.String(),
			"name":          family.CanonicalName,
			"version":       manifest.App.Version,
			"team":          teamSlug,
			"exports":       projectPublicManifestV2Exports(manifest),
		})
	}
	return results, nil
}

// loadTeamSlugMap resolves team IDs to slugs for optional team filtering in projectAppContracts,
// paginating within the TeamRepository page-size ceiling of 100 rows.
func loadTeamSlugMap(ctx context.Context, s store.Store) map[uuid.UUID]string {
	repo, ok := s.(store.TeamRepository)
	// Return an empty map when the backing store does not expose team records.
	if !ok {
		return map[uuid.UUID]string{}
	}
	out := make(map[uuid.UUID]string)
	const pageSize = 100
	for offset := 0; ; offset += pageSize {
		teams, total, err := repo.ListTeams(ctx, store.TeamListOptions{Limit: pageSize, Offset: offset})
		// Stop pagination cleanly on error or empty page to keep lookup bounded.
		if err != nil || len(teams) == 0 {
			break
		}
		for _, team := range teams {
			out[team.ID] = team.Slug
		}
		// Avoid an extra round trip once every team record has been read.
		if offset+len(teams) >= total {
			break
		}
	}
	return out
}

// findMatchingVisibleAppFamily locates an authorized, non-archived family matching name and optional team slug.
func findMatchingVisibleAppFamily(families []store.AppFamily, teamSlugs map[uuid.UUID]string, ref projectAppContractRefArg) (store.AppFamily, string, bool) {
	for _, f := range families {
		// Match canonical or display name consistently with resolveProjectApps in project_plan.go.
		if f.CanonicalName != ref.Name && f.DisplayName != ref.Name {
			continue
		}
		teamSlug := teamSlugs[f.OwnerTeamID]
		// When the caller specifies a team filter, require exact case-insensitive slug equality.
		if ref.Team != "" && !strings.EqualFold(teamSlug, ref.Team) {
			continue
		}
		return f, teamSlug, true
	}
	return store.AppFamily{}, "", false
}

// projectPublicManifestV2Exports projects ONLY manifest.Exports descriptors, keeping all private
// entries, internal pins, bundle source, and credentials strictly hidden.
func projectPublicManifestV2Exports(manifest *UnifiedAppManifestV2) []map[string]any {
	entriesByID := indexEntriesByID(manifest.Entries)
	// Sort export keys deterministically for empty, single-export, and multi-export manifests alike.
	exportPaths := sortedMapKeys(manifest.Exports)
	out := make([]map[string]any, 0, len(exportPaths))
	for _, exportPath := range exportPaths {
		entry := entriesByID[manifest.Exports[exportPath]]
		out = append(out, map[string]any{
			"export_path": exportPath,
			"description": entry.Description,
			"input_type":  renderJSONSchemaMapType(entry.InputSchema, 0),
			"output_type": renderJSONSchemaMapType(entry.OutputSchema, 0),
		})
	}
	return out
}

// renderEndpointInputType renders a compact TypeScript input type from endpoint parameters and request body.
func renderEndpointInputType(ep fusedobject.Endpoint) string {
	fields := make(map[string]string)
	required := make(map[string]bool)
	for _, param := range ep.Parameters {
		// Skip unnamed placeholder parameters so generated object types remain valid TypeScript.
		if strings.TrimSpace(param.Name) == "" {
			continue
		}
		paramType := renderParameterType(param)
		fields[param.Name] = paramType
		// Preserve parameter optionality accurately for generated callers.
		if param.Required {
			required[param.Name] = true
		}
	}
	if bodySchema := firstJSONRequestSchema(ep.RequestContent); bodySchema != nil {
		// Return the body type directly when no parameters exist; otherwise nest it under body to prevent collisions.
		if len(fields) == 0 {
			return renderSchemaContractType(bodySchema, 0)
		}
		fields["body"] = renderSchemaContractType(bodySchema, 1)
		required["body"] = ep.RequestContent.Required
	}
	// Endpoints with neither parameters nor a JSON body accept an open object bag.
	if len(fields) == 0 {
		return "Record<string, unknown>"
	}
	return renderTSObjectFields(fields, required)
}

// renderEndpointOutputType renders a compact TypeScript output type from the endpoint's success JSON response.
func renderEndpointOutputType(ep fusedobject.Endpoint) string {
	for _, code := range []string{"200", "201", "202", "204", "default"} {
		resp, ok := ep.Responses[code]
		// Advance to the next preferred success status code when this one is undeclared.
		if !ok {
			continue
		}
		// Return void for explicit 204 responses lacking a body representation.
		if code == "204" && len(resp.Representations) == 0 {
			return "void"
		}
		for _, rep := range resp.Representations {
			// Pick the first JSON media type carrying a schema contract.
			if strings.Contains(strings.ToLower(rep.MediaType), "json") && rep.Schema != nil {
				return renderSchemaContractType(rep.Schema, 0)
			}
		}
	}
	return "unknown"
}

// renderWebhookPayloadType renders a compact TypeScript payload type from a webhook contract.
func renderWebhookPayloadType(wh fusedobject.Webhook) string {
	// Prefer the direct request_body projection when present.
	if wh.RequestBody != nil {
		return renderJSONSchemaMapType(projectionOpenAPISchema(*wh.RequestBody), 0)
	}
	// Fall back to the richer HTTP request contract when no direct payload projection is stored.
	if wh.Contract != nil {
		if bodySchema := firstJSONRequestSchema(wh.Contract.RequestContent); bodySchema != nil {
			return renderSchemaContractType(bodySchema, 0)
		}
	}
	return "unknown"
}

// firstJSONRequestSchema locates the first JSON request body schema contract when present.
func firstJSONRequestSchema(content *fusedobject.RequestContent) *fusedobject.SchemaContract {
	// Guard absent request body definitions before inspecting representations.
	if content == nil {
		return nil
	}
	for _, rep := range content.Representations {
		// Accept any +json or application/json representation that declares a schema.
		if strings.Contains(strings.ToLower(rep.MediaType), "json") && rep.Schema != nil {
			return rep.Schema
		}
	}
	return nil
}

// renderParameterType translates one endpoint parameter definition into a TypeScript type string.
func renderParameterType(param fusedobject.Parameter) string {
	// Prefer the full schema contract over the coarse legacy parameter type string.
	if param.Schema != nil {
		return renderSchemaContractType(param.Schema, 1)
	}
	return renderPrimitiveSchemaType(param.Type)
}

// renderSchemaContractType prefers raw JSON Schema bytes when valid and falls back to the projected Schema.
func renderSchemaContractType(contract *fusedobject.SchemaContract, depth int) string {
	// Stop recursion on absent contracts or once the rendering depth budget is reached.
	if contract == nil || depth >= maxProjectSyncTypeDepth {
		return "unknown"
	}
	// Prefer raw JSON Schema bytes to preserve const/enum/oneOf fidelity lost in the bounded projection.
	if len(contract.Raw) > 0 {
		var raw map[string]any
		if json.Unmarshal(contract.Raw, &raw) == nil && len(raw) > 0 {
			return renderJSONSchemaMapType(raw, depth)
		}
	}
	// Reuse projectionOpenAPISchema so projected schemas share the single JSON Schema renderer.
	return renderJSONSchemaMapType(projectionOpenAPISchema(contract.Projection), depth)
}

// renderJSONSchemaMapType renders a JSON Schema map into a deterministic, bounded TypeScript type string.
func renderJSONSchemaMapType(schema map[string]any, depth int) string {
	// Stop recursion on empty schemas or once the rendering depth budget is reached.
	if len(schema) == 0 || depth >= maxProjectSyncTypeDepth {
		return "unknown"
	}
	// Literal const values yield exact TypeScript literals.
	if constVal, hasConst := schema["const"]; hasConst {
		return renderTSLiteral(constVal)
	}
	// Enum lists produce unions of literal values when bounded and primitive.
	if enumRaw, hasEnum := schema["enum"].([]any); hasEnum && len(enumRaw) > 0 {
		parts := make([]string, 0, len(enumRaw))
		for _, v := range enumRaw {
			parts = append(parts, renderTSLiteral(v))
		}
		return strings.Join(parts, " | ")
	}
	// Combinators (oneOf / anyOf) produce TypeScript union types.
	for _, key := range []string{"oneOf", "anyOf"} {
		if variants, ok := schema[key].([]any); ok && len(variants) > 0 {
			parts := make([]string, 0, len(variants))
			for _, v := range variants {
				// Ignore non-object combinator entries that cannot be rendered as schemas.
				if sub, ok := v.(map[string]any); ok {
					parts = append(parts, renderJSONSchemaMapType(sub, depth+1))
				}
			}
			// Return only when at least one variant rendered cleanly.
			if len(parts) > 0 {
				return strings.Join(parts, " | ")
			}
		}
	}
	// Multi-type JSON Schema declarations (e.g. ["string", "null"]) become TypeScript unions.
	if typeArr, ok := schema["type"].([]any); ok && len(typeArr) > 0 {
		parts := make([]string, 0, len(typeArr))
		for _, item := range typeArr {
			// Skip non-string elements inside malformed type arrays.
			if name, ok := item.(string); ok {
				parts = append(parts, renderSingleJSONSchemaType(schema, name, depth))
			}
		}
		// Return only when at least one type name rendered cleanly.
		if len(parts) > 0 {
			return strings.Join(parts, " | ")
		}
	}
	// Single-type keyword declarations delegate directly to the type switch.
	if typeName, ok := schema["type"].(string); ok {
		return renderSingleJSONSchemaType(schema, typeName, depth)
	}
	// Schemas declaring properties without an explicit type still represent TypeScript objects.
	if _, hasProps := schema["properties"].(map[string]any); hasProps {
		return renderSingleJSONSchemaType(schema, "object", depth)
	}
	return "unknown"
}

// renderSingleJSONSchemaType handles one named JSON Schema type keyword.
func renderSingleJSONSchemaType(schema map[string]any, typeName string, depth int) string {
	// Dispatch structural keywords (object/array) separately from scalar primitives.
	switch strings.ToLower(strings.TrimSpace(typeName)) {
	case "object":
		props, _ := schema["properties"].(map[string]any)
		// Render property-less objects as Record types using additionalProperties when typed.
		if len(props) == 0 {
			if addl, ok := schema["additionalProperties"].(map[string]any); ok {
				return fmt.Sprintf("Record<string, %s>", renderJSONSchemaMapType(addl, depth+1))
			}
			return "Record<string, unknown>"
		}
		fields := make(map[string]string, len(props))
		for k, v := range props {
			// Default malformed non-object property schemas to unknown so rendering never fails.
			if sub, ok := v.(map[string]any); ok {
				fields[k] = renderJSONSchemaMapType(sub, depth+1)
			} else {
				fields[k] = "unknown"
			}
		}
		// Reuse shared stringSlice so both []string (from projectionOpenAPISchema) and []any (from raw JSON) work.
		reqNames := stringSlice(schema["required"])
		required := make(map[string]bool, len(reqNames))
		for _, name := range reqNames {
			required[name] = true
		}
		return renderTSObjectFields(fields, required)
	case "array":
		// Emit generic Array<T> when an item schema map is declared; otherwise fall back to unknown[].
		if items, ok := schema["items"].(map[string]any); ok {
			return fmt.Sprintf("Array<%s>", renderJSONSchemaMapType(items, depth+1))
		}
		return "unknown[]"
	default:
		return renderPrimitiveSchemaType(typeName)
	}
}

// renderPrimitiveSchemaType maps scalar JSON Schema type names to TypeScript primitive keywords.
func renderPrimitiveSchemaType(typeName string) string {
	// Normalize case and whitespace so provider-specific schema casings map consistently.
	switch strings.ToLower(strings.TrimSpace(typeName)) {
	case "string":
		return "string"
	case "integer", "number":
		return "number"
	case "boolean":
		return "boolean"
	case "null":
		return "null"
	case "object":
		return "Record<string, unknown>"
	case "array":
		return "unknown[]"
	default:
		return "unknown"
	}
}

// renderTSLiteral formats JSON scalar values as safe TypeScript literal types.
func renderTSLiteral(v any) string {
	// Only render JSON scalar types as literals; fall back to unknown for nested values.
	switch typed := v.(type) {
	case string:
		return strconv.Quote(typed)
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case int:
		return strconv.Itoa(typed)
	case bool:
		return strconv.FormatBool(typed)
	case nil:
		return "null"
	default:
		return "unknown"
	}
}

// renderTSObjectFields formats sorted TypeScript object properties, quoting non-identifier keys.
func renderTSObjectFields(fields map[string]string, required map[string]bool) string {
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		key := k
		// Quote keys that are not valid TypeScript identifiers so generated .d.ts files always parse.
		if !tsIdentifierPattern.MatchString(key) {
			key = strconv.Quote(key)
		}
		opt := "?"
		// Omit the optional marker only for properties listed as required by the schema.
		if required[k] {
			opt = ""
		}
		parts = append(parts, fmt.Sprintf("%s%s: %s", key, opt, fields[k]))
	}
	return "{ " + strings.Join(parts, "; ") + " }"
}
