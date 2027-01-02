package sandbox

import (
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
)

// bucketMCPToolEntry holds the decoded fields of one tool entry in a bucket-scoped MCP catalog snapshot.
type bucketMCPToolEntry struct {
	Name         string          `json:"name"`
	Title        string          `json:"title"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"inputSchema"`
	OutputSchema json.RawMessage `json:"outputSchema"`
	stableKey    string
}

// bucketMCPPromptArgEntry holds one argument declaration on a bucket-scoped MCP prompt entry.
type bucketMCPPromptArgEntry struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Required    bool   `json:"required"`
}

// bucketMCPPromptEntry holds the decoded fields of one prompt entry in a bucket-scoped MCP catalog snapshot.
type bucketMCPPromptEntry struct {
	Name        string                    `json:"name"`
	Title       string                    `json:"title"`
	Description string                    `json:"description"`
	Arguments   []bucketMCPPromptArgEntry `json:"arguments"`
	stableKey   string
}

// bucketMCPResourceEntry holds the decoded fields of one fixed resource entry in a bucket-scoped MCP catalog snapshot.
type bucketMCPResourceEntry struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	URI         string `json:"uri"`
	Description string `json:"description"`
	MimeType    string `json:"mimeType"`
}

// bucketMCPResourceTemplateEntry holds the decoded fields of one resource template entry in a bucket-scoped MCP catalog snapshot.
type bucketMCPResourceTemplateEntry struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	URITemplate string `json:"uriTemplate"`
	Description string `json:"description"`
	MimeType    string `json:"mimeType"`
}

// mergeBucketMCPCatalogEndpoints replaces a service version's baseline MCP endpoints with the approved
// bucket-scoped MCP catalog snapshot while preserving all non-MCP (REST, GraphQL, A2A) endpoints first.
// Because MCP operations execute under `<service>/mcp:<op>`, MCP tool names are tracked in an isolated
// surface namespace rather than being prefixed when primary REST, GraphQL, or A2A operations share a name.
func mergeBucketMCPCatalogEndpoints(
	versionID uuid.UUID,
	versionName string,
	metadata *fusedobject.ServiceMetadata,
	existing []fusedobject.Endpoint,
	snap *store.MCPCatalogSnapshot,
) []fusedobject.Endpoint {
	// Keep baseline contract operations untouched whenever the bucket has no synced MCP catalog override.
	if snap == nil {
		return existing
	}

	kept := make([]fusedobject.Endpoint, 0, len(existing)+len(snap.Catalog.Tools))
	mcpUsedNames := make(map[string]bool, len(snap.Catalog.Tools)+8)
	usedStableKeys := make(map[string]bool, len(existing)+8)
	for _, ep := range existing {
		// Drop baseline Registry MCP endpoints when a bucket-specific MCP snapshot is active for this token's bucket.
		if strings.EqualFold(strings.TrimSpace(ep.ProviderProtocol), models.ProviderProtocolMCP) {
			continue
		}
		kept = append(kept, ep)
		// Reserve primary stable keys so repeated merges remain deterministic and collision-free.
		if ep.StableKey != "" {
			usedStableKeys[ep.StableKey] = true
		}
	}

	security := buildBucketMCPSecurityRequirements(metadata)
	var servers fusedobject.Servers
	// Bind the bucket snapshot's reviewed MCP Streamable HTTP endpoint URL as the operation server when present.
	if endpointURL := strings.TrimSpace(snap.URL); endpointURL != "" {
		servers = fusedobject.Servers{{
			URL:         endpointURL,
			Description: "MCP Streamable HTTP endpoint",
			IsDefault:   true,
		}}
	}

	kept = append(kept, synthesizeBucketMCPTools(versionID, versionName, snap, servers, security, mcpUsedNames, usedStableKeys)...)
	kept = append(kept, synthesizeBucketMCPPrompts(versionID, versionName, snap, servers, security, mcpUsedNames, usedStableKeys)...)
	kept = append(kept, synthesizeBucketMCPResources(versionID, versionName, snap, servers, security, mcpUsedNames, usedStableKeys)...)
	kept = append(kept, synthesizeBucketMCPResourceTemplates(versionID, versionName, snap, servers, security, mcpUsedNames, usedStableKeys)...)
	return kept
}

