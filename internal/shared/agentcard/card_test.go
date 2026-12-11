package agentcard

import (
	"encoding/json"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"testing"
)

// validCard isolates publisher metadata so tests can independently mutate protocol and authentication contracts.
func validCard(t *testing.T) map[string]any {
	t.Helper()
	return map[string]any{"name": "Billing", "description": "Invoice questions", "version": "1.0.0", "supportedInterfaces": []any{map[string]any{"url": "https://billing.example/a2a", "protocolBinding": "HTTP+JSON", "protocolVersion": "1.0"}}, "defaultInputModes": []string{"text/plain"}, "defaultOutputModes": []string{"text/plain"}, "skills": []any{map[string]any{"id": "invoice", "name": "Invoices", "description": "Invoice status", "tags": []string{"billing"}}}}
}

// TestCardProjectionAndBinding separates descriptive revisions from reviewed origin authority.
func TestCardProjectionAndBinding(t *testing.T) {
	card := validCard(t)
	card["signatures"] = []any{map[string]string{"signature": "publisher-signature"}}
	card["capabilities"] = map[string]bool{"streaming": true, "pushNotifications": true}
	raw, err := json.Marshal(card)
	require.NoError(t, err)
	value := models.AgentRegistration{ID: uuid.New(), Name: "billing", Environment: "production", Owner: "platform", Status: "active", Card: raw}
	require.NoError(t, ValidateRegistration(&value))
	originalHash := value.BindingHash
	projected, err := GatewayCard(value, "https://engine.example")
	require.NoError(t, err)
	require.NotContains(t, string(projected), "publisher-signature")
	require.NotContains(t, string(projected), "https://billing.example")
	require.NotContains(t, string(projected), `"streaming":true`)
	require.Contains(t, string(projected), "https://engine.example/a2a/"+value.ID.String())
	card["description"] = "Revised description"
	value.Card, err = json.Marshal(card)
	require.NoError(t, err)
	require.NoError(t, ValidateRegistration(&value))
	require.Equal(t, originalHash, value.BindingHash)
	card["supportedInterfaces"] = []any{map[string]any{"url": "https://billing.example/a2a", "protocolBinding": "JSONRPC", "protocolVersion": "0.3"}}
	value.Card, err = json.Marshal(card)
	require.NoError(t, err)
	require.Error(t, ValidateRegistration(&value))
}

// TestCardAuthenticationRejectsUnsupportedRequirements prevents registering an origin the gateway cannot authenticate to.
func TestCardAuthenticationRejectsUnsupportedRequirements(t *testing.T) {
	card := validCard(t)
	card["securitySchemes"] = map[string]any{"origin": map[string]any{"httpAuthSecurityScheme": map[string]string{"scheme": "bearer"}}}
	card["securityRequirements"] = []any{map[string]any{"schemes": map[string]any{"origin": map[string]any{"list": []string{}}}}}
	raw, err := json.Marshal(card)
	require.NoError(t, err)
	value := models.AgentRegistration{Name: "billing", Environment: "production", Owner: "platform", Status: "active", Card: raw}
	require.Error(t, ValidateRegistration(&value))
	value.Upstream.BucketID = uuid.New()
	value.Upstream.SecretRef = "${bucket.secrets.AGENT_TOKEN}"
	require.NoError(t, ValidateRegistration(&value))
	card["securitySchemes"] = map[string]any{"origin": map[string]any{"apiKeySecurityScheme": map[string]string{"location": "header", "name": "X-Key"}}}
	value.Card, err = json.Marshal(card)
	require.NoError(t, err)
	require.Error(t, ValidateRegistration(&value))
}
