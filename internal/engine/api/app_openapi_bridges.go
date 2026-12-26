package api

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
)

// buildStoredAppOpenAPIDocument loads local schemas from the exact successful app publication.
func buildStoredAppOpenAPIDocument(ctx context.Context, engineStore store.Store, contracts appOpenAPIContractStore, bundles store.UnifiedAppBundleStore, app *store.App, family *store.AppFamily, filter string) ([]byte, error) {
	bindings, err := storedOpenAPIBridgeBindings(ctx, engineStore, app)
	// Missing immutable contracts cannot silently disappear from a mixed export.
	if err != nil {
		return nil, err
	}
	var agents []models.AgentBinding
	// Unified Apps project strictly Manifest v2 exports; legacy agent bindings apply only to sdk/mcp families.
	if family == nil || family.Kind != store.AppKindUnifiedApp {
		// Optional agent storage preserves compatibility for existing provider-only adapters.
		if repository := agentRepository(engineStore); repository != nil {
			agents, err = repository.ReadBindings(ctx, app.AccountID, app.AppID)
			// An unreadable selection must not silently disappear from the exported contract.
			if err != nil {
				return nil, err
			}
		}
	}
	unifiedApps, err := storedOpenAPIUnifiedAppBindings(ctx, engineStore, app)
	// Preserve attached Unified App contract failures instead of silently omitting them from export.
	if err != nil {
		return nil, err
	}
	return buildAppOpenAPIWithAttachments(ctx, engineStore, contracts, bundles, app, family, filter, bindings, agents, unifiedApps)
}

// storedOpenAPIUnifiedAppBindings reads immutable attached Unified App contracts from the published consumer version.
func storedOpenAPIUnifiedAppBindings(ctx context.Context, engineStore store.Store, app *store.App) ([]models.UnifiedAppBinding, error) {
	count := 0
	for _, key := range app.CapabilityKeys {
		// Count immutable unified capability grants so storage mismatches fail closed.
		if strings.HasPrefix(key, "unified:") {
			count++
		}
	}
	repository, ok := engineStore.(store.UnifiedAppAttachmentStore)
	// Legacy stores without attachment persistence are acceptable only when no unified capabilities are granted.
	if !ok {
		// Fail closed when the app declares unified capabilities that the active store cannot read.
		if count > 0 {
			return nil, unavailableAppOpenAPISchemaError()
		}
		return nil, nil
	}
	bindings, err := repository.ReadUnifiedAppBindings(ctx, app.AccountID, app.AppID)
	// Distinguish unreadable attachment storage for apps that actually require attached Unified Apps.
	if err != nil {
		// Apps without unified capabilities can proceed even when optional attachment persistence is unavailable.
		if count == 0 {
			return nil, nil
		}
		return nil, unavailableAppOpenAPISchemaError()
	}
	// Require every declared unified capability to resolve to its preserved binding contract.
	if count > 0 && len(bindings) != count {
		return nil, unavailableAppOpenAPISchemaError()
	}
	return bindings, nil
}

// appendAttachedUnifiedAppOpenAPIOperations exports attached `unified_app:<alias>` operations and their backing services.
func appendAttachedUnifiedAppOpenAPIOperations(ctx context.Context, engineStore store.Store, bundles store.UnifiedAppBundleStore, export *appOpenAPIExport, accountID uuid.UUID, bindings []models.UnifiedAppBinding, filter string) error {
	for _, binding := range bindings {
		name := attachedAppOperationPrefix + binding.Alias
		// Skip non-matching aliases when exporting a single filtered operation.
		if filter != "" && filter != name {
			continue
		}
		// Reject malformed aliases so attached Unified Apps cannot publish unsafe operation identifiers.
		if !unifiedAppAlias.MatchString(binding.Alias) {
			return invalidAppOpenAPIProjectionError("Unified App alias is unavailable")
		}
		scope := &appOpenAPISchemaScope{export: export, namespace: "UnifiedApp_" + openAPIOperationComponentKey(name) + "_"}
		input := scope.schema(&fusedobject.SchemaContract{Raw: binding.InputSchema})
		output := scope.schema(&fusedobject.SchemaContract{Raw: binding.OutputSchema})
		// Abort export if schema rewriting failed while moving local $ref definitions into OpenAPI components.
		if export.err != nil {
			return export.err
		}
		request := map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"operation", "input"},
			"properties": map[string]any{
				"operation": map[string]any{"type": "string", "const": name, "enum": []string{name}},
				"input":     input,
			},
		}
		// Export backing service keys on attached legacy unified_app:<alias> operations when resolvable.
		if services := resolveAttachedUnifiedAppOpenAPIServices(ctx, engineStore, bundles, accountID, binding, 0); len(services) > 0 {
			request["x-fused-services"] = services
		}
		export.operations = append(export.operations, appOpenAPIOperation{
			name:           name,
			requestSchema:  request,
			responseSchema: unifiedAppOpenAPIResponseSchema(name, output),
		})
	}
	return nil
}

