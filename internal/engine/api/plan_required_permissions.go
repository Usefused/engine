package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
)

var errRequiredPermissionContext = errors.New("authenticated workspace scope is required to compute plan permissions")

func workspacePlanRequiredPermissions(ctx context.Context, actions json.RawMessage) (json.RawMessage, int, error) {
	actor, ok := accesscontrol.ActorFromContext(ctx)
	if !ok || actor.WorkspaceID == uuid.Nil {
		return nil, 0, errRequiredPermissionContext
	}
	requirements, err := accesscontrol.WorkspacePlanApplyRequirements(actor.WorkspaceID, actions)
	displayNames := map[accesscontrol.ResourceRef]string{
		{Type: accesscontrol.ResourceWorkspace, ID: actor.WorkspaceID}: "workspace",
	}
	var namedActions []struct {
		ServiceID   uuid.UUID `json:"service_id"`
		ServiceName string    `json:"service_name"`
	}
	if json.Unmarshal(actions, &namedActions) == nil {
		for _, action := range namedActions {
			if action.ServiceID != uuid.Nil && action.ServiceName != "" {
				displayNames[accesscontrol.ResourceRef{Type: accesscontrol.ResourceService, ID: action.ServiceID}] = action.ServiceName
			}
		}
	}
	return marshalPlanRequiredPermissions(requirements, displayNames, err)
}

// configPlanRequiredPermissionsWithBuckets persists exact app type, optional hosted delivery, and dependency authority for apply.
func configPlanRequiredPermissionsWithBuckets(
	ctx context.Context,
	s store.Store,
	current *store.ConfigState,
	serviceNames map[uuid.UUID]string,
	buckets []store.Bucket,
	configName string,
	appType string,
	hostedMCP ...bool,
) (json.RawMessage, int, error) {
	return configPlanRequiredPermissionsInternal(ctx, s, current, serviceNames, buckets, configName, appType, true, hostedMCP...)
}

// configPlanRequiredPermissionsWithoutServiceConsume preserves app, hosted MCP, and bucket.use
// prerequisites for Manifest v2 Unified Apps whose operation authority is checked via operation grants.
func configPlanRequiredPermissionsWithoutServiceConsume(
	ctx context.Context,
	s store.Store,
	current *store.ConfigState,
	buckets []store.Bucket,
	configName string,
	appType string,
	hostedMCP ...bool,
) (json.RawMessage, int, error) {
	return configPlanRequiredPermissionsInternal(ctx, s, current, nil, buckets, configName, appType, false, hostedMCP...)
}

// configPlanRequiredPermissionsInternal builds the persisted plan permission snapshot,
// optionally omitting coarse service.consume when per-operation grants govern access.
func configPlanRequiredPermissionsInternal(
	ctx context.Context,
	s store.Store,
	current *store.ConfigState,
	serviceNames map[uuid.UUID]string,
	buckets []store.Bucket,
	configName string,
	appType string,
	includeServiceConsume bool,
	hostedMCP ...bool,
) (json.RawMessage, int, error) {
	workspaceID, err := requiredPermissionWorkspaceID(ctx)
	if err != nil {
		return nil, 0, errRequiredPermissionContext
	}
	familyID, err := currentAppFamilyID(ctx, s, current)
	if err != nil {
		return nil, 0, err
	}
	requirements := configMutationRequirements(workspaceID, current, familyID, appType)
	// Adding hosted MCP must require its workspace creation grant alongside the shared App's SDK authority.
	if len(hostedMCP) > 0 && hostedMCP[0] {
		requirements = append(requirements, accesscontrol.Requirement{
			Permission: accesscontrol.PermissionAppMCPCreate,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID},
		})
	}
	displayNames := map[accesscontrol.ResourceRef]string{
		{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}: "workspace",
	}
	// Only coarse v1/SDK/MCP plans require wildcard service.consume; Manifest v2 apps evaluate per-operation grants.
	if includeServiceConsume {
		serviceRequirements, serviceDisplayNames, err := configServiceRequirements(serviceNames)
		if err != nil {
			return nil, 0, err
		}
		requirements = append(requirements, serviceRequirements...)
		mergeResourceDisplayNames(displayNames, serviceDisplayNames)
	}
	// A durable family keeps management scoped across immutable versions.
	if familyID != uuid.Nil {
		displayNames[accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: familyID}] = configName
	}
	bucketRequirement, bucketDisplayNames, err := configBucketRequirements(buckets)
	if err != nil {
		return nil, 0, err
	}
	requirements = append(requirements, bucketRequirement...)
	mergeResourceDisplayNames(displayNames, bucketDisplayNames)
	return marshalPlanRequiredPermissions(requirements, displayNames, nil)
}

