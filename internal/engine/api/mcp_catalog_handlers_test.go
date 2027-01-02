package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/mcpcatalog"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

type catalogAPIStore struct {
	store.Store
	active     bool
	bucket     *store.Bucket
	secrets    map[string]*store.WorkspaceSecret
	connection *store.AuthConnection
	snapshot   *store.MCPCatalogSnapshot
	draft      *store.MCPCatalogDraft
	scope      store.MCPCatalogScope
	saves      int
}

// IsWorkspaceServiceVersionActive returns the configured test active-version flag.
func (s *catalogAPIStore) IsWorkspaceServiceVersionActive(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
	return s.active, nil
}

// GetBucket matches the configured test bucket by UUID.
func (s *catalogAPIStore) GetBucket(_ context.Context, id uuid.UUID) (*store.Bucket, error) {
	// Return the fixture bucket only when IDs match.
	if s.bucket != nil && s.bucket.ID == id {
		return s.bucket, nil
	}
	return nil, store.ErrBucketNotFound
}

// GetBucketByName matches the configured test bucket by name.
func (s *catalogAPIStore) GetBucketByName(_ context.Context, name string) (*store.Bucket, error) {
	// Return the fixture bucket only when names match.
	if s.bucket != nil && s.bucket.Name == name {
		return s.bucket, nil
	}
	return nil, store.ErrBucketNotFound
}

// GetSecret looks up an encrypted test secret by serviceID:keyName.
func (s *catalogAPIStore) GetSecret(_ context.Context, bucketID, serviceID uuid.UUID, keyName string) (*store.WorkspaceSecret, error) {
	// Reject lookups for non-matching buckets or nil secret maps.
	if s.bucket == nil || s.bucket.ID != bucketID || s.secrets == nil {
		return nil, nil
	}
	return s.secrets[serviceID.String()+":"+keyName], nil
}

// GetAuthConnectionByIDForBuckets returns the configured OAuth connection when scoped to the fixture bucket.
func (s *catalogAPIStore) GetAuthConnectionByIDForBuckets(_ context.Context, id uuid.UUID, bucketIDs []uuid.UUID) (*store.AuthConnection, error) {
	// Match only the configured connection ID inside the authorized bucket list.
	if s.connection != nil && s.connection.ID == id && len(bucketIDs) == 1 && bucketIDs[0] == s.connection.BucketID {
		return s.connection, nil
	}
	return nil, nil
}

// GetMCPCatalog returns the current test snapshot when scopes match.
func (s *catalogAPIStore) GetMCPCatalog(_ context.Context, scope store.MCPCatalogScope) (*store.MCPCatalogSnapshot, error) {
	// Enforce bucket scope matching in unit tests.
	if s.snapshot != nil && (s.snapshot.BucketID == uuid.Nil || s.snapshot.BucketID == scope.BucketID) {
		return s.snapshot, nil
	}
	return nil, nil
}

// ListBucketMCPCatalogs returns the current test snapshot slice.
func (s *catalogAPIStore) ListBucketMCPCatalogs(context.Context, uuid.UUID, uuid.UUID) ([]store.MCPCatalogSnapshot, error) {
	// Return single-element slice when a snapshot is present.
	if s.snapshot != nil {
		return []store.MCPCatalogSnapshot{*s.snapshot}, nil
	}
	return nil, nil
}

// SaveMCPCatalogDraft records the bucket-scoped draft for assertions.
func (s *catalogAPIStore) SaveMCPCatalogDraft(_ context.Context, scope store.MCPCatalogScope, draft store.MCPCatalogDraft) error {
	s.scope = scope
	s.draft = &draft
	s.saves++
	return nil
}

// GetMCPCatalogDraft returns the recorded draft when IDs and bucket scopes match.
func (s *catalogAPIStore) GetMCPCatalogDraft(_ context.Context, scope store.MCPCatalogScope, id uuid.UUID) (*store.MCPCatalogDraft, error) {
	// Enforce draft ID and bucket scope matching.
	if s.draft != nil && s.draft.ID == id && s.scope == scope {
		return s.draft, nil
	}
	return nil, store.ErrMCPCatalogConflict
}

