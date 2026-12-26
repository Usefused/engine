package sandbox

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/auth"
	enginev1 "github.com/Usefused/engine/internal/engine/grpc/v1"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// TestGRPCConnectRejectsUnifiedApp ensures raw gRPC SDK channels fail closed for Unified Apps.
func TestGRPCConnectRejectsUnifiedApp(t *testing.T) {
	appID := uuid.New()
	oldCache, oldValidator := globalObjectCache, globalTokenValidator
	t.Cleanup(func() { globalObjectCache, globalTokenValidator = oldCache, oldValidator })
	globalObjectCache = &LocalObjectCache{}
	globalTokenValidator = mcpTestTokenValidator{fn: func(_ context.Context, id uuid.UUID, _ string) (auth.RuntimeIdentity, error) {
		return auth.RuntimeIdentity{AppID: id, Kind: store.AppKindUnifiedApp, Status: store.AppStatusActive}, nil
	}}
	srv := NewEngineGRPCServer()
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-app-id", appID.String(), "x-api-key", "tok"))
	_, err := srv.Connect(ctx, &enginev1.ConnectRequest{})
	// Unified Apps must never open raw gRPC SDK channels even with a valid token.
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("Connect(unified_app) err = %v, want PermissionDenied", err)
	}
}

// unifiedAppFixtureCache supplies required MCP server metadata over LocalObjectCache.
type unifiedAppFixtureCache struct {
	*LocalObjectCache
}

// GetMCPServerMetadata returns complete synthetic server identity for fixture tests.
func (c *unifiedAppFixtureCache) GetMCPServerMetadata(context.Context, string) (FixtureServerMetadata, error) {
	return FixtureServerMetadata{
		Name: "mixed-app", Title: "Mixed App", Version: "1.0.0",
		Description: "Mixed native and function Unified App.",
	}, nil
}

// TestBuildUnifiedAppSessionFixtureExcludesPrivateOps proves MCP fixtures and
// search_docs expose strictly token-allowed Manifest v2 public exports.
func TestBuildUnifiedAppSessionFixtureExcludesPrivateOps(t *testing.T) {
	appID := uuid.New()
	jiraServiceID, jiraVersionID, jiraGetID, jiraCreateID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	slackServiceID, slackVersionID, slackPostID := uuid.New(), uuid.New(), uuid.New()
	selections := []models.SDKSelection{
		{SchemaVersion: models.AppSelectionSchemaVersion, ServiceID: jiraServiceID, ServiceVersionID: jiraVersionID, EndpointIDs: []uuid.UUID{jiraGetID, jiraCreateID}},
		{SchemaVersion: models.AppSelectionSchemaVersion, ServiceID: slackServiceID, ServiceVersionID: slackVersionID, EndpointIDs: []uuid.UUID{slackPostID}},
	}
	cache, _ := exactResolverTestCache(t, appID, selections, []fusedobject.Endpoint{
		{ID: jiraGetID, Name: "getIssue", Method: "GET", Path: "/issues/{id}", Pagination: testCursorPagination("cursor", "$.next")},
		{ID: jiraCreateID, Name: "createIssue", Method: "POST", Path: "/issues", Pagination: testCursorPagination("cursor", "$.next")},
		{ID: slackPostID, Name: "postMessage", Method: "POST", Path: "/chat.postMessage"},
	})
	adapter := &mcpUnifiedAppFixture{
		ops: []MCPUnifiedAppOperation{
			{OperationID: "jira.getIssue", Kind: "native", Description: "Get issue", ServiceID: jiraServiceID, ServiceVersionID: jiraVersionID, EndpointID: jiraGetID, EndpointName: "getIssue"},
			{OperationID: "jira.createIssue", Kind: "native", Description: "Create issue", ServiceID: jiraServiceID, ServiceVersionID: jiraVersionID, EndpointID: jiraCreateID, EndpointName: "createIssue"},
			{OperationID: "orders.summarize", Kind: "function", Description: "Summarize orders", InputSchema: json.RawMessage(`{"type":"object","properties":{"limit":{"type":"integer"}}}`), OutputSchema: json.RawMessage(`{"type":"object","properties":{"total":{"type":"number"}}}`)},
		},
	}
	SetMCPCapabilityAdapter(adapter)
	defer SetMCPCapabilityAdapter(nil)

	identity := auth.RuntimeIdentity{
		AppID: appID, Kind: store.AppKindUnifiedApp, HostedMCP: true, Status: store.AppStatusActive,
		TokenPolicy: store.AppTokenPolicy{AllowAll: true},
	}
	fixture, err := buildUnifiedAppSessionFixture(context.Background(), &unifiedAppFixtureCache{LocalObjectCache: cache}, appID.String(), identity)
	if err != nil {
		t.Fatalf("buildUnifiedAppSessionFixture error = %v", err)
	}
	// Private Slack operation must never appear in Fixture.Operations.
	if len(fixture.Operations) != 3 {
		t.Fatalf("fixture.Operations len = %d, want 3: %#v", len(fixture.Operations), fixture.Operations)
	}
	if _, leaked := fixture.Resolve("postMessage"); leaked {
		t.Fatal("private endpoint postMessage leaked into Unified App fixture")
	}
	if _, leaked := fixture.Resolve("slack.postMessage"); leaked {
		t.Fatal("private operation slack.postMessage leaked into Unified App fixture")
	}
	// Native GET read exposes pagination; native POST write suppresses pagination even if spec had it.
	getOp, ok := fixture.Resolve("jira.getIssue")
	if !ok || getOp.Kind != "native" || !getOp.Pagination.Supported {
		t.Fatalf("jira.getIssue = %#v, want native with pagination supported", getOp)
	}
	createOp, ok := fixture.Resolve("jira.createIssue")
	if !ok || createOp.Kind != "native" || createOp.Pagination.Supported {
		t.Fatalf("jira.createIssue = %#v, want native with pagination unsupported", createOp)
	}
	// Function export omits HTTP method/path and disables pagination.
	fnOp, ok := fixture.Resolve("orders.summarize")
	if !ok || fnOp.Kind != "function" || fnOp.Method != "" || fnOp.Path != "" || fnOp.Pagination.Supported {
		t.Fatalf("orders.summarize = %#v, want function without method/path/pagination", fnOp)
	}
	// Verify the rebuilt embedded metadata bundle renders mixed native+function exports cleanly via search_docs.
	listResult, err := runMCPDocumentation(context.Background(), fixture, map[string]any{})
	if err != nil {
		t.Fatalf("runMCPDocumentation(list) error = %v", err)
	}
	encodedList, _ := json.Marshal(listResult)
	// Confirm private Slack service identifiers never appear in the search_docs listing.
	if string(encodedList) == "" || strings.Contains(string(encodedList), "postMessage") || strings.Contains(string(encodedList), "slack") {
		t.Fatalf("search_docs list leaked private operation: %s", encodedList)
	}
	fnResult, err := runMCPDocumentation(context.Background(), fixture, map[string]any{"operationId": "orders.summarize"})
	if err != nil || fnResult["isError"] == true {
		t.Fatalf("runMCPDocumentation(orders.summarize) = %#v err=%v", fnResult, err)
	}
}
