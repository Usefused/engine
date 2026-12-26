package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

// MCPUnifiedAppOperation describes one token-allowed Manifest v2 public export
// surfaced to MCP discovery without exposing private service selections.
type MCPUnifiedAppOperation struct {
	OperationID      string
	Kind             string // "native" or "function"
	Description      string
	ServiceID        uuid.UUID
	ServiceVersionID uuid.UUID
	EndpointID       uuid.UUID
	EndpointName     string
	InputSchema      json.RawMessage
	OutputSchema     json.RawMessage
}

// MCPCapabilityAdapter connects MCP discovery and /mcp/call execution to the
// shared Unified App v2 entry resolver and executor owned by the API package.
type MCPCapabilityAdapter interface {
	ListUnifiedAppMCPOperations(context.Context, auth.RuntimeIdentity) ([]MCPUnifiedAppOperation, error)
	ExecuteUnifiedAppMCPOperation(context.Context, auth.RuntimeIdentity, string, json.RawMessage, *engine.PaginationIntent) (json.RawMessage, error)
}

type mcpCapabilityAdapterHolder struct{ adapter MCPCapabilityAdapter }

var mcpCapabilityAdapter atomic.Pointer[mcpCapabilityAdapterHolder]

// ErrMCPCapabilityUnavailable distinguishes an absent immutable app execute contract from a runtime failure.
var ErrMCPCapabilityUnavailable = errors.New("MCP unified app is unavailable")

// ErrMCPCapabilityForbidden indicates a valid token does not allow the requested public export.
var ErrMCPCapabilityForbidden = errors.New("MCP unified app operation is forbidden")

// ErrMCPCapabilityNotFound indicates the requested operation is not a public export of the Unified App.
var ErrMCPCapabilityNotFound = errors.New("MCP unified app operation not found")

// ErrMCPCapabilityInvalidInput indicates caller params or pagination controls are invalid for the export.
var ErrMCPCapabilityInvalidInput = errors.New("MCP unified app invocation input is invalid")

// SetMCPCapabilityAdapter installs the API-owned executor shared by SDK, REST, and MCP on this Engine process.
func SetMCPCapabilityAdapter(adapter MCPCapabilityAdapter) {
	// A nil adapter removes authored execution without affecting legacy MCP tools.
	if adapter == nil {
		mcpCapabilityAdapter.Store(nil)
		return
	}
	mcpCapabilityAdapter.Store(&mcpCapabilityAdapterHolder{adapter: adapter})
}

// loadMCPCapabilityAdapter returns the installed Unified App adapter, or nil when unwired.
func loadMCPCapabilityAdapter() MCPCapabilityAdapter {
	holder := mcpCapabilityAdapter.Load()
	// Missing startup wiring cannot grant a second execution path.
	if holder == nil {
		return nil
	}
	return holder.adapter
}

// admittedMCPCapabilityAdapter permits only exact authenticated Unified App versions opted into hosted MCP.
func admittedMCPCapabilityAdapter(admission *mcpModernAdmission) MCPCapabilityAdapter {
	// SDK and MCP-kind apps retain their existing transport behavior.
	if admission == nil || admission.target == nil || admission.identity.Kind != store.AppKindUnifiedApp || !admission.identity.HostedMCP || admission.identity.AppID != admission.target.AppID {
		return nil
	}
	return loadMCPCapabilityAdapter()
}

// appendMCPHostedCapabilityTools verifies the Unified App's public Manifest v2
// export catalog is live and updates execute guidance without injecting a
// singleton "operation": {"const": "execute"} schema branch.
func appendMCPHostedCapabilityTools(ctx context.Context, result map[string]any, admission *mcpModernAdmission) error {
	adapter := admittedMCPCapabilityAdapter(admission)
	// Legacy MCP and SDK apps keep their existing catalogue unchanged.
	if adapter == nil {
		return nil
	}
	ops, err := adapter.ListUnifiedAppMCPOperations(ctx, admission.identity)
	// Fail closed when the immutable v2 bundle or active traffic pointer cannot be verified.
	if err != nil {
		return err
	}
	// Preserve standard search_docs/execute tool definitions while clarifying that
	// callers should discover public export names via search_docs.
	tools, ok := result["tools"].([]any)
	// Refuse to mutate a malformed tool catalogue missing its tools slice.
	if !ok {
		return errors.New("MCP tool catalogue is invalid")
	}
	// Nothing to update when the caller's token admits zero public exports.
	if len(ops) == 0 {
		return nil
	}
	for _, rawTool := range tools {
		tool, ok := rawTool.(map[string]any)
		// Non-execute tools keep their standard discovery schema.
		if !ok || tool["name"] != "execute" {
			continue
		}
		tool["description"] = mcpModernExecuteToolDescription + " For this Unified App, discover public operations with search_docs and invoke them by exact operationId via execute or call()."
		return nil
	}
	return errors.New("MCP execute tool is unavailable")
}

// validMCPToolInputSchema requires the object shape used by MCP tools/call arguments.
func validMCPToolInputSchema(raw json.RawMessage) bool {
	var schema map[string]json.RawMessage
	// Scalar JSON schema cannot describe the authored input object.
	if len(raw) == 0 || json.Unmarshal(raw, &schema) != nil || schema == nil {
		return false
	}
	return string(schema["type"]) == `"object"`
}
