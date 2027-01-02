package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// executionLogGraphQLTestStore wraps executionGrantTestStore with an in-memory ExecutionRequestRepository
// so executionLog and executionLogPayload GraphQL queries can be verified end-to-end without Postgres.
type executionLogGraphQLTestStore struct {
	*executionGrantTestStore
	repo store.ExecutionRequestRepository
}

var _ store.ExecutionRequestStore = (*executionLogGraphQLTestStore)(nil)

// ExecutionRequests exposes the in-memory execution request repository for GraphQL log resolvers.
func (s *executionLogGraphQLTestStore) ExecutionRequests() store.ExecutionRequestRepository {
	return s.repo
}

// GetBucket returns the seeded bucket by ID so bucket_name resolution does not hit the nil embedded Store interface.
func (s *executionLogGraphQLTestStore) GetBucket(_ context.Context, bucketID uuid.UUID) (*store.Bucket, error) {
	// Return the seeded bucket matching bucketID.
	for _, b := range s.buckets {
		if b.ID == bucketID {
			copied := b
			return &copied, nil
		}
	}
	return nil, nil
}

// TestExecutionLogGraphQLPermissionsAndPayloadIsolation verifies that:
//   - executionLog requires audit.read and returns attribution metadata (bucket/grant/token) without raw payloads;
//   - executionLogPayload requires BOTH audit.read and explicit execution.payload.read, failing closed (HTTP 403)
//     for callers holding audit.read alone (such as Admin).
func TestExecutionLogGraphQLPermissionsAndPayloadIsolation(t *testing.T) {
	workspaceID := uuid.New()
	accountID := uuid.New()
	bucketID := uuid.New()
	grantID := uuid.New()
	tokenID := uuid.New()
	parentTokenID := uuid.New()
	principalID := uuid.New()
	authConnID := uuid.New()
	serviceID := uuid.New()
	executionID := uuid.New()

	baseStore := newExecutionGrantTestStore(store.Bucket{ID: bucketID, Name: "prod-billing", IsDefault: true})
	baseStore.grants[grantID] = &store.ExecutionGrant{
		ID:              grantID,
		Name:            "support-agent",
		DefaultBucketID: &bucketID,
	}

	repo := newInMemoryExecutionRequestRepo()
	createdAt := time.Now().UTC().Add(-2 * time.Second)
	completedAt := createdAt.Add(145 * time.Millisecond)
	hash := sha256.Sum256([]byte("test-execution-log"))
	hexHash := hex.EncodeToString(hash[:])

	// Seed one completed execution record carrying full attribution and raw payloads.
	if err := repo.RecordCompleted(context.Background(), store.ExecutionRequestRecord{
		ExecutionID:       executionID,
		PrincipalID:       principalID,
		TokenID:           tokenID,
		ParentTokenID:     &parentTokenID,
		GrantID:           &grantID,
		Transport:         "mcp",
		ScopeFingerprint:  hexHash,
		Operation:         "stripe:GetCustomers",
		OperationKind:     store.ExecutionRequestKindService,
		OperationVersion:  "2026-09-30",
		ServiceID:         &serviceID,
		ServiceSlug:       "stripe",
		RequestHash:       hexHash,
		CanonicalInput:    []byte(`{"limit":5}`),
		RequestSelector:   []byte(`{"end_user_ref":"user_42"}`),
		RequestPagination: []byte(`{"max_pages":2}`),
		ReadHandleHash:    hexHash,
		Status:            store.ExecutionRequestStatusCompleted,
		StatusCode:        200,
		OutputJSON:        []byte(`{"data":[{"id":"cus_123"}]}`),
		BucketID:          &bucketID,
		AuthConnectionID:  &authConnID,
		Attempt:           1,
		CreatedAt:         createdAt,
		UpdatedAt:         completedAt,
		CompletedAt:       &completedAt,
		ExpiresAt:         completedAt.Add(time.Hour),
	}); err != nil {
		t.Fatalf("RecordCompleted: %v", err)
	}

	testStore := &executionLogGraphQLTestStore{
		executionGrantTestStore: baseStore,
		repo:                    repo,
	}

	r := chi.NewRouter()
	if err := MountMCPGraphQLRoute(r, nil, testStore, nil, nil, nil, "", nil, nil, nil); err != nil {
		t.Fatalf("MountMCPGraphQLRoute: %v", err)
	}

	metaQuery := `query GetExecutionLog($id: ID!) {
		executionLog(execution_id: $id) {
			execution_id operation kind version transport service_slug
			status status_code attempt principal_id grant_id grant_name
			token_id parent_token_id bucket_id bucket_name auth_connection_id
			has_input has_output latency_ms
		}
	}`
	payloadQuery := `query GetExecutionLogPayload($id: ID!) {
		executionLogPayload(execution_id: $id) {
			execution_id input_json output_json selector_json pagination_json
		}
	}`

	// 1. Viewer (no audit.read) is denied executionLog with HTTP 403.
	viewer := actorWithWorkspacePermissions(t, workspaceID, accesscontrol.PermissionWorkspaceRead)
	viewer.AccountID = accountID
	status, _, raw := executeEngineGraphQL(t, r, &viewer, metaQuery, map[string]any{"id": executionID.String()})
	if status != http.StatusForbidden {
		t.Fatalf("viewer executionLog = %d / %s, want 403", status, raw)
	}

	// 2. Admin-like actor (audit.read WITHOUT execution.payload.read) can read metadata & attribution...
	auditor := actorWithWorkspacePermissions(t, workspaceID, accesscontrol.PermissionAuditRead)
	auditor.AccountID = accountID
	status, decoded, raw := executeEngineGraphQL(t, r, &auditor, metaQuery, map[string]any{"id": executionID.String()})
	if status != http.StatusOK {
		t.Fatalf("auditor executionLog = %d / %s, want 200", status, raw)
	}
	if errs, _ := decoded["errors"].([]any); len(errs) > 0 {
		t.Fatalf("unexpected GraphQL errors on executionLog: %+v", errs)
	}
	dataMap, _ := decoded["data"].(map[string]any)
	logMap, _ := dataMap["executionLog"].(map[string]any)
	if logMap["execution_id"] != executionID.String() ||
		logMap["operation"] != "stripe:GetCustomers" ||
		logMap["transport"] != "mcp" ||
		logMap["grant_id"] != grantID.String() ||
		logMap["grant_name"] != "support-agent" ||
		logMap["bucket_id"] != bucketID.String() ||
		logMap["bucket_name"] != "prod-billing" ||
		logMap["token_id"] != tokenID.String() ||
		logMap["parent_token_id"] != parentTokenID.String() ||
		logMap["auth_connection_id"] != authConnID.String() ||
		logMap["has_input"] != true ||
		logMap["has_output"] != true ||
		logMap["latency_ms"] != float64(145) {
		t.Fatalf("unexpected executionLog metadata: %#v", logMap)
	}

	// ...but MUST be denied executionLogPayload (HTTP 403) without execution.payload.read!
	status, _, raw = executeEngineGraphQL(t, r, &auditor, payloadQuery, map[string]any{"id": executionID.String()})
	if status != http.StatusForbidden {
		t.Fatalf("auditor without execution.payload.read got %d / %s, want 403", status, raw)
	}

	// 3. Actor holding audit.read + execution.payload.read receives raw input/output/selector/pagination JSON.
	owner := actorWithWorkspacePermissions(t, workspaceID, accesscontrol.PermissionAuditRead, accesscontrol.PermissionExecutionPayloadRead)
	owner.AccountID = accountID
	status, decoded, raw = executeEngineGraphQL(t, r, &owner, payloadQuery, map[string]any{"id": executionID.String()})
	if status != http.StatusOK {
		t.Fatalf("owner executionLogPayload = %d / %s, want 200", status, raw)
	}
	if errs, _ := decoded["errors"].([]any); len(errs) > 0 {
		t.Fatalf("unexpected GraphQL errors on executionLogPayload: %+v", errs)
	}
	payloadDataMap, _ := decoded["data"].(map[string]any)
	payloadMap, _ := payloadDataMap["executionLogPayload"].(map[string]any)
	if payloadMap["input_json"] != `{"limit":5}` ||
		payloadMap["output_json"] != `{"data":[{"id":"cus_123"}]}` ||
		payloadMap["selector_json"] != `{"end_user_ref":"user_42"}` ||
		payloadMap["pagination_json"] != `{"max_pages":2}` {
		t.Fatalf("unexpected executionLogPayload: %#v", payloadMap)
	}

	// 4. Unknown execution_id returns null cleanly without errors.
	status, decoded, raw = executeEngineGraphQL(t, r, &auditor, metaQuery, map[string]any{"id": uuid.New().String()})
	if status != http.StatusOK {
		t.Fatalf("missing executionLog = %d / %s, want 200", status, raw)
	}
	if errs, _ := decoded["errors"].([]any); len(errs) > 0 {
		t.Fatalf("unexpected GraphQL errors on missing executionLog: %+v", errs)
	}
	missingData, _ := decoded["data"].(map[string]any)
	if missingData["executionLog"] != nil {
		t.Fatalf("expected nil executionLog for unknown ID, got %#v", missingData["executionLog"])
	}
}
