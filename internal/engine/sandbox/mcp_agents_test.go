package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"net/http/httptest"
	"testing"
)

type mcpAgentFixture struct {
	mcpUnifiedAppFixture
	revoked   bool
	operation string
	identity  auth.RuntimeIdentity
}

// AttachedAgents simulates live graph filtering independently from cached physical documentation.
func (f *mcpAgentFixture) AttachedAgents(context.Context, auth.RuntimeIdentity) ([]models.AgentBinding, error) {
	// Revoked targets disappear from descriptions immediately.
	if f.revoked {
		return nil, nil
	}
	return []models.AgentBinding{{Alias: "billing", Name: "billing", Description: "Invoice questions"}}, nil
}

// ExecuteAttachedAgent captures the authenticated consumer and returns private failures for redaction assertions.
func (f *mcpAgentFixture) ExecuteAttachedAgent(_ context.Context, id auth.RuntimeIdentity, op string, _ json.RawMessage) (json.RawMessage, error) {
	f.operation = op
	f.identity = id
	// A storage or policy error must not become model-visible private metadata.
	if f.revoked {
		return nil, errors.New("private-target.database.internal")
	}
	return json.RawMessage(`{"task":{"id":"owned-task","contextId":"owned-context","status":{"state":"TASK_STATE_WORKING"}}}`), nil
}

// TestMCPAgentOutputSchema validates real tool output and ordinary execution against the advertised contract.
func TestMCPAgentOutputSchema(t *testing.T) {
	fixture := &mcpAgentFixture{}
	SetMCPCapabilityAdapter(fixture)
	defer SetMCPCapabilityAdapter(nil)
	id := uuid.New()
	admission := &mcpModernAdmission{target: &store.MCPRouteTarget{AppID: id}, identity: auth.RuntimeIdentity{AppID: id, Kind: store.AppKindMCP}}
	tools, err := runMCPMetadata(t.Context(), nil, nil)
	require.NoError(t, err)
	require.NoError(t, adaptMCPModernToolList(tools))
	require.NoError(t, appendAgentMCPTools(t.Context(), tools, admission))
	var schema jsonschema.Schema
	for _, item := range tools["tools"].([]any) {
		tool := item.(map[string]any)
		// Only execute returns agent results; documentation retains its own contract.
		if tool["name"] == "execute" {
			raw, marshalErr := json.Marshal(tool["outputSchema"])
			require.NoError(t, marshalErr)
			require.NoError(t, json.Unmarshal(raw, &schema))
		}
	}
	require.NotEmpty(t, schema.AnyOf)
	resolved, err := schema.Resolve(nil)
	require.NoError(t, err)
	request := mcpJSONRPCRequest{ID: json.RawMessage(`1`), Params: json.RawMessage(`{"name":"execute","arguments":{"operationId":"agent:billing:sendMessage","params":{"message":{"messageId":"one","role":"ROLE_USER","parts":[{"text":"invoice"}]}}}}`)}
	response := httptest.NewRecorder()
	require.True(t, handleAgentMCPCall(t.Context(), response, httptest.NewRequest("POST", "/mcp", nil), request, admission))
	var envelope struct {
		Result struct {
			StructuredContent any `json:"structuredContent"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &envelope))
	require.NoError(t, resolved.Validate(envelope.Result.StructuredContent))
	for _, payload := range []string{
		`{"message":{"messageId":"reply","role":"ROLE_AGENT","parts":[{"text":"Invoice paid"}]}}`,
		`{"id":"owned-task","contextId":"owned-context","status":{"state":"TASK_STATE_WORKING"}}`,
		`{"stateHandle":"ordinary-state","content":[{"type":"text","text":"health"}]}`,
	} {
		var value any
		require.NoError(t, json.Unmarshal([]byte(payload), &value))
		require.NoError(t, resolved.Validate(value), payload)
	}
	// Broadening the response union must not make empty or malformed successes acceptable.
	require.Error(t, resolved.Validate(map[string]any{}))
	require.Error(t, resolved.Validate(map[string]any{"message": "invalid"}))
}

// TestMCPAgentsSearchAndExecution checks the agent-only catalogue and the existing generic execute tool.
func TestMCPAgentsSearchAndExecution(t *testing.T) {
	fixture := &mcpAgentFixture{}
	SetMCPCapabilityAdapter(fixture)
	defer SetMCPCapabilityAdapter(nil)
	id := uuid.New()
	admission := &mcpModernAdmission{target: &store.MCPRouteTarget{AppID: id}, identity: auth.RuntimeIdentity{AppID: id, Kind: store.AppKindMCP}, server: FixtureServerMetadata{Name: "consumer", Title: "Consumer", Version: "1.0.0", Description: "Calls agents"}}
	arguments := map[string]any{"query": "billing agent"}
	result, err := runMCPDocumentation(t.Context(), &Fixture{Server: admission.server, Operations: []FixtureOperation{}}, arguments)
	require.NoError(t, err)
	require.NoError(t, mergeAgentSearchResults(t.Context(), admission, arguments, result))
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	require.Contains(t, string(raw), "agent:billing:sendMessage")
	request := mcpJSONRPCRequest{ID: json.RawMessage(`1`), Params: json.RawMessage(`{"name":"execute","arguments":{"operationId":"agent:billing:sendMessage","params":{"message":{"messageId":"one","role":"ROLE_USER","parts":[{"text":"invoice"}]}}}}`)}
	response := httptest.NewRecorder()
	require.True(t, handleAgentMCPCall(t.Context(), response, httptest.NewRequest("POST", "/mcp", nil), request, admission))
	require.Equal(t, 200, response.Code)
	require.Equal(t, id, fixture.identity.AppID)
	require.Equal(t, "agent:billing:sendMessage", fixture.operation)
	require.Contains(t, response.Body.String(), "owned-task")
	fixture.revoked = true
	found, err := agentSearchResults(t.Context(), admission, arguments)
	require.NoError(t, err)
	require.Empty(t, found)
	response = httptest.NewRecorder()
	handleAgentMCPCall(t.Context(), response, httptest.NewRequest("POST", "/mcp", nil), request, admission)
	require.Contains(t, response.Body.String(), `"isError":true`)
	require.NotContains(t, response.Body.String(), "private-target")
}
