// Package fusedagent declares Fused's browser-executed client tools for the embedded Harnest runtime.
package fusedagent

import "github.com/usefused/harnest/sdk/go/harnest"

// compileUnifiedAppInput identifies the draft revision to validate and compile.
type compileUnifiedAppInput struct {
	ExpectedRevision int `json:"expected_revision" desc:"Current page revision returned by get_page_context."`
}

// describeUnifiedAppInput passes the user's goal to the Unified App Describe workflow.
type describeUnifiedAppInput struct {
	Goal string `json:"goal" desc:"User goal and explicit service/publisher choices for the Unified App draft."`
}

// navigateUIInput names an allowlisted destination path returned by get_page_context.
type navigateUIInput struct {
	Path string `json:"path" desc:"Destination Fused page path returned by the current page context."`
}

// prepareServiceImportInput specifies an endpoint or webhook specification import review.
type prepareServiceImportInput struct {
	ExpectedRevision int    `json:"expected_revision" desc:"Current page revision returned by get_page_context."`
	TargetType       string `json:"target_type" enum:"endpoints,webhooks" desc:"Import target surface: endpoints or webhooks."`
	SourceURL        string `json:"source_url,omitempty" desc:"Public specification or webhook documentation URL."`
	SourceContent    string `json:"source_content,omitempty" desc:"Credential-free OpenAPI specification document."`
	SourceMode       string `json:"source_mode,omitempty" enum:"spec,docs" desc:"Import source mode: spec (default) or docs for webhook documentation websites."`
}

// readSelectedContractsInput paginates selected provider contracts in the connected editor.
type readSelectedContractsInput struct {
	Path   string `json:"path,omitempty" desc:"Optional contract path returned by a previous read."`
	Offset int    `json:"offset,omitempty" desc:"Pagination offset within the selected contracts."`
}

// readServiceContractInput identifies one authorized service operation contract to inspect.
type readServiceContractInput struct {
	ServiceID string `json:"service_id" desc:"Service identifier returned by search_services."`
	Version   string `json:"version" desc:"Exact service version returned by search_service_operations."`
	Operation string `json:"operation" desc:"Operation name returned by search_service_operations."`
	Path      string `json:"path,omitempty" desc:"Optional bounded detail path returned by a previous read."`
	Offset    int    `json:"offset,omitempty" desc:"Pagination offset within the contract."`
}

// reviseUnifiedAppInput requests an atomic capability and TypeScript draft revision.
type reviseUnifiedAppInput struct {
	Goal             string `json:"goal" desc:"Requested capability, service, or business-logic change."`
	ExpectedRevision int    `json:"expected_revision" desc:"Current page revision returned by get_page_context."`
}

// searchServiceOperationsInput browses versions or searches endpoints within one observed service.
type searchServiceOperationsInput struct {
	ServiceID string `json:"service_id" desc:"Service identifier returned by search_services."`
	Version   string `json:"version,omitempty" desc:"Exact version to inspect; omit to list available versions."`
	Query     string `json:"query,omitempty" desc:"Concise search query; omit to browse endpoints."`
	Offset    int    `json:"offset,omitempty" desc:"Pagination offset (20 results per page)."`
}

// searchServicesInput searches the authorized service catalog by name or keyword.
type searchServicesInput struct {
	Query  string `json:"query" desc:"Service name or keyword to search."`
	Offset int    `json:"offset,omitempty" desc:"Pagination offset (20 results per page)."`
}

// setUnifiedAppViewInput switches between the YAML and TypeScript tabs of the connected editor.
type setUnifiedAppViewInput struct {
	View             string `json:"view" enum:"yaml,typescript" desc:"Editor tab to open: yaml or typescript."`
	ExpectedRevision int    `json:"expected_revision" desc:"Current page revision returned by get_page_context."`
}

// updateFormFieldInput updates one visible non-private field using a fresh page revision.
type updateFormFieldInput struct {
	ExpectedRevision int    `json:"expected_revision" desc:"Current page revision returned by get_page_context."`
	FieldID          string `json:"field_id" desc:"Visible field handle returned by get_page_context."`
	Value            any    `json:"value" desc:"Replacement string or boolean value for the visible field."`
}