// synthesizeDeferredMCPToolEndpoint constructs a callable MCP tool endpoint for an endpoint-only ("deferred")
// MCP service whose bound bucket has not yet synced a catalog (enabling seamless first-call OAuth connect links).
func synthesizeDeferredMCPToolEndpoint(
	versionID uuid.UUID,
	versionName string,
	metadata *fusedobject.ServiceMetadata,
	toolName string,
) fusedobject.Endpoint {
	mcpURL := ""
	// Bind the deferred MCP endpoint URL recorded on the service metadata snapshot.
	if metadata != nil {
		mcpURL = strings.TrimSpace(metadata.DeferredMCPURL)
	}
	var servers fusedobject.Servers
	// Attach the MCP Streamable HTTP endpoint as the operation's default server when present.
	if mcpURL != "" {
		servers = fusedobject.Servers{{
			URL:         mcpURL,
			Description: "MCP Streamable HTTP endpoint",
			IsDefault:   true,
		}}
	}
	stableKey := "mcp:tool:" + toolName
	path := "/mcp/tools/" + toolName
	inSchema := rawSchemaContract(nil, `{"type":"object","additionalProperties":true}`)
	outSchema := rawSchemaContract(nil, `{"type":"object","additionalProperties":true}`)
	return fusedobject.Endpoint{
		ID:               bucketSurfaceOperationID(versionID, stableKey),
		StableKey:        stableKey,
		Name:             toolName,
		Description:      "Deferred MCP tool operation",
		ResourceName:     "mcp",
		Version:          versionName,
		Method:           "POST",
		Path:             path,
		NormalizedPath:   path,
		OperationServers: servers,
		Parameters:       fusedobject.Parameters{},
		RequestContent: &fusedobject.RequestContent{
			Required: false,
			Representations: []fusedobject.RequestRepresentation{{
				MediaType:     "application/json",
				Serialization: fusedobject.RequestSerializationJSON,
				Schema:        &inSchema,
			}},
		},
		Responses: fusedobject.Responses{
			"200": {
				Description: "MCP tool result",
				Representations: []fusedobject.ResponseRepresentation{{
					MediaType: "application/json",
					Schema:    &outSchema,
				}},
			},
		},
		ProviderProtocol:     models.ProviderProtocolMCP,
		OperationKind:        models.OperationKindTool,
		SecurityRequirements: buildBucketMCPSecurityRequirements(metadata),
	}
}

// buildBucketMCPSecurityRequirements translates service metadata AuthConfigs into non-empty authrouting.Requirements.
func buildBucketMCPSecurityRequirements(metadata *fusedobject.ServiceMetadata) authrouting.Requirements {
	// Zero-auth services emit one explicit anonymous alternative so outbound auth routing sees a non-empty contract.
	if metadata == nil || len(metadata.AuthConfigs) == 0 {
		return authrouting.Requirements{{Schemes: []authrouting.Requirement{}}}
	}
	requirements := make(authrouting.Requirements, 0, len(metadata.AuthConfigs))
	for _, cfg := range metadata.AuthConfigs {
		name := strings.TrimSpace(cfg.Name)
		// Skip unnamed entries so every security alternative references an addressable scheme name.
		if name == "" {
			continue
		}
		requirements = append(requirements, authrouting.Alternative{
			Schemes: []authrouting.Requirement{{Scheme: name, Scopes: []string{}}},
		})
	}
	// Fall back to explicit anonymous requirements if no configured scheme carried a valid name.
	if len(requirements) == 0 {
		return authrouting.Requirements{{Schemes: []authrouting.Requirement{}}}
	}
	return requirements
}