// resolveAttachedUnifiedAppOpenAPIServices validates an attached Unified App bundle digest
// and resolves its direct and transitively attached backing service keys across v1 and v2 manifests.
func resolveAttachedUnifiedAppOpenAPIServices(ctx context.Context, engineStore store.Store, bundles store.UnifiedAppBundleStore, accountID uuid.UUID, binding models.UnifiedAppBinding, depth int) []string {
	// Stop recursion when bundle storage is absent, depth ceiling is reached, or target app ID is empty.
	if bundles == nil || depth >= maxUnifiedAppCallDepth || binding.AppID == uuid.Nil {
		return nil
	}
	bundle, err := bundles.GetUnifiedAppBundle(ctx, binding.AppID)
	// Skip unreadable or missing target bundles without failing the entire SDK OpenAPI projection.
	if err != nil || bundle == nil {
		return nil
	}
	// Require matching source hash whenever the attachment pinned one at plan time.
	if binding.SourceHash != "" && bundle.SourceHash != binding.SourceHash {
		return nil
	}
	// Require matching bundle digest whenever the attachment pinned one at plan time.
	if binding.BundleDigest != "" && store.UnifiedAppBundleDigest([]byte(bundle.BundleJS)) != binding.BundleDigest {
		return nil
	}
	return resolveUnifiedAppOpenAPIServices(ctx, engineStore, bundles, accountID, binding.AppID, bundle.Manifest, depth)
}

// resolveUnifiedAppOpenAPIServices collects sorted distinct service keys declared directly
// on rawManifest (supporting both Manifest v2 and legacy v1) and transitively on child apps.
func resolveUnifiedAppOpenAPIServices(ctx context.Context, engineStore store.Store, bundles store.UnifiedAppBundleStore, accountID, appID uuid.UUID, rawManifest json.RawMessage, depth int) []string {
	services := manifestSelectedServices(rawManifest)
	// Traverse child attachments and Manifest v2 useApp dependencies within the call-depth ceiling.
	if depth+1 < maxUnifiedAppCallDepth && engineStore != nil && accountID != uuid.Nil && appID != uuid.Nil {
		visitedTargets := make(map[uuid.UUID]struct{})
		// Collect backing services from explicitly stored child Unified App attachment bindings.
		if repository, ok := engineStore.(store.UnifiedAppAttachmentStore); ok {
			// Ignore unreadable child binding rows so one missing attachment does not abort OpenAPI export.
			if children, err := repository.ReadUnifiedAppBindings(ctx, accountID, appID); err == nil {
				for _, child := range children {
					visitedTargets[child.AppFamilyID] = struct{}{}
					services = append(services, resolveAttachedUnifiedAppOpenAPIServices(ctx, engineStore, bundles, accountID, child, depth+1)...)
				}
			}
		}
		// Also walk Manifest v2 useApp target families whose active promoted versions were not already traversed via attachment bindings.
		if v2, err := ParseUnifiedAppManifestV2(rawManifest); err == nil && len(v2.Apps) > 0 {
			// Only follow useApp family references when traffic routing and bundle storage are both wired.
			if targets, ok := engineStore.(unifiedAppTrafficReader); ok && bundles != nil {
				for _, dep := range v2.Apps {
					targetFamilyID, parseErr := uuid.Parse(strings.TrimSpace(dep.TargetFamilyID))
					// Skip malformed family references before attempting traffic target resolution.
					if parseErr != nil || targetFamilyID == uuid.Nil {
						continue
					}
					// Deduplicate target families already traversed via attachments or earlier deps to prevent cycles.
					if _, already := visitedTargets[targetFamilyID]; already {
						continue
					}
					visitedTargets[targetFamilyID] = struct{}{}
					activeAppID, activeErr := targets.UnifiedAppTrafficTarget(ctx, targetFamilyID)
					// Skip unpromoted or unavailable target families rather than aborting OpenAPI export.
					if activeErr != nil || activeAppID == uuid.Nil {
						continue
					}
					childBundle, bundleErr := bundles.GetUnifiedAppBundle(ctx, activeAppID)
					// Only inspect target bundles that are present in storage.
					if bundleErr != nil || childBundle == nil {
						continue
					}
					services = append(services, resolveUnifiedAppOpenAPIServices(ctx, engineStore, bundles, accountID, activeAppID, childBundle.Manifest, depth+1)...)
				}
			}
		}
	}
	return sortedDistinctStrings(services)
}

