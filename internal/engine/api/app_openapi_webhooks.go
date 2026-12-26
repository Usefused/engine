package api

import (
	"context"
	"net/http"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/schemacontract"
)

// loadPhysicalAppOpenAPIWebhooks projects selected service-contract webhooks
// into OpenAPI 3.1 webhook items when the backing contract store supports
// set-based webhook lookup.
func loadPhysicalAppOpenAPIWebhooks(
	ctx context.Context,
	contracts appOpenAPIContractStore,
	export *appOpenAPIExport,
	selections []models.SDKSelection,
) ([]appOpenAPIWebhook, error) {
	if len(selections) == 0 {
		return nil, nil
	}
	webhookStore, ok := contracts.(store.ServiceContractWebhookSelectionBatchStore)
	if !ok {
		return nil, nil
	}
	requests := openAPIWebhookSelections(selections)
	if len(requests) == 0 {
		return nil, nil
	}
	matches, err := webhookStore.ListServiceContractWebhooksForSelections(ctx, requests)
	if err != nil {
		return nil, workspaceConfigHTTPError{
			status: http.StatusServiceUnavailable, code: "app_openapi_schema_unavailable", category: "dependency",
			message:     "failed to load immutable webhook schemas",
			remediation: "Restore Engine immutable service-contract storage, then retry the OpenAPI export.",
		}
	}
	if len(matches) == 0 {
		return nil, nil
	}
	metadata, err := loadAppOpenAPIWebhookMetadata(ctx, contracts, selections, matches)
	if err != nil {
		return nil, err
	}
	scopes := make(map[store.ServiceContractMetadataRef]*appOpenAPISchemaScope)
	seenKeys := make(map[string]struct{}, len(matches))
	webhooks := make([]appOpenAPIWebhook, 0, len(matches))
	for _, match := range matches {
		if match.SelectionIndex < 0 || match.SelectionIndex >= len(selections) {
			continue
		}
		eventName := strings.TrimSpace(match.Webhook.Name)
		if eventName == "" {
			continue
		}
		selection := selections[match.SelectionIndex]
		ref := store.ServiceContractMetadataRef{ServiceID: selection.ServiceID, ServiceVersionID: selection.ServiceVersionID}
		scope := scopes[ref]
		if scope == nil {
			scope = &appOpenAPISchemaScope{export: export, namespace: "Version_" + strings.ReplaceAll(ref.ServiceVersionID.String(), "-", "") + "_"}
			if owner := metadata[ref]; owner != nil {
				scope.index = owner.DefinitionIndex
			}
			scopes[ref] = scope
		}
		serviceName := strings.TrimSpace(match.ServiceName)
		if serviceName == "" && metadata[ref] != nil {
			serviceName = strings.TrimSpace(metadata[ref].Name)
		}
		key := canonicalOpenAPIWebhookKey(serviceName, eventName)
		if _, dup := seenKeys[key]; dup {
			continue
		}
		seenKeys[key] = struct{}{}

		method := strings.ToLower(strings.TrimSpace(match.Webhook.Method))
		if method == "" {
			method = "post"
		}
		summary := ""
		description := strings.TrimSpace(match.Webhook.Description)
		if match.Webhook.Contract != nil {
			if s := strings.TrimSpace(match.Webhook.Contract.Summary); s != "" {
				summary = s
			}
			if d := strings.TrimSpace(match.Webhook.Contract.Description); d != "" && description == "" {
				description = d
			}
		}
		serviceID := ""
		// Emit the stable Registry service UUID when the selection pins one so Direct Connect clients can subscribe without OAuth.
		if selection.ServiceID != uuid.Nil {
			serviceID = selection.ServiceID.String()
		}
		webhooks = append(webhooks, appOpenAPIWebhook{
			key:         key,
			serviceID:   serviceID,
			serviceName: serviceName,
			eventName:   eventName,
			method:      method,
			summary:     summary,
			description: description,
			bodySchema:  physicalWebhookBodySchema(match.Webhook, scope),
		})
	}
	sort.Slice(webhooks, func(i, j int) bool { return webhooks[i].key < webhooks[j].key })
	return webhooks, export.err
}

func openAPIWebhookSelections(selections []models.SDKSelection) []store.ServiceContractWebhookSelection {
	requests := make([]store.ServiceContractWebhookSelection, 0, len(selections))
	for index, selection := range selections {
		selectAll := selection.SelectAll || selection.WebhookSelectAll
		if !selectAll && len(selection.WebhookIDs) == 0 && len(selection.WebhookNames) == 0 {
			continue
		}
		requests = append(requests, store.ServiceContractWebhookSelection{
			SelectionIndex:   index,
			ServiceID:        selection.ServiceID,
			ServiceVersionID: selection.ServiceVersionID,
			SelectAll:        selectAll,
			WebhookIDs:       selection.WebhookIDs,
			WebhookNames:     selection.WebhookNames,
		})
	}
	return requests
}