// synthesizeBucketMCPTools converts valid bucket-synced MCP tools into callable fusedobject.Endpoint entries.
func synthesizeBucketMCPTools(
	versionID uuid.UUID,
	versionName string,
	snap *store.MCPCatalogSnapshot,
	servers fusedobject.Servers,
	security authrouting.Requirements,
	usedNames map[string]bool,
	usedStableKeys map[string]bool,
) []fusedobject.Endpoint {
	// Short-circuit when the bucket catalog declares zero tools.
	if len(snap.Catalog.Tools) == 0 {
		return nil
	}
	tools := make([]bucketMCPToolEntry, 0, len(snap.Catalog.Tools))
	for _, rawTool := range snap.Catalog.Tools {
		var tool bucketMCPToolEntry
		// Skip malformed raw JSON entries rather than failing the entire runtime catalog read.
		if json.Unmarshal(rawTool, &tool) != nil {
			continue
		}
		tool.Name = strings.TrimSpace(tool.Name)
		// Require a non-empty, control-character-free tool identifier before building a stable key.
		if tool.Name == "" || containsControlChars(tool.Name) {
			continue
		}
		stableKey := "mcp:tool:" + tool.Name
		// Skip duplicate tool entries already present on this version snapshot.
		if usedStableKeys[stableKey] {
			continue
		}
		tool.stableKey = stableKey
		tools = append(tools, tool)
	}
	// Sort tools deterministically by protocol name so synthesis order never depends on upstream ordering.
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })

	defaultOutSchema := rawSchemaContract(nil, `{"type":"object","additionalProperties":true}`)
	endpoints := make([]fusedobject.Endpoint, 0, len(tools))
	for _, tool := range tools {
		// Guard against duplicate tool names in unnormalized snapshot payloads.
		if usedStableKeys[tool.stableKey] {
			continue
		}
		usedStableKeys[tool.stableKey] = true
		opName := disambiguateBucketMCPOperationName(tool.Name, "mcp_", usedNames)

		description := strings.TrimSpace(tool.Description)
		// Fall back to the MCP tool display title when description is omitted.
		if description == "" {
			description = strings.TrimSpace(tool.Title)
		}

		inSchema, hasRequired := rawObjectInputSchemaContract(tool.InputSchema)
		reqContent := &fusedobject.RequestContent{
			Required: hasRequired,
			Representations: []fusedobject.RequestRepresentation{{
				MediaType:     "application/json",
				Serialization: fusedobject.RequestSerializationJSON,
				Schema:        &inSchema,
			}},
		}

		outSchema := defaultOutSchema
		// Preserve the tool's declared outputSchema whenever it is a non-empty JSON Schema object.
		if isNonEmptyRawObjectSchema(tool.OutputSchema) {
			outSchema = rawSchemaContract(tool.OutputSchema, `{"type":"object","additionalProperties":true}`)
		}
		outCopy := outSchema
		path := "/mcp/tools/" + tool.Name

		endpoints = append(endpoints, fusedobject.Endpoint{
			ID:               bucketSurfaceOperationID(versionID, tool.stableKey),
			StableKey:        tool.stableKey,
			Name:             opName,
			Description:      description,
			ResourceName:     "mcp",
			Version:          versionName,
			Method:           "POST",
			Path:             path,
			NormalizedPath:   path,
			OperationServers: cloneEndpointServers(servers),
			Parameters:       fusedobject.Parameters{},
			RequestContent:   reqContent,
			Responses: fusedobject.Responses{
				"200": {
					Description: "MCP tool result",
					Representations: []fusedobject.ResponseRepresentation{{
						MediaType: "application/json",
						Schema:    &outCopy,
					}},
				},
			},
			ProviderProtocol:     models.ProviderProtocolMCP,
			OperationKind:        models.OperationKindTool,
			SecurityRequirements: cloneAuthRequirements(security),
		})
	}
	return endpoints
}

