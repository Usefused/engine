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

type appOpenAPIWebhookTestStore struct {
	*appOpenAPITestStore
	webhookMatches    []store.ServiceContractWebhookMatch
	webhookSelections []store.ServiceContractWebhookSelection
}

func (s *appOpenAPIWebhookTestStore) ListServiceContractWebhooksForSelections(
	_ context.Context,
	selections []store.ServiceContractWebhookSelection,
) ([]store.ServiceContractWebhookMatch, error) {
	s.webhookSelections = append([]store.ServiceContractWebhookSelection(nil), selections...)
	return append([]store.ServiceContractWebhookMatch(nil), s.webhookMatches...), nil
}

func TestAppOpenAPIHandlerExportsWebhooksWithSchemas(t *testing.T) {
	base, endpoint := newAppOpenAPIFixture(t)
	serviceID, versionID := uuid.New(), uuid.New()
	selections, err := json.Marshal([]models.SDKSelection{{
		ServiceID:        serviceID,
		ServiceVersionID: versionID,
		SchemaVersion:    models.AppSelectionSchemaVersion,
		EndpointIDs:      []uuid.UUID{endpoint.ID},
		OperationNames:   []string{endpoint.Name},
		WebhookSelectAll: true,
	}})
	if err != nil {
		t.Fatalf("marshal selections: %v", err)
	}
	base.app.Selections = selections

	ws := &appOpenAPIWebhookTestStore{
		appOpenAPITestStore: base,
		webhookMatches: []store.ServiceContractWebhookMatch{
			{
				SelectionIndex: 0,
				ServiceName:    "stripe",
				Webhook: fusedobject.Webhook{
					ID:          uuid.New(),
					Name:        "charge.disputed",
					Method:      "POST",
					Description: "Fired when a charge is disputed",
					Contract: &fusedobject.InboundOperationContract{
						Kind:    fusedobject.InboundOperationKindWebhook,
						Summary: "Charge disputed",
						RequestContent: &fusedobject.RequestContent{
							Representations: []fusedobject.RequestRepresentation{{
								MediaType: "application/json",
								Schema: rawOpenAPISchema(`{
									"type": "object",
									"required": ["id", "amount"],
									"properties": {
										"id": {"type": "string"},
										"amount": {"type": "integer"},
										"metadata": {"type": "object", "properties": {"order_id": {"type": "string"}}}
									}
								}`),
							}},
						},
					},
				},
			},
			{
				SelectionIndex: 0,
				ServiceName:    "stripe",
				Webhook: fusedobject.Webhook{
					ID:     uuid.New(),
					Name:   "charge.succeeded",
					Method: "POST",
					RequestBody: &fusedobject.Schema{
						Type:     "object",
						Required: []string{"id"},
						Properties: map[string]fusedobject.Schema{
							"id":       {Type: "string"},
							"currency": {Type: "string"},
						},
					},
				},
			},
		},
	}

	router := newControlTestRouter(ws.app.AccountID)
	router.Get("/apps/{app_id}/openapi", AppOpenAPIHandler(ws, ws))

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/apps/"+ws.app.AppID.String()+"/openapi", nil)
	router.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}

	if len(ws.webhookSelections) != 1 || !ws.webhookSelections[0].SelectAll {
		t.Fatalf("expected 1 webhook selection with SelectAll=true, got %+v", ws.webhookSelections)
	}

	var doc map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &doc); err != nil {
		t.Fatalf("unmarshal OpenAPI doc: %v", err)
	}
	if got := doc["x-fused-webhook-count"]; got != float64(2) {
		t.Fatalf("x-fused-webhook-count = %v, want 2", got)
	}
	webhooks, ok := doc["webhooks"].(map[string]any)
	if !ok {
		t.Fatalf("expected top-level webhooks object, got %T", doc["webhooks"])
	}
	disputed, ok := webhooks["stripe.charge.disputed"].(map[string]any)
	if !ok {
		t.Fatalf("expected stripe.charge.disputed in webhooks, got keys %v", webhooks)
	}
	postOp, _ := disputed["post"].(map[string]any)
	if postOp["x-fused-service"] != "stripe" || postOp["x-fused-event"] != "charge.disputed" {
		t.Fatalf("unexpected vendor extensions: %+v", postOp)
	}
	reqBody, _ := postOp["requestBody"].(map[string]any)
	content, _ := reqBody["content"].(map[string]any)
	appJSON, _ := content["application/json"].(map[string]any)
	schema, _ := appJSON["schema"].(map[string]any)
	if ref, ok := schema["$ref"].(string); ok {
		refName := ref[len("#/components/schemas/"):]
		comp, _ := doc["components"].(map[string]any)
		schemas, _ := comp["schemas"].(map[string]any)
		schema, _ = schemas[refName].(map[string]any)
	}
	props, _ := schema["properties"].(map[string]any)
	if _, hasAmount := props["amount"]; !hasAmount {
		t.Fatalf("expected amount property in charge.disputed schema, got %+v", props)
	}

	succeeded, ok := webhooks["stripe.charge.succeeded"].(map[string]any)
	if !ok {
		t.Fatalf("expected stripe.charge.succeeded in webhooks")
	}
	sPost, _ := succeeded["post"].(map[string]any)
	sReqBody, _ := sPost["requestBody"].(map[string]any)
	sContent, _ := sReqBody["content"].(map[string]any)
	sAppJSON, _ := sContent["application/json"].(map[string]any)
	sSchema, _ := sAppJSON["schema"].(map[string]any)
	sProps, _ := sSchema["properties"].(map[string]any)
	if _, hasCurrency := sProps["currency"]; !hasCurrency {
		t.Fatalf("expected currency property in charge.succeeded fallback schema, got %+v", sProps)
	}
}