// ClientTools returns all 13 declarative browser-executed Fused workspace tools.
func ClientTools() []*harnest.ToolDef {
	updateField := harnest.ClientTool[updateFormFieldInput](
		"update_form_field",
		"Update one visible non-private form field, using its current page revision. Does not submit or save.",
	)
	// Restrict the reflected union field schema to string or boolean to match the browser executor contract.
	if props, ok := updateField.InputSchema()["properties"].(map[string]any); ok {
		if valueSchema, ok := props["value"].(map[string]any); ok {
			valueSchema["anyOf"] = []map[string]any{
				{"type": "string"},
				{"type": "boolean"},
			}
		}
	}

	return []*harnest.ToolDef{
		harnest.ClientTool[compileUnifiedAppInput](
			"compile_unified_app",
			"Validate and compile the current Unified App draft when its editor is connected. Does not deploy.",
		),
		harnest.ClientTool[describeUnifiedAppInput](
			"describe_unified_app",
			"Use the open Unified App creation form's Describe flow to select exact service operations and generate an unsaved TypeScript draft. Supply the user's goal and explicit service/publisher choices. Does not activate services, create credentials, save, deploy, or execute provider operations. Read the resulting page before editing or compiling.",
		),
		harnest.ClientTool[struct{}](
			"get_page_context",
			"Read the current Fused page, non-sensitive form fields, links and connected editor metadata.",
		),
		harnest.ClientTool[navigateUIInput](
			"navigate_ui",
			"Open a Fused page whose path was returned by the current page context.",
		),
		harnest.ClientTool[prepareServiceImportInput](
			"prepare_service_import",
			"Prepare a reviewed endpoint or webhook specification import for the service version currently open in the UI. Use target_type endpoints or webhooks and exactly one public specification URL or credential-free OpenAPI document. Uses the same import plan API as fused-cli; opens a review with additions, changes and removals. Does not apply, save, register a receiving URL, or create secrets. Requires fresh page context with serviceImport.available. For a webhook documentation website, set source_mode docs and source_url: the shared Registry discovery API crawls, extracts cited event schemas, preserves existing events and settings, and opens a review. Never fabricate schemas from an unread URL. Website discovery supports documented JSON POST events.",
		),
		harnest.ClientTool[readSelectedContractsInput](
			"read_selected_contracts",
			"Read the exact authorized provider contracts selected in the connected Unified App editor.",
		),
		harnest.ClientTool[readServiceContractInput](
			"read_service_contract",
			"Read a discovered endpoint's authorized request/response contract without selecting or executing it. Use returned paths and offsets for bounded details. Never reads credentials.",
		),
		harnest.ClientTool[reviseUnifiedAppInput](
			"revise_unified_app",
			"Revise the open Unified App draft using Describe's intent, service discovery, operation classification and source APIs. Use for missing operations, additional services or changed business logic. Pass the current page revision. Preserves existing source, service versions, aliases and settings while adding discovered capabilities and revising TypeScript together. Produces an unsaved draft only; never activates services, changes credentials, saves, deploys or executes providers. Read the resulting page and compile.",
		),
		harnest.ClientTool[searchServiceOperationsInput](
			"search_service_operations",
			"Browse an observed service's versions when version is empty; otherwise search endpoints in that exact version. Empty query lists endpoints. Returns 20 per page. Preserve an existing app's pinned version.",
		),
		harnest.ClientTool[searchServicesInput](
			"search_services",
			"Search authorized services by name or keyword. Returns 20 names, canonical refs and internal IDs per page; use next_offset to continue. Never enables a service.",
		),
		harnest.ClientTool[setUnifiedAppViewInput](
			"set_unified_app_view",
			"Open the connected Unified App's yaml or typescript editor with a fresh page revision. Returns visible config/source fields for reading and update_form_field. YAML contains configuration and credential references, not secret values. Repair invalid YAML before switching back. This only changes the editor tab; never saves or deploys.",
		),
		updateField,
		harnest.ClientTool[struct{}](
			"validate_form",
			"Check native form constraints on the current page without submitting any form.",
		),
	}
}