// synthesizeBucketMCPPrompts converts valid bucket-synced MCP prompts into callable POST /mcp/prompts/<name> endpoints.
func synthesizeBucketMCPPrompts(
	versionID uuid.UUID,
	versionName string,
	snap *store.MCPCatalogSnapshot,
	servers fusedobject.Servers,
	security authrouting.Requirements,
	usedNames map[string]bool,
	usedStableKeys map[string]bool,
) []fusedobject.Endpoint {
	// Short-circuit when the bucket catalog declares zero prompts.
	if len(snap.Catalog.Prompts) == 0 {
		return nil
	}
	prompts := make([]bucketMCPPromptEntry, 0, len(snap.Catalog.Prompts))
	for _, rawPrompt := range snap.Catalog.Prompts {
		var prompt bucketMCPPromptEntry
		// Skip malformed raw JSON prompt entries defensively.
		if json.Unmarshal(rawPrompt, &prompt) != nil {
			continue
		}
		prompt.Name = strings.TrimSpace(prompt.Name)
		// Reject blank or control-character prompt names before synthesis.
		if prompt.Name == "" || containsControlChars(prompt.Name) {
			continue
		}
		stableKey := "mcp:prompt:" + prompt.Name
		// Skip prompts whose stable key was already emitted.
		if usedStableKeys[stableKey] {
			continue
		}
		prompt.stableKey = stableKey
		prompts = append(prompts, prompt)
	}
	// Sort prompts deterministically by protocol name.
	sort.Slice(prompts, func(i, j int) bool { return prompts[i].Name < prompts[j].Name })

	promptOutSchema := rawSchemaContract(
		nil,
		`{"type":"object","required":["text","messages"],"properties":{"description":{"type":"string"},"text":{"type":"string"},"messages":{"type":"array","items":{"type":"object","additionalProperties":true}}}}`,
	)
	endpoints := make([]fusedobject.Endpoint, 0, len(prompts))
	for _, prompt := range prompts {
		// Deduplicate repeated prompt names in unnormalized fixtures.
		if usedStableKeys[prompt.stableKey] {
			continue
		}
		usedStableKeys[prompt.stableKey] = true
		opName := disambiguateBucketMCPOperationName(prompt.Name, "prompt_", usedNames)

		description := strings.TrimSpace(prompt.Description)
		// Fall back to prompt title when description is omitted.
		if description == "" {
			description = strings.TrimSpace(prompt.Title)
		}

		props := make(map[string]any, len(prompt.Arguments))
		reqArgs := make([]string, 0, len(prompt.Arguments))
		seenReq := make(map[string]bool, len(prompt.Arguments))
		for _, arg := range prompt.Arguments {
			argName := strings.TrimSpace(arg.Name)
			// Ignore unnamed argument declarations.
			if argName == "" {
				continue
			}
			propObj := map[string]any{"type": "string"}
			// Preserve declared argument descriptions on the synthesized JSON Schema property.
			if argDesc := strings.TrimSpace(arg.Description); argDesc != "" {
				propObj["description"] = argDesc
			}
			props[argName] = propObj
			// Collect unique required prompt argument names in declaration order.
			if arg.Required && !seenReq[argName] {
				seenReq[argName] = true
				reqArgs = append(reqArgs, argName)
			}
		}
		schemaObj := map[string]any{"type": "object"}
		// Attach properties when the prompt declares at least one named argument.
		if len(props) > 0 {
			schemaObj["properties"] = props
		}
		// Attach required list only when one or more prompt arguments are mandatory.
		if len(reqArgs) > 0 {
			schemaObj["required"] = reqArgs
		}
		rawIn, _ := json.Marshal(schemaObj)
		inSchema := rawSchemaContract(rawIn, `{"type":"object"}`)
		reqContent := &fusedobject.RequestContent{
			Required: len(reqArgs) > 0,
			Representations: []fusedobject.RequestRepresentation{{
				MediaType:     "application/json",
				Serialization: fusedobject.RequestSerializationJSON,
				Schema:        &inSchema,
			}},
		}
		outCopy := promptOutSchema
		path := "/mcp/prompts/" + prompt.Name

		endpoints = append(endpoints, fusedobject.Endpoint{
			ID:               bucketSurfaceOperationID(versionID, prompt.stableKey),
			StableKey:        prompt.stableKey,
			Name:             opName,
			Description:      description,
			ResourceName:     "mcp",
			Version:          versionName,
			Method:           "POST",
			Path:             path,
			NormalizedPath:   path,
			OperationServers: cloneEndpointServers(servers),
			Parameters:       fusedobject.Parameters{},
			RequestContent:   reqContent,
			Responses: fusedobject.Responses{
				"200": {
					Description: "MCP prompt result",
					Representations: []fusedobject.ResponseRepresentation{{
						MediaType: "application/json",
						Schema:    &outCopy,
					}},
				},
			},
			ProviderProtocol:     models.ProviderProtocolMCP,
			OperationKind:        models.OperationKindPrompt,
			SecurityRequirements: cloneAuthRequirements(security),
		})
	}
	return endpoints
}

