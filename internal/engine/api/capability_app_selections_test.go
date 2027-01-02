package api

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
)

// TestDeriveCapabilityAppSelectionsFromManifest verifies bare/scoped slug matching,
// deduplication, deterministic sorting, and ambiguity guarding.
func TestDeriveCapabilityAppSelectionsFromManifest(t *testing.T) {
	stripeID, stripeVerID := uuid.New(), uuid.New()
	hubspotAID, hubspotAVerID := uuid.New(), uuid.New()
	hubspotBID, hubspotBVerID := uuid.New(), uuid.New()

	s := &workspaceTestStore{
		workspaceServices: []store.WorkspaceService{
			{
				ServiceID:        stripeID,
				ServiceVersionID: stripeVerID,
				ServiceSlug:      "@local/stripe",
				ServiceName:      "Stripe",
				Version:          "2026-09-30.endive",
			},
			{
				ServiceID:        hubspotAID,
				ServiceVersionID: hubspotAVerID,
				ServiceSlug:      "@provider-a/hubspot",
				ServiceName:      "HubSpot A",
				Version:          "1.0.0",
			},
			{
				ServiceID:        hubspotBID,
				ServiceVersionID: hubspotBVerID,
				ServiceSlug:      "@provider-b/hubspot",
				ServiceName:      "HubSpot B",
				Version:          "2.0.0",
			},
		},
	}

	manifest := json.RawMessage(`{
		"schemaVersion": 1,
		"kind": "capability_app",
		"app": { "name": "payment", "version": "1.0.0" },
		"entries": {
			"run": {
				"idempotency": "off",
				"inputSchema": { "type": "object" },
				"outputSchema": { "type": "object" },
				"operations": [
					"stripe:GetWebhookEndpoints",
					"@local/stripe:PostPaymentIntents",
					"stripe:GetWebhookEndpoints",
					"hubspot:listContacts",
					"@provider-b/hubspot:createContact",
					"unknown-service:doThing"
				]
			}
		}
	}`)

	selections, summaries, err := deriveCapabilityAppSelectionsFromManifest(context.Background(), s, manifest)
	// Derivation must succeed without error against valid manifest and workspace services.
	if err != nil {
		t.Fatalf("deriveCapabilityAppSelectionsFromManifest failed: %v", err)
	}
	// Expect exactly two matched services: @local/stripe and @provider-b/hubspot (ambiguous bare hubspot ignored).
	if len(selections) != 2 || len(summaries) != 2 {
		t.Fatalf("expected 2 derived services, got selections=%d summaries=%d (%#v)", len(selections), len(summaries), selections)
	}

	// Results must be sorted alphabetically by service slug: @local/stripe then @provider-b/hubspot.
	if selections[0].ServiceID != stripeID || selections[0].ServiceVersionID != stripeVerID {
		t.Fatalf("unexpected first selection identity: %#v", selections[0])
	}
	if selections[0].SchemaVersion != models.AppScopeSchemaVersion {
		t.Fatalf("expected V3 schema version %d, got %d", models.AppScopeSchemaVersion, selections[0].SchemaVersion)
	}
	if len(selections[0].OperationNames) != 2 ||
		selections[0].OperationNames[0] != "GetWebhookEndpoints" ||
		selections[0].OperationNames[1] != "PostPaymentIntents" {
		t.Fatalf("unexpected stripe operations: %#v", selections[0].OperationNames)
	}
	if summaries[0].ServiceSlug != "@local/stripe" || summaries[0].ServiceName != "Stripe" || summaries[0].EndpointCount != 2 {
		t.Fatalf("unexpected stripe summary: %#v", summaries[0])
	}

	if selections[1].ServiceID != hubspotBID || len(selections[1].OperationNames) != 1 || selections[1].OperationNames[0] != "createContact" {
		t.Fatalf("unexpected second selection: %#v", selections[1])
	}
	if summaries[1].ServiceSlug != "@provider-b/hubspot" || summaries[1].EndpointCount != 1 {
		t.Fatalf("unexpected hubspot summary: %#v", summaries[1])
	}
}

// TestDeriveCapabilityAppSelectionsFromManifestSurfaceQualifiedAndPinned verifies that surface-qualified
// `/mcp` and `/a2a` operations (with or without inline `@<version>` pins and `@<provider>/` scopes) resolve
// to their base workspace services cleanly.
func TestDeriveCapabilityAppSelectionsFromManifestSurfaceQualifiedAndPinned(t *testing.T) {
	stripeID, stripeVerID := uuid.New(), uuid.New()
	agentID, agentVerID := uuid.New(), uuid.New()
	s := &workspaceTestStore{
		workspaceServices: []store.WorkspaceService{
			{
				ServiceID:        stripeID,
				ServiceVersionID: stripeVerID,
				ServiceSlug:      "@local/stripe",
				ServiceName:      "Stripe",
				Version:          "1.0.0",
			},
			{
				ServiceID:        agentID,
				ServiceVersionID: agentVerID,
				ServiceSlug:      "dispute-agent",
				ServiceName:      "Dispute Agent",
				Version:          "1.0.0",
			},
		},
	}

	manifest := json.RawMessage(`{
		"schemaVersion": 1,
		"kind": "capability_app",
		"app": { "name": "support-ops", "version": "1.0.0" },
		"entries": {
			"triage": {
				"idempotency": "off",
				"inputSchema": { "type": "object" },
				"outputSchema": { "type": "object" },
				"operations": [
					"stripe/mcp:get_stripe_account_info",
					"stripe/mcp@1.0.0:list_customers",
					"@local/stripe/mcp@1.0.0:get_balance",
					"dispute-agent/a2a@1.0.0:sendMessage"
				]
			}
		}
	}`)

	selections, summaries, err := deriveCapabilityAppSelectionsFromManifest(context.Background(), s, manifest)
	// Surface-qualified and version-pinned manifest entries must resolve to their owning workspace services.
	if err != nil {
		t.Fatalf("deriveCapabilityAppSelectionsFromManifest(surface) failed: %v", err)
	}
	if len(selections) != 2 || len(summaries) != 2 {
		t.Fatalf("expected 2 derived services, got selections=%d summaries=%d (%#v)", len(selections), len(summaries), selections)
	}
	// Stripe must collect all three MCP tool names across bare, pinned, and scoped references.
	if selections[0].ServiceID != stripeID || len(selections[0].OperationNames) != 3 ||
		selections[0].OperationNames[0] != "get_balance" ||
		selections[0].OperationNames[1] != "get_stripe_account_info" ||
		selections[0].OperationNames[2] != "list_customers" {
		t.Fatalf("unexpected stripe MCP selection: %#v", selections[0])
	}
	// Dispute Agent must collect the A2A sendMessage action under its base workspace service.
	if selections[1].ServiceID != agentID || len(selections[1].OperationNames) != 1 || selections[1].OperationNames[0] != "sendMessage" {
		t.Fatalf("unexpected agent A2A selection: %#v", selections[1])
	}
}