func loadAppOpenAPIWebhookMetadata(
	ctx context.Context,
	contracts appOpenAPIContractStore,
	selections []models.SDKSelection,
	matches []store.ServiceContractWebhookMatch,
) (map[store.ServiceContractMetadataRef]*fusedobject.ServiceMetadata, error) {
	seen := make(map[store.ServiceContractMetadataRef]bool)
	refs := make([]store.ServiceContractMetadataRef, 0)
	for _, match := range matches {
		if match.SelectionIndex < 0 || match.SelectionIndex >= len(selections) {
			continue
		}
		if match.Webhook.Contract == nil || match.Webhook.Contract.RequestContent == nil {
			continue
		}
		shared := false
		err := schemacontract.Walk(match.Webhook.Contract.RequestContent, func(schema *fusedobject.SchemaContract) error {
			shared = shared || schema.SharedDefinitions
			return nil
		})
		if err != nil {
			return nil, unavailableAppOpenAPISchemaError()
		}
		if !shared {
			continue
		}
		selection := selections[match.SelectionIndex]
		ref := store.ServiceContractMetadataRef{ServiceID: selection.ServiceID, ServiceVersionID: selection.ServiceVersionID}
		if !seen[ref] {
			seen[ref] = true
			refs = append(refs, ref)
		}
	}
	if len(refs) == 0 {
		return nil, nil
	}
	batch, ok := contracts.(store.ServiceContractMetadataBatchStore)
	if !ok {
		return nil, unavailableAppOpenAPISchemaError()
	}
	metadata, err := batch.ListServiceContractMetadata(ctx, refs)
	if err != nil {
		return nil, unavailableAppOpenAPISchemaError()
	}
	for _, ref := range refs {
		if err := validateAppOpenAPIMetadata(ref, metadata[ref]); err != nil {
			return nil, err
		}
	}
	return metadata, nil
}

func canonicalOpenAPIWebhookKey(serviceName, eventName string) string {
	svc := strings.ToLower(strings.TrimSpace(serviceName))
	evt := strings.TrimSpace(eventName)
	if svc == "" {
		return evt
	}
	if strings.HasPrefix(strings.ToLower(evt), svc+".") {
		return evt
	}
	return svc + "." + evt
}

func physicalWebhookBodySchema(webhook fusedobject.Webhook, scope *appOpenAPISchemaScope) map[string]any {
	if webhook.Contract != nil && webhook.Contract.RequestContent != nil {
		if rep, ok := pickWebhookRequestRepresentation(webhook.Contract.RequestContent); ok && rep.Schema != nil {
			return scope.schema(rep.Schema)
		}
	}
	if webhook.RequestBody != nil {
		return fusedObjectSchemaToOpenAPI(webhook.RequestBody)
	}
	return map[string]any{"type": "object", "additionalProperties": true}
}

func pickWebhookRequestRepresentation(content *fusedobject.RequestContent) (fusedobject.RequestRepresentation, bool) {
	if content == nil || len(content.Representations) == 0 {
		return fusedobject.RequestRepresentation{}, false
	}
	for _, rep := range content.Representations {
		if strings.Contains(strings.ToLower(rep.MediaType), "json") && rep.Schema != nil {
			return rep, true
		}
	}
	for _, rep := range content.Representations {
		if rep.Schema != nil {
			return rep, true
		}
	}
	return fusedobject.RequestRepresentation{}, false
}

func fusedObjectSchemaToOpenAPI(s *fusedobject.Schema) map[string]any {
	if s == nil {
		return map[string]any{"type": "object", "additionalProperties": true}
	}
	out := make(map[string]any)
	if s.Ref != "" {
		out["$ref"] = s.Ref
		return out
	}
	if s.Type != "" {
		out["type"] = s.Type
	}
	if s.Format != "" {
		out["format"] = s.Format
	}
	if len(s.Properties) > 0 {
		props := make(map[string]any, len(s.Properties))
		for k, v := range s.Properties {
			vCopy := v
			props[k] = fusedObjectSchemaToOpenAPI(&vCopy)
		}
		out["properties"] = props
	}
	if s.Items != nil {
		out["items"] = fusedObjectSchemaToOpenAPI(s.Items)
	}
	if s.AdditionalProperties != nil {
		out["additionalProperties"] = fusedObjectSchemaToOpenAPI(s.AdditionalProperties)
	}
	if len(s.Required) > 0 {
		req := append([]string(nil), s.Required...)
		sort.Strings(req)
		out["required"] = req
	}
	if s.Example != nil {
		out["example"] = s.Example
	}
	if len(out) == 0 {
		out["type"] = "object"
		out["additionalProperties"] = true
	}
	return out
}

func openAPIWebhooksMap(webhooks []appOpenAPIWebhook) map[string]any {
	result := make(map[string]any, len(webhooks))
	for _, wh := range webhooks {
		op := map[string]any{
			"requestBody": map[string]any{
				"required": true,
				"content": map[string]any{
					"application/json": map[string]any{
						"schema": wh.bodySchema,
					},
				},
			},
			"responses": map[string]any{
				"200": map[string]any{"description": "Webhook received"},
			},
			"x-fused-event": wh.eventName,
		}
		// Include the stable Registry service UUID alongside the display name for non-OAuth webhook subscribers.
		if wh.serviceID != "" {
			op["x-fused-service-id"] = wh.serviceID
		}
		if wh.serviceName != "" {
			op["x-fused-service"] = wh.serviceName
		}
		if wh.summary != "" {
			op["summary"] = wh.summary
		}
		if wh.description != "" {
			op["description"] = wh.description
		}
		result[wh.key] = map[string]any{
			wh.method: op,
		}
	}
	return result
}
