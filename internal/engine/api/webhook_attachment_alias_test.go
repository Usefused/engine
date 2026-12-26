package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
)

// TestValidateWebhookAttachmentCoverage_ResolvesScopedAndCaseAliases proves that
// short aliases in kind: webhook desired state (e.g. "stripe", "googledrive")
// match display names or canonical scoped slugs ("Stripe", "@org/googledrive")
// in an attaching SDK/API plan.
func TestValidateWebhookAttachmentCoverage_ResolvesScopedAndCaseAliases(t *testing.T) {
	stripeID, driveID := uuid.New(), uuid.New()
	configStore := &mockConfigStore{state: &store.ConfigState{
		DesiredState: []byte(`{"name":"live-webhooks","services":{"stripe":{},"googledrive":{}}}`),
	}}
	workspaceStore := &workspaceTestStore{workspaceServices: []store.WorkspaceService{
		{ServiceID: stripeID, ServiceSlug: "@local-webhook-stack/stripe", ServiceName: "Stripe"},
		{ServiceID: driveID, ServiceSlug: "@local-webhook-stack/googledrive", ServiceName: "Google Drive"},
	}}
	err := validateWebhookAttachmentCoverage(context.Background(), configStore, workspaceStore, sdkConfigDocument{
		WebhookAttachment: "live-webhooks",
		Services: map[string]sdkConfigServiceDoc{
			"Stripe":       {Webhooks: []string{"invoice.paid"}},
			"Google Drive": {Webhooks: []string{"change"}},
		},
	})
	// Both resolved service identities are covered by the attached webhook bundle.
	if err != nil {
		t.Fatalf("expected scoped and case-insensitive aliases to match attachment, got %v", err)
	}
}

// TestValidateWebhookAttachmentCoverage_FailsClosedOnAmbiguousShortAlias proves
// that two distinct activated services sharing the same trailing slug segment
// never resolve ambiguously.
func TestValidateWebhookAttachmentCoverage_FailsClosedOnAmbiguousShortAlias(t *testing.T) {
	firstID, secondID := uuid.New(), uuid.New()
	configStore := &mockConfigStore{state: &store.ConfigState{
		DesiredState: []byte(`{"name":"live-webhooks","services":{"stripe":{}}}`),
	}}
	workspaceStore := &workspaceTestStore{workspaceServices: []store.WorkspaceService{
		{ServiceID: firstID, ServiceSlug: "@org-a/stripe", ServiceName: "Stripe A"},
		{ServiceID: secondID, ServiceSlug: "@org-b/stripe", ServiceName: "Stripe B"},
	}}
	err := validateWebhookAttachmentCoverage(context.Background(), configStore, workspaceStore, sdkConfigDocument{
		WebhookAttachment: "live-webhooks",
		Services:          map[string]sdkConfigServiceDoc{"Stripe A": {Webhooks: []string{"invoice.paid"}}},
	})
	// Ambiguous short aliases must fail closed with HTTP 400 rather than guessing ownership.
	if err == nil {
		t.Fatal("expected ambiguous short alias to fail closed")
	}
}

// TestValidateWebhookAttachmentCoverage_AcceptsCommittedOwnerRegistration proves
// that committed webhook registration ownership covers a service even when the
// webhook config desired_state used an arbitrary Registry alias.
func TestValidateWebhookAttachmentCoverage_AcceptsCommittedOwnerRegistration(t *testing.T) {
	stripeID := uuid.New()
	configStore := &mockConfigStore{state: &store.ConfigState{
		DesiredState: []byte(`{"name":"live-webhooks","services":{"payments-alias":{}}}`),
	}}
	workspaceStore := &workspaceTestStore{
		workspaceServices: []store.WorkspaceService{
			{ServiceID: stripeID, ServiceSlug: "@org/stripe", ServiceName: "Stripe"},
		},
		webhookOwnersByLabel: map[uuid.UUID]string{
			stripeID: "webhook:live-webhooks",
		},
	}
	err := validateWebhookAttachmentCoverage(context.Background(), configStore, workspaceStore, sdkConfigDocument{
		WebhookAttachment: "live-webhooks",
		Services:          map[string]sdkConfigServiceDoc{"Stripe": {Webhooks: []string{"invoice.paid"}}},
	})
	// Persisted registration ownership proves the attachment covers this exact service ID.
	if err != nil {
		t.Fatalf("expected committed webhook owner to satisfy coverage, got %v", err)
	}
}

// TestAppOpenAPIHandlerEmitsWebhookServiceID proves exported OpenAPI webhook
// operations include x-fused-service-id so Direct Connect consumers can map
// webhooks to stable Fused Service UUIDs without OAuth.
func TestAppOpenAPIHandlerEmitsWebhookServiceID(t *testing.T) {
	base, endpoint := newAppOpenAPIFixture(t)
	serviceID, versionID := uuid.New(), uuid.New()
	selections, err := json.Marshal([]models.SDKSelection{{
		ServiceID:        serviceID,
		ServiceVersionID: versionID,
		SchemaVersion:    models.AppSelectionSchemaVersion,
		EndpointIDs:      []uuid.UUID{endpoint.ID},
		OperationNames:   []string{endpoint.Name},
		WebhookNames:     []string{"change"},
	}})
	if err != nil {
		t.Fatalf("marshal selections: %v", err)
	}
	base.app.Selections = selections
	ws := &appOpenAPIWebhookTestStore{
		appOpenAPITestStore: base,
		webhookMatches: []store.ServiceContractWebhookMatch{{
			SelectionIndex: 0,
			ServiceName:    "Google Drive",
			Webhook: fusedobject.Webhook{
				ID:     uuid.New(),
				Name:   "change",
				Method: "POST",
			},
		}},
	}
	router := newControlTestRouter(ws.app.AccountID)
	router.Get("/apps/{app_id}/openapi", AppOpenAPIHandler(ws, ws))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/apps/"+base.app.AppID.String()+"/openapi", nil)
	router.ServeHTTP(rec, req)
	// Export must succeed with HTTP 200.
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode openapi: %v", err)
	}
	webhooks, _ := doc["webhooks"].(map[string]any)
	entry, _ := webhooks["google drive.change"].(map[string]any)
	postOp, _ := entry["post"].(map[string]any)
	// The exported webhook operation must carry x-fused-service-id matching the selected service UUID.
	if got := postOp["x-fused-service-id"]; got != serviceID.String() {
		t.Fatalf("x-fused-service-id = %v, want %s", got, serviceID.String())
	}
}