// extractManifestV2OperationGrantRequirements parses a Manifest v2 contract once and expands
// every entry's directOperationIds ∪ transitiveOperationIds into deterministic store grant requirements.
// Non-v2 or empty manifests return (nil, nil, false, nil) so legacy v1/SDK/MCP paths stay unchanged.
func extractManifestV2OperationGrantRequirements(raw json.RawMessage) (*UnifiedAppManifestV2, []store.OperationGrantRequirement, bool, error) {
	// Empty manifests cannot declare v2 per-entry operation requirements.
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, nil, false, nil
	}
	version, err := parseRawSchemaVersion(raw)
	// Non-v2 manifests remain governed by coarse service.consume; parse errors are returned only for v2.
	if err != nil || version != UnifiedAppManifestV2SchemaVersion {
		return nil, nil, false, nil
	}
	manifest, err := ParseUnifiedAppManifestV2(raw)
	// Reject invalid v2 manifests instead of silently skipping per-operation checks.
	if err != nil {
		return nil, nil, true, err
	}
	opsByID := make(map[string]ManifestV2OperationPin, len(manifest.Operations))
	for _, op := range manifest.Operations {
		opsByID[op.ID] = op
	}
	// Index trigger and lifecycle binding operationIds by handlerEntryId so separate per-hook
	// grants are enforced even if a hand-crafted manifest omits them from the entry lists.
	hookOpsByEntry := make(map[string][]string)
	for _, trg := range manifest.Triggers {
		if len(trg.OperationIDs) > 0 {
			hookOpsByEntry[trg.HandlerEntryID] = append(hookOpsByEntry[trg.HandlerEntryID], trg.OperationIDs...)
		}
	}
	for _, lc := range manifest.Lifecycle {
		if len(lc.OperationIDs) > 0 {
			hookOpsByEntry[lc.HandlerEntryID] = append(hookOpsByEntry[lc.HandlerEntryID], lc.OperationIDs...)
		}
	}
	reqs := make([]store.OperationGrantRequirement, 0)
	for _, entry := range manifest.Entries {
		sourceSpan := formatManifestV2SourceSpan(entry.SourceSpan)
		combined := unionEntryOps(entry)
		// Merge trigger/lifecycle binding operationIds so hook-declared operations cannot bypass grants.
		if extraOps := hookOpsByEntry[entry.ID]; len(extraOps) > 0 {
			seen := make(map[string]struct{}, len(combined)+len(extraOps))
			for _, opID := range combined {
				seen[opID] = struct{}{}
			}
			for _, opID := range extraOps {
				// Deduplicate hook-declared operations already present in the entry's direct/transitive sets.
				if _, ok := seen[opID]; !ok {
					seen[opID] = struct{}{}
					combined = append(combined, opID)
				}
			}
			sort.Strings(combined)
		}
		for _, opID := range combined {
			op, ok := opsByID[opID]
			// Fail closed if an entry references an operation absent from the pinned table.
			if !ok {
				return nil, nil, true, fmt.Errorf("manifest v2 entry %q references unknown operation %q", entry.ID, opID)
			}
			serviceID, err := uuid.Parse(op.ServiceID)
			// Pin lookups require valid UUID identities before querying grants.
			if err != nil || serviceID == uuid.Nil {
				return nil, nil, true, fmt.Errorf("manifest v2 operation %q has invalid serviceId", opID)
			}
			var versionID *uuid.UUID
			// Preserve explicit version pins when declared; leave nil for wildcard matching.
			if strings.TrimSpace(op.ServiceVersionID) != "" {
				parsedVersion, err := uuid.Parse(op.ServiceVersionID)
				// Reject malformed or nil version pins so versioned grants never fall back to wildcard checks.
				if err != nil || parsedVersion == uuid.Nil {
					return nil, nil, true, fmt.Errorf("manifest v2 operation %q has invalid serviceVersionId", opID)
				}
				versionID = &parsedVersion
			}
			req := accesscontrol.OperationRequirement{
				ServiceID:          serviceID,
				ServiceVersionID:   versionID,
				StableOperationKey: op.StableKey,
				EntryID:            entry.ID,
				OperationID:        op.ID,
				SourceSpan:         sourceSpan,
			}
			// Reuse the typed validator to reject malformed keys or empty identifiers before DB checks.
			if err := accesscontrol.ValidateOperationRequirement(req); err != nil {
				return nil, nil, true, err
			}
			reqs = append(reqs, store.OperationGrantRequirement{
				EntryID:            req.EntryID,
				OperationID:        req.OperationID,
				ServiceID:          req.ServiceID,
				ServiceVersionID:   req.ServiceVersionID,
				StableOperationKey: req.StableOperationKey,
				SourceSpan:         req.SourceSpan,
			})
		}
	}
	// Deterministic ordering ensures diagnostics and audit snapshots are reproducible.
	sort.Slice(reqs, func(i, j int) bool {
		if reqs[i].EntryID != reqs[j].EntryID {
			return reqs[i].EntryID < reqs[j].EntryID
		}
		return reqs[i].OperationID < reqs[j].OperationID
	})
	return manifest, reqs, true, nil
}