// synthesizeBucketMCPResources converts fixed bucket-synced MCP resources into callable GET /mcp/resources/<uri> endpoints.
func synthesizeBucketMCPResources(
	versionID uuid.UUID,
	versionName string,
	snap *store.MCPCatalogSnapshot,
	servers fusedobject.Servers,
	security authrouting.Requirements,
	usedNames map[string]bool,
	usedStableKeys map[string]bool,
) []fusedobject.Endpoint {
	// Short-circuit when the bucket catalog declares zero fixed resources.
	if len(snap.Catalog.Resources) == 0 {
		return nil
	}
	resources := make([]bucketMCPResourceEntry, 0, len(snap.Catalog.Resources))
	for _, rawRes := range snap.Catalog.Resources {
		var res bucketMCPResourceEntry
		// Skip malformed raw JSON resource entries defensively.
		if json.Unmarshal(rawRes, &res) != nil {
			continue
		}
		res.URI = strings.TrimSpace(res.URI)
		// Require a non-empty control-character-free URI so escaped paths remain valid.
		if res.URI == "" || strings.ContainsAny(res.URI, "\r\n\x00") {
			continue
		}
		resources = append(resources, res)
	}
	// Sort fixed resources deterministically by URI before allocating disambiguated identifiers.
	sort.Slice(resources, func(i, j int) bool { return resources[i].URI < resources[j].URI })

	resOutSchema := rawSchemaContract(
		nil,
		`{"type":"object","required":["text","contents"],"properties":{"text":{"type":"string"},"contents":{"type":"array","items":{"type":"object","additionalProperties":true}}}}`,
	)
	seenURIs := make(map[string]bool, len(resources))
	endpoints := make([]fusedobject.Endpoint, 0, len(resources))
	for _, res := range resources {
		// Deduplicate repeated URIs in unnormalized test fixtures.
		if seenURIs[res.URI] {
			continue
		}
		seenURIs[res.URI] = true

		safeName := sanitizeBucketMCPResourceToken(res.Name, res.URI)
		stableKey := allocateBucketMCPResourceStableKey(safeName, usedStableKeys)
		opName := disambiguateBucketMCPOperationName(safeName, "resource_", usedNames)

		description := strings.TrimSpace(res.Description)
		// Fall back to resource title when description is omitted.
		if description == "" {
			description = strings.TrimSpace(res.Title)
		}
		outCopy := resOutSchema
		path := "/mcp/resources/" + url.PathEscape(res.URI)

		endpoints = append(endpoints, fusedobject.Endpoint{
			ID:               bucketSurfaceOperationID(versionID, stableKey),
			StableKey:        stableKey,
			Name:             opName,
			Description:      description,
			ResourceName:     "mcp",
			Version:          versionName,
			Method:           "GET",
			Path:             path,
			NormalizedPath:   path,
			OperationServers: cloneEndpointServers(servers),
			Parameters:       fusedobject.Parameters{},
			RequestContent:   nil,
			Responses: fusedobject.Responses{
				"200": {
					Description: "MCP resource contents",
					Representations: []fusedobject.ResponseRepresentation{{
						MediaType: "application/json",
						Schema:    &outCopy,
					}},
				},
			},
			ProviderProtocol:     models.ProviderProtocolMCP,
			OperationKind:        models.OperationKindResource,
			SecurityRequirements: cloneAuthRequirements(security),
		})
	}
	return endpoints
}

