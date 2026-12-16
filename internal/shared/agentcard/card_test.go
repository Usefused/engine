package agentcard

import (
	"encoding/json"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"strings"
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

// TestCardAuthenticationRejectsUnsupportedRequirements distinguishes deferred bearer setup from unsupported schemes.
func TestCardAuthenticationRejectsUnsupportedRequirements(t *testing.T) {
	card := validCard(t)
	card["securitySchemes"] = map[string]any{"origin": map[string]any{"httpAuthSecurityScheme": map[string]string{"scheme": "bearer"}}}
	card["securityRequirements"] = []any{map[string]any{"schemes": map[string]any{"origin": map[string]any{"list": []string{}}}}}
	raw, err := json.Marshal(card)
	require.NoError(t, err)
	value := models.AgentRegistration{Name: "billing", Environment: "production", Owner: "platform", Status: "active", Card: raw}
	require.NoError(t, ValidateRegistration(&value))
	decoded, err := Decode(value.Card)
	require.NoError(t, err)
	require.False(t, AuthenticationReady(decoded, false))
	require.True(t, AuthenticationReady(decoded, true))
	value.Upstream.BucketID = uuid.New()
	require.Error(t, ValidateRegistration(&value), "a partial credential must never be saved")
	value.Upstream.SecretRef = "${bucket.secrets.AGENT_TOKEN}"
	require.NoError(t, ValidateRegistration(&value))
	value.Upstream.SecretRef = "${bucket.env.AGENT_TOKEN}"
	require.Error(t, ValidateRegistration(&value))
	value.Upstream.SecretRef = "${bucket.secrets.AGENT_TOKEN}"
	card["securitySchemes"] = map[string]any{"origin": map[string]any{"apiKeySecurityScheme": map[string]string{"location": "header", "name": "X-Key"}}}
	value.Card, err = json.Marshal(card)
	require.NoError(t, err)
	require.Error(t, ValidateRegistration(&value))
}

// TestOriginSecretReference preserves compatibility with UI references without admitting literal credentials or other stores.
func TestOriginSecretReference(t *testing.T) {
	for _, reference := range []string{"${bucket.secret.TOKEN}", "${bucket.secrets.TOKEN}", "${bucket.secrets.secret.TOKEN}", "${bucket.secrets.secrets.TOKEN}"} {
		t.Run(reference, func(t *testing.T) {
			// Both spellings must select the same exact secret key while preserving an explicit bucket name.
			ref, err := OriginSecretReference(reference)
			require.NoError(t, err)
			require.Equal(t, "secret:TOKEN", ref.SecretKeyName())
			// The first secrets segment is a bucket name only in the four-segment forms.
			if strings.Count(reference, ".") == 3 {
				require.Equal(t, "secrets", ref.Bucket)
			} else {
				require.Equal(t, "default", ref.Bucket)
			}
		})
	}
	for _, reference := range []string{"literal-token", "Bearer ${bucket.secrets.TOKEN}", "${bucket.env.TOKEN}", "${bucket.auth.billing.token}", "${bucket.secrets.TOKEN.extra}"} {
		t.Run(reference, func(t *testing.T) {
			// Invalid input must never become an implicit credential or a different storage namespace.
			_, err := OriginSecretReference(reference)
			require.Error(t, err)
		})
	}
}
