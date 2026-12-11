package sandbox

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/shared/models"
)

// MCPAgentAdapter preserves app identity while sharing Engine's registered-agent gateway.
type MCPAgentAdapter interface {
	AttachedAgents(context.Context, auth.RuntimeIdentity) ([]models.AgentBinding, error)
	ExecuteAttachedAgent(context.Context, auth.RuntimeIdentity, string, json.RawMessage) (json.RawMessage, error)
}

// agentMCPAdapter admits only the authenticated SDK/MCP version selected by this connection.
func agentMCPAdapter(admission *mcpModernAdmission) MCPAgentAdapter {
	// Hosted authored apps keep their distinct single-input contract.
	if admission == nil || admission.target == nil || admission.identity.AppID != admission.target.AppID || admission.identity.Kind.String() == "unified_app" {
		return nil
	}
	holder := mcpCapabilityAdapter.Load()
	// An unconfigured adapter cannot advertise unexecutable or unauthenticated agents.
	if holder == nil {
		return nil
	}
	adapter, _ := holder.adapter.(MCPAgentAdapter)
	return adapter
}

// appendAgentMCPTools describes available agent aliases on the existing generic execution tool.
func appendAgentMCPTools(ctx context.Context, result map[string]any, admission *mcpModernAdmission) error {
	adapter := agentMCPAdapter(admission)
	// Existing runtimes without registered agents keep their original catalogue.
	if adapter == nil {
		return nil
	}
	bindings, err := adapter.AttachedAgents(ctx, admission.identity)
	// Failed permission reads cannot accidentally expose stale private aliases.
	if err != nil {
		return err
	}
	// The generic operationId/params schema already supports agent operations without overlapping oneOf variants.
	if len(bindings) == 0 {
		return nil
	}
	names := make([]string, 0, len(bindings))
	for _, binding := range bindings {
		names = append(names, binding.Alias)
	}
	tools, _ := result["tools"].([]any)
	for _, raw := range tools {
		tool, ok := raw.(map[string]any)
		// Sibling tools retain their existing purpose and input schemas.
		if ok && tool["name"] == "execute" {
			description, _ := tool["description"].(string)
			tool["description"] = description + " Registered agents: " + strings.Join(names, ", ") + ". Use search_docs for their message and task methods; agent calls return A2A message/task objects."
			// Validating MCP clients must accept A2A results as well as ordinary execution state.
			tool["outputSchema"] = agentMCPOutputSchema(tool["outputSchema"])
		}
	}
	return nil
}

// agentMCPOutputSchema preserves ordinary execution output while admitting the A2A response variants.
func agentMCPOutputSchema(ordinary any) map[string]any {
	message := map[string]any{"type": "object", "required": []string{"messageId", "role", "parts"}, "properties": map[string]any{"messageId": map[string]any{"type": "string"}, "role": map[string]any{"type": "string"}, "parts": map[string]any{"type": "array", "items": map[string]any{"type": "object"}}}}
	task := map[string]any{"type": "object", "required": []string{"id", "contextId", "status"}, "properties": map[string]any{"id": map[string]any{"type": "string"}, "contextId": map[string]any{"type": "string"}, "status": map[string]any{"type": "object", "required": []string{"state"}, "properties": map[string]any{"state": map[string]any{"type": "string"}}}}}
	variants := []any{
		map[string]any{"type": "object", "required": []string{"message"}, "properties": map[string]any{"message": message}},
		map[string]any{"type": "object", "required": []string{"task"}, "properties": map[string]any{"task": task}},
		task,
	}
	// An absent ordinary schema must not introduce a null or unconstrained union branch.
	if ordinary != nil {
		variants = append(variants, ordinary)
	}
	return map[string]any{"type": "object", "anyOf": variants}
}

// agentMethodSchema describes protocol communication, never a business skill permission.
func agentMethodSchema(method string) map[string]any {
	// Task methods accept only a caller-owned handle obtained from an earlier response.
	if method != "sendMessage" {
		return map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "string"}}, "required": []string{"id"}, "additionalProperties": false}
	}
	return map[string]any{"type": "object", "properties": map[string]any{"message": map[string]any{"type": "object", "properties": map[string]any{"messageId": map[string]any{"type": "string"}, "role": map[string]any{"const": "ROLE_USER"}, "parts": map[string]any{"type": "array", "minItems": 1, "items": map[string]any{"type": "object"}}, "contextId": map[string]any{"type": "string"}, "taskId": map[string]any{"type": "string"}}, "required": []string{"messageId", "role", "parts"}}, "configuration": map[string]any{"type": "object"}}, "required": []string{"message"}}
}