// storedOpenAPIBridgeBindings reads immutable local contracts even when a lightweight app projection omits capability keys.
func storedOpenAPIBridgeBindings(ctx context.Context, engineStore store.Store, app *store.App) ([]models.BridgeBinding, error) {
	count := 0
	for _, key := range app.CapabilityKeys {
		// Capability keys are server-generated and keep local scope separate from provider names.
		if strings.HasPrefix(key, "bridge:") {
			count++
		}
	}
	repository, ok := engineStore.(store.BridgeBindingStore)
	// Provider-only legacy adapters have no local contract storage, while known Bridge scope must fail closed.
	if !ok {
		if count > 0 {
			return nil, unavailableAppOpenAPISchemaError()
		}
		return nil, nil
	}
	bindings, err := repository.ReadBridgeBindings(ctx, app.AccountID, app.AppID)
	// Every immutable local capability must have its preserved contract.
	if err != nil || (count > 0 && len(bindings) != count) {
		return nil, unavailableAppOpenAPISchemaError()
	}
	return bindings, nil
}

// appendBridgeOpenAPIOperations exposes unary aliases and preserves their pinned JSON Schema references.
func appendBridgeOpenAPIOperations(export *appOpenAPIExport, bindings []models.BridgeBinding, filter string) error {
	for _, binding := range bindings {
		name := "bridge:" + binding.Alias
		// Events use the SDK receiver and cannot be advertised as callable REST operations.
		if binding.Kind == "event" || filter != "" && filter != name {
			continue
		}
		// Corrupt aliases cannot create misleading public operation identifiers.
		if !unifiedAppAlias.MatchString(binding.Alias) {
			return invalidAppOpenAPIProjectionError("Bridge alias is unavailable")
		}
		scope := &appOpenAPISchemaScope{export: export, namespace: "Bridge_" + openAPIOperationComponentKey(name) + "_"}
		input := scope.schema(&fusedobject.SchemaContract{Raw: binding.InputSchema})
		output := scope.schema(&fusedobject.SchemaContract{Raw: binding.OutputSchema})
		// Shared export rewriting keeps local refs valid after schemas move into OpenAPI components.
		if export.err != nil {
			return export.err
		}
		request := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"operation", "input"}, "properties": map[string]any{
			"operation": map[string]any{"type": "string", "const": name, "enum": []string{name}}, "input": input,
		}}
		export.operations = append(export.operations, appOpenAPIOperation{name: name, requestSchema: request, responseSchema: bridgeOpenAPIResponseSchema(name, output)})
	}
	return nil
}

// bridgeOpenAPIResponseSchema matches the shared REST envelope while retaining the exact local result schema.
func bridgeOpenAPIResponseSchema(operation string, output map[string]any) map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"app_id", "operation", "kind", "status_code", "results"}, "properties": map[string]any{
		"app_id":      map[string]any{"type": "string", "format": "uuid"},
		"operation":   map[string]any{"type": "string", "const": operation, "enum": []string{operation}},
		"kind":        map[string]any{"type": "string", "const": "bridge", "enum": []string{"bridge"}},
		"status_code": map[string]any{"type": "integer", "const": 200},
		"results":     map[string]any{"type": "array", "minItems": 1, "maxItems": 1, "items": output},
	}}
}