// formatManifestV2SourceSpan renders a compact file:line:column reference when available.
func formatManifestV2SourceSpan(span ManifestV2SourceSpan) string {
	// Omit source span when the compiler did not record a file path.
	if strings.TrimSpace(span.File) == "" {
		return ""
	}
	return fmt.Sprintf("%s:%d:%d", span.File, span.Line, span.Column)
}

func requiredPermissionWorkspaceID(ctx context.Context) (uuid.UUID, error) {
	actor, ok := accesscontrol.ActorFromContext(ctx)
	if !ok || actor.WorkspaceID == uuid.Nil {
		return uuid.Nil, errRequiredPermissionContext
	}
	return actor.WorkspaceID, nil
}

func configServiceRequirements(serviceNames map[uuid.UUID]string) ([]accesscontrol.Requirement, map[accesscontrol.ResourceRef]string, error) {
	requirements := make([]accesscontrol.Requirement, 0, len(serviceNames))
	displayNames := make(map[accesscontrol.ResourceRef]string, len(serviceNames))
	for serviceID, serviceName := range serviceNames {
		if serviceID == uuid.Nil {
			return nil, nil, accesscontrol.ErrInvalidRequirement
		}
		resource := accesscontrol.ResourceRef{Type: accesscontrol.ResourceService, ID: serviceID}
		requirements = append(requirements, accesscontrol.Requirement{Permission: accesscontrol.PermissionServiceConsume, Resource: resource})
		displayNames[resource] = serviceName
	}
	return requirements, displayNames, nil
}

func configBucketRequirements(buckets []store.Bucket) ([]accesscontrol.Requirement, map[accesscontrol.ResourceRef]string, error) {
	requirements := make([]accesscontrol.Requirement, 0, len(buckets))
	displayNames := make(map[accesscontrol.ResourceRef]string, len(buckets))
	for _, bucket := range buckets {
		if bucket.ID == uuid.Nil || bucket.Name == "" {
			return nil, nil, accesscontrol.ErrInvalidRequirement
		}
		resource := accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucket.ID}
		requirements = append(requirements, accesscontrol.Requirement{Permission: accesscontrol.PermissionBucketUse, Resource: resource})
		displayNames[resource] = bucket.Name
	}
	return requirements, displayNames, nil
}