// handleAgentMCPCall intercepts only the reserved agent namespace before physical operation dispatch.
func handleAgentMCPCall(ctx context.Context, w http.ResponseWriter, r *http.Request, request mcpJSONRPCRequest, admission *mcpModernAdmission) bool {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	var args struct {
		OperationID string          `json:"operationId"`
		Params      json.RawMessage `json:"params"`
	}
	// Ordinary tools and service operations retain their existing admission paths.
	if json.Unmarshal(request.Params, &params) != nil || params.Name != "execute" || json.Unmarshal(params.Arguments, &args) != nil || !strings.HasPrefix(args.OperationID, "agent:") {
		return false
	}
	adapter := agentMCPAdapter(admission)
	var fields map[string]json.RawMessage
	// Exact fields exclude script, pagination, and routing overrides alongside an agent call.
	if adapter == nil || json.Unmarshal(params.Arguments, &fields) != nil || len(fields) != 2 || len(args.Params) == 0 {
		writeMCPModernError(w, request.ID, -32602, "invalid agent call", 400, nil)
		return true
	}
	// Per-request user selectors retain the same validation boundary as ordinary execution.
	if _, err := mcpSessionAuthContext(r.Header); err != nil {
		writeMCPModernError(w, request.ID, -32602, "invalid session context", 400, nil)
		return true
	}
	result, err := adapter.ExecuteAttachedAgent(ContextWithMCPExecutionTransport(ctx), admission.identity, args.OperationID, args.Params)
	// A valid tool call with denied execution returns a tool error without leaking target metadata.
	if err != nil {
		writeMCPModernResult(w, request.ID, map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "Agent call failed or access was denied. If work may have started, reconcile its task before retrying."}}}, admission.server)
		return true
	}
	writeMCPModernResult(w, request.ID, map[string]any{"content": []any{map[string]any{"type": "text", "text": string(result)}}, "structuredContent": json.RawMessage(result)}, admission.server)
	return true
}

// agentSearchResults searches already authorized aliases and returns complete A2A call inputs.
func agentSearchResults(ctx context.Context, admission *mcpModernAdmission, arguments map[string]any) ([]any, error) {
	adapter := agentMCPAdapter(admission)
	// Optional agent support does not change existing physical-service searches.
	if adapter == nil {
		return nil, nil
	}
	bindings, err := adapter.AttachedAgents(ctx, admission.identity)
	// Discovery must not reuse unfiltered catalogue data when live policy is unavailable.
	if err != nil {
		return nil, err
	}
	query, _ := arguments["query"].(string)
	query = strings.ToLower(query)
	results := make([]any, 0)
	for _, binding := range bindings {
		haystack := strings.ToLower(binding.Alias + " " + binding.Name + " " + binding.Description + " agent")
		matched := strings.Contains(query, "agent:"+binding.Alias+":")
		for _, word := range strings.Fields(query) {
			// Match useful intent terms only within the authorized agent's descriptive metadata.
			if len(word) > 2 && strings.Contains(haystack, word) {
				matched = true
			}
		}
		// Unrelated agent descriptions do not crowd out physical-service results.
		if !matched {
			continue
		}
		for _, method := range []string{"sendMessage", "getTask", "cancelTask"} {
			results = append(results, map[string]any{"operationId": "agent:" + binding.Alias + ":" + method, "description": binding.Description, "agent": binding.Name, "params_schema": agentMethodSchema(method), "execution_ready": true})
		}
	}
	return results, nil
}

// mergeAgentSearchResults adds agent communication contracts without dropping physical operation matches.
func mergeAgentSearchResults(ctx context.Context, admission *mcpModernAdmission, arguments map[string]any, result map[string]any) error {
	agents, err := agentSearchResults(ctx, admission, arguments)
	// Empty agent scope preserves the exact existing response envelope.
	if err != nil || len(agents) == 0 {
		return err
	}
	raw, err := json.Marshal(map[string]any{"agents": agents})
	// Serialization failures must not produce malformed model-visible tool content.
	if err != nil {
		return err
	}
	content, _ := result["content"].([]any)
	result["content"] = append(content, map[string]any{"type": "text", "text": string(raw)})
	return nil
}
