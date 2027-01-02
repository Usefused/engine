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

// inMemoryBucketWebhookStore is a thread-safe test double implementing store.Store and store.BucketWebhookStore.
type inMemoryBucketWebhookStore struct {
	store.Store
	mu       sync.Mutex
	buckets  map[uuid.UUID]bool
	webhooks map[uuid.UUID]store.BucketWebhook
	inUse    map[uuid.UUID]bool
}

// newInMemoryBucketWebhookStore initializes a bucket webhook handler test store with seeded bucket IDs.
func newInMemoryBucketWebhookStore(bucketIDs ...uuid.UUID) *inMemoryBucketWebhookStore {
	buckets := make(map[uuid.UUID]bool, len(bucketIDs))
	for _, id := range bucketIDs {
		buckets[id] = true
	}
	return &inMemoryBucketWebhookStore{
		buckets:  buckets,
		webhooks: make(map[uuid.UUID]store.BucketWebhook),
		inUse:    make(map[uuid.UUID]bool),
	}
}

// BucketWebhooks exposes the in-memory BucketWebhookRepository implementation.
func (m *inMemoryBucketWebhookStore) BucketWebhooks() store.BucketWebhookRepository { return m }

// UpsertBucketWebhook enforces bucket existence, unique (bucket_id, service_id, name),
// unique slug, and per-row owning_config_key isolation in memory.
func (m *inMemoryBucketWebhookStore) UpsertBucketWebhook(_ context.Context, webhook store.BucketWebhook) (*store.BucketWebhook, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Reject writes targeting unknown buckets.
	if !m.buckets[webhook.BucketID] {
		return nil, store.ErrBucketNotFound
	}
	now := time.Now().UTC()
	for id, existing := range m.webhooks {
		// Match natural key (bucket_id, service_id, name).
		if existing.BucketID == webhook.BucketID && existing.ServiceID == webhook.ServiceID && existing.Name == webhook.Name {
			// Refuse cross-owner overwrites unconditionally.
			if existing.OwningConfigKey != webhook.OwningConfigKey {
				return nil, store.ErrBucketWebhookOwnerConflict
			}
			webhook.ID = id
			webhook.Slug = existing.Slug
			webhook.CreatedAt = existing.CreatedAt
			webhook.UpdatedAt = now
			m.webhooks[id] = webhook
			copied := webhook
			return &copied, nil
		}
		// Reject duplicate slugs across distinct rows.
		if webhook.Slug != "" && existing.Slug == webhook.Slug {
			return nil, store.ErrBucketWebhookSlugConflict
		}
	}
	// Assign a fresh UUID when the caller omitted one.
	if webhook.ID == uuid.Nil {
		webhook.ID = uuid.New()
	}
	// Mint an opaque test slug when the caller did not preallocate one.
	if webhook.Slug == "" {
		webhook.Slug = "bwh_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	}
	webhook.CreatedAt, webhook.UpdatedAt = now, now
	m.webhooks[webhook.ID] = webhook
	copied := webhook
	return &copied, nil
}

// GetBucketWebhook loads a stored webhook scoped strictly to bucketID.
func (m *inMemoryBucketWebhookStore) GetBucketWebhook(_ context.Context, bucketID, webhookID uuid.UUID) (*store.BucketWebhook, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	hook, ok := m.webhooks[webhookID]
	// Missing or cross-bucket IDs fail closed identically.
	if !ok || hook.BucketID != bucketID {
		return nil, store.ErrBucketWebhookNotFound
	}
	return &hook, nil
}

// GetBucketWebhookBySlug resolves a webhook by slug.
func (m *inMemoryBucketWebhookStore) GetBucketWebhookBySlug(_ context.Context, slug string) (*store.BucketWebhook, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, hook := range m.webhooks {
		// Match exact globally unique ingress slug.
		if hook.Slug == slug {
			copied := hook
			return &copied, nil
		}
	}
	return nil, store.ErrBucketWebhookNotFound
}

// GetBucketWebhookByKey resolves a webhook by (bucket_id, service_id, name).
func (m *inMemoryBucketWebhookStore) GetBucketWebhookByKey(_ context.Context, bucketID, serviceID uuid.UUID, name string) (*store.BucketWebhook, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, hook := range m.webhooks {
		// Match natural composite key (bucket_id, service_id, name).
		if hook.BucketID == bucketID && hook.ServiceID == serviceID && hook.Name == name {
			copied := hook
			return &copied, nil
		}
	}
	return nil, store.ErrBucketWebhookNotFound
}

// ListBucketWebhooks lists every webhook belonging to bucketID.
func (m *inMemoryBucketWebhookStore) ListBucketWebhooks(_ context.Context, bucketID uuid.UUID) ([]store.BucketWebhook, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Mirror Postgres ErrBucketNotFound when the target bucket does not exist.
	if !m.buckets[bucketID] {
		return nil, store.ErrBucketNotFound
	}
	out := make([]store.BucketWebhook, 0)
	for _, hook := range m.webhooks {
		// Collect only webhooks owned by bucketID.
		if hook.BucketID == bucketID {
			out = append(out, hook)
		}
	}
	return out, nil
}

// DeleteBucketWebhook enforces exact ownership match and active-trigger restriction before deleting.
func (m *inMemoryBucketWebhookStore) DeleteBucketWebhook(_ context.Context, bucketID, webhookID uuid.UUID, owningConfigKey string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	hook, ok := m.webhooks[webhookID]
	// Missing or cross-bucket webhook IDs map uniformly to ErrBucketWebhookNotFound.
	if !ok || hook.BucketID != bucketID {
		return store.ErrBucketWebhookNotFound
	}
	// Refuse cross-owner deletions to preserve shared-bucket team isolation.
	if hook.OwningConfigKey != owningConfigKey {
		return store.ErrBucketWebhookOwnerConflict
	}
	// Mirror ON DELETE RESTRICT when dependent triggers still reference the webhook.
	if m.inUse[webhookID] {
		return store.ErrBucketWebhookInUse
	}
	delete(m.webhooks, webhookID)
	return nil
}

// TestBucketWebhookControlHandlersLifecycleAndOwnershipIsolation proves shared-bucket multi-webhook
// CRUD, strict per-row team ownership isolation, secret-ref enforcement, and fail-closed validation.
func TestBucketWebhookControlHandlersLifecycleAndOwnershipIsolation(t *testing.T) {
	bucketID := uuid.New()
	serviceID := uuid.New()
	versionID := uuid.New()
	memStore := newInMemoryBucketWebhookStore(bucketID)

	router := chi.NewRouter()
	MountBucketWebhookControlRoutes(router, memStore)

	// Unauthenticated requests must fail closed with 401.
	unauthRec := httptest.NewRecorder()
	router.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/v1/buckets/"+bucketID.String()+"/webhooks", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET status = %d, want 401", unauthRec.Code)
	}

	// Team A registers eng-prod/github/repo-a with a symbolic secret_ref.
	reqA := withControlActor(httptest.NewRequest(http.MethodPost, "/v1/buckets/"+bucketID.String()+"/webhooks", strings.NewReader(`{
		"service_id": "`+serviceID.String()+`",
		"service_version_id": "`+versionID.String()+`",
		"name": "repo-a",
		"auth_type": "hmac_sha256",
		"signature_header": "X-Hub-Signature-256",
		"verification_headers": ["X-GitHub-Event"],
		"event_extraction_path": "header.X-GitHub-Event",
		"secret_ref": "${bucket.eng-prod.secret.github_repo_a}",
		"owning_config_key": "team-a/github"
	}`)))
	recA := httptest.NewRecorder()
	router.ServeHTTP(recA, reqA)
	if recA.Code != http.StatusOK {
		t.Fatalf("Team A upsert status = %d, body = %s", recA.Code, recA.Body.String())
	}
	var hookA BucketWebhookResponse
	if err := json.Unmarshal(recA.Body.Bytes(), &hookA); err != nil {
		t.Fatalf("decode Team A response: %v", err)
	}
	if hookA.Name != "repo-a" || hookA.Slug == "" || hookA.OwningConfigKey != "team-a/github" {
		t.Fatalf("unexpected Team A webhook: %#v", hookA)
	}

	// Team B registers eng-prod/github/repo-b in the same shared bucket without interfering with Team A.
	reqB := withControlActor(httptest.NewRequest(http.MethodPost, "/v1/buckets/"+bucketID.String()+"/webhooks", strings.NewReader(`{
		"service_id": "`+serviceID.String()+`",
		"service_version_id": "`+versionID.String()+`",
		"name": "repo-b",
		"owning_config_key": "team-b/github"
	}`)))
	recB := httptest.NewRecorder()
	router.ServeHTTP(recB, reqB)
	if recB.Code != http.StatusOK {
		t.Fatalf("Team B upsert status = %d, body = %s", recB.Code, recB.Body.String())
	}

	// Team B attempting to overwrite Team A's repo-a must fail closed with 409 Conflict.
	overwriteReq := withControlActor(httptest.NewRequest(http.MethodPost, "/v1/buckets/"+bucketID.String()+"/webhooks", strings.NewReader(`{
		"service_id": "`+serviceID.String()+`",
		"service_version_id": "`+versionID.String()+`",
		"name": "repo-a",
		"owning_config_key": "team-b/github"
	}`)))
	overwriteRec := httptest.NewRecorder()
	router.ServeHTTP(overwriteRec, overwriteReq)
	if overwriteRec.Code != http.StatusConflict || !strings.Contains(overwriteRec.Body.String(), "bucket_webhook_owner_conflict") {
		t.Fatalf("cross-team overwrite status/body = %d / %s, want 409 bucket_webhook_owner_conflict", overwriteRec.Code, overwriteRec.Body.String())
	}

	// Team B attempting to delete Team A's repo-a must also fail closed with 409 Conflict.
	crossDelRec := httptest.NewRecorder()
	router.ServeHTTP(crossDelRec, withControlActor(httptest.NewRequest(
		http.MethodDelete,
		"/v1/buckets/"+bucketID.String()+"/webhooks/"+hookA.ID.String()+"?owning_config_key=team-b/github",
		nil,
	)))
	if crossDelRec.Code != http.StatusConflict || !strings.Contains(crossDelRec.Body.String(), "bucket_webhook_owner_conflict") {
		t.Fatalf("cross-team delete status/body = %d / %s, want 409 bucket_webhook_owner_conflict", crossDelRec.Code, crossDelRec.Body.String())
	}

	// Reject literal signing secrets passed in secret_ref AND never echo the secret value back in the error.
	literalSecret := "whsec_super_secret_do_not_echo_9999"
	secretReq := withControlActor(httptest.NewRequest(http.MethodPost, "/v1/buckets/"+bucketID.String()+"/webhooks", strings.NewReader(`{
		"service_id": "`+serviceID.String()+`",
		"service_version_id": "`+versionID.String()+`",
		"name": "repo-c",
		"secret_ref": "`+literalSecret+`"
	}`)))
	secretRec := httptest.NewRecorder()
	router.ServeHTTP(secretRec, secretReq)
	if secretRec.Code != http.StatusBadRequest || strings.Contains(secretRec.Body.String(), literalSecret) {
		t.Fatalf("literal secret_ref status=%d leaked=%v", secretRec.Code, strings.Contains(secretRec.Body.String(), literalSecret))
	}

	// Reject ASCII control characters (\r\n and \x00) inside or trailing secret_ref without echoing the input.
	for _, badSecretRef := range []string{
		`${bucket.eng-prod.secret.github_key}\r\n`,
		`${bucket.eng-prod.secret.git\r\nhub}`,
		`${bucket.eng-prod.secret.github\u0000key}`,
	} {
		ctrlReq := withControlActor(httptest.NewRequest(http.MethodPost, "/v1/buckets/"+bucketID.String()+"/webhooks", strings.NewReader(`{
			"service_id": "`+serviceID.String()+`",
			"service_version_id": "`+versionID.String()+`",
			"name": "repo-ctrl",
			"secret_ref": "`+badSecretRef+`"
		}`)))
		ctrlRec := httptest.NewRecorder()
		router.ServeHTTP(ctrlRec, ctrlReq)
		// Control bytes in secret_ref must always fail closed with 400.
		if ctrlRec.Code != http.StatusBadRequest || strings.Contains(ctrlRec.Body.String(), "github") {
			t.Fatalf("control-char secret_ref %q status=%d body=%s, want 400 without reflection", badSecretRef, ctrlRec.Code, ctrlRec.Body.String())
		}
	}

	// Reject wildcard or dot-smuggled webhook names.
	for _, badName := range []string{"*", "repo.a", "repo>a"} {
		badReq := withControlActor(httptest.NewRequest(http.MethodPost, "/v1/buckets/"+bucketID.String()+"/webhooks", strings.NewReader(`{
			"service_id": "`+serviceID.String()+`",
			"service_version_id": "`+versionID.String()+`",
			"name": "`+badName+`"
		}`)))
		badRec := httptest.NewRecorder()
		router.ServeHTTP(badRec, badReq)
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("bad webhook name %q status = %d, want 400", badName, badRec.Code)
		}
	}

	// List returns both isolated webhooks in the shared bucket.
	listRec := httptest.NewRecorder()
	router.ServeHTTP(listRec, withControlActor(httptest.NewRequest(http.MethodGet, "/v1/buckets/"+bucketID.String()+"/webhooks", nil)))
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET webhooks status = %d, body = %s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		Webhooks []BucketWebhookResponse `json:"webhooks"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if len(listResp.Webhooks) != 2 {
		t.Fatalf("listed webhooks = %d, want 2", len(listResp.Webhooks))
	}

	// Deleting a webhook referenced by active triggers returns 409 bucket_webhook_in_use.
	memStore.inUse[hookA.ID] = true
	inUseRec := httptest.NewRecorder()
	router.ServeHTTP(inUseRec, withControlActor(httptest.NewRequest(
		http.MethodDelete,
		"/v1/buckets/"+bucketID.String()+"/webhooks/"+hookA.ID.String()+"?owning_config_key=team-a/github",
		nil,
	)))
	if inUseRec.Code != http.StatusConflict || !strings.Contains(inUseRec.Body.String(), "bucket_webhook_in_use") {
		t.Fatalf("in-use delete status/body = %d / %s, want 409 bucket_webhook_in_use", inUseRec.Code, inUseRec.Body.String())
	}

	// Once triggers are removed, Team A can delete its own repo-a webhook while Team B's repo-b remains intact.
	memStore.inUse[hookA.ID] = false
	delRec := httptest.NewRecorder()
	router.ServeHTTP(delRec, withControlActor(httptest.NewRequest(
		http.MethodDelete,
		"/v1/buckets/"+bucketID.String()+"/webhooks/"+hookA.ID.String()+"?owning_config_key=team-a/github",
		nil,
	)))
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("owner delete status = %d, body = %s, want 204", delRec.Code, delRec.Body.String())
	}
}