// synthesizeBucketMCPResourceTemplates converts bucket-synced MCP resource templates into GET /mcp/resource-templates/<tpl> endpoints.
func synthesizeBucketMCPResourceTemplates(
	versionID uuid.UUID,
	versionName string,
	snap *store.MCPCatalogSnapshot,
	servers fusedobject.Servers,
	security authrouting.Requirements,
	usedNames map[string]bool,
	usedStableKeys map[string]bool,
) []fusedobject.Endpoint {
	// Short-circuit when the bucket catalog declares zero resource templates.
	if len(snap.Catalog.ResourceTemplates) == 0 {
		return nil
	}
	templates := make([]bucketMCPResourceTemplateEntry, 0, len(snap.Catalog.ResourceTemplates))
	for _, rawTpl := range snap.Catalog.ResourceTemplates {
		var tpl bucketMCPResourceTemplateEntry
		// Skip malformed raw JSON template entries defensively.
		if json.Unmarshal(rawTpl, &tpl) != nil {
			continue
		}
		tpl.URITemplate = strings.TrimSpace(tpl.URITemplate)
		// Require a non-empty control-character-free URI template.
		if tpl.URITemplate == "" || strings.ContainsAny(tpl.URITemplate, "\r\n\x00") {
			continue
		}
		templates = append(templates, tpl)
	}
	// Sort resource templates deterministically by uriTemplate before allocating disambiguated identifiers.
	sort.Slice(templates, func(i, j int) bool { return templates[i].URITemplate < templates[j].URITemplate })

	resOutSchema := rawSchemaContract(
		nil,
		`{"type":"object","required":["text","contents"],"properties":{"text":{"type":"string"},"contents":{"type":"array","items":{"type":"object","additionalProperties":true}}}}`,
	)
	seenTemplates := make(map[string]bool, len(templates))
	endpoints := make([]fusedobject.Endpoint, 0, len(templates))
	for _, tpl := range templates {
		// Deduplicate repeated uriTemplate entries in unnormalized test fixtures.
		if seenTemplates[tpl.URITemplate] {
			continue
		}
		seenTemplates[tpl.URITemplate] = true

		safeName := sanitizeBucketMCPResourceToken(tpl.Name, tpl.URITemplate)
		stableKey := allocateBucketMCPResourceStableKey(safeName, usedStableKeys)
		opName := disambiguateBucketMCPOperationName(safeName, "resource_", usedNames)

		description := strings.TrimSpace(tpl.Description)
		// Fall back to template title when description is omitted.
		if description == "" {
			description = strings.TrimSpace(tpl.Title)
		}

		var reqContent *fusedobject.RequestContent
		vars := extractBucketRFC6570Vars(tpl.URITemplate)
		// Build a required string-property JSON Schema body only when the template declares RFC 6570 placeholders.
		if len(vars) > 0 {
			props := make(map[string]any, len(vars))
			for _, v := range vars {
				props[v] = map[string]any{"type": "string"}
			}
			rawIn, _ := json.Marshal(map[string]any{
				"type":       "object",
				"required":   vars,
				"properties": props,
			})
			inSchema := rawSchemaContract(rawIn, `{"type":"object"}`)
			reqContent = &fusedobject.RequestContent{
				Required: true,
				Representations: []fusedobject.RequestRepresentation{{
					MediaType:     "application/json",
					Serialization: fusedobject.RequestSerializationJSON,
					Schema:        &inSchema,
				}},
			}
		}

		outCopy := resOutSchema
		path := "/mcp/resource-templates/" + url.PathEscape(tpl.URITemplate)

		endpoints = append(endpoints, fusedobject.Endpoint{
			ID:               bucketSurfaceOperationID(versionID, stableKey),
			StableKey:        stableKey,
			Name:             opName,
			Description:      description,
			ResourceName:     "mcp",
			Version:          versionName,
			Method:           "GET",
			Path:             path,
			NormalizedPath:   path,
			OperationServers: cloneEndpointServers(servers),
			Parameters:       fusedobject.Parameters{},
			RequestContent:   reqContent,
			Responses: fusedobject.Responses{
				"200": {
					Description: "MCP resource contents",
					Representations: []fusedobject.ResponseRepresentation{{
						MediaType: "application/json",
						Schema:    &outCopy,
					}},
				},
			},
			ProviderProtocol:     models.ProviderProtocolMCP,
			OperationKind:        models.OperationKindResource,
			SecurityRequirements: cloneAuthRequirements(security),
		})
	}
	return endpoints
}

// bucketSurfaceOperationID computes the deterministic UUIDv5-style SHA-1 identifier matching surfaceops.OperationID.
func bucketSurfaceOperationID(versionID uuid.UUID, stableKey string) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("fused:surface-op:"+versionID.String()+":"+stableKey))
}

