package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// inMemoryTriggerStore is a thread-safe test double implementing store.Store and store.TriggerStore.
type inMemoryTriggerStore struct {
	store.Store
	mu          sync.Mutex
	webhooks    map[uuid.UUID]bool
	tokenGrants map[uuid.UUID]map[string]bool
	revokedTok  map[uuid.UUID]bool
	triggers    map[uuid.UUID]store.Trigger
}

// newInMemoryTriggerStore constructs a trigger handler test fixture.
func newInMemoryTriggerStore() *inMemoryTriggerStore {
	return &inMemoryTriggerStore{
		webhooks:    make(map[uuid.UUID]bool),
		tokenGrants: make(map[uuid.UUID]map[string]bool),
		revokedTok:  make(map[uuid.UUID]bool),
		triggers:    make(map[uuid.UUID]store.Trigger),
	}
}

// Triggers exposes the in-memory TriggerRepository implementation.
func (m *inMemoryTriggerStore) Triggers() store.TriggerRepository { return m }

// CreateTrigger enforces active token authorization, webhook existence, and unique trigger names.
func (m *inMemoryTriggerStore) CreateTrigger(_ context.Context, tr store.Trigger) (*store.Trigger, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Reject revoked, missing, or ungranted execution tokens.
	grants, exists := m.tokenGrants[tr.ExecutionTokenID]
	target := strings.ToLower(tr.AppSlug) + ":" + tr.EntryName
	targetWild := strings.ToLower(tr.AppSlug) + ":*"
	if !exists || m.revokedTok[tr.ExecutionTokenID] || (!grants[target] && !grants[targetWild]) {
		return nil, store.ErrTriggerTokenUnauthorized
	}
	// Reject webhook triggers referencing unknown bucket webhooks.
	if tr.Kind == store.TriggerKindWebhook && (tr.BucketWebhookID == nil || !m.webhooks[*tr.BucketWebhookID]) {
		return nil, store.ErrBucketWebhookNotFound
	}
	for _, existing := range m.triggers {
		// Enforce unique trigger name constraint.
		if existing.Name == tr.Name {
			return nil, store.ErrTriggerNameConflict
		}
	}
	// Assign a durable UUID when the caller omitted one.
	if tr.ID == uuid.Nil {
		tr.ID = uuid.New()
	}
	now := time.Now().UTC()
	tr.CreatedAt, tr.UpdatedAt = now, now
	m.triggers[tr.ID] = tr
	copied := tr
	return &copied, nil
}

// GetTrigger returns one trigger by UUID.
func (m *inMemoryTriggerStore) GetTrigger(_ context.Context, id uuid.UUID) (*store.Trigger, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tr, ok := m.triggers[id]
	// Missing trigger IDs return ErrTriggerNotFound to trigger 404 handling.
	if !ok {
		return nil, store.ErrTriggerNotFound
	}
	return &tr, nil
}

// ListTriggers returns all persisted test triggers.
func (m *inMemoryTriggerStore) ListTriggers(_ context.Context) ([]store.Trigger, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]store.Trigger, 0, len(m.triggers))
	for _, tr := range m.triggers {
		out = append(out, tr)
	}
	return out, nil
}

// SetTriggerEnabled updates a trigger's enabled flag.
func (m *inMemoryTriggerStore) SetTriggerEnabled(_ context.Context, id uuid.UUID, enabled bool) (*store.Trigger, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tr, ok := m.triggers[id]
	// Absent triggers return ErrTriggerNotFound rather than creating a new row.
	if !ok {
		return nil, store.ErrTriggerNotFound
	}
	tr.Enabled = enabled
	tr.UpdatedAt = time.Now().UTC()
	m.triggers[id] = tr
	return &tr, nil
}

// DeleteTrigger deletes a trigger by UUID.
func (m *inMemoryTriggerStore) DeleteTrigger(_ context.Context, id uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Absent triggers return ErrTriggerNotFound so repeated deletes report 404.
	if _, ok := m.triggers[id]; !ok {
		return store.ErrTriggerNotFound
	}
	delete(m.triggers, id)
	return nil
}

