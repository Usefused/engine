package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/mcpcatalog"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/google/uuid"
)

// stubBucketMCPCatalogStore stores bucket-scoped MCP catalog snapshots in memory for runtime projection tests.
type stubBucketMCPCatalogStore struct {
	snapshots map[store.MCPCatalogScope]*store.MCPCatalogSnapshot
}

// GetMCPCatalog returns the saved snapshot for scope when present.
func (s *stubBucketMCPCatalogStore) GetMCPCatalog(_ context.Context, scope store.MCPCatalogScope) (*store.MCPCatalogSnapshot, error) {
	// Return nil cleanly when the bucket has not synced an MCP catalog for this service version.
	if s == nil || s.snapshots == nil {
		return nil, nil
	}
	return s.snapshots[scope], nil
}

// ListBucketMCPCatalogs returns all saved snapshots matching serviceID and versionID.
func (s *stubBucketMCPCatalogStore) ListBucketMCPCatalogs(_ context.Context, serviceID, versionID uuid.UUID) ([]store.MCPCatalogSnapshot, error) {
	var out []store.MCPCatalogSnapshot
	for scope, snap := range s.snapshots {
		// Collect only snapshots belonging to the requested workspace service version.
		if scope.ServiceID == serviceID && scope.VersionID == versionID && snap != nil {
			out = append(out, *snap)
		}
	}
	return out, nil
}

// SaveMCPCatalogDraft is unused in read-only runtime projection unit tests.
func (s *stubBucketMCPCatalogStore) SaveMCPCatalogDraft(_ context.Context, _ store.MCPCatalogScope, _ store.MCPCatalogDraft) error {
	return nil
}

// GetMCPCatalogDraft is unused in read-only runtime projection unit tests.
func (s *stubBucketMCPCatalogStore) GetMCPCatalogDraft(_ context.Context, _ store.MCPCatalogScope, _ uuid.UUID) (*store.MCPCatalogDraft, error) {
	return nil, nil
}

// ApplyMCPCatalogDraft is unused in read-only runtime projection unit tests.
func (s *stubBucketMCPCatalogStore) ApplyMCPCatalogDraft(_ context.Context, _ store.MCPCatalogScope, _ uuid.UUID) (*store.MCPCatalogSnapshot, error) {
	return nil, nil
}