// disambiguateBucketMCPOperationName returns a unique flat-catalog-valid operation name, sanitizing or prefixing collisions.
func disambiguateBucketMCPOperationName(baseName, prefix string, usedNames map[string]bool) string {
	cleanBase := baseName
	// Sanitize raw upstream identifiers that contain characters outside flat-catalog activity grammar.
	if !auth.IsValidCatalogActivity(cleanBase) {
		cleanBase = sanitizeBucketMCPResourceToken(baseName, prefix+"op")
	}
	candidate := cleanBase
	// Prefix when the candidate collides with a reserved primary operation or contains a colon.
	if usedNames[candidate] || strings.Contains(candidate, ":") || !auth.IsValidCatalogActivity(candidate) {
		candidate = prefix + cleanBase
	}
	// Append an ascending numeric suffix if even the prefixed name was already claimed on this version.
	for suffix := 2; usedNames[candidate]; suffix++ {
		candidate = fmt.Sprintf("%s%d_%s", prefix, suffix, cleanBase)
	}
	usedNames[candidate] = true
	return candidate
}

// sanitizeBucketMCPResourceToken derives a safe [A-Za-z0-9][A-Za-z0-9_.-]* token from name or fallbackURI.
func sanitizeBucketMCPResourceToken(name, fallbackURI string) string {
	cleaned := cleanBucketResourceChars(name)
	// Fall back to deriving an identifier from the URI or URI template when name has no usable ASCII characters.
	if cleaned == "" {
		cleaned = cleanBucketResourceChars(fallbackURI)
	}
	// Guarantee a non-empty alphanumeric-leading token even for purely symbolic inputs.
	if cleaned == "" {
		return "res_resource"
	}
	// Prefix with res_ if the trimmed identifier does not start with an ASCII letter or digit.
	if !isBucketASCIIAlphaNum(cleaned[0]) {
		return "res_" + cleaned
	}
	return cleaned
}

// cleanBucketResourceChars replaces characters outside [A-Za-z0-9_.-] with '_', collapses repeats, and trims edge punctuation.
func cleanBucketResourceChars(raw string) string {
	raw = strings.TrimSpace(raw)
	// Short-circuit blank strings without allocating a builder.
	if raw == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	prevUnderscore := false
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		// Preserve flat-catalog-safe identifier characters verbatim.
		if isBucketASCIIAlphaNum(ch) || ch == '.' || ch == '-' {
			b.WriteByte(ch)
			prevUnderscore = false
			continue
		}
		// Collapse underscores and out-of-range bytes into a single '_'.
		if !prevUnderscore {
			b.WriteByte('_')
			prevUnderscore = true
		}
	}
	return strings.Trim(b.String(), "_.-")
}

// isBucketASCIIAlphaNum reports whether b is an ASCII letter or decimal digit.
func isBucketASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// allocateBucketMCPResourceStableKey reserves a unique mcp:resource:<token> stable key across resources and templates.
func allocateBucketMCPResourceStableKey(safeName string, usedStableKeys map[string]bool) string {
	candidate := safeName
	for suffix := 2; ; suffix++ {
		stableKey := "mcp:resource:" + candidate
		// Claim the first resource stable key not yet used on this service version.
		if !usedStableKeys[stableKey] {
			usedStableKeys[stableKey] = true
			return stableKey
		}
		candidate = fmt.Sprintf("%s_%d", safeName, suffix)
	}
}