// ListActiveWebhookTriggers returns enabled webhook triggers matching (bucketWebhookID, eventName).
func (m *inMemoryTriggerStore) ListActiveWebhookTriggers(_ context.Context, bucketWebhookID uuid.UUID, eventName string) ([]store.Trigger, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]store.Trigger, 0)
	for _, tr := range m.triggers {
		// Admit only enabled webhook triggers whose webhook, event, and unrevoked execution token match.
		if tr.Kind == store.TriggerKindWebhook && tr.Enabled && tr.BucketWebhookID != nil &&
			*tr.BucketWebhookID == bucketWebhookID && tr.EventName == eventName && !m.revokedTok[tr.ExecutionTokenID] {
			out = append(out, tr)
		}
	}
	return out, nil
}

// TestTriggerControlHandlersLifecycleAndSecurity verifies webhook/schedule trigger CRUD,
// token capability enforcement, secret/encrypted_input non-leakage, and invalid input rejection.
func TestTriggerControlHandlersLifecycleAndSecurity(t *testing.T) {
	memStore := newInMemoryTriggerStore()
	hookID := uuid.New()
	authTokenID := uuid.New()
	wrongScopeTokenID := uuid.New()
	memStore.webhooks[hookID] = true
	memStore.tokenGrants[authTokenID] = map[string]bool{
		"billing-ops:handlePush":  true,
		"billing-ops:nightlySync": true,
	}
	memStore.tokenGrants[wrongScopeTokenID] = map[string]bool{
		"support-ops:escalate": true,
	}

	router := chi.NewRouter()
	MountTriggerControlRoutes(router, memStore)

	// Unauthenticated trigger requests fail closed with 401.
	unauthRec := httptest.NewRecorder()
	router.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/v1/triggers", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /v1/triggers = %d, want 401", unauthRec.Code)
	}

	// Create a webhook trigger bound to an authorized Execution Token.
	encryptedBlob := "enc:v1:sensitive_ciphertext_never_echo"
	createWebhookReq := withControlActor(httptest.NewRequest(http.MethodPost, "/v1/triggers", strings.NewReader(`{
		"name": "github-push-billing",
		"kind": "webhook",
		"bucket_webhook_id": "`+hookID.String()+`",
		"event_name": "push",
		"encrypted_input": "`+encryptedBlob+`",
		"app_slug": "billing-ops",
		"entry_name": "handlePush",
		"execution_token_id": "`+authTokenID.String()+`"
	}`)))
	createWebhookRec := httptest.NewRecorder()
	router.ServeHTTP(createWebhookRec, createWebhookReq)
	if createWebhookRec.Code != http.StatusCreated {
		t.Fatalf("POST /v1/triggers (webhook) = %d, body = %s", createWebhookRec.Code, createWebhookRec.Body.String())
	}
	// Encrypted input ciphertext must NEVER be echoed back in create or read responses.
	if strings.Contains(createWebhookRec.Body.String(), encryptedBlob) {
		t.Fatalf("POST /v1/triggers echoed encrypted_input ciphertext")
	}
	var whResp TriggerResponse
	if err := json.Unmarshal(createWebhookRec.Body.Bytes(), &whResp); err != nil {
		t.Fatalf("decode webhook trigger response: %v", err)
	}
	if !whResp.Enabled || !whResp.HasEncryptedInput || whResp.Kind != store.TriggerKindWebhook {
		t.Fatalf("unexpected webhook trigger response: %#v", whResp)
	}

	// Create a scheduled trigger with standard 5-field cron syntax.
	createSchedReq := withControlActor(httptest.NewRequest(http.MethodPost, "/v1/triggers", strings.NewReader(`{
		"name": "nightly-billing-sync",
		"kind": "schedule",
		"cron_expr": "0 3 * * *",
		"app_slug": "billing-ops",
		"entry_name": "nightlySync",
		"execution_token_id": "`+authTokenID.String()+`",
		"enabled": false
	}`)))
	createSchedRec := httptest.NewRecorder()
	router.ServeHTTP(createSchedRec, createSchedReq)
	if createSchedRec.Code != http.StatusCreated {
		t.Fatalf("POST /v1/triggers (schedule) = %d, body = %s", createSchedRec.Code, createSchedRec.Body.String())
	}

	// Token lacking app_slug:entry_name must be rejected with 403 without leaking the token's allowlist.
	unauthTokReq := withControlActor(httptest.NewRequest(http.MethodPost, "/v1/triggers", strings.NewReader(`{
		"name": "unauthorized-trigger",
		"kind": "webhook",
		"bucket_webhook_id": "`+hookID.String()+`",
		"event_name": "push",
		"app_slug": "billing-ops",
		"entry_name": "handlePush",
		"execution_token_id": "`+wrongScopeTokenID.String()+`"
	}`)))
	unauthTokRec := httptest.NewRecorder()
	router.ServeHTTP(unauthTokRec, unauthTokReq)
	if unauthTokRec.Code != http.StatusForbidden || !strings.Contains(unauthTokRec.Body.String(), "trigger_token_unauthorized") {
		t.Fatalf("wrong-scope token status/body = %d / %s, want 403 trigger_token_unauthorized", unauthTokRec.Code, unauthTokRec.Body.String())
	}
	if strings.Contains(unauthTokRec.Body.String(), "support-ops") {
		t.Fatalf("403 response leaked unrelated allowlist: %s", unauthTokRec.Body.String())
	}

	// Invalid trigger shapes (cross-kind fields, bad cron, wildcard entry, unknown JSON field) fail with 400.
	invalidPayloads := []string{
		`{"name":"t1","kind":"webhook","bucket_webhook_id":"` + hookID.String() + `","event_name":"push","cron_expr":"* * * * *","app_slug":"billing-ops","entry_name":"handlePush","execution_token_id":"` + authTokenID.String() + `"}`,
		`{"name":"t2","kind":"schedule","cron_expr":"invalid-cron","app_slug":"billing-ops","entry_name":"nightlySync","execution_token_id":"` + authTokenID.String() + `"}`,
		`{"name":"t3","kind":"schedule","bucket_webhook_id":"` + hookID.String() + `","cron_expr":"0 * * * *","app_slug":"billing-ops","entry_name":"nightlySync","execution_token_id":"` + authTokenID.String() + `"}`,
		`{"name":"t4","kind":"schedule","cron_expr":"0 * * * *","app_slug":"billing-ops","entry_name":"*","execution_token_id":"` + authTokenID.String() + `"}`,
		`{"name":"t5","kind":"schedule","cron_expr":"0 * * * *","app_slug":"billing-ops","entry_name":"nightlySync","execution_token_id":"` + authTokenID.String() + `","token":"fused-tok-raw"}`,
	}
	for _, body := range invalidPayloads {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, withControlActor(httptest.NewRequest(http.MethodPost, "/v1/triggers", strings.NewReader(body))))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid trigger payload %s status = %d, want 400", body, rec.Code)
		}
	}

	// GET /v1/triggers/{id} and GET /v1/triggers return secret-free projections.
	getRec := httptest.NewRecorder()
	router.ServeHTTP(getRec, withControlActor(httptest.NewRequest(http.MethodGet, "/v1/triggers/"+whResp.ID.String(), nil)))
	if getRec.Code != http.StatusOK || strings.Contains(getRec.Body.String(), encryptedBlob) {
		t.Fatalf("GET /v1/triggers/{id} status=%d leaked=%v", getRec.Code, strings.Contains(getRec.Body.String(), encryptedBlob))
	}

	listRec := httptest.NewRecorder()
	router.ServeHTTP(listRec, withControlActor(httptest.NewRequest(http.MethodGet, "/v1/triggers", nil)))
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/triggers = %d, body = %s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		Triggers []TriggerResponse `json:"triggers"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode trigger list: %v", err)
	}
	if len(listResp.Triggers) != 2 {
		t.Fatalf("listed triggers = %d, want 2", len(listResp.Triggers))
	}

	// DELETE /v1/triggers/{id} deletes cleanly and a second delete returns 404.
	delRec := httptest.NewRecorder()
	router.ServeHTTP(delRec, withControlActor(httptest.NewRequest(http.MethodDelete, "/v1/triggers/"+whResp.ID.String(), nil)))
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /v1/triggers/{id} = %d, want 204", delRec.Code)
	}
	delAgainRec := httptest.NewRecorder()
	router.ServeHTTP(delAgainRec, withControlActor(httptest.NewRequest(http.MethodDelete, "/v1/triggers/"+whResp.ID.String(), nil)))
	if delAgainRec.Code != http.StatusNotFound {
		t.Fatalf("second DELETE /v1/triggers/{id} = %d, want 404", delAgainRec.Code)
	}
}