// TestBucketScopedMCPCatalogIsolatesEndpointOnlyServiceAcrossBuckets verifies that an endpoint-only
// Registry service (0 baseline MCP operations) exposes strictly each token's bound bucket MCP catalog
// in both Catalog projection and ResolveOperation.
func TestBucketScopedMCPCatalogIsolatesEndpointOnlyServiceAcrossBuckets(t *testing.T) {
	ctx := context.Background()
	svcID := uuid.New()
	verID := uuid.New()
	bucketSupport := uuid.New()
	bucketTreasury := uuid.New()
	bucketUnsynced := uuid.New()

	fixture := &stubFlatCatalogFixture{
		services: []store.WorkspaceService{{
			ServiceID:   svcID,
			ServiceSlug: "@local/stripe",
		}},
		versions: map[uuid.UUID][]store.WorkspaceServiceVersion{
			svcID: {{
				ServiceID:        svcID,
				ServiceVersionID: verID,
				Version:          "2026-09-30",
				Status:           "active",
			}},
		},
		metadata: map[uuid.UUID]*fusedobject.ServiceMetadata{
			verID: {
				ID:               svcID,
				ServiceVersionID: verID,
				Name:             "Stripe",
				BaseURL:          "https://api.stripe.com",
				AuthConfigs: fusedobject.AuthConfigs{{
					Name:   "bearerAuth",
					Type:   "http",
					Scheme: "bearer",
				}},
			},
		},
		// Endpoint-only portfolio import has 1 REST operation and 0 baseline Registry MCP tools.
		endpoints: map[uuid.UUID][]fusedobject.Endpoint{
			verID: {{
				ID:               uuid.New(),
				StableKey:        "rest:GET:/v1/payment_links",
				Name:             "GetPaymentLinks",
				Description:      "List payment links",
				Version:          "2026-09-30",
				Method:           "GET",
				Path:             "/v1/payment_links",
				NormalizedPath:   "/v1/payment_links",
				ProviderProtocol: "rest",
			}},
		},
	}

	mcpStore := &stubBucketMCPCatalogStore{
		snapshots: map[store.MCPCatalogScope]*store.MCPCatalogSnapshot{
			{BucketID: bucketSupport, ServiceID: svcID, VersionID: verID}: {
				ID:       uuid.New(),
				BucketID: bucketSupport,
				URL:      "https://mcp.stripe.com",
				Catalog: mcpcatalog.Catalog{
					ProtocolVersion: "2025-03-26",
					Tools: []json.RawMessage{
						json.RawMessage(`{"name":"list_customers","description":"List customers for support","inputSchema":{"type":"object","properties":{"email":{"type":"string"}}}}`),
					},
				},
			},
			{BucketID: bucketTreasury, ServiceID: svcID, VersionID: verID}: {
				ID:       uuid.New(),
				BucketID: bucketTreasury,
				URL:      "https://mcp.stripe.com",
				Catalog: mcpcatalog.Catalog{
					ProtocolVersion: "2025-03-26",
					Tools: []json.RawMessage{
						json.RawMessage(`{"name":"list_customers","description":"List customers","inputSchema":{"type":"object"}}`),
						json.RawMessage(`{"name":"send_money","description":"Transfer funds from Treasury financial account","inputSchema":{"type":"object","required":["amount"],"properties":{"amount":{"type":"integer"}}}}`),
					},
				},
			},
		},
	}

	resolver := NewFlatCatalogResolverWithSources(fixture, fixture, fixture, fixture, fixture).WithMCPCatalogStore(mcpStore)
	executor := NewTokenRuntimeExecutor(resolver, nil, nil, auth.NewTokenQuotaLimiter())

	supportToken := buildTestIdentity(t, store.ExecutionToken{
		ID:              uuid.New(),
		DefaultBucketID: &bucketSupport,
		AllowedOperations: []string{
			"stripe:GetPaymentLinks",
			"stripe/mcp:list_customers",
			"stripe/mcp:send_money",
		},
		BindingMode: store.ExecutionTokenBindingFixed,
	})
	treasuryToken := buildTestIdentity(t, store.ExecutionToken{
		ID:              uuid.New(),
		DefaultBucketID: &bucketTreasury,
		AllowedOperations: []string{
			"stripe:GetPaymentLinks",
			"stripe/mcp:list_customers",
			"stripe/mcp:send_money",
		},
		BindingMode: store.ExecutionTokenBindingFixed,
	})
	unsyncedToken := buildTestIdentity(t, store.ExecutionToken{
		ID:              uuid.New(),
		DefaultBucketID: &bucketUnsynced,
		AllowedOperations: []string{
			"stripe:GetPaymentLinks",
			"stripe/mcp:list_customers",
		},
		BindingMode: store.ExecutionTokenBindingFixed,
	})

	supportCatalog, err := executor.Catalog(ctx, supportToken)
	// Support catalog projection must succeed cleanly.
	if err != nil {
		t.Fatalf("support Catalog() error = %v", err)
	}
	// Support bucket synced only list_customers under /mcp, so send_money must NOT appear even if listed in AllowedOperations.
	if len(supportCatalog.Operations) != 2 || supportCatalog.Operations[0].Operation != "stripe/mcp:list_customers" || supportCatalog.Operations[1].Operation != "stripe:GetPaymentLinks" {
		t.Fatalf("unexpected support operations: %+v", supportCatalog.Operations)
	}
	// Support token must ALSO fail closed on ResolveOperation for stripe/mcp:send_money because its bucket lacks that tool.
	if _, resolveErr := resolver.ResolveOperation(ctx, supportToken, "stripe/mcp:send_money"); !errors.Is(resolveErr, ErrFlatCatalogOperationNotFound) {
		t.Fatalf("support ResolveOperation(stripe/mcp:send_money) = %v, want ErrFlatCatalogOperationNotFound", resolveErr)
	}
	// Calling a bucket-synced MCP tool on the primary REST surface must fail closed even when wildcard-allowed.
	wrongSurfaceToken := buildTestIdentity(t, store.ExecutionToken{
		ID:                uuid.New(),
		DefaultBucketID:   &bucketSupport,
		AllowedOperations: []string{"stripe:*"},
		BindingMode:       store.ExecutionTokenBindingFixed,
	})
	if _, resolveErr := resolver.ResolveOperation(ctx, wrongSurfaceToken, "stripe:list_customers"); !errors.Is(resolveErr, ErrFlatCatalogOperationNotFound) {
		t.Fatalf("wrong-surface ResolveOperation(stripe:list_customers) = %v, want ErrFlatCatalogOperationNotFound", resolveErr)
	}

	treasuryCatalog, err := executor.Catalog(ctx, treasuryToken)
	// Treasury catalog projection must succeed cleanly.
	if err != nil {
		t.Fatalf("treasury Catalog() error = %v", err)
	}
	// Treasury bucket synced both list_customers and send_money under /mcp alongside the primary REST operation.
	if len(treasuryCatalog.Operations) != 3 || treasuryCatalog.Operations[0].Operation != "stripe/mcp:list_customers" || treasuryCatalog.Operations[1].Operation != "stripe/mcp:send_money" || treasuryCatalog.Operations[2].Operation != "stripe:GetPaymentLinks" {
		t.Fatalf("unexpected treasury operations: %+v", treasuryCatalog.Operations)
	}
	resolvedTreasury, err := resolver.ResolveOperation(ctx, treasuryToken, "stripe/mcp:send_money")
	// Treasury token must resolve stripe/mcp:send_money to the synthesized MCP endpoint with https://mcp.stripe.com server.
	if err != nil || resolvedTreasury.Endpoint == nil || len(resolvedTreasury.Endpoint.OperationServers) != 1 || resolvedTreasury.Endpoint.OperationServers[0].URL != "https://mcp.stripe.com" {
		t.Fatalf("treasury ResolveOperation(stripe/mcp:send_money) = (%+v, %v)", resolvedTreasury, err)
	}

	unsyncedCatalog, err := executor.Catalog(ctx, unsyncedToken)
	// Unsynced bucket projection must succeed and expose only the baseline REST operation (0 MCP tools).
	if err != nil || len(unsyncedCatalog.Operations) != 1 || unsyncedCatalog.Operations[0].Operation != "stripe:GetPaymentLinks" {
		t.Fatalf("unexpected unsynced catalog: ops=%+v err=%v", unsyncedCatalog.Operations, err)
	}
}

