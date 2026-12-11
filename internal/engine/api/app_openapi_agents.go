package api

import "github.com/Usefused/engine/internal/shared/models"

// appendAgentOpenAPIOperations describes protocol methods without turning card skills into permission scopes.
func appendAgentOpenAPIOperations(export *appOpenAPIExport, bindings []models.AgentBinding, filter string) {
	for _, binding := range bindings {
		for _, method := range []string{"sendMessage", "getTask", "cancelTask"} {
			name := "agent:" + binding.Alias + ":" + method
			// A filtered export contains only the exact selected communication method.
			if filter != "" && filter != name {
				continue
			}
			input := map[string]any{"type": "object", "required": []string{"id"}, "additionalProperties": false, "properties": map[string]any{"id": map[string]any{"type": "string"}}}
			output := map[string]any{"type": "object", "required": []string{"id", "contextId", "status"}, "properties": map[string]any{"id": map[string]any{"type": "string"}, "contextId": map[string]any{"type": "string"}, "status": map[string]any{"type": "object"}}}
			// SendMessage retains A2A's message-or-task result and complete message input.
			if method == "sendMessage" {
				message := map[string]any{"type": "object", "required": []string{"messageId", "role", "parts"}, "properties": map[string]any{"messageId": map[string]any{"type": "string"}, "role": map[string]any{"type": "string", "const": "ROLE_USER"}, "parts": map[string]any{"type": "array", "minItems": 1, "items": map[string]any{"type": "object"}}, "contextId": map[string]any{"type": "string"}, "taskId": map[string]any{"type": "string"}}}
				input = map[string]any{"type": "object", "required": []string{"message"}, "properties": map[string]any{"message": message, "configuration": map[string]any{"type": "object"}}}
				output = map[string]any{"oneOf": []any{map[string]any{"type": "object", "required": []string{"task"}, "properties": map[string]any{"task": output}}, map[string]any{"type": "object", "required": []string{"message"}, "properties": map[string]any{"message": map[string]any{"type": "object"}}}}}
			}
			request := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"operation", "input"}, "properties": map[string]any{"operation": map[string]any{"type": "string", "const": name, "enum": []string{name}}, "input": input}}
			export.operations = append(export.operations, appOpenAPIOperation{name: name, requestSchema: request, responseSchema: output})
		}
	}
}