// ApplyMCPCatalogDraft promotes the recorded draft when IDs and bucket scopes match.
func (s *catalogAPIStore) ApplyMCPCatalogDraft(_ context.Context, scope store.MCPCatalogScope, id uuid.UUID) (*store.MCPCatalogSnapshot, error) {
	// Reject mismatched draft IDs or cross-bucket promotion attempts.
	if s.draft == nil || s.draft.ID != id || s.scope != scope {
		return nil, store.ErrMCPCatalogConflict
	}
	snap := s.draft.MCPCatalogSnapshot
	s.snapshot = &snap
	return &snap, nil
}

// buildCatalogTestActor creates a control actor with exact service and bucket grants.
func buildCatalogTestActor(t *testing.T, wsID uuid.UUID, grants ...accesscontrol.Grant) accesscontrol.Actor {
	t.Helper()
	snap, err := accesscontrol.NewAuthorizationSnapshot(1, grants...)
	// Fail immediately if test authorization snapshot construction fails.
	if err != nil {
		t.Fatal(err)
	}
	return accesscontrol.Actor{
		Kind:          accesscontrol.SubjectUser,
		SubjectID:     uuid.New(),
		WorkspaceID:   wsID,
		Authorization: snap,
	}
}

// catalogAPIRequest invokes an MCP catalog handler mounted under chi route parameters.
func catalogAPIRequest(handler http.HandlerFunc, method string, actor *accesscontrol.Actor, serviceID, versionID uuid.UUID, pathAndQuery, body string) *httptest.ResponseRecorder {
	routeSuffix, _, _ := strings.Cut(pathAndQuery, "?")
	router := chi.NewRouter()
	router.MethodFunc(method, "/services/{id}/versions/{version_id}/mcp-catalog"+routeSuffix, handler)
	req := httptest.NewRequest(method, "/services/"+serviceID.String()+"/versions/"+versionID.String()+"/mcp-catalog"+pathAndQuery, strings.NewReader(body))
	// Attach actor context when testing authenticated callers.
	if actor != nil {
		req = req.WithContext(accesscontrol.ContextWithActor(req.Context(), *actor))
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// TestBucketMCPCatalogDiscoveryWithSecretAndOAuthAndApply verifies bucket RBAC, secret headers, OAuth connection headers, and promotion.
func TestBucketMCPCatalogDiscoveryWithSecretAndOAuthAndApply(t *testing.T) {
	masterKey := []byte("0123456789abcdef0123456789abcdef")
	wsID := uuid.New()
	bucketID := uuid.New()
	serviceID := uuid.New()
	versionID := uuid.New()
	connID := uuid.New()

	encDEK, dek, err := store.WrapDEK(masterKey)
	// Abort setup if DEK wrapping fails.
	if err != nil {
		t.Fatal(err)
	}
	encOAuthAccess, err := store.EncryptWithDEK(dek, "oauth-live-token-xyz")
	// Abort setup if OAuth token encryption fails.
	if err != nil {
		t.Fatal(err)
	}

	s := &catalogAPIStore{
		active: true,
		bucket: &store.Bucket{ID: bucketID, Name: "team-treasury"},
		secrets: map[string]*store.WorkspaceSecret{
			serviceID.String() + ":bearerAuth": buildHybridEncryptedSecret(t, masterKey, bucketID, serviceID, "bearerAuth", "bearer", "sk_live_treasury"),
		},
		connection: &store.AuthConnection{
			ID:                   connID,
			BucketID:             bucketID,
			ServiceID:            serviceID,
			ServiceVersionID:     versionID,
			EndUserRef:           "alice@acme.com",
			AuthType:             "oauth",
			EncryptedDEK:         encDEK,
			EncryptedAccessToken: encOAuthAccess,
		},
	}

	var capturedHeaders map[string]string
	discover := func(_ context.Context, _ string, headers map[string]string) (mcpcatalog.Catalog, error) {
		capturedHeaders = headers
		return mcpcatalog.Catalog{
			ProtocolVersion: "2025-11-25",
			Server:          mcpcatalog.ServerInfo{Name: "stripe-mcp", Version: "1.0.0"},
			Supported:       map[string]bool{"tools": true},
			Tools:           []json.RawMessage{json.RawMessage(`{"name":"send_money","description":"Send money","inputSchema":{"type":"object"}}`)},
		}, nil
	}

	// 1. Actor lacking bucket.manage cannot mutate the bucket's MCP catalog.
	readOnlyActor := buildCatalogTestActor(t, wsID,
		accesscontrol.Grant{Permission: accesscontrol.PermissionServiceConsume, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceService, ID: serviceID}},
		accesscontrol.Grant{Permission: accesscontrol.PermissionBucketUse, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucketID}},
	)
	denied := catalogAPIRequest(
		discoverMCPCatalogHandler(s, masterKey, discover, nil),
		http.MethodPost, &readOnlyActor, serviceID, versionID, "/discover",
		`{"url":"https://mcp.stripe.com","bucket":"team-treasury","secret_name":"bearerAuth","service_id":"`+serviceID.String()+`"}`,
	)
	if denied.Code != http.StatusForbidden || s.saves != 0 {
		t.Fatalf("expected 403 without bucket.manage, got %d (%s)", denied.Code, denied.Body.String())
	}

	// 2. Authorized bucket manager discovers with service credential (sk_live_treasury) without requiring Registry service ownership.
	managerActor := buildCatalogTestActor(t, wsID,
		accesscontrol.Grant{Permission: accesscontrol.PermissionServiceRead, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceService, ID: serviceID}},
		accesscontrol.Grant{Permission: accesscontrol.PermissionServiceConsume, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceService, ID: serviceID}},
		accesscontrol.Grant{Permission: accesscontrol.PermissionBucketUse, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucketID}},
		accesscontrol.Grant{Permission: accesscontrol.PermissionBucketManage, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucketID}},
		accesscontrol.Grant{Permission: accesscontrol.PermissionConnectionRead, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucketID}},
	)
	secretRes := catalogAPIRequest(
		discoverMCPCatalogHandler(s, masterKey, discover, nil),
		http.MethodPost, &managerActor, serviceID, versionID, "/discover",
		`{"url":"https://mcp.stripe.com","bucket":"team-treasury","secret_name":"bearerAuth","service_id":"`+serviceID.String()+`"}`,
	)
	if secretRes.Code != http.StatusOK || capturedHeaders["Authorization"] != "Bearer sk_live_treasury" || s.scope.BucketID != bucketID {
		t.Fatalf("secret discovery failed: status=%d headers=%v body=%s", secretRes.Code, capturedHeaders, secretRes.Body.String())
	}

	// 3. Connected OAuth user in the bucket resolves Authorization: Bearer oauth-live-token-xyz and promotes cleanly.
	oauthRes := catalogAPIRequest(
		discoverMCPCatalogHandler(s, masterKey, discover, nil),
		http.MethodPost, &managerActor, serviceID, versionID, "/discover",
		`{"url":"https://mcp.stripe.com","bucket":"team-treasury","connection_id":"`+connID.String()+`"}`,
	)
	if oauthRes.Code != http.StatusOK || capturedHeaders["Authorization"] != "Bearer oauth-live-token-xyz" || s.draft == nil || s.draft.EndUserRef != "alice@acme.com" {
		t.Fatalf("oauth discovery failed: status=%d headers=%v body=%s", oauthRes.Code, capturedHeaders, oauthRes.Body.String())
	}

	applyRes := catalogAPIRequest(
		ApplyMCPCatalogHandler(s),
		http.MethodPost, &managerActor, serviceID, versionID, "/apply",
		`{"bucket":"team-treasury","draft_id":"`+s.draft.ID.String()+`"}`,
	)
	if applyRes.Code != http.StatusOK || s.snapshot == nil {
		t.Fatalf("apply failed: status=%d body=%s", applyRes.Code, applyRes.Body.String())
	}

	// 4. GET with ?bucket=team-treasury returns the bucket-scoped snapshot with source="bucket".
	getRes := catalogAPIRequest(
		GetMCPCatalogHandlerWithRegistry(s, nil),
		http.MethodGet, &managerActor, serviceID, versionID, "?bucket=team-treasury", "",
	)
	if getRes.Code != http.StatusOK || !strings.Contains(getRes.Body.String(), `"source":"bucket"`) || !strings.Contains(getRes.Body.String(), `"send_money"`) {
		t.Fatalf("get bucket catalog failed: status=%d body=%s", getRes.Code, getRes.Body.String())
	}
}
