package api

import (
	"context"
	"sort"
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
	// Agent bindings are only valid for SDK and MCP families; querying agents for unified_app returns no rows.
	if repository := agentRepository(engineStore); repository != nil && (family == nil || family.Kind != store.AppKindUnifiedApp) {
		agents, err = repository.ReadBindings(ctx, app.AccountID, app.AppID)
		// An unreadable selection must not silently disappear from the exported contract.
		if err != nil {
			return nil, err
		}
	}
	unifiedApps, err := storedOpenAPIUnifiedAppBindings(ctx, engineStore, app)
	if err != nil {
		return nil, err
	}
	return buildAppOpenAPIWithAttachments(ctx, engineStore, contracts, bundles, app, family, filter, bindings, agents, unifiedApps)
}

// storedOpenAPIUnifiedAppBindings reads immutable attached Unified App contracts from the published consumer version.
func storedOpenAPIUnifiedAppBindings(ctx context.Context, engineStore store.Store, app *store.App) ([]models.UnifiedAppBinding, error) {
	count := 0
	for _, key := range app.CapabilityKeys {
		if strings.HasPrefix(key, "unified:") {
			count++
		}
	}
	repository, ok := engineStore.(store.UnifiedAppAttachmentStore)
	if !ok {
		if count > 0 {
			return nil, unavailableAppOpenAPISchemaError()
		}
		return nil, nil
	}
	bindings, err := repository.ReadUnifiedAppBindings(ctx, app.AccountID, app.AppID)
	if err != nil {
		if count == 0 {
			return nil, nil
		}
		return nil, unavailableAppOpenAPISchemaError()
	}
	if count > 0 && len(bindings) != count {
		return nil, unavailableAppOpenAPISchemaError()
	}
	return bindings, nil
}

// appendAttachedUnifiedAppOpenAPIOperations exports attached `unified_app:<alias>` operations and their backing services.
func appendAttachedUnifiedAppOpenAPIOperations(ctx context.Context, engineStore store.Store, bundles store.UnifiedAppBundleStore, export *appOpenAPIExport, accountID uuid.UUID, bindings []models.UnifiedAppBinding, filter string) error {
	for _, binding := range bindings {
		name := attachedAppOperationPrefix + binding.Alias
		if filter != "" && filter != name {
			continue
		}
		if !unifiedAppAlias.MatchString(binding.Alias) {
			return invalidAppOpenAPIProjectionError("Unified App alias is unavailable")
		}
		scope := &appOpenAPISchemaScope{export: export, namespace: "UnifiedApp_" + openAPIOperationComponentKey(name) + "_"}
		input := scope.schema(&fusedobject.SchemaContract{Raw: binding.InputSchema})
		output := scope.schema(&fusedobject.SchemaContract{Raw: binding.OutputSchema})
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
		if services := resolveAttachedUnifiedAppOpenAPIServices(ctx, engineStore, bundles, accountID, binding, 0); len(services) > 0 {
			request["x-fused-services"] = services
		}
		export.operations = append(export.operations, appOpenAPIOperation{
			name:           name,
			requestSchema:  request,
			responseSchema: unifiedAppOpenAPIResponseSchema(output),
		})
	}
	return nil
}

func resolveAttachedUnifiedAppOpenAPIServices(ctx context.Context, engineStore store.Store, bundles store.UnifiedAppBundleStore, accountID uuid.UUID, binding models.UnifiedAppBinding, depth int) []string {
	if bundles == nil || depth >= maxUnifiedAppCallDepth || binding.AppID == uuid.Nil {
		return nil
	}
	bundle, err := bundles.GetUnifiedAppBundle(ctx, binding.AppID)
	if err != nil || bundle == nil {
		return nil
	}
	if binding.SourceHash != "" && bundle.SourceHash != binding.SourceHash {
		return nil
	}
	if binding.BundleDigest != "" && store.UnifiedAppBundleDigest([]byte(bundle.BundleJS)) != binding.BundleDigest {
		return nil
	}
	manifest, err := parseUnifiedAppManifest(bundle.Manifest)
	if err != nil {
		return nil
	}
	return resolveUnifiedAppOpenAPIServices(ctx, engineStore, bundles, accountID, binding.AppID, manifest, depth)
}

func resolveUnifiedAppOpenAPIServices(ctx context.Context, engineStore store.Store, bundles store.UnifiedAppBundleStore, accountID, appID uuid.UUID, manifest *unifiedAppManifest, depth int) []string {
	seen := make(map[string]struct{})
	for _, svc := range manifestSelectedServices(manifest) {
		seen[svc] = struct{}{}
	}
	if depth+1 < maxUnifiedAppCallDepth && engineStore != nil && accountID != uuid.Nil && appID != uuid.Nil {
		if repository, ok := engineStore.(store.UnifiedAppAttachmentStore); ok {
			if children, err := repository.ReadUnifiedAppBindings(ctx, accountID, appID); err == nil {
				for _, child := range children {
					for _, svc := range resolveAttachedUnifiedAppOpenAPIServices(ctx, engineStore, bundles, accountID, child, depth+1) {
						seen[svc] = struct{}{}
					}
				}
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for svc := range seen {
		out = append(out, svc)
	}
	sort.Strings(out)
	return out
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