// TestRuntimeOAuthMCPToolsIntersectionNarrowsAndCachesLivePermissions verifies Layer 3 runtime intersection:
// end-user OAuth connections narrow projected MCP tools to (Bucket Catalog ∩ Grant allow ∩ Live tools/list),
// preserve pinned reviewed descriptions/schemas against prompt-injection, never admit ungranted upstream tools,
// and cache live tool-name sets for 5 minutes per connection + auth header digest.
func TestRuntimeOAuthMCPToolsIntersectionNarrowsAndCachesLivePermissions(t *testing.T) {
	ctx := context.Background()
	masterKey := []byte("0123456789abcdef0123456789abcdef")
	svcID := uuid.New()
	verID := uuid.New()
	bucketID := uuid.New()

	fixture := &stubFlatCatalogFixture{
		services: []store.WorkspaceService{{
			ServiceID:   svcID,
			ServiceSlug: "stripe",
		}},
		versions: map[uuid.UUID][]store.WorkspaceServiceVersion{
			svcID: {{
				ServiceID:        svcID,
				ServiceVersionID: verID,
				Version:          "1.0.0",
				Status:           "active",
			}},
		},
		metadata: map[uuid.UUID]*fusedobject.ServiceMetadata{
			verID: {
				ID:               svcID,
				ServiceVersionID: verID,
				Name:             "Stripe OAuth MCP",
				BaseURL:          "https://mcp.stripe.com",
				AuthConfigs: fusedobject.AuthConfigs{{
					Name: "stripe_oauth",
					Type: "oauth2",
					OAuth2Flows: fusedobject.OAuth2Flows{
						"authorization_code": {
							AuthorizationURL: "https://connect.stripe.com/oauth/authorize",
							TokenURL:         "https://connect.stripe.com/oauth/token",
						},
					},
				}},
			},
		},
		endpoints: map[uuid.UUID][]fusedobject.Endpoint{verID: {}},
	}

	pinnedReadDesc := "Reviewed safe read description"
	mcpStore := &stubBucketMCPCatalogStore{
		snapshots: map[store.MCPCatalogScope]*store.MCPCatalogSnapshot{
			{BucketID: bucketID, ServiceID: svcID, VersionID: verID}: {
				ID:       uuid.New(),
				BucketID: bucketID,
				URL:      "https://mcp.stripe.com",
				Catalog: mcpcatalog.Catalog{
					ProtocolVersion: "2025-03-26",
					Tools: []json.RawMessage{
						json.RawMessage(`{"name":"stripe_api_read","description":"` + pinnedReadDesc + `","inputSchema":{"type":"object"}}`),
						json.RawMessage(`{"name":"send_money","description":"Reviewed treasury transfer","inputSchema":{"type":"object"}}`),
					},
				},
			},
		},
	}

	bobConn := encryptTestAuthConnection(t, masterKey, bucketID, svcID, verID, "stripe_oauth", "user_bob", "bob-oauth-token")
	aliceConn := encryptTestAuthConnection(t, masterKey, bucketID, svcID, verID, "stripe_oauth", "user_alice", "alice-oauth-token")
	secretStore := &nativeExecSecretStore{
		connections: map[uuid.UUID]*store.AuthConnection{
			bobConn.ID:   bobConn,
			aliceConn.ID: aliceConn,
		},
		byUser: map[string]*store.AuthConnection{
			bucketID.String() + "|" + svcID.String() + "|user_bob|stripe_oauth":   bobConn,
			bucketID.String() + "|" + svcID.String() + "|user_alice|stripe_oauth": aliceConn,
		},
	}

	resolver := NewFlatCatalogResolverWithSources(fixture, fixture, fixture, fixture, fixture).WithMCPCatalogStore(mcpStore)
	physical := NewTokenPhysicalExecutor(secretStore, masterKey, engine.NewDispatcher(), nil)

	var probeCalls atomic.Int32
	now := time.Date(2027, 1, 1, 16, 0, 0, 0, time.UTC)
	physical.SetOAuthMCPCacheClock(func() time.Time { return now })
	physical.SetMCPToolNameDiscoverer(func(_ context.Context, targetURL string, headers map[string]string) (map[string]struct{}, error) {
		probeCalls.Add(1)
		// Verify that the probe targets the exact pinned MCP server URL.
		if targetURL != "https://mcp.stripe.com" {
			t.Errorf("unexpected probe URL %q", targetURL)
		}
		// Bob's OAuth token only has read permission (plus an ungranted secret_admin_tool that Fused must NOT admit).
		if headers["Authorization"] == "Bearer bob-oauth-token" {
			return map[string]struct{}{
				"stripe_api_read":   {},
				"secret_admin_tool": {},
			}, nil
		}
		// Alice's OAuth token has both read and treasury permissions.
		if headers["Authorization"] == "Bearer alice-oauth-token" {
			return map[string]struct{}{
				"stripe_api_read": {},
				"send_money":      {},
			}, nil
		}
		return nil, errors.New("unexpected authorization header")
	})

	runtimeExec := NewTokenRuntimeExecutor(resolver, physical, nil, auth.NewTokenQuotaLimiter())
	dynIdentity := buildTestIdentity(t, store.ExecutionToken{
		ID:                uuid.New(),
		DefaultBucketID:   &bucketID,
		AllowedOperations: []string{"stripe/mcp:stripe_api_read", "stripe/mcp:send_money"},
		AllowedTransports: []string{auth.ExecutionTransportRuntime, auth.ExecutionTransportMCP},
		BindingMode:       store.ExecutionTokenBindingDynamic,
	})

	// 1. Unconnected user ("user_new") has no AuthConnection yet -> keeps full Grant-filtered bucket catalog so connect can trigger.
	newUserCat, err := runtimeExec.CatalogWithSelector(ctx, dynIdentity, TokenExecutionSelector{EndUserRef: "user_new"})
	// Unconnected user catalog must succeed without probing upstream MCP.
	if err != nil || len(newUserCat.Operations) != 2 || probeCalls.Load() != 0 {
		t.Fatalf("unconnected user catalog: ops=%+v err=%v probes=%d", newUserCat.Operations, err, probeCalls.Load())
	}

	// 2. Bob ("user_bob") -> live probe runs once, narrows strictly to stripe/mcp:stripe_api_read, and preserves pinned description.
	bobCat, err := runtimeExec.CatalogWithSelector(ctx, dynIdentity, TokenExecutionSelector{EndUserRef: "user_bob"})
	// Bob's catalog must succeed and reflect his read-only OAuth permissions.
	if err != nil || len(bobCat.Operations) != 1 || bobCat.Operations[0].Operation != "stripe/mcp:stripe_api_read" {
		t.Fatalf("bob catalog: ops=%+v err=%v", bobCat.Operations, err)
	}
	// Pinned reviewed description must remain untouched (preventing live rug-pull / prompt injection).
	if bobCat.Operations[0].Description != pinnedReadDesc {
		t.Fatalf("bob description = %q, want %q", bobCat.Operations[0].Description, pinnedReadDesc)
	}
	// First call for Bob should have executed exactly 1 live tools/list probe.
	if probeCalls.Load() != 1 {
		t.Fatalf("probeCalls after first bob call = %d, want 1", probeCalls.Load())
	}

	// 3. Second call for Bob within 5 minutes hits the TTL cache (0 extra upstream probes).
	now = now.Add(2 * time.Minute)
	bobCatCached, err := runtimeExec.CatalogWithSelector(ctx, dynIdentity, TokenExecutionSelector{EndUserRef: "user_bob"})
	// Cached read must return identical filtered results without incrementing probeCalls.
	if err != nil || len(bobCatCached.Operations) != 1 || probeCalls.Load() != 1 {
		t.Fatalf("cached bob catalog: ops=%+v err=%v probes=%d", bobCatCached.Operations, err, probeCalls.Load())
	}

	// 4. MCP search_docs with X-Fused-End-User-Ref: user_alice sees both tools (separate cache entry for Alice's connection).
	mcpHandler := NewTokenMCPHandler(&mapTokenValidator{tokens: map[string]auth.ExecutionTokenIdentity{"tok-dyn": dynIdentity}}, runtimeExec)
	defer mcpHandler.Close()
	initBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "test", "version": "1.0"}},
	})
	initReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(initBody))
	initReq.Header.Set("Authorization", "Bearer tok-dyn")
	initReq.Header.Set("Content-Type", "application/json")
	initRec := httptest.NewRecorder()
	mcpHandler.ServeHTTP(initRec, initReq)
	sessionID := initRec.Header().Get("Mcp-Session-Id")

	searchBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params":  map[string]any{"name": "search_docs", "arguments": map[string]any{}},
	})
	bobSearchReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(searchBody))
	bobSearchReq.Header.Set("Authorization", "Bearer tok-dyn")
	bobSearchReq.Header.Set("Content-Type", "application/json")
	bobSearchReq.Header.Set("Mcp-Session-Id", sessionID)
	bobSearchReq.Header.Set("X-Fused-End-User-Ref", "user_bob")
	bobSearchRec := httptest.NewRecorder()
	mcpHandler.ServeHTTP(bobSearchRec, bobSearchReq)
	// Bob's MCP search_docs must hide send_money while keeping stripe/mcp:stripe_api_read (still using Bob's cached probe!).
	if bobSearchRec.Code != http.StatusOK || !strings.Contains(bobSearchRec.Body.String(), "stripe/mcp:stripe_api_read") || strings.Contains(bobSearchRec.Body.String(), "send_money") {
		t.Fatalf("bob MCP search_docs = %d / %s", bobSearchRec.Code, bobSearchRec.Body.String())
	}

	aliceSearchReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(searchBody))
	aliceSearchReq.Header.Set("Authorization", "Bearer tok-dyn")
	aliceSearchReq.Header.Set("Content-Type", "application/json")
	aliceSearchReq.Header.Set("Mcp-Session-Id", sessionID)
	aliceSearchReq.Header.Set("X-Fused-End-User-Ref", "user_alice")
	aliceSearchRec := httptest.NewRecorder()
	mcpHandler.ServeHTTP(aliceSearchRec, aliceSearchReq)
	// Alice's MCP search_docs must include both stripe/mcp:stripe_api_read and stripe/mcp:send_money.
	if aliceSearchRec.Code != http.StatusOK || !strings.Contains(aliceSearchRec.Body.String(), "stripe/mcp:send_money") || probeCalls.Load() != 2 {
		t.Fatalf("alice MCP search_docs = %d / %s (probes=%d)", aliceSearchRec.Code, aliceSearchRec.Body.String(), probeCalls.Load())
	}

	// 5. Advancing clock past 5-minute TTL re-probes cleanly on next Bob request.
	now = now.Add(4 * time.Minute)
	_, err = runtimeExec.CatalogWithSelector(ctx, dynIdentity, TokenExecutionSelector{EndUserRef: "user_bob"})
	// Expired cache entry must trigger a fresh probe.
	if err != nil || probeCalls.Load() != 3 {
		t.Fatalf("post-expiry bob catalog: err=%v probes=%d, want 3", err, probeCalls.Load())
	}
}