func mergeResourceDisplayNames(target, additions map[accesscontrol.ResourceRef]string) {
	for resource, name := range additions {
		target[resource] = name
	}
}

func currentAppFamilyID(ctx context.Context, s store.Store, current *store.ConfigState) (uuid.UUID, error) {
	if current == nil || current.LatestResourceID == nil || *current.LatestResourceID == uuid.Nil {
		return uuid.Nil, nil
	}
	if s == nil {
		return uuid.Nil, accesscontrol.ErrInvalidRequirement
	}
	app, err := s.GetApp(ctx, *current.LatestResourceID)
	if err != nil || app == nil || app.AppFamilyID == uuid.Nil {
		return uuid.Nil, accesscontrol.ErrInvalidRequirement
	}
	return app.AppFamilyID, nil
}

// configMutationRequirements keeps create workspace-scoped and existing app management family-scoped.
func configMutationRequirements(workspaceID uuid.UUID, current *store.ConfigState, familyID uuid.UUID, appType string) []accesscontrol.Requirement {
	// New apps require create at workspace scope. Once a version exists, the
	// family is the stable boundary so one grant consistently covers every version.
	if current == nil {
		return []accesscontrol.Requirement{{
			Permission: accesscontrol.AppPermission(appType, accesscontrol.PermissionAppCreate),
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID},
		}}
	}
	// A durable family keeps management scoped across immutable versions.
	if familyID != uuid.Nil {
		return []accesscontrol.Requirement{{
			Permission: accesscontrol.AppPermission(appType, accesscontrol.PermissionAppManage),
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: familyID},
		}}
	}
	return []accesscontrol.Requirement{{
		Permission: accesscontrol.AppPermission(appType, accesscontrol.PermissionAppManage),
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID},
	}}
}

func marshalPlanRequiredPermissions(requirements []accesscontrol.Requirement, displayNames map[accesscontrol.ResourceRef]string, requirementErr error) (json.RawMessage, int, error) {
	if requirementErr != nil {
		return nil, 0, requirementErr
	}
	raw, err := accesscontrol.MarshalRequiredPermissionsWithDisplayNames(requirements, displayNames)
	if err != nil {
		return nil, 0, err
	}
	return raw, len(requirements), nil
}

func serviceNamesFromResolved(services []sdkResolvedService) map[uuid.UUID]string {
	names := make(map[uuid.UUID]string, len(services))
	for _, service := range services {
		names[service.ServiceID] = service.ServiceName
	}
	return names
}

func requiredPermissionsFromContext(ctx context.Context, actions json.RawMessage) (json.RawMessage, int, error) {
	// Middleware captures the requirements it actually authorized. Persist that
	// server-owned snapshot with the plan so apply cannot accept a weaker set
	// reconstructed later from client-provided action text.
	requirements, ok := accesscontrol.RequiredPermissionsFromContext(ctx)
	if !ok || len(requirements) == 0 {
		return nil, 0, errRequiredPermissionContext
	}
	displayNames := map[accesscontrol.ResourceRef]string{}
	var namedActions []struct {
		ServiceID   uuid.UUID `json:"service_id"`
		ServiceName string    `json:"service_name"`
	}
	if json.Unmarshal(actions, &namedActions) == nil {
		for _, action := range namedActions {
			if action.ServiceID != uuid.Nil && action.ServiceName != "" {
				displayNames[accesscontrol.ResourceRef{Type: accesscontrol.ResourceService, ID: action.ServiceID}] = action.ServiceName
			}
		}
	}
	if actor, present := accesscontrol.ActorFromContext(ctx); present {
		displayNames[accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: actor.WorkspaceID}] = "workspace"
	}
	return marshalPlanRequiredPermissions(requirements, displayNames, nil)
}