// extractBucketRFC6570Vars extracts unique template variable names in first-seen order from an RFC 6570 URI template.
func extractBucketRFC6570Vars(uriTemplate string) []string {
	var vars []string
	seen := make(map[string]bool)
	remaining := uriTemplate
	for {
		openIdx := strings.IndexByte(remaining, '{')
		// Stop scanning once no further template expressions remain.
		if openIdx < 0 {
			break
		}
		remaining = remaining[openIdx+1:]
		closeIdx := strings.IndexByte(remaining, '}')
		// Ignore unclosed trailing braces defensively.
		if closeIdx < 0 {
			break
		}
		expr := strings.TrimSpace(remaining[:closeIdx])
		remaining = remaining[closeIdx+1:]
		// Skip empty "{}" placeholder expressions.
		if expr == "" {
			continue
		}
		// Strip optional leading RFC 6570 expression operators (+, #, ., /, ;, ?, &).
		switch expr[0] {
		case '+', '#', '.', '/', ';', '?', '&':
			expr = expr[1:]
		}
		for _, part := range strings.Split(expr, ",") {
			varName := strings.TrimSpace(part)
			varName = strings.TrimSuffix(varName, "*")
			// Strip optional RFC 6570 prefix-length modifier (:N).
			if colonIdx := strings.IndexByte(varName, ':'); colonIdx >= 0 {
				varName = varName[:colonIdx]
			}
			varName = strings.TrimSpace(varName)
			// Record each non-empty variable name once in declaration order.
			if varName != "" && !seen[varName] {
				seen[varName] = true
				vars = append(vars, varName)
			}
		}
	}
	return vars
}

// rawObjectInputSchemaContract wraps a tool's raw JSON Schema object and reports whether any top-level fields are required.
func rawObjectInputSchemaContract(raw json.RawMessage) (fusedobject.SchemaContract, bool) {
	var decoded map[string]any
	// Fall back to an empty JSON object schema when inputSchema is omitted or non-object JSON.
	if len(raw) == 0 || json.Unmarshal(raw, &decoded) != nil || decoded == nil {
		return rawSchemaContract(nil, `{"type":"object"}`), false
	}
	hasRequired := false
	// Detect non-empty top-level "required" arrays so RequestContent.Required stays accurate.
	if reqList, ok := decoded["required"].([]any); ok && len(reqList) > 0 {
		hasRequired = true
	}
	return rawSchemaContract(raw, `{"type":"object"}`), hasRequired
}

// isNonEmptyRawObjectSchema reports whether raw decodes to a non-empty JSON object schema.
func isNonEmptyRawObjectSchema(raw json.RawMessage) bool {
	var decoded map[string]any
	// Reject empty bytes, invalid JSON, or non-object values.
	if len(raw) == 0 || json.Unmarshal(raw, &decoded) != nil {
		return false
	}
	return len(decoded) > 0
}

// rawSchemaContract wraps raw JSON Schema bytes (or fallbackJSON when empty) in a fusedobject.SchemaContract.
func rawSchemaContract(raw json.RawMessage, fallbackJSON string) fusedobject.SchemaContract {
	trimmed := strings.TrimSpace(string(raw))
	// Substitute fallbackJSON whenever raw is empty or JSON null.
	if trimmed == "" || trimmed == "null" {
		return fusedobject.SchemaContract{Raw: json.RawMessage(fallbackJSON)}
	}
	copied := make(json.RawMessage, len(raw))
	copy(copied, raw)
	return fusedobject.SchemaContract{Raw: copied}
}

// cloneEndpointServers returns an independent copy of a fusedobject.Servers slice.
func cloneEndpointServers(servers fusedobject.Servers) fusedobject.Servers {
	// Return an empty non-nil slice so operation_servers never serializes as JSON null.
	if len(servers) == 0 {
		return fusedobject.Servers{}
	}
	copied := make(fusedobject.Servers, len(servers))
	copy(copied, servers)
	return copied
}

// cloneAuthRequirements deep-copies authrouting.Requirements so synthesized endpoints never alias slice backing arrays.
func cloneAuthRequirements(source authrouting.Requirements) authrouting.Requirements {
	copied := make(authrouting.Requirements, len(source))
	for i := range source {
		schemes := make([]authrouting.Requirement, len(source[i].Schemes))
		for j := range source[i].Schemes {
			scopes := make([]string, len(source[i].Schemes[j].Scopes))
			copy(scopes, source[i].Schemes[j].Scopes)
			schemes[j] = authrouting.Requirement{
				Scheme: source[i].Schemes[j].Scheme,
				Scopes: scopes,
			}
		}
		copied[i] = authrouting.Alternative{
			Schemes:         schemes,
			ServerSelection: source[i].ServerSelection,
		}
	}
	return copied
}
