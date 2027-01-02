package api

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/apptokeninvalidation"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// integrationRuntimeStore combines execution-token authorization, workspace service/contract catalogs,
// encrypted bucket secrets, and capability app snapshots in memory for full-stack Milestone 2 tests.
type integrationRuntimeStore struct {
	store.Store
	mu              sync.RWMutex
	tokens          map[uuid.UUID]store.ExecutionToken
	byHash          map[string]uuid.UUID
	bindings        map[uuid.UUID][]store.ExecutionTokenBinding
	services        []store.WorkspaceService
	versions        map[uuid.UUID][]store.WorkspaceServiceVersion
	metadata        map[uuid.UUID]*fusedobject.ServiceMetadata
	endpoints       map[uuid.UUID][]fusedobject.Endpoint
	webhooks        map[uuid.UUID][]fusedobject.Webhook
	secrets         map[uuid.UUID]map[string]store.WorkspaceSecret
	apps            []sandbox.CapabilityAppSnapshot
	masterKey       []byte
	endpointLookups atomic.Int32
}

// GetAppRuntime panics if ever called to prove Milestone 2 native execution never looks up AppRuntime.
func (s *integrationRuntimeStore) GetAppRuntime(_ context.Context, _ uuid.UUID) (*store.AppRuntime, error) {
	panic("single runtime native execution must never invoke GetAppRuntime")
}

// addToken hashes and registers a root or depth-1 substitute token in memory.
func (s *integrationRuntimeStore) addToken(plaintext string, tok store.ExecutionToken, bindings ...store.ExecutionTokenBinding) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Populate non-nil token ID for concise test fixtures.
	if tok.ID == uuid.Nil {
		tok.ID = uuid.New()
	}
	// Populate a distinct durable principal ID when omitted.
	if tok.PrincipalID == uuid.Nil {
		tok.PrincipalID = uuid.New()
	}
	// Default binding mode to dynamic unless fixed-binding semantics are under test.
	if tok.BindingMode == "" {
		tok.BindingMode = store.ExecutionTokenBindingDynamic
	}
	s.tokens[tok.ID] = tok
	s.byHash[auth.HashToken(plaintext)] = tok.ID
	// Attach fixed token bindings when provided by the test case.
	if len(bindings) > 0 {
		s.bindings[tok.ID] = append([]store.ExecutionTokenBinding(nil), bindings...)
	}
}

// revokeToken marks tokenID revoked in storage so subsequent DB lookups reject it and its children.
func (s *integrationRuntimeStore) revokeToken(tokenID uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Mark existing token row revoked using current UTC time.
	if tok, ok := s.tokens[tokenID]; ok {
		now := time.Now().UTC()
		tok.RevokedAt = &now
		s.tokens[tokenID] = tok
	}
}

// AuthorizeToken mirrors PostgresStore's single-JOIN active parent+child authorization query.
func (s *integrationRuntimeStore) AuthorizeToken(_ context.Context, tokenHash string) (*store.AuthorizedExecutionToken, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	id, ok := s.byHash[tokenHash]
	// Unknown hashes fail closed with ErrExecutionTokenNotFound.
	if !ok {
		return nil, store.ErrExecutionTokenNotFound
	}
	tok := s.tokens[id]
	now := time.Now().UTC()
	// Reject revoked or expired tokens.
	if tok.RevokedAt != nil || (tok.ExpiresAt != nil && !tok.ExpiresAt.After(now)) {
		return nil, store.ErrExecutionTokenNotFound
	}
	authz := &store.AuthorizedExecutionToken{
		Token:    tok,
		Bindings: append([]store.ExecutionTokenBinding(nil), s.bindings[id]...),
	}
	// Enforce active parent lineage on depth-1 substitute tokens.
	if tok.ParentTokenID != nil {
		parent, exists := s.tokens[*tok.ParentTokenID]
		// Reject child tokens whenever their parent is absent, revoked, or expired.
		if !exists || parent.RevokedAt != nil || (parent.ExpiresAt != nil && !parent.ExpiresAt.After(now)) {
			return nil, store.ErrExecutionTokenNotFound
		}
		authz.ParentExpiresAt = parent.ExpiresAt
		authz.ParentRateLimitRPM = parent.RateLimitRPM
		authz.ParentConcurrencyLimit = parent.ConcurrencyLimit
	}
	return authz, nil
}

// ListWorkspaceServices returns configured workspace services.
func (s *integrationRuntimeStore) ListWorkspaceServices(_ context.Context, _ []string) ([]store.WorkspaceService, error) {
	return append([]store.WorkspaceService(nil), s.services...), nil
}

// ListWorkspaceServiceVersionsForServices returns enabled versions grouped by service ID.
func (s *integrationRuntimeStore) ListWorkspaceServiceVersionsForServices(_ context.Context, ids []uuid.UUID) (map[uuid.UUID][]store.WorkspaceServiceVersion, error) {
	out := make(map[uuid.UUID][]store.WorkspaceServiceVersion, len(ids))
	for _, id := range ids {
		out[id] = append([]store.WorkspaceServiceVersion(nil), s.versions[id]...)
	}
	return out, nil
}

// UpsertServiceContractSnapshot satisfies ServiceContractSnapshotStore for tests.
func (s *integrationRuntimeStore) UpsertServiceContractSnapshot(_ context.Context, snap store.ServiceContractSnapshot) (*store.ServiceContractSnapshot, error) {
	return &snap, nil
}

// GetServiceContractMetadata returns service metadata by service version ID.
func (s *integrationRuntimeStore) GetServiceContractMetadata(_ context.Context, _, versionID uuid.UUID) (*fusedobject.ServiceMetadata, error) {
	meta, ok := s.metadata[versionID]
	// Mirror PostgresStore not-found sentinel when a service version lacks metadata.
	if !ok {
		return nil, store.ErrServiceContractSnapshotNotFound
	}
	return meta, nil
}

// GetServiceContractEndpointByName returns one exact operation endpoint by name and counts lookups for Finding #12.
func (s *integrationRuntimeStore) GetServiceContractEndpointByName(_ context.Context, _, versionID uuid.UUID, name string) (*fusedobject.Endpoint, error) {
	s.endpointLookups.Add(1)
	for i := range s.endpoints[versionID] {
		// Return a copy of the exact matching contract endpoint.
		if s.endpoints[versionID][i].Name == name {
			ep := s.endpoints[versionID][i]
			return &ep, nil
		}
	}
	return nil, store.ErrServiceContractEndpointNotFound
}

// ListServiceContractEndpointsByNames returns endpoints matching names.
func (s *integrationRuntimeStore) ListServiceContractEndpointsByNames(_ context.Context, _, versionID uuid.UUID, names []string) ([]fusedobject.Endpoint, error) {
	return nil, nil
}

// ListServiceContractEndpointsForSelections satisfies ServiceContractSnapshotStore for tests.
func (s *integrationRuntimeStore) ListServiceContractEndpointsForSelections(_ context.Context, _ []store.ServiceContractEndpointSelection, _ []string) ([]store.ServiceContractEndpointMatch, error) {
	return nil, nil
}

// ListServiceContractEndpointsByIDs satisfies ServiceContractSnapshotStore for tests.
func (s *integrationRuntimeStore) ListServiceContractEndpointsByIDs(_ context.Context, _, _ uuid.UUID, _ []uuid.UUID) ([]fusedobject.Endpoint, error) {
	return nil, nil
}

// ListServiceContractOperations lists all operations on one service version.
func (s *integrationRuntimeStore) ListServiceContractOperations(_ context.Context, _, versionID uuid.UUID) ([]fusedobject.Endpoint, error) {
	eps, ok := s.endpoints[versionID]
	// Mirror PostgresStore not-found sentinel when no endpoints exist for versionID.
	if !ok {
		return nil, store.ErrServiceContractSnapshotNotFound
	}
	return append([]fusedobject.Endpoint(nil), eps...), nil
}

// ListServiceContractWebhooksForSelections returns contract webhooks for requested selections.
func (s *integrationRuntimeStore) ListServiceContractWebhooksForSelections(_ context.Context, selections []store.ServiceContractWebhookSelection) ([]store.ServiceContractWebhookMatch, error) {
	var out []store.ServiceContractWebhookMatch
	for _, sel := range selections {
		for _, wh := range s.webhooks[sel.ServiceVersionID] {
			out = append(out, store.ServiceContractWebhookMatch{SelectionIndex: sel.SelectionIndex, Webhook: wh})
		}
	}
	return out, nil
}

// ListCapabilityApps returns deployed capability App snapshots.
func (s *integrationRuntimeStore) ListCapabilityApps(_ context.Context) ([]sandbox.CapabilityAppSnapshot, error) {
	return append([]sandbox.CapabilityAppSnapshot(nil), s.apps...), nil
}

// GetFirstCompleteSecretSet returns encrypted bucket secrets strictly from bucketID.
func (s *integrationRuntimeStore) GetFirstCompleteSecretSet(_ context.Context, bucketID, _ uuid.UUID, alternatives []store.SecretKeyAlternative) ([]store.WorkspaceSecret, error) {
	bucketSecrets := s.secrets[bucketID]
	for _, alt := range alternatives {
		var matched []store.WorkspaceSecret
		complete := true
		for _, reqKey := range alt.Required {
			sec, ok := bucketSecrets[reqKey]
			// Reject this alternative if any required secret key is absent in bucketID.
			if !ok {
				complete = false
				break
			}
			matched = append(matched, sec)
		}
		// Return the first complete secret alternative in declared priority order.
		if complete {
			return matched, nil
		}
	}
	return nil, nil
}

// stubCapabilityAppRunner implements sandbox.CapabilityEntryExecutor for integration tests.
type stubCapabilityAppRunner struct {
	mu      sync.Mutex
	calls   int
	handler func(ctx context.Context, req sandbox.CapabilityEntryRequest) (sandbox.CapabilityEntryResult, error)
}

// ExecuteCapabilityEntry tracks invocations and runs the configured capability handler.
func (r *stubCapabilityAppRunner) ExecuteCapabilityEntry(ctx context.Context, req sandbox.CapabilityEntryRequest) (sandbox.CapabilityEntryResult, error) {
	r.mu.Lock()
	r.calls++
	fn := r.handler
	r.mu.Unlock()
	// Delegate to a custom test handler when supplied.
	if fn != nil {
		return fn(ctx, req)
	}
	return sandbox.CapabilityEntryResult{
		Output:     json.RawMessage(`{"invoiceId":"inv_123","refundId":"rf_900","status":"refunded"}`),
		StatusCode: http.StatusOK,
		BucketID:   req.Identity.DefaultBucketID,
	}, nil
}

// integrationHarness wires the complete Milestone 2 single runtime (/v1/execute, /v1/catalog, /v1/executions/*, /mcp)
// behind one chi.Router with real validator, shared quota limiter, real native Go Dispatcher, and invalidation fanout.
type integrationHarness struct {
	router      chi.Router
	store       *integrationRuntimeStore
	validator   *auth.CachedExecutionTokenValidator
	mcpHandler  *sandbox.TokenMCPHandler
	invalidator *apptokeninvalidation.FanoutInvalidator
	capRunner   *stubCapabilityAppRunner
	bucketID    uuid.UUID
	serviceID   uuid.UUID
	invoiceHits *atomic.Int32
	refundHits  *atomic.Int32
	closeFn     func()
}

// newIntegrationHarness builds a live Milestone 2 runtime test stack with acme-billing + billing-ops.
func newIntegrationHarness(t *testing.T, capHandler func(context.Context, sandbox.CapabilityEntryRequest) (sandbox.CapabilityEntryResult, error)) *integrationHarness {
	t.Helper()
	masterKey := []byte("01234567890123456789012345678901")
	bucketID := uuid.New()
	svcID := uuid.New()
	svcVerID := uuid.New()
	appFamID := uuid.New()
	appID := uuid.New()

	var invoiceHits atomic.Int32
	var refundHits atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Require the exact decrypted bucket API key on every native call.
		if r.Header.Get("X-Acme-Key") != "acme-secret-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/invoices/") {
			invoiceHits.Add(1)
			invID := strings.TrimPrefix(r.URL.Path, "/invoices/")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"` + invID + `","amountCents":4200,"status":"paid"}`))
			return
		}
		if r.URL.Path == "/refunds" {
			refundHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"refundId":"rf_direct","status":"refunded"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))

	wrappedDEK, dek, err := store.WrapDEK(masterKey)
	if err != nil {
		t.Fatalf("WrapDEK: %v", err)
	}
	encVal, err := store.EncryptWithDEK(dek, "acme-secret-key")
	if err != nil {
		t.Fatalf("EncryptWithDEK: %v", err)
	}

	manifest := json.RawMessage(`{
		"schemaVersion": 1,
		"entries": [
			{
				"name": "refundInvoice",
				"description": "Verify an invoice and issue a guarded refund.",
				"idempotency": "required",
				"inputSchema": {
					"type": "object",
					"properties": { "invoiceId": { "type": "string" }, "reason": { "type": "string" } },
					"required": ["invoiceId", "reason"]
				},
				"outputSchema": {
					"type": "object",
					"properties": { "invoiceId": { "type": "string" }, "refundId": { "type": "string" }, "status": { "type": "string" } }
				},
				"operations": ["acme-billing:getInvoice", "acme-billing:createRefund"]
			}
		]
	}`)

	st := &integrationRuntimeStore{
		tokens:    map[uuid.UUID]store.ExecutionToken{},
		byHash:    map[string]uuid.UUID{},
		bindings:  map[uuid.UUID][]store.ExecutionTokenBinding{},
		masterKey: masterKey,
		services:  []store.WorkspaceService{{ServiceID: svcID, ServiceSlug: "acme-billing"}},
		versions: map[uuid.UUID][]store.WorkspaceServiceVersion{
			svcID: {{ID: uuid.New(), ServiceID: svcID, Version: "1.0.0", ServiceVersionID: svcVerID, Status: "active"}},
		},
		metadata: map[uuid.UUID]*fusedobject.ServiceMetadata{
			svcVerID: {
				ID:               svcID,
				ServiceVersionID: svcVerID,
				Name:             "Acme Billing",
				BaseURL:          provider.URL,
				AuthConfigs: fusedobject.AuthConfigs{{
					Name:     "acme_key",
					Type:     "api_key",
					Location: "header",
					KeyName:  "X-Acme-Key",
				}},
			},
		},
		endpoints: map[uuid.UUID][]fusedobject.Endpoint{
			svcVerID: {
				{
					ID:          uuid.New(),
					Name:        "getInvoice",
					Description: "Fetch invoice by ID.",
					Method:      "GET",
					Path:        "/invoices/{invoiceId}",
					Parameters:  fusedobject.Parameters{{Name: "invoiceId", In: "path", Required: true, Type: "string"}},
					Responses:   fusedobject.Responses{"200": {Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}}}},
					SecurityRequirements: authrouting.Requirements{{
						Schemes: []authrouting.Requirement{{Scheme: "acme_key"}},
					}},
				},
				{
					ID:          uuid.New(),
					Name:        "createRefund",
					Description: "Private write refund endpoint.",
					Method:      "POST",
					Path:        "/refunds",
					Responses:   fusedobject.Responses{"200": {Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}}}},
					SecurityRequirements: authrouting.Requirements{{
						Schemes: []authrouting.Requirement{{Scheme: "acme_key"}},
					}},
				},
			},
		},
		webhooks: map[uuid.UUID][]fusedobject.Webhook{
			svcVerID: {{ID: uuid.New(), Name: "invoice.paid", Description: "Invoice paid event"}},
		},
		secrets: map[uuid.UUID]map[string]store.WorkspaceSecret{
			bucketID: {
				"acme_key": {
					ID:             uuid.New(),
					BucketID:       bucketID,
					ServiceID:      svcID,
					KeyName:        "acme_key",
					EncryptedValue: encVal,
					EncryptedDEK:   wrappedDEK,
				},
			},
		},
		apps: []sandbox.CapabilityAppSnapshot{{
			AppFamilyID: appFamID,
			Slug:        "billing-ops",
			Versions: []sandbox.CapabilityAppVersionSnapshot{{
				AppID:   appID,
				Version: "1.0.0",
				Status:  store.AppStatusActive,
				Bundle:  &store.UnifiedAppBundle{AppID: appID, Manifest: manifest},
			}},
		}},
	}

	validator := auth.NewExecutionTokenValidator(st)
	quota := auth.NewTokenQuotaLimiter()
	catalog := sandbox.NewFlatCatalogResolver(st, uuid.Nil)
	physical := sandbox.NewTokenPhysicalExecutor(st, masterKey, engine.NewDispatcher(), nil)
	capRunner := &stubCapabilityAppRunner{handler: capHandler}
	runtimeExec := sandbox.NewTokenRuntimeExecutor(catalog, physical, capRunner, quota)
	mcpHandler := sandbox.NewTokenMCPHandler(validator, runtimeExec)
	invalidator := apptokeninvalidation.NewFanoutInvalidator(validator, mcpHandler)

	router := chi.NewRouter()
	MountTokenRuntimeRoutes(router, TokenRuntimeHandlerDeps{
		Validator: validator,
		Executor:  runtimeExec,
	})
	sandbox.MountTokenMCPRoutes(router, mcpHandler)

	return &integrationHarness{
		router:      router,
		store:       st,
		validator:   validator,
		mcpHandler:  mcpHandler,
		invalidator: invalidator,
		capRunner:   capRunner,
		bucketID:    bucketID,
		serviceID:   svcID,
		invoiceHits: &invoiceHits,
		refundHits:  &refundHits,
		closeFn: func() {
			mcpHandler.Close()
			provider.Close()
		},
	}
}

// doJSON executes one HTTP JSON request against the test router with optional Bearer token and custom headers.
func doJSON(t *testing.T, router http.Handler, method, path, bearer string, headers map[string]string, body any) *httptest.ResponseRecorder {
	t.Helper()
	// doJSON helper serializes optional body and attaches optional Bearer auth + headers.
	var reader *bytes.Reader
	// Marshal request JSON only when a body object is supplied.
	if body != nil {
		raw, err := json.Marshal(body)
		// Abort test immediately if test payload cannot be encoded.
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	} else {
		// Use an empty reader for bodyless GET or empty POST requests.
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, "http://engine.local"+path, reader)
	// Set Content-Type only when transmitting a JSON request body.
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// Attach strict Bearer token when requested by the test case.
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// TestMilestone2SingleRuntimeAndMCPParityIntegration verifies all four Milestone 2 exit-gate guarantees end-to-end:
//  1. One token spanning acme-billing:getInvoice + billing-ops:refundInvoice runs identically on POST /v1/execute and POST /mcp.
//  2. Private internal acme-billing:createRefund is absent from GET /v1/catalog & MCP search_docs and denied (403) on BOTH transports.
//  3. Shared parent+child quota enforcement holds across POST /v1/execute and POST /mcp.
//  4. Parent revocation immediately evicts cached child token and terminates active child MCP sessions.
func TestMilestone2SingleRuntimeAndMCPParityIntegration(t *testing.T) {
	h := newIntegrationHarness(t, nil)
	defer h.closeFn()

	parentID := uuid.New()
	principalID := uuid.New()
	parentRPM := 2
	h.store.addToken("fused-tok-root", store.ExecutionToken{
		ID:                parentID,
		Name:              "billing-root",
		PrincipalID:       principalID,
		DefaultBucketID:   &h.bucketID,
		AllowedOperations: []string{"acme-billing:getInvoice", "billing-ops:refundInvoice"},
		AllowedEvents:     []string{"acme-billing:invoice.paid"},
		AllowedTransports: []string{"runtime", "mcp"},
		CanDelegate:       true,
		RateLimitRPM:      &parentRPM,
	})

	// 1a. GET /v1/catalog exposes ONLY acme-billing:getInvoice + billing-ops:refundInvoice (NEVER acme-billing:createRefund).
	catRec := doJSON(t, h.router, http.MethodGet, "/v1/catalog", "fused-tok-root", nil, nil)
	if catRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/catalog status = %d, body=%s", catRec.Code, catRec.Body.String())
	}
	var catalog sandbox.CatalogResponse
	if err := json.Unmarshal(catRec.Body.Bytes(), &catalog); err != nil {
		t.Fatalf("decode catalog: %v", err)
	}
	if len(catalog.Operations) != 2 || catalog.Operations[0].Operation != "acme-billing:getInvoice" || catalog.Operations[1].Operation != "billing-ops:refundInvoice" {
		t.Fatalf("unexpected catalog operations: %+v", catalog.Operations)
	}
	if strings.Contains(catRec.Body.String(), "createRefund") {
		t.Fatalf("GET /v1/catalog leaked private acme-billing:createRefund: %s", catRec.Body.String())
	}
	if len(catalog.Events) != 1 || catalog.Events[0].Event != "acme-billing:invoice.paid" {
		t.Fatalf("unexpected catalog events: %+v", catalog.Events)
	}

	// 1b. Mint two depth-1 substitute tokens under parent (shared parent RPM = 2) and test parity + shared quota!
	// First use an unlimited root token for full parity checks across /v1/execute and /mcp.
	parityTokenID := uuid.New()
	h.store.addToken("fused-tok-parity", store.ExecutionToken{
		ID:                parityTokenID,
		Name:              "parity-token",
		PrincipalID:       uuid.New(),
		DefaultBucketID:   &h.bucketID,
		AllowedOperations: []string{"acme-billing:getInvoice", "billing-ops:refundInvoice"},
		AllowedTransports: []string{"runtime", "mcp"},
	})

	// Execute acme-billing:getInvoice on POST /v1/execute.
	httpNative := doJSON(t, h.router, http.MethodPost, "/v1/execute", "fused-tok-parity", nil, map[string]any{
		"operation": "acme-billing:getInvoice",
		"input":     map[string]any{"invoiceId": "inv_123"},
	})
	if httpNative.Code != http.StatusOK {
		t.Fatalf("POST /v1/execute native = %d, body=%s", httpNative.Code, httpNative.Body.String())
	}
	var nativeReceipt RuntimeExecutionReceipt
	if err := json.Unmarshal(httpNative.Body.Bytes(), &nativeReceipt); err != nil {
		t.Fatalf("decode native receipt: %v", err)
	}
	if nativeReceipt.Status != runtimeStatusCompleted || nativeReceipt.Operation != "acme-billing:getInvoice" || nativeReceipt.Kind != "service" || !strings.Contains(string(nativeReceipt.Output), `"inv_123"`) {
		t.Fatalf("unexpected native receipt: %+v", nativeReceipt)
	}

	// Execute billing-ops:refundInvoice on POST /v1/execute (requires Idempotency-Key).
	httpCap := doJSON(t, h.router, http.MethodPost, "/v1/execute", "fused-tok-parity", map[string]string{"Idempotency-Key": "idem-refund-1"}, map[string]any{
		"operation": "billing-ops:refundInvoice",
		"input":     map[string]any{"invoiceId": "inv_123", "reason": "duplicate"},
	})
	if httpCap.Code != http.StatusOK {
		t.Fatalf("POST /v1/execute capability = %d, body=%s", httpCap.Code, httpCap.Body.String())
	}
	var capReceipt RuntimeExecutionReceipt
	if err := json.Unmarshal(httpCap.Body.Bytes(), &capReceipt); err != nil {
		t.Fatalf("decode capability receipt: %v", err)
	}
	if capReceipt.Status != runtimeStatusCompleted || capReceipt.Kind != "app" || !strings.Contains(string(capReceipt.Output), `"rf_900"`) {
		t.Fatalf("unexpected capability receipt: %+v", capReceipt)
	}

	// Execute the EXACT SAME operations on POST /mcp using the EXACT SAME token!
	mcpSearch := doJSON(t, h.router, http.MethodPost, "/mcp", "fused-tok-parity", nil, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "search_docs", "arguments": map[string]any{}},
	})
	if mcpSearch.Code != http.StatusOK || !strings.Contains(mcpSearch.Body.String(), "acme-billing:getInvoice") || !strings.Contains(mcpSearch.Body.String(), "billing-ops:refundInvoice") {
		t.Fatalf("MCP search_docs = %d / %s", mcpSearch.Code, mcpSearch.Body.String())
	}
	if strings.Contains(mcpSearch.Body.String(), "createRefund") {
		t.Fatalf("MCP search_docs leaked private createRefund: %s", mcpSearch.Body.String())
	}

	mcpNative := doJSON(t, h.router, http.MethodPost, "/mcp", "fused-tok-parity", nil, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{
			"name":      "execute",
			"arguments": map[string]any{"operation": "acme-billing:getInvoice", "input": map[string]any{"invoiceId": "inv_123"}},
		},
	})
	if mcpNative.Code != http.StatusOK || !strings.Contains(mcpNative.Body.String(), `"inv_123"`) {
		t.Fatalf("MCP native execute = %d / %s", mcpNative.Code, mcpNative.Body.String())
	}

	mcpCap := doJSON(t, h.router, http.MethodPost, "/mcp", "fused-tok-parity", nil, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{
			"name":      "execute",
			"arguments": map[string]any{"operation": "billing-ops:refundInvoice", "input": map[string]any{"invoiceId": "inv_123", "reason": "duplicate"}},
		},
	})
	if mcpCap.Code != http.StatusOK || !strings.Contains(mcpCap.Body.String(), `"rf_900"`) {
		t.Fatalf("MCP capability execute = %d / %s", mcpCap.Code, mcpCap.Body.String())
	}

	// 2. Direct calls to private internal acme-billing:createRefund are denied (403) on BOTH /v1/execute and /mcp!
	httpDenied := doJSON(t, h.router, http.MethodPost, "/v1/execute", "fused-tok-parity", nil, map[string]any{
		"operation": "acme-billing:createRefund",
		"input":     map[string]any{"invoiceId": "inv_123"},
	})
	if httpDenied.Code != http.StatusForbidden || !strings.Contains(httpDenied.Body.String(), "token_operation_forbidden") {
		t.Fatalf("POST /v1/execute private op = %d / %s, want 403 token_operation_forbidden", httpDenied.Code, httpDenied.Body.String())
	}
	mcpDenied := doJSON(t, h.router, http.MethodPost, "/mcp", "fused-tok-parity", nil, map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "tools/call",
		"params": map[string]any{
			"name":      "execute",
			"arguments": map[string]any{"operation": "acme-billing:createRefund", "input": map[string]any{"invoiceId": "inv_123"}},
		},
	})
	if mcpDenied.Code != http.StatusForbidden || !strings.Contains(mcpDenied.Body.String(), "token_operation_forbidden") {
		t.Fatalf("POST /mcp private op = %d / %s, want 403 token_operation_forbidden", mcpDenied.Code, mcpDenied.Body.String())
	}
	if h.refundHits.Load() != 0 {
		t.Fatalf("private /refunds upstream hit count = %d, want 0", h.refundHits.Load())
	}

	// 3. Shared parent+child quota enforcement across BOTH /v1/execute and /mcp (parent RPM = 2).
	subAID := uuid.New()
	subBID := uuid.New()
	h.store.addToken("fused-sub-a", store.ExecutionToken{
		ID:                subAID,
		ParentTokenID:     &parentID,
		PrincipalID:       principalID,
		DefaultBucketID:   &h.bucketID,
		AllowedOperations: []string{"acme-billing:getInvoice"},
		AllowedTransports: []string{"runtime"},
	})
	h.store.addToken("fused-sub-b", store.ExecutionToken{
		ID:                subBID,
		ParentTokenID:     &parentID,
		PrincipalID:       principalID,
		DefaultBucketID:   &h.bucketID,
		AllowedOperations: []string{"acme-billing:getInvoice"},
		AllowedTransports: []string{"mcp"},
	})

	// Substitute A consumes parent slot #1 via POST /v1/execute.
	if rec := doJSON(t, h.router, http.MethodPost, "/v1/execute", "fused-sub-a", nil, map[string]any{
		"operation": "acme-billing:getInvoice", "input": map[string]any{"invoiceId": "inv_1"},
	}); rec.Code != http.StatusOK {
		t.Fatalf("sub-a /v1/execute = %d / %s", rec.Code, rec.Body.String())
	}

	// Substitute B initializes an MCP session and consumes parent slot #2 via POST /mcp.
	subBInit := doJSON(t, h.router, http.MethodPost, "/mcp", "fused-sub-b", nil, map[string]any{
		"jsonrpc": "2.0", "id": 10, "method": "initialize",
	})
	if subBInit.Code != http.StatusOK {
		t.Fatalf("sub-b initialize = %d / %s", subBInit.Code, subBInit.Body.String())
	}
	subBSessionID := subBInit.Header().Get("Mcp-Session-Id")
	if rec := doJSON(t, h.router, http.MethodPost, "/mcp", "fused-sub-b", map[string]string{"Mcp-Session-Id": subBSessionID}, map[string]any{
		"jsonrpc": "2.0", "id": 11, "method": "tools/call",
		"params": map[string]any{"name": "execute", "arguments": map[string]any{"operation": "acme-billing:getInvoice", "input": map[string]any{"invoiceId": "inv_2"}}},
	}); rec.Code != http.StatusOK {
		t.Fatalf("sub-b /mcp execute = %d / %s", rec.Code, rec.Body.String())
	}

	// 3rd call (on /v1/execute OR /mcp) exceeds parent's shared RPM = 2 and fails with 429 rate_limit_exceeded!
	quotaRecHTTP := doJSON(t, h.router, http.MethodPost, "/v1/execute", "fused-sub-a", nil, map[string]any{
		"operation": "acme-billing:getInvoice", "input": map[string]any{"invoiceId": "inv_3"},
	})
	if quotaRecHTTP.Code != http.StatusTooManyRequests || !strings.Contains(quotaRecHTTP.Body.String(), "rate_limit_exceeded") {
		t.Fatalf("sub-a 3rd call = %d / %s, want 429 rate_limit_exceeded", quotaRecHTTP.Code, quotaRecHTTP.Body.String())
	}
	quotaRecMCP := doJSON(t, h.router, http.MethodPost, "/mcp", "fused-sub-b", map[string]string{"Mcp-Session-Id": subBSessionID}, map[string]any{
		"jsonrpc": "2.0", "id": 12, "method": "tools/call",
		"params": map[string]any{"name": "execute", "arguments": map[string]any{"operation": "acme-billing:getInvoice", "input": map[string]any{"invoiceId": "inv_3"}}},
	})
	if quotaRecMCP.Code != http.StatusTooManyRequests || !strings.Contains(quotaRecMCP.Body.String(), "rate_limit_exceeded") {
		t.Fatalf("sub-b 3rd call = %d / %s, want 429 rate_limit_exceeded", quotaRecMCP.Code, quotaRecMCP.Body.String())
	}

	// 4. Parent revocation via FanoutInvalidator(validator, mcpHandler) immediately evicts cached child tokens AND terminates child MCP sessions!
	if !h.mcpHandler.HasSession(subBSessionID) {
		t.Fatal("expected sub-b MCP session active prior to parent revocation")
	}
	h.store.revokeToken(parentID)
	evicted := h.invalidator.InvalidateToken(parentID)
	if evicted < 2 {
		t.Fatalf("FanoutInvalidator.InvalidateToken(parentID) = %d, want >= 2 (cached child + MCP session)", evicted)
	}
	if h.mcpHandler.HasSession(subBSessionID) {
		t.Fatal("child MCP session survived parent revocation")
	}
	// Follow-up calls with cached child tokens immediately return 401 on BOTH /v1/execute and /mcp!
	revokedHTTP := doJSON(t, h.router, http.MethodPost, "/v1/execute", "fused-sub-a", nil, map[string]any{
		"operation": "acme-billing:getInvoice", "input": map[string]any{"invoiceId": "inv_4"},
	})
	if revokedHTTP.Code != http.StatusUnauthorized {
		t.Fatalf("revoked child /v1/execute = %d, want 401", revokedHTTP.Code)
	}
	revokedMCP := doJSON(t, h.router, http.MethodPost, "/mcp", "fused-sub-b", map[string]string{"Mcp-Session-Id": subBSessionID}, map[string]any{
		"jsonrpc": "2.0", "id": 13, "method": "ping",
	})
	if revokedMCP.Code != http.StatusUnauthorized {
		t.Fatalf("revoked child /mcp = %d, want 401", revokedMCP.Code)
	}
}

// TestRuntimeExecuteIdempotencyAsyncRerunAndPrincipalOwnership verifies Idempotency-Key deduplication & conflict detection,
// Prefer: respond-async lifecycle, rerun attempt numbering, transport enforcement, and strict principal_id ownership.
func TestRuntimeExecuteIdempotencyAsyncRerunAndPrincipalOwnership(t *testing.T) {
	asyncGate := make(chan struct{})
	var asyncStarted atomic.Bool
	h := newIntegrationHarness(t, func(ctx context.Context, req sandbox.CapabilityEntryRequest) (sandbox.CapabilityEntryResult, error) {
		if req.Input["slow"] == true {
			asyncStarted.Store(true)
			<-asyncGate
		}
		return sandbox.CapabilityEntryResult{
			Output:     json.RawMessage(`{"refundId":"rf_idem","status":"refunded"}`),
			StatusCode: http.StatusOK,
			BucketID:   req.Identity.DefaultBucketID,
		}, nil
	})
	defer h.closeFn()

	principalA := uuid.New()
	principalB := uuid.New()
	h.store.addToken("tok-a", store.ExecutionToken{
		ID:                uuid.New(),
		PrincipalID:       principalA,
		DefaultBucketID:   &h.bucketID,
		AllowedOperations: []string{"acme-billing:getInvoice", "billing-ops:refundInvoice"},
		AllowedTransports: []string{"runtime"},
	})
	h.store.addToken("tok-a-narrow", store.ExecutionToken{
		ID:                uuid.New(),
		PrincipalID:       principalA, // Same principal, narrowed ONLY to getInvoice!
		DefaultBucketID:   &h.bucketID,
		AllowedOperations: []string{"acme-billing:getInvoice"},
		AllowedTransports: []string{"runtime"},
	})
	h.store.addToken("tok-b", store.ExecutionToken{
		ID:                uuid.New(),
		PrincipalID:       principalB,
		DefaultBucketID:   &h.bucketID,
		AllowedOperations: []string{"acme-billing:getInvoice", "billing-ops:refundInvoice"},
		AllowedTransports: []string{"runtime"},
	})
	h.store.addToken("tok-mcp-only", store.ExecutionToken{
		ID:                uuid.New(),
		PrincipalID:       principalA,
		DefaultBucketID:   &h.bucketID,
		AllowedOperations: []string{"acme-billing:getInvoice"},
		AllowedTransports: []string{"mcp"},
	})

	// 1. Auth boundary & transport checks: X-API-Key alone returns 401; mcp-only token returns 403 token_transport_forbidden.
	noBearer := doJSON(t, h.router, http.MethodPost, "/v1/execute", "", map[string]string{"X-API-Key": "fsk_control"}, map[string]any{
		"operation": "acme-billing:getInvoice",
	})
	if noBearer.Code != http.StatusUnauthorized {
		t.Fatalf("X-API-Key on /v1/execute = %d, want 401", noBearer.Code)
	}
	mcpOnly := doJSON(t, h.router, http.MethodPost, "/v1/execute", "tok-mcp-only", nil, map[string]any{
		"operation": "acme-billing:getInvoice",
	})
	if mcpOnly.Code != http.StatusForbidden || !strings.Contains(mcpOnly.Body.String(), "token_transport_forbidden") {
		t.Fatalf("mcp-only token on /v1/execute = %d / %s, want 403 token_transport_forbidden", mcpOnly.Code, mcpOnly.Body.String())
	}

	// 2. idempotency="required" rejects missing Idempotency-Key with 400.
	missingIdem := doJSON(t, h.router, http.MethodPost, "/v1/execute", "tok-a", nil, map[string]any{
		"operation": "billing-ops:refundInvoice",
		"input":     map[string]any{"invoiceId": "inv_1", "reason": "dup"},
	})
	if missingIdem.Code != http.StatusBadRequest || !strings.Contains(missingIdem.Body.String(), "idempotency_key_required") {
		t.Fatalf("missing Idempotency-Key = %d / %s, want 400 idempotency_key_required", missingIdem.Code, missingIdem.Body.String())
	}

	// 3. Idempotency-Key deduplicates identical retries without re-invoking upstream, and rejects conflicting payload with 409.
	first := doJSON(t, h.router, http.MethodPost, "/v1/execute", "tok-a", map[string]string{"Idempotency-Key": "key-1"}, map[string]any{
		"operation": "acme-billing:getInvoice",
		"input":     map[string]any{"invoiceId": "inv_10"},
	})
	if first.Code != http.StatusOK || h.invoiceHits.Load() != 1 {
		t.Fatalf("first execute = %d, hits=%d", first.Code, h.invoiceHits.Load())
	}
	var firstReceipt RuntimeExecutionReceipt
	_ = json.Unmarshal(first.Body.Bytes(), &firstReceipt)

	replay := doJSON(t, h.router, http.MethodPost, "/v1/execute", "tok-a", map[string]string{"Idempotency-Key": "key-1"}, map[string]any{
		"operation": "acme-billing:getInvoice",
		"input":     map[string]any{"invoiceId": "inv_10"},
	})
	if replay.Code != http.StatusOK || h.invoiceHits.Load() != 1 {
		t.Fatalf("replay execute = %d, hits=%d (want 1)", replay.Code, h.invoiceHits.Load())
	}
	var replayReceipt RuntimeExecutionReceipt
	_ = json.Unmarshal(replay.Body.Bytes(), &replayReceipt)
	if replayReceipt.ExecutionID != firstReceipt.ExecutionID || !replayReceipt.Replayed {
		t.Fatalf("replay receipt = %+v, want same ID %s with Replayed=true", replayReceipt, firstReceipt.ExecutionID)
	}

	conflict := doJSON(t, h.router, http.MethodPost, "/v1/execute", "tok-a", map[string]string{"Idempotency-Key": "key-1"}, map[string]any{
		"operation": "acme-billing:getInvoice",
		"input":     map[string]any{"invoiceId": "inv_DIFFERENT"},
	})
	if conflict.Code != http.StatusConflict || !strings.Contains(conflict.Body.String(), "idempotency_key_conflict") {
		t.Fatalf("conflict execute = %d / %s, want 409 idempotency_key_conflict", conflict.Code, conflict.Body.String())
	}

	// 4. Principal ownership + X-Execution-Read-Handle enforcement: Principal B cannot GET or rerun Principal A's execution (404); Principal A CAN with read_handle!
	if len(firstReceipt.ReadHandle) != runtimeReadHandleHexLen {
		t.Fatalf("creation receipt missing 64-hex read_handle: %q", firstReceipt.ReadHandle)
	}
	// Replay receipt must not re-expose plaintext read_handle.
	if replayReceipt.ReadHandle != "" {
		t.Fatalf("replay receipt unexpectedly re-exposed read_handle: %q", replayReceipt.ReadHandle)
	}
	ownerHandleHdr := map[string]string{"X-Execution-Read-Handle": firstReceipt.ReadHandle}
	getB := doJSON(t, h.router, http.MethodGet, "/v1/executions/"+firstReceipt.ExecutionID.String(), "tok-b", ownerHandleHdr, nil)
	if getB.Code != http.StatusNotFound {
		t.Fatalf("cross-principal GET /v1/executions/{id} = %d, want 404", getB.Code)
	}
	rerunB := doJSON(t, h.router, http.MethodPost, "/v1/executions/"+firstReceipt.ExecutionID.String()+"/rerun", "tok-b", ownerHandleHdr, map[string]any{})
	if rerunB.Code != http.StatusNotFound {
		t.Fatalf("cross-principal POST /v1/executions/{id}/rerun = %d, want 404", rerunB.Code)
	}

	getA := doJSON(t, h.router, http.MethodGet, "/v1/executions/"+firstReceipt.ExecutionID.String(), "tok-a", ownerHandleHdr, nil)
	if getA.Code != http.StatusOK {
		t.Fatalf("owner GET /v1/executions/{id} = %d / %s", getA.Code, getA.Body.String())
	}
	var gotAReceipt RuntimeExecutionReceipt
	_ = json.Unmarshal(getA.Body.Bytes(), &gotAReceipt)
	// GET receipt must never re-expose plaintext read_handle.
	if gotAReceipt.ReadHandle != "" {
		t.Fatalf("GET receipt unexpectedly exposed read_handle: %q", gotAReceipt.ReadHandle)
	}
	rerunA := doJSON(t, h.router, http.MethodPost, "/v1/executions/"+firstReceipt.ExecutionID.String()+"/rerun", "tok-a", ownerHandleHdr, map[string]any{})
	if rerunA.Code != http.StatusOK || h.invoiceHits.Load() != 2 {
		t.Fatalf("owner rerun = %d, hits=%d, body=%s", rerunA.Code, h.invoiceHits.Load(), rerunA.Body.String())
	}
	var rerunReceipt RuntimeExecutionReceipt
	_ = json.Unmarshal(rerunA.Body.Bytes(), &rerunReceipt)
	if rerunReceipt.Attempt != 2 || rerunReceipt.ExecutionID == firstReceipt.ExecutionID || len(rerunReceipt.ReadHandle) != runtimeReadHandleHexLen || rerunReceipt.ReadHandle == firstReceipt.ReadHandle {
		t.Fatalf("unexpected rerun receipt: %+v", rerunReceipt)
	}

	// 5. Async execution (Prefer: respond-async) + narrowed substitute read denial!
	asyncRec := doJSON(t, h.router, http.MethodPost, "/v1/execute", "tok-a", map[string]string{
		"Idempotency-Key": "async-refund-1",
		"Prefer":          "respond-async",
	}, map[string]any{
		"operation": "billing-ops:refundInvoice",
		"input":     map[string]any{"invoiceId": "inv_1", "reason": "dup", "slow": true},
	})
	if asyncRec.Code != http.StatusAccepted {
		t.Fatalf("async POST /v1/execute = %d / %s, want 202", asyncRec.Code, asyncRec.Body.String())
	}
	var pendingReceipt RuntimeExecutionReceipt
	_ = json.Unmarshal(asyncRec.Body.Bytes(), &pendingReceipt)
	if pendingReceipt.Status != runtimeStatusQueued && pendingReceipt.Status != runtimeStatusRunning {
		t.Fatalf("async initial status = %q, want queued|running", pendingReceipt.Status)
	}
	if len(pendingReceipt.ReadHandle) != runtimeReadHandleHexLen {
		t.Fatalf("async receipt missing 64-hex read_handle: %q", pendingReceipt.ReadHandle)
	}
	asyncHandleHdr := map[string]string{"X-Execution-Read-Handle": pendingReceipt.ReadHandle}

	// Unblock async capability and poll until completed.
	close(asyncGate)
	deadline := time.Now().Add(2 * time.Second)
	var finalReceipt RuntimeExecutionReceipt
	for time.Now().Before(deadline) {
		poll := doJSON(t, h.router, http.MethodGet, "/v1/executions/"+pendingReceipt.ExecutionID.String(), "tok-a", asyncHandleHdr, nil)
		// Inspect polled receipt once HTTP 200 is returned.
		if poll.Code == http.StatusOK {
			_ = json.Unmarshal(poll.Body.Bytes(), &finalReceipt)
			// Stop polling as soon as the async run commits completed status.
			if finalReceipt.Status == runtimeStatusCompleted {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !asyncStarted.Load() || finalReceipt.Status != runtimeStatusCompleted {
		t.Fatalf("async receipt did not complete: %+v", finalReceipt)
	}

	// Narrowed token under same Principal A lacking billing-ops:refundInvoice cannot GET that execution even with read_handle!
	narrowGet := doJSON(t, h.router, http.MethodGet, "/v1/executions/"+pendingReceipt.ExecutionID.String(), "tok-a-narrow", asyncHandleHdr, nil)
	if narrowGet.Code != http.StatusNotFound {
		t.Fatalf("narrowed token GET out-of-scope execution = %d, want 404", narrowGet.Code)
	}
}

// TestRuntimeExecuteSiblingUserCrossBucketReadHandleAndVersionHashIsolation covers Finding #2:
//   - Sibling fixed substitute tokens (cust_42 vs cust_99, same PrincipalID & bucket) never share idempotency cache or receipts.
//   - Cross-bucket tokens (staging vs prod, same PrincipalID) never share idempotency cache or receipts.
//   - resolved.Version is included in requestHash so reusing Idempotency-Key across versions returns 409 conflict.
//   - X-Execution-Read-Handle enforces missing/wrong->404 and duplicate/malformed->400.
func TestRuntimeExecuteSiblingUserCrossBucketReadHandleAndVersionHashIsolation(t *testing.T) {
	h := newIntegrationHarness(t, func(_ context.Context, req sandbox.CapabilityEntryRequest) (sandbox.CapabilityEntryResult, error) {
		connTag := "none"
		// Distinguish each fixed substitute's pinned connection in capability output so cross-user replay would be caught immediately.
		if len(req.Identity.Bindings) > 0 {
			connTag = req.Identity.Bindings[0].AuthConnectionID.String()
		}
		return sandbox.CapabilityEntryResult{
			Output:     json.RawMessage(`{"conn":"` + connTag + `","bucket":"` + req.Identity.DefaultBucketID.String() + `"}`),
			StatusCode: http.StatusOK,
			BucketID:   req.Identity.DefaultBucketID,
		}, nil
	})
	defer h.closeFn()

	sharedPrincipal := uuid.New()
	connCust42 := uuid.New()
	connCust99 := uuid.New()
	stagingBucket := h.bucketID
	prodBucket := uuid.New()
	// Seed prodBucket with its own encrypted secret for native getInvoice calls too.
	wrappedDEK, dek, err := store.WrapDEK(h.store.masterKey)
	if err != nil {
		t.Fatalf("WrapDEK: %v", err)
	}
	encVal, err := store.EncryptWithDEK(dek, "acme-secret-key")
	if err != nil {
		t.Fatalf("EncryptWithDEK: %v", err)
	}
	h.store.secrets[prodBucket] = map[string]store.WorkspaceSecret{
		"acme_key": {ID: uuid.New(), BucketID: prodBucket, ServiceID: h.serviceID, KeyName: "acme_key", EncryptedValue: encVal, EncryptedDEK: wrappedDEK},
	}

	h.store.addToken("sub-cust-42", store.ExecutionToken{
		ID:                uuid.New(),
		PrincipalID:       sharedPrincipal,
		DefaultBucketID:   &stagingBucket,
		AllowedOperations: []string{"billing-ops:refundInvoice", "acme-billing:getInvoice"},
		AllowedTransports: []string{"runtime"},
		BindingMode:       store.ExecutionTokenBindingFixed,
	}, store.ExecutionTokenBinding{ServiceID: h.serviceID, AuthName: "acme_oauth", AuthConnectionID: connCust42})

	h.store.addToken("sub-cust-99", store.ExecutionToken{
		ID:                uuid.New(),
		PrincipalID:       sharedPrincipal,
		DefaultBucketID:   &stagingBucket,
		AllowedOperations: []string{"billing-ops:refundInvoice", "acme-billing:getInvoice"},
		AllowedTransports: []string{"runtime"},
		BindingMode:       store.ExecutionTokenBindingFixed,
	}, store.ExecutionTokenBinding{ServiceID: h.serviceID, AuthName: "acme_oauth", AuthConnectionID: connCust99})

	h.store.addToken("tok-prod-bucket", store.ExecutionToken{
		ID:                uuid.New(),
		PrincipalID:       sharedPrincipal,
		DefaultBucketID:   &prodBucket,
		AllowedOperations: []string{"billing-ops:refundInvoice", "acme-billing:getInvoice"},
		AllowedTransports: []string{"runtime"},
		BindingMode:       store.ExecutionTokenBindingFixed,
	}, store.ExecutionTokenBinding{ServiceID: h.serviceID, AuthName: "acme_oauth", AuthConnectionID: connCust42})

	// 1. Sibling substitutes cust_42 and cust_99 using the EXACT SAME Idempotency-Key execute independently and never replay each other.
	rec42 := doJSON(t, h.router, http.MethodPost, "/v1/execute", "sub-cust-42", map[string]string{"Idempotency-Key": "shared-idem-key"}, map[string]any{
		"operation": "billing-ops:refundInvoice",
		"input":     map[string]any{"invoiceId": "inv_1", "reason": "dup"},
	})
	rec99 := doJSON(t, h.router, http.MethodPost, "/v1/execute", "sub-cust-99", map[string]string{"Idempotency-Key": "shared-idem-key"}, map[string]any{
		"operation": "billing-ops:refundInvoice",
		"input":     map[string]any{"invoiceId": "inv_1", "reason": "dup"},
	})
	var r42, r99 RuntimeExecutionReceipt
	_ = json.Unmarshal(rec42.Body.Bytes(), &r42)
	_ = json.Unmarshal(rec99.Body.Bytes(), &r99)
	// Confirm distinct executions with each user's own connection output and zero cross-user replay.
	if rec42.Code != http.StatusOK || rec99.Code != http.StatusOK || r42.ExecutionID == r99.ExecutionID || r99.Replayed ||
		!strings.Contains(string(r42.Output), connCust42.String()) || !strings.Contains(string(r99.Output), connCust99.String()) {
		t.Fatalf("sibling isolation failed: r42=%+v r99=%+v", r42, r99)
	}

	// 2. Even if cust_99 holds cust_42's execution_id + read_handle, GET and rerun return uniform 404.
	stolenHandle := map[string]string{"X-Execution-Read-Handle": r42.ReadHandle}
	if rec := doJSON(t, h.router, http.MethodGet, "/v1/executions/"+r42.ExecutionID.String(), "sub-cust-99", stolenHandle, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("sibling GET with stolen handle = %d, want 404", rec.Code)
	}
	if rec := doJSON(t, h.router, http.MethodPost, "/v1/executions/"+r42.ExecutionID.String()+"/rerun", "sub-cust-99", map[string]string{"X-Execution-Read-Handle": r42.ReadHandle, "Idempotency-Key": "rerun-stolen"}, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("sibling rerun with stolen handle = %d, want 404", rec.Code)
	}

	// 3. Cross-bucket token (prodBucket vs stagingBucket, same PrincipalID & binding) cannot replay idempotency or read/rerun staging receipt.
	recProd := doJSON(t, h.router, http.MethodPost, "/v1/execute", "tok-prod-bucket", map[string]string{"Idempotency-Key": "shared-idem-key"}, map[string]any{
		"operation": "billing-ops:refundInvoice",
		"input":     map[string]any{"invoiceId": "inv_1", "reason": "dup"},
	})
	var rProd RuntimeExecutionReceipt
	_ = json.Unmarshal(recProd.Body.Bytes(), &rProd)
	// Confirm prod execution does not replay staging's cached output.
	if recProd.Code != http.StatusOK || rProd.ExecutionID == r42.ExecutionID || rProd.Replayed || !strings.Contains(string(rProd.Output), prodBucket.String()) {
		t.Fatalf("cross-bucket idempotency isolation failed: rProd=%+v", rProd)
	}
	if rec := doJSON(t, h.router, http.MethodGet, "/v1/executions/"+r42.ExecutionID.String(), "tok-prod-bucket", stolenHandle, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-bucket GET = %d, want 404", rec.Code)
	}

	// 4. Read-handle validation: missing->404, wrong 64-hex->404, malformed->400, duplicate->400.
	if rec := doJSON(t, h.router, http.MethodGet, "/v1/executions/"+r42.ExecutionID.String(), "sub-cust-42", nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("missing read handle = %d, want 404", rec.Code)
	}
	if rec := doJSON(t, h.router, http.MethodGet, "/v1/executions/"+r42.ExecutionID.String(), "sub-cust-42", map[string]string{"X-Execution-Read-Handle": strings.Repeat("0", 64)}, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("mismatched read handle = %d, want 404", rec.Code)
	}
	if rec := doJSON(t, h.router, http.MethodGet, "/v1/executions/"+r42.ExecutionID.String(), "sub-cust-42", map[string]string{"X-Execution-Read-Handle": "NOT-VALID-HEX"}, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed read handle = %d, want 400", rec.Code)
	}
	dupReq := httptest.NewRequest(http.MethodGet, "http://engine.local/v1/executions/"+r42.ExecutionID.String(), nil)
	dupReq.Header.Set("Authorization", "Bearer sub-cust-42")
	dupReq.Header.Add("X-Execution-Read-Handle", r42.ReadHandle)
	dupReq.Header.Add("X-Execution-Read-Handle", strings.Repeat("a", 64))
	dupRec := httptest.NewRecorder()
	h.router.ServeHTTP(dupRec, dupReq)
	// Confirm duplicate X-Execution-Read-Handle headers fail closed with 400.
	if dupRec.Code != http.StatusBadRequest {
		t.Fatalf("duplicate read handle = %d, want 400", dupRec.Code)
	}

	// 5. resolved.Version is incorporated into requestHash: pinning v2.0.0 with same Idempotency-Key returns 409 conflict.
	v2ID := uuid.New()
	h.store.versions[h.serviceID] = append(h.store.versions[h.serviceID], store.WorkspaceServiceVersion{
		ID: uuid.New(), ServiceID: h.serviceID, Version: "2.0.0", ServiceVersionID: v2ID, Status: "active", EnabledAt: time.Now().Add(time.Minute),
	})
	h.store.metadata[v2ID] = h.store.metadata[h.store.versions[h.serviceID][0].ServiceVersionID]
	h.store.endpoints[v2ID] = h.store.endpoints[h.store.versions[h.serviceID][0].ServiceVersionID]
	h.store.addToken("tok-v1", store.ExecutionToken{
		ID: uuid.New(), PrincipalID: sharedPrincipal, DefaultBucketID: &stagingBucket,
		AllowedOperations: []string{"acme-billing:getInvoice"}, AllowedTransports: []string{"runtime"},
		VersionPins: map[string]string{"acme-billing": "1.0.0"},
	})
	h.store.addToken("tok-v2", store.ExecutionToken{
		ID: uuid.New(), PrincipalID: sharedPrincipal, DefaultBucketID: &stagingBucket,
		AllowedOperations: []string{"acme-billing:getInvoice"}, AllowedTransports: []string{"runtime"},
		VersionPins: map[string]string{"acme-billing": "2.0.0"},
	})
	if rec := doJSON(t, h.router, http.MethodPost, "/v1/execute", "tok-v1", map[string]string{"Idempotency-Key": "ver-key"}, map[string]any{
		"operation": "acme-billing:getInvoice", "input": map[string]any{"invoiceId": "inv_1"},
	}); rec.Code != http.StatusOK {
		t.Fatalf("v1 execute = %d / %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(t, h.router, http.MethodPost, "/v1/execute", "tok-v2", map[string]string{"Idempotency-Key": "ver-key"}, map[string]any{
		"operation": "acme-billing:getInvoice", "input": map[string]any{"invoiceId": "inv_1"},
	}); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "idempotency_key_conflict") {
		t.Fatalf("v2 same Idempotency-Key = %d / %s, want 409 idempotency_key_conflict", rec.Code, rec.Body.String())
	}
}

// TestRuntimeExecutionReceiptStoreBoundedDeleteNoTombstoneLeak covers Finding #3:
// proves O(1) linked-list deletion leaves zero tombstones behind a live head entry across 500 cycles.
func TestRuntimeExecutionReceiptStoreBoundedDeleteNoTombstoneLeak(t *testing.T) {
	receiptStore := NewRuntimeExecutionReceiptStore(16, time.Hour, time.Now)
	principalID := uuid.New()

	// Pin one live head entry that remains in the store throughout the test.
	headID := uuid.New()
	headEntry := &storedRuntimeExecution{
		receipt:          RuntimeExecutionReceipt{ExecutionID: headID, Operation: "acme:op", IdempotencyKey: "head-key"},
		principalID:      principalID,
		scopeFingerprint: "scope-a",
		requestHash:      "hash-head",
	}
	if _, _, err := receiptStore.ReserveOrReplay(context.Background(), headEntry); err != nil {
		t.Fatalf("reserve head entry: %v", err)
	}

	// Perform 500 ReserveOrReplay + Delete cycles behind the live head entry.
	for i := 0; i < 500; i++ {
		tempID := uuid.New()
		tempEntry := &storedRuntimeExecution{
			receipt:          RuntimeExecutionReceipt{ExecutionID: tempID, Operation: "acme:op", IdempotencyKey: "temp-" + tempID.String()},
			principalID:      principalID,
			scopeFingerprint: "scope-a",
			requestHash:      "hash-temp",
		}
		if _, _, err := receiptStore.ReserveOrReplay(context.Background(), tempEntry); err != nil {
			t.Fatalf("reserve cycle %d: %v", i, err)
		}
		receiptStore.Delete(context.Background(), tempID)
	}

	receiptStore.mu.RLock()
	orderLen := receiptStore.order.Len()
	byIDLen := len(receiptStore.byID)
	byIdemLen := len(receiptStore.byIdempotency)
	receiptStore.mu.RUnlock()
	// Confirm linked list, receipt map, and idempotency map hold ONLY the single live head entry (zero tombstones).
	if orderLen != 1 || byIDLen != 1 || byIdemLen != 1 {
		t.Fatalf("receipt store leaked entries: order=%d byID=%d byIdempotency=%d, want 1/1/1", orderLen, byIDLen, byIdemLen)
	}
}

// TestRuntimeExecuteAuthHardeningRerunAsyncPreDispatchAndSingleResolve covers Findings #6, #7, #8, and #12:
//   - Duplicate Authorization headers return 401; handler clock h.now() enforces min(ExpiresAt, ParentExpiresAt).
//   - Rerun enforces idempotency="required", canonicalizes `<`/`>`/`&` inputs consistently, and rejects unexpected body fields.
//   - Async Prefer: respond-async pre-dispatch errors release the idempotency slot AND record exact error codes on the receipt.
//   - Single POST /v1/execute performs exactly one catalog endpoint resolution (no double Resolve).
func TestRuntimeExecuteAuthHardeningRerunAsyncPreDispatchAndSingleResolve(t *testing.T) {
	now := time.Now().UTC()
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	h := newIntegrationHarness(t, nil)
	defer h.closeFn()
	// Rebuild a router sharing the same harness store/validator/executor with our injectable clock.
	router := chi.NewRouter()
	MountTokenRuntimeRoutes(router, TokenRuntimeHandlerDeps{
		Validator: h.validator,
		Executor:  sandbox.NewTokenRuntimeExecutor(sandbox.NewFlatCatalogResolver(h.store, uuid.Nil), sandbox.NewTokenPhysicalExecutor(h.store, h.store.masterKey, engine.NewDispatcher(), nil), h.capRunner, auth.NewTokenQuotaLimiter()),
		Now:       clock,
	})

	parentID := uuid.New()
	principalID := uuid.New()
	parentExp := now.Add(5 * time.Minute)
	childExp := now.Add(30 * time.Minute)
	h.store.addToken("tok-parent-clock", store.ExecutionToken{
		ID: parentID, PrincipalID: principalID, DefaultBucketID: &h.bucketID,
		AllowedOperations: []string{"acme-billing:getInvoice", "billing-ops:refundInvoice"},
		AllowedTransports: []string{"runtime"}, ExpiresAt: &parentExp,
	})
	h.store.addToken("tok-child-clock", store.ExecutionToken{
		ID: uuid.New(), ParentTokenID: &parentID, PrincipalID: principalID, DefaultBucketID: &h.bucketID,
		AllowedOperations: []string{"acme-billing:getInvoice", "billing-ops:refundInvoice"},
		AllowedTransports: []string{"runtime"}, ExpiresAt: &childExp,
	})
	h.store.addToken("tok-no-bucket", store.ExecutionToken{
		ID: uuid.New(), PrincipalID: uuid.New(),
		AllowedOperations: []string{"acme-billing:getInvoice"},
		AllowedTransports: []string{"runtime"},
	})

	// 1. Finding #6: Duplicate Authorization headers fail closed with 401.
	dupAuthReq := httptest.NewRequest(http.MethodGet, "http://engine.local/v1/catalog", nil)
	dupAuthReq.Header.Add("Authorization", "Bearer tok-child-clock")
	dupAuthReq.Header.Add("Authorization", "Bearer tok-parent-clock")
	dupAuthRec := httptest.NewRecorder()
	router.ServeHTTP(dupAuthRec, dupAuthReq)
	// Confirm duplicate Authorization headers are rejected cleanly with 401.
	if dupAuthRec.Code != http.StatusUnauthorized {
		t.Fatalf("duplicate Authorization header = %d, want 401", dupAuthRec.Code)
	}

	// 2. Finding #12: Single POST /v1/execute invokes GetServiceContractEndpointByName exactly ONCE (zero double Resolve).
	h.store.endpointLookups.Store(0)
	singleRec := doJSON(t, router, http.MethodPost, "/v1/execute", "tok-child-clock", map[string]string{"Idempotency-Key": "single-resolve"}, map[string]any{
		"operation": "acme-billing:getInvoice",
		"input":     map[string]any{"invoiceId": "inv_77"},
	})
	// Confirm successful native dispatch performed exactly one contract endpoint lookup.
	if singleRec.Code != http.StatusOK || h.store.endpointLookups.Load() != 1 {
		t.Fatalf("single resolve check: code=%d lookups=%d, want 200 / 1", singleRec.Code, h.store.endpointLookups.Load())
	}

	// 3. Finding #7: Rerun enforces idempotency="required", rejects non-empty body overrides, and hashes `<`/`>`/`&` canonically.
	capInit := doJSON(t, router, http.MethodPost, "/v1/execute", "tok-child-clock", map[string]string{"Idempotency-Key": "cap-html-1"}, map[string]any{
		"operation": "billing-ops:refundInvoice",
		"input":     map[string]any{"invoiceId": "inv_1", "reason": "a < b & c > d"},
	})
	var capReceipt RuntimeExecutionReceipt
	_ = json.Unmarshal(capInit.Body.Bytes(), &capReceipt)
	capHandle := map[string]string{"X-Execution-Read-Handle": capReceipt.ReadHandle}

	// Rerun omitting Idempotency-Key on idempotency="required" capability fails with 400 idempotency_key_required.
	noIdemRerun := doJSON(t, router, http.MethodPost, "/v1/executions/"+capReceipt.ExecutionID.String()+"/rerun", "tok-child-clock", capHandle, map[string]any{})
	if noIdemRerun.Code != http.StatusBadRequest || !strings.Contains(noIdemRerun.Body.String(), "idempotency_key_required") {
		t.Fatalf("rerun missing Idempotency-Key = %d / %s, want 400 idempotency_key_required", noIdemRerun.Code, noIdemRerun.Body.String())
	}
	// Rerun with unexpected override fields in body fails with 400 invalid_rerun_request.
	badBodyRerun := doJSON(t, router, http.MethodPost, "/v1/executions/"+capReceipt.ExecutionID.String()+"/rerun", "tok-child-clock", map[string]string{
		"X-Execution-Read-Handle": capReceipt.ReadHandle,
		"Idempotency-Key":         "rerun-bad-body",
	}, map[string]any{"input": map[string]any{"invoiceId": "spoof"}})
	if badBodyRerun.Code != http.StatusBadRequest || !strings.Contains(badBodyRerun.Body.String(), "invalid_rerun_request") {
		t.Fatalf("rerun unknown body field = %d / %s, want 400 invalid_rerun_request", badBodyRerun.Code, badBodyRerun.Body.String())
	}
	// Rerun reusing the original Idempotency-Key on `<`/`>`/`&` input matches the canonical RFC 8785 hash and replays cleanly (200 Replayed=true, NOT 409 conflict)!
	replayRerun := doJSON(t, router, http.MethodPost, "/v1/executions/"+capReceipt.ExecutionID.String()+"/rerun", "tok-child-clock", map[string]string{
		"X-Execution-Read-Handle": capReceipt.ReadHandle,
		"Idempotency-Key":         "cap-html-1",
	}, nil)
	var replayedCap RuntimeExecutionReceipt
	_ = json.Unmarshal(replayRerun.Body.Bytes(), &replayedCap)
	// Confirm canonical `<`/`>`/`&` hashing produced an exact idempotency replay instead of a spurious 409 mismatch.
	if replayRerun.Code != http.StatusOK || !replayedCap.Replayed || replayedCap.ExecutionID != capReceipt.ExecutionID {
		t.Fatalf("canonical html-char rerun replay = %d / %+v, want 200 replayed", replayRerun.Code, replayedCap)
	}

	// 4. Finding #8: Async pre-dispatch error (missing bucket) records exact 409 bucket_required AND releases the idempotency slot!
	asyncNoBucket := doJSON(t, router, http.MethodPost, "/v1/execute", "tok-no-bucket", map[string]string{
		"Idempotency-Key": "async-retry-key",
		"Prefer":          "respond-async, wait=5",
	}, map[string]any{
		"operation": "acme-billing:getInvoice",
		"input":     map[string]any{"invoiceId": "inv_1"},
	})
	var failedAsync RuntimeExecutionReceipt
	_ = json.Unmarshal(asyncNoBucket.Body.Bytes(), &failedAsync)
	// Verify pre-dispatch failure classified accurately as 409 bucket_required (NOT generic 502 execution_failed).
	if asyncNoBucket.Code != http.StatusOK || failedAsync.Status != runtimeStatusFailed || failedAsync.StatusCode != http.StatusConflict ||
		failedAsync.Error == nil || failedAsync.Error.Code != "bucket_required" {
		t.Fatalf("async pre-dispatch receipt = %d / %+v, want failed 409 bucket_required", asyncNoBucket.Code, failedAsync)
	}
	// Re-submitting with the EXACT SAME Idempotency-Key must NOT replay the failed pre-dispatch receipt (slot was released!).
	retryRec := doJSON(t, router, http.MethodPost, "/v1/execute", "tok-no-bucket", map[string]string{
		"Idempotency-Key": "async-retry-key",
		"Prefer":          "respond-async, wait=5",
	}, map[string]any{
		"operation": "acme-billing:getInvoice",
		"input":     map[string]any{"invoiceId": "inv_1"},
	})
	var retryReceipt RuntimeExecutionReceipt
	_ = json.Unmarshal(retryRec.Body.Bytes(), &retryReceipt)
	// Confirm retry got a brand-new execution ID rather than replaying the aborted pre-dispatch failure.
	if retryReceipt.Replayed || retryReceipt.ExecutionID == failedAsync.ExecutionID {
		t.Fatalf("async pre-dispatch idempotency slot was not released: retry=%+v orig=%s", retryReceipt, failedAsync.ExecutionID)
	}

	// 5. Finding #6: Advancing handler clock h.now() past parentExp (5m) rejects cached child token with 401 immediately!
	clockMu.Lock()
	now = parentExp.Add(time.Second) // Past parentExp (5m), still well before childExp (30m) and cached in validator!
	clockMu.Unlock()
	expiredRec := doJSON(t, router, http.MethodGet, "/v1/catalog", "tok-child-clock", nil, nil)
	// Confirm handler-clock effective expiry rejects cached child tokens fail-closed.
	if expiredRec.Code != http.StatusUnauthorized {
		t.Fatalf("expired child token against handler clock = %d, want 401", expiredRec.Code)
	}
}

// inMemoryExecutionRequestRepo is a thread-safe store.ExecutionRequestRepository test double
// mirroring PostgreSQL unique-index idempotency, conflict/in-progress/indeterminate states, and read-handle checks.
type inMemoryExecutionRequestRepo struct {
	mu            sync.Mutex
	byID          map[uuid.UUID]*store.ExecutionRequestRecord
	byIdem        map[string]uuid.UUID
	reserveCalls  atomic.Int32
	completeCalls atomic.Int32
	failReserve   error
	failGet       error
}

// newInMemoryExecutionRequestRepo constructs an empty thread-safe execution-request repository stub.
func newInMemoryExecutionRequestRepo() *inMemoryExecutionRequestRepo {
	return &inMemoryExecutionRequestRepo{
		byID:   make(map[uuid.UUID]*store.ExecutionRequestRecord),
		byIdem: make(map[string]uuid.UUID),
	}
}

// idemCompositeKey formats the exact four-column partial unique index key used by PostgreSQL.
func idemCompositeKey(principalID uuid.UUID, scopeFingerprint, operation, idemHash string) string {
	return principalID.String() + "|" + scopeFingerprint + "|" + operation + "|" + idemHash
}

// cloneExecutionRequestRecord deep-copies mutable fields of an ExecutionRequestRecord.
func cloneExecutionRequestRecord(src store.ExecutionRequestRecord) *store.ExecutionRequestRecord {
	copied := src
	copied.CanonicalInput = append([]byte(nil), src.CanonicalInput...)
	copied.RequestSelector = append([]byte(nil), src.RequestSelector...)
	copied.RequestPagination = append([]byte(nil), src.RequestPagination...)
	copied.OutputJSON = append([]byte(nil), src.OutputJSON...)
	// Copy optional idempotency hash pointer defensively.
	if src.IdempotencyKeyHash != nil {
		v := *src.IdempotencyKeyHash
		copied.IdempotencyKeyHash = &v
	}
	copied.ParentTokenID = cloneOptionalUUID(src.ParentTokenID)
	copied.GrantID = cloneOptionalUUID(src.GrantID)
	copied.ServiceID = cloneOptionalUUID(src.ServiceID)
	copied.BucketID = cloneOptionalUUID(src.BucketID)
	copied.AuthConnectionID = cloneOptionalUUID(src.AuthConnectionID)
	// Copy optional completion timestamp defensively.
	if src.CompletedAt != nil {
		t := *src.CompletedAt
		copied.CompletedAt = &t
	}
	return &copied
}

// ReserveOrReplay enforces atomic reservation, request_hash conflict, in-progress conflict, and indeterminate fences.
func (r *inMemoryExecutionRequestRepo) ReserveOrReplay(ctx context.Context, req store.ExecutionRequestRecord) (*store.ExecutionRequestRecord, bool, error) {
	// Mirror pgxpool behavior by rejecting already-cancelled contexts fail-closed.
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	r.reserveCalls.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	// Allow tests to inject transient storage outages on reservation.
	if r.failReserve != nil {
		return nil, false, r.failReserve
	}
	now := time.Now().UTC()
	// Check scoped idempotency uniqueness when an idempotency hash was provided.
	if req.IdempotencyKeyHash != nil && *req.IdempotencyKeyHash != "" {
		key := idemCompositeKey(req.PrincipalID, req.ScopeFingerprint, req.Operation, *req.IdempotencyKeyHash)
		// Inspect any existing record owning the idempotency slot.
		if existingID, ok := r.byIdem[key]; ok {
			// Verify the target receipt still exists in the primary map before evaluating conflicts.
			if existing, exists := r.byID[existingID]; exists {
				// Evict expired completed/failed rows while keeping queued/running/indeterminate fences intact.
				if (existing.Status == store.ExecutionRequestStatusCompleted || existing.Status == store.ExecutionRequestStatusFailed) && !existing.ExpiresAt.After(now) {
					delete(r.byID, existingID)
					delete(r.byIdem, key)
				} else {
					// Reject mismatched payloads fail-closed.
					if existing.RequestHash != req.RequestHash {
						return nil, false, store.ErrExecutionIdempotencyConflict
					}
					// Classify active, indeterminate, and terminal existing records identically to Postgres.
					switch existing.Status {
					case store.ExecutionRequestStatusQueued, store.ExecutionRequestStatusRunning:
						return nil, false, store.ErrExecutionInProgress
					case store.ExecutionRequestStatusIndeterminate:
						return nil, false, store.ErrExecutionIndeterminate
					default:
						return cloneExecutionRequestRecord(*existing), true, nil
					}
				}
			} else {
				delete(r.byIdem, key)
			}
		}
		r.byIdem[key] = req.ExecutionID
	}
	stored := cloneExecutionRequestRecord(req)
	stored.CreatedAt = now
	stored.UpdatedAt = now
	r.byID[req.ExecutionID] = stored
	return cloneExecutionRequestRecord(*stored), false, nil
}

// RecordCompleted stores a settled execution log entry directly without counting as a reservation or idempotency lock.
func (r *inMemoryExecutionRequestRepo) RecordCompleted(ctx context.Context, req store.ExecutionRequestRecord) error {
	// Mirror pgxpool behavior: cancelled contexts fail closed unless detached.
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Ignore duplicate execution IDs identically to ON CONFLICT (execution_id) DO NOTHING.
	if _, exists := r.byID[req.ExecutionID]; exists {
		return nil
	}
	r.byID[req.ExecutionID] = cloneExecutionRequestRecord(req)
	return nil
}

// MarkRunning transitions a queued record to running.
func (r *inMemoryExecutionRequestRepo) MarkRunning(ctx context.Context, executionID uuid.UUID) error {
	// Mirror pgxpool behavior by rejecting already-cancelled contexts.
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Promote only queued records to running.
	if rec, ok := r.byID[executionID]; ok && rec.Status == store.ExecutionRequestStatusQueued {
		rec.Status = store.ExecutionRequestStatusRunning
	}
	return nil
}

// Complete commits a terminal state onto an active execution record, failing closed if ctx is cancelled.
func (r *inMemoryExecutionRequestRepo) Complete(ctx context.Context, executionID uuid.UUID, terminal store.ExecutionRequestTerminalState) (*store.ExecutionRequestRecord, error) {
	// Mirror pgxpool behavior: a cancelled/expired context must abort the write unless the caller detached it.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.completeCalls.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.byID[executionID]
	// Reject missing or already-terminal rows identically to PostgreSQL.
	if !ok || (rec.Status != store.ExecutionRequestStatusQueued && rec.Status != store.ExecutionRequestStatusRunning) {
		return nil, store.ErrExecutionRequestNotFound
	}
	rec.Status = terminal.Status
	rec.StatusCode = terminal.StatusCode
	rec.OutputJSON = append([]byte(nil), terminal.OutputJSON...)
	rec.ActionRequired = append([]byte(nil), terminal.ActionRequired...)
	rec.BucketID = cloneOptionalUUID(terminal.BucketID)
	rec.AuthConnectionID = cloneOptionalUUID(terminal.AuthConnectionID)
	rec.ErrorCode = terminal.ErrorCode
	rec.ErrorMessage = terminal.ErrorMessage
	rec.ErrorRetryable = terminal.ErrorRetryable
	rec.ProviderLatencyMs = terminal.ProviderLatencyMs
	completedAt := terminal.CompletedAt.UTC()
	rec.CompletedAt = &completedAt
	return cloneExecutionRequestRecord(*rec), nil
}

// Delete removes only active queued/running reservations, failing closed if ctx is cancelled.
func (r *inMemoryExecutionRequestRepo) Delete(ctx context.Context, executionID uuid.UUID) error {
	// Mirror pgxpool behavior: pre-dispatch deletes fail unless the caller detached ctx.
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.byID[executionID]
	// Protect settled terminal records from accidental deletion.
	if !ok || (rec.Status != store.ExecutionRequestStatusQueued && rec.Status != store.ExecutionRequestStatusRunning) {
		return nil
	}
	// Clean up the secondary idempotency index when this reservation carried an Idempotency-Key hash.
	if rec.IdempotencyKeyHash != nil {
		key := idemCompositeKey(rec.PrincipalID, rec.ScopeFingerprint, rec.Operation, *rec.IdempotencyKeyHash)
		// Remove secondary pointer only when it still references this execution.
		if cur, exists := r.byIdem[key]; exists && cur == executionID {
			delete(r.byIdem, key)
		}
	}
	delete(r.byID, executionID)
	return nil
}

// ReleaseIdempotency detaches idempotency_key_hash on pre-dispatch async failures, failing closed if ctx is cancelled.
func (r *inMemoryExecutionRequestRepo) ReleaseIdempotency(ctx context.Context, executionID uuid.UUID) error {
	// Mirror pgxpool behavior: idempotency release fails unless the caller detached ctx.
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.byID[executionID]
	// Protect settled records from idempotency detachment.
	if !ok || (rec.Status != store.ExecutionRequestStatusQueued && rec.Status != store.ExecutionRequestStatusRunning) || rec.IdempotencyKeyHash == nil {
		return nil
	}
	key := idemCompositeKey(rec.PrincipalID, rec.ScopeFingerprint, rec.Operation, *rec.IdempotencyKeyHash)
	// Detach secondary index only if it still maps to executionID.
	if cur, exists := r.byIdem[key]; exists && cur == executionID {
		delete(r.byIdem, key)
	}
	rec.IdempotencyKeyHash = nil
	return nil
}

// GetForPrincipal enforces exact principal, scopeFingerprint, constant-time readHandleHash, and expiry.
func (r *inMemoryExecutionRequestRepo) GetForPrincipal(ctx context.Context, executionID, principalID uuid.UUID, scopeFingerprint, readHandleHash string) (*store.ExecutionRequestRecord, error) {
	rec, err := r.GetByIDForPrincipal(ctx, executionID, principalID, readHandleHash)
	// Propagate uniform not-found errors.
	if err != nil {
		return nil, err
	}
	// Enforce constant-time scope equality.
	if subtle.ConstantTimeCompare([]byte(rec.ScopeFingerprint), []byte(scopeFingerprint)) != 1 {
		return nil, store.ErrExecutionRequestNotFound
	}
	return rec, nil
}

// GetByIDForPrincipal enforces exact principal, constant-time readHandleHash, and unexpired TTL.
func (r *inMemoryExecutionRequestRepo) GetByIDForPrincipal(ctx context.Context, executionID, principalID uuid.UUID, readHandleHash string) (*store.ExecutionRequestRecord, error) {
	// Mirror pgxpool behavior by rejecting cancelled read contexts.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Allow tests to inject transient database outages on GET/rerun receipt lookups.
	if r.failGet != nil {
		return nil, r.failGet
	}
	rec, ok := r.byID[executionID]
	// Collapse missing, expired, foreign-principal, or handle-mismatched rows to ErrExecutionRequestNotFound.
	if !ok || rec.PrincipalID != principalID || !rec.ExpiresAt.After(time.Now().UTC()) {
		return nil, store.ErrExecutionRequestNotFound
	}
	// Enforce constant-time verification of the stored read-handle SHA-256 digest.
	if subtle.ConstantTimeCompare([]byte(rec.ReadHandleHash), []byte(readHandleHash)) != 1 {
		return nil, store.ErrExecutionRequestNotFound
	}
	return cloneExecutionRequestRecord(*rec), nil
}

// Snapshot returns one record by executionID.
func (r *inMemoryExecutionRequestRepo) Snapshot(_ context.Context, executionID uuid.UUID) (*store.ExecutionRequestRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.byID[executionID]
	// Return ErrExecutionRequestNotFound when absent.
	if !ok {
		return nil, store.ErrExecutionRequestNotFound
	}
	return cloneExecutionRequestRecord(*rec), nil
}

// CleanupExpired deletes expired completed/failed records while keeping active and indeterminate rows.
func (r *inMemoryExecutionRequestRepo) CleanupExpired(_ context.Context, _ int) (int64, error) {
	return 0, nil
}

// ReserveTriggerDelivery satisfies store.ExecutionRequestRepository for tests.
func (r *inMemoryExecutionRequestRepo) ReserveTriggerDelivery(_ context.Context, _ uuid.UUID, _ string, _ uuid.UUID) (bool, error) {
	return true, nil
}

// ListActiveScheduleTriggers satisfies store.ExecutionRequestRepository for tests.
func (r *inMemoryExecutionRequestRepo) ListActiveScheduleTriggers(_ context.Context) ([]store.Trigger, error) {
	return nil, nil
}

// TestRuntimeExecuteFastPathSkipsDurableReservationForUnkeyedSyncNativeReads proves that unkeyed
// synchronous native reads (idempotency == "off") bypass durable receipt writes completely, while
// keyed calls, async calls, mutating native ops (idempotency == "on"), and ALL Capability Apps use durable storage.
func TestRuntimeExecuteFastPathSkipsDurableReservationForUnkeyedSyncNativeReads(t *testing.T) {
	h := newIntegrationHarness(t, nil)
	defer h.closeFn()

	// Add an idempotency="off" Capability App entry to prove Capability Apps NEVER bypass durable storage.
	h.store.apps[0].Versions[0].Bundle.Manifest = json.RawMessage(`{
		"schemaVersion": 1,
		"entries": [
			{"name": "refundInvoice", "description": "Refund", "idempotency": "required", "operations": ["acme-billing:getInvoice"]},
			{"name": "readSummary", "description": "Read-only capability", "idempotency": "off", "operations": ["acme-billing:getInvoice"]}
		]
	}`)

	repo := newInMemoryExecutionRequestRepo()
	pgReceipts := NewPostgresRuntimeReceiptStore(repo, time.Hour, time.Now)
	router := chi.NewRouter()
	MountTokenRuntimeRoutes(router, TokenRuntimeHandlerDeps{
		Validator: h.validator,
		Executor:  sandbox.NewTokenRuntimeExecutor(sandbox.NewFlatCatalogResolver(h.store, uuid.Nil), sandbox.NewTokenPhysicalExecutor(h.store, h.store.masterKey, engine.NewDispatcher(), nil), h.capRunner, auth.NewTokenQuotaLimiter()),
		Receipts:  pgReceipts,
	})

	h.store.addToken("tok-fast", store.ExecutionToken{
		ID:                uuid.New(),
		PrincipalID:       uuid.New(),
		DefaultBucketID:   &h.bucketID,
		AllowedOperations: []string{"acme-billing:getInvoice", "acme-billing:createRefund", "billing-ops:readSummary"},
		AllowedTransports: []string{"runtime"},
	})

	// 1. Unkeyed sync native GET (idempotency == "off"): ZERO calls to ReserveOrReplay or Complete!
	fastRec := doJSON(t, router, http.MethodPost, "/v1/execute", "tok-fast", nil, map[string]any{
		"operation": "acme-billing:getInvoice",
		"input":     map[string]any{"invoiceId": "inv_fast"},
	})
	if fastRec.Code != http.StatusOK {
		t.Fatalf("unkeyed sync native read = %d / %s, want 200", fastRec.Code, fastRec.Body.String())
	}
	var fastReceipt RuntimeExecutionReceipt
	_ = json.Unmarshal(fastRec.Body.Bytes(), &fastReceipt)
	// Confirm fast-path bypassed durable store completely while returning a clean completed envelope.
	if repo.reserveCalls.Load() != 0 || repo.completeCalls.Load() != 0 || fastReceipt.Status != runtimeStatusCompleted || fastReceipt.ReadHandle != "" {
		t.Fatalf("unkeyed sync native read touched durable store or returned handle: reserve=%d complete=%d receipt=%+v",
			repo.reserveCalls.Load(), repo.completeCalls.Load(), fastReceipt)
	}

	// 2. Keyed sync native GET (Idempotency-Key present): MUST hit durable store!
	keyedRec := doJSON(t, router, http.MethodPost, "/v1/execute", "tok-fast", map[string]string{"Idempotency-Key": "read-key-1"}, map[string]any{
		"operation": "acme-billing:getInvoice",
		"input":     map[string]any{"invoiceId": "inv_fast"},
	})
	if keyedRec.Code != http.StatusOK || repo.reserveCalls.Load() != 1 || repo.completeCalls.Load() != 1 {
		t.Fatalf("keyed native read: code=%d reserve=%d complete=%d, want 200 / 1 / 1", keyedRec.Code, repo.reserveCalls.Load(), repo.completeCalls.Load())
	}

	// 3. Unkeyed async native GET (Prefer: respond-async): MUST hit durable store!
	asyncRec := doJSON(t, router, http.MethodPost, "/v1/execute", "tok-fast", map[string]string{"Prefer": "respond-async, wait=5"}, map[string]any{
		"operation": "acme-billing:getInvoice",
		"input":     map[string]any{"invoiceId": "inv_async"},
	})
	if asyncRec.Code != http.StatusOK || repo.reserveCalls.Load() != 2 || repo.completeCalls.Load() != 2 {
		t.Fatalf("unkeyed async native read: code=%d reserve=%d complete=%d, want 200 / 2 / 2", asyncRec.Code, repo.reserveCalls.Load(), repo.completeCalls.Load())
	}

	// 4. Unkeyed sync native POST (idempotency == "on"): MUST hit durable store!
	postRec := doJSON(t, router, http.MethodPost, "/v1/execute", "tok-fast", nil, map[string]any{
		"operation": "acme-billing:createRefund",
		"input":     map[string]any{},
	})
	if postRec.Code != http.StatusOK || repo.reserveCalls.Load() != 3 || repo.completeCalls.Load() != 3 {
		t.Fatalf("unkeyed sync native POST: code=%d reserve=%d complete=%d, want 200 / 3 / 3", postRec.Code, repo.reserveCalls.Load(), repo.completeCalls.Load())
	}

	// 5. Unkeyed sync Capability App (even with idempotency == "off"): MUST hit durable store!
	capRec := doJSON(t, router, http.MethodPost, "/v1/execute", "tok-fast", nil, map[string]any{
		"operation": "billing-ops:readSummary",
		"input":     map[string]any{},
	})
	if capRec.Code != http.StatusOK || repo.reserveCalls.Load() != 4 || repo.completeCalls.Load() != 4 {
		t.Fatalf("unkeyed sync Capability App: code=%d reserve=%d complete=%d, want 200 / 4 / 4", capRec.Code, repo.reserveCalls.Load(), repo.completeCalls.Load())
	}
}

// TestPostgresRuntimeReceiptStoreCrossReplicaConcurrencyAsyncAndFences exercises two independent
// HTTP handler replicas sharing one durable ExecutionRequestRepository for:
//   - 20-goroutine cross-replica concurrent Idempotency-Key race (exactly 1 execution + 19 replays/409 in-progress)
//   - Cross-replica Prefer: respond-async creation on Replica A + GET polling and rerun on Replica B
//   - Indeterminate fence 409 execution_indeterminate and fail-closed 503 on storage outage
func TestPostgresRuntimeReceiptStoreCrossReplicaConcurrencyAsyncAndFences(t *testing.T) {
	var capExecutions atomic.Int32
	asyncGate := make(chan struct{})
	h := newIntegrationHarness(t, func(ctx context.Context, req sandbox.CapabilityEntryRequest) (sandbox.CapabilityEntryResult, error) {
		// Pause async test calls until released; sleep briefly on race calls so contenders overlap in-flight.
		if req.Input["mode"] == "async" {
			<-asyncGate
		} else if req.Input["mode"] == "interrupt" {
			return sandbox.CapabilityEntryResult{}, context.Canceled
		} else {
			time.Sleep(35 * time.Millisecond)
		}
		n := capExecutions.Add(1)
		return sandbox.CapabilityEntryResult{
			Output:     json.RawMessage(`{"call":` + strconv.Itoa(int(n)) + `}`),
			StatusCode: http.StatusOK,
			BucketID:   req.Identity.DefaultBucketID,
		}, nil
	})
	defer h.closeFn()

	sharedRepo := newInMemoryExecutionRequestRepo()
	newReplicaRouter := func() chi.Router {
		r := chi.NewRouter()
		exec := sandbox.NewTokenRuntimeExecutor(
			sandbox.NewFlatCatalogResolver(h.store, uuid.Nil),
			sandbox.NewTokenPhysicalExecutor(h.store, h.store.masterKey, engine.NewDispatcher(), nil),
			h.capRunner,
			auth.NewTokenQuotaLimiter(),
		)
		MountTokenRuntimeRoutes(r, TokenRuntimeHandlerDeps{
			Validator: h.validator,
			Executor:  exec,
			Receipts:  NewPostgresRuntimeReceiptStore(sharedRepo, time.Hour, time.Now),
		})
		return r
	}
	replicaA := newReplicaRouter()
	replicaB := newReplicaRouter()

	h.store.addToken("tok-replica", store.ExecutionToken{
		ID:                uuid.New(),
		PrincipalID:       uuid.New(),
		DefaultBucketID:   &h.bucketID,
		AllowedOperations: []string{"billing-ops:refundInvoice"},
		AllowedTransports: []string{"runtime"},
	})

	// 1. 20-goroutine concurrent race across Replica A and Replica B on one Idempotency-Key -> strictly 1 execution!
	const contenders = 20
	barrier := make(chan struct{})
	var ok200 atomic.Int32
	var conflict409InProgress atomic.Int32
	var unexpectedStatus atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < contenders; i++ {
		wg.Add(1)
		target := replicaA
		// Alternate contenders across both independent HTTP replicas.
		if i%2 == 1 {
			target = replicaB
		}
		go func(router chi.Router) {
			defer wg.Done()
			<-barrier
			rec := doJSON(t, router, http.MethodPost, "/v1/execute", "tok-replica", map[string]string{
				"Idempotency-Key": "cross-replica-race-20",
			}, map[string]any{
				"operation": "billing-ops:refundInvoice",
				"input":     map[string]any{"invoiceId": "inv_race", "reason": "dup"},
			})
			// Count clean 200 winner/replays versus 409 execution_in_progress rejections.
			switch {
			case rec.Code == http.StatusOK:
				ok200.Add(1)
			case rec.Code == http.StatusConflict && strings.Contains(rec.Body.String(), "execution_in_progress"):
				conflict409InProgress.Add(1)
			default:
				unexpectedStatus.Add(1)
			}
		}(target)
	}
	close(barrier)
	wg.Wait()
	if unexpectedStatus.Load() != 0 || capExecutions.Load() != 1 || ok200.Load()+conflict409InProgress.Load() != contenders {
		t.Fatalf("cross-replica race: executions=%d ok200=%d inProgress409=%d unexpected=%d, want 1 / sum=20 / 0",
			capExecutions.Load(), ok200.Load(), conflict409InProgress.Load(), unexpectedStatus.Load())
	}

	// 2. Async execution created on Replica A is polled AND rerun cleanly on Replica B!
	asyncResp := doJSON(t, replicaA, http.MethodPost, "/v1/execute", "tok-replica", map[string]string{
		"Idempotency-Key": "cross-replica-async-1",
		"Prefer":          "respond-async",
	}, map[string]any{
		"operation": "billing-ops:refundInvoice",
		"input":     map[string]any{"invoiceId": "inv_async", "reason": "cross-replica", "mode": "async"},
	})
	if asyncResp.Code != http.StatusAccepted {
		t.Fatalf("Replica A async execute = %d / %s, want 202", asyncResp.Code, asyncResp.Body.String())
	}
	var pending RuntimeExecutionReceipt
	_ = json.Unmarshal(asyncResp.Body.Bytes(), &pending)
	close(asyncGate)

	handleHdr := map[string]string{"X-Execution-Read-Handle": pending.ReadHandle}
	deadline := time.Now().Add(2 * time.Second)
	var polled RuntimeExecutionReceipt
	for time.Now().Before(deadline) {
		getRec := doJSON(t, replicaB, http.MethodGet, "/v1/executions/"+pending.ExecutionID.String(), "tok-replica", handleHdr, nil)
		// Stop polling once Replica B observes the completed receipt committed by Replica A.
		if getRec.Code == http.StatusOK {
			_ = json.Unmarshal(getRec.Body.Bytes(), &polled)
			// Break immediately as soon as the terminal completed status is observed.
			if polled.Status == runtimeStatusCompleted {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if polled.Status != runtimeStatusCompleted || polled.ReadHandle != "" {
		t.Fatalf("Replica B poll after Replica A async completion = %+v, want completed without read_handle", polled)
	}

	// Rerun from Replica B carries attempt == 2 and succeeds independently.
	rerunRec := doJSON(t, replicaB, http.MethodPost, "/v1/executions/"+pending.ExecutionID.String()+"/rerun", "tok-replica", map[string]string{
		"X-Execution-Read-Handle": pending.ReadHandle,
		"Idempotency-Key":         "cross-replica-rerun-2",
	}, map[string]any{})
	var rerunReceipt RuntimeExecutionReceipt
	_ = json.Unmarshal(rerunRec.Body.Bytes(), &rerunReceipt)
	if rerunRec.Code != http.StatusOK || rerunReceipt.Attempt != 2 || rerunReceipt.ExecutionID == pending.ExecutionID {
		t.Fatalf("Replica B rerun = %d / %+v, want 200 attempt=2 new ID", rerunRec.Code, rerunReceipt)
	}

	// 3. Interrupted post-dispatch call commits indeterminate fence; retrying same key returns 409 execution_indeterminate!
	indetFirst := doJSON(t, replicaA, http.MethodPost, "/v1/execute", "tok-replica", map[string]string{
		"Idempotency-Key": "cross-replica-indet-1",
	}, map[string]any{
		"operation": "billing-ops:refundInvoice",
		"input":     map[string]any{"invoiceId": "inv_indet", "reason": "cancel", "mode": "interrupt"},
	})
	var indetReceipt RuntimeExecutionReceipt
	_ = json.Unmarshal(indetFirst.Body.Bytes(), &indetReceipt)
	if indetFirst.Code != http.StatusOK || indetReceipt.Status != runtimeStatusIndeterminate {
		t.Fatalf("interrupted execution = %d / %+v, want 200 indeterminate receipt", indetFirst.Code, indetReceipt)
	}
	indetRetry := doJSON(t, replicaB, http.MethodPost, "/v1/execute", "tok-replica", map[string]string{
		"Idempotency-Key": "cross-replica-indet-1",
	}, map[string]any{
		"operation": "billing-ops:refundInvoice",
		"input":     map[string]any{"invoiceId": "inv_indet", "reason": "cancel", "mode": "interrupt"},
	})
	if indetRetry.Code != http.StatusConflict || !strings.Contains(indetRetry.Body.String(), "execution_indeterminate") {
		t.Fatalf("retry on indeterminate fence = %d / %s, want 409 execution_indeterminate", indetRetry.Code, indetRetry.Body.String())
	}

	// 4. Storage outage on ReserveOrReplay fails closed with 503 runtime_unavailable and ZERO capability executions!
	beforeCalls := capExecutions.Load()
	sharedRepo.mu.Lock()
	sharedRepo.failReserve = errors.New("postgres unavailable")
	sharedRepo.mu.Unlock()
	outageRec := doJSON(t, replicaA, http.MethodPost, "/v1/execute", "tok-replica", map[string]string{
		"Idempotency-Key": "outage-key-1",
	}, map[string]any{
		"operation": "billing-ops:refundInvoice",
		"input":     map[string]any{"invoiceId": "inv_outage", "reason": "fail-closed"},
	})
	if outageRec.Code != http.StatusServiceUnavailable || capExecutions.Load() != beforeCalls {
		t.Fatalf("storage outage response = %d (calls=%d vs %d), want 503 with zero executions", outageRec.Code, capExecutions.Load(), beforeCalls)
	}
}

// TestPostgresRuntimeReceiptStoreDetachedWriteShutdownDrainAndErrorPropagation verifies:
//   - Cancelled sync request contexts still commit durable indeterminate receipts (detached write context).
//   - Pre-dispatch Delete and ReleaseIdempotency succeed even when called with a cancelled context.
//   - TokenRuntimeHandler.Stop(ctx) cancels active Prefer: respond-async runs and waits until indeterminate commits.
//   - Transient DB failures on GetForPrincipal return 503 runtime_unavailable (retryable: true) instead of 404.
//   - Corrupted persisted canonical_input fails closed (503) rather than silently substituting `{}`.
func TestPostgresRuntimeReceiptStoreDetachedWriteShutdownDrainAndErrorPropagation(t *testing.T) {
	syncStarted := make(chan struct{})
	asyncStarted := make(chan struct{})
	h := newIntegrationHarness(t, func(ctx context.Context, req sandbox.CapabilityEntryRequest) (sandbox.CapabilityEntryResult, error) {
		// Block until ctx cancels so the test exercises real request/shutdown cancellation paths.
		switch req.Input["waitFor"] {
		case "sync-cancel":
			close(syncStarted)
			<-ctx.Done()
			return sandbox.CapabilityEntryResult{}, ctx.Err()
		case "async-stop":
			close(asyncStarted)
			<-ctx.Done()
			return sandbox.CapabilityEntryResult{}, ctx.Err()
		default:
			return sandbox.CapabilityEntryResult{
				Output:     json.RawMessage(`{"ok":true}`),
				StatusCode: http.StatusOK,
				BucketID:   req.Identity.DefaultBucketID,
			}, nil
		}
	})
	defer h.closeFn()

	strictRepo := newInMemoryExecutionRequestRepo()
	pgReceipts := NewPostgresRuntimeReceiptStore(strictRepo, time.Hour, time.Now)
	runtimeExec := sandbox.NewTokenRuntimeExecutor(
		sandbox.NewFlatCatalogResolver(h.store, uuid.Nil),
		sandbox.NewTokenPhysicalExecutor(h.store, h.store.masterKey, engine.NewDispatcher(), nil),
		h.capRunner,
		auth.NewTokenQuotaLimiter(),
	)
	handler := NewTokenRuntimeHandler(TokenRuntimeHandlerDeps{
		Validator: h.validator,
		Executor:  runtimeExec,
		Receipts:  pgReceipts,
	})
	router := chi.NewRouter()
	handler.MountRoutes(router)

	principalID := uuid.New()
	h.store.addToken("tok-drain", store.ExecutionToken{
		ID:                uuid.New(),
		PrincipalID:       principalID,
		DefaultBucketID:   &h.bucketID,
		AllowedOperations: []string{"billing-ops:refundInvoice"},
		AllowedTransports: []string{"runtime"},
	})

	// 1. BLOCKER #1: Synchronous request cancelled mid-execution still commits durable indeterminate receipt!
	reqCtx, cancelReq := context.WithCancel(context.Background())
	syncBody, _ := json.Marshal(map[string]any{
		"operation": "billing-ops:refundInvoice",
		"input":     map[string]any{"invoiceId": "inv_cancel", "reason": "disconnect", "waitFor": "sync-cancel"},
	})
	syncReq := httptest.NewRequest(http.MethodPost, "http://engine.local/v1/execute", bytes.NewReader(syncBody)).WithContext(reqCtx)
	syncReq.Header.Set("Authorization", "Bearer tok-drain")
	syncReq.Header.Set("Content-Type", "application/json")
	syncReq.Header.Set("Idempotency-Key", "sync-cancel-key")
	syncRec := httptest.NewRecorder()

	syncDone := make(chan struct{})
	go func() {
		defer close(syncDone)
		router.ServeHTTP(syncRec, syncReq)
	}()
	<-syncStarted
	cancelReq()
	<-syncDone

	// Confirm the row committed as indeterminate in strictRepo despite reqCtx being cancelled!
	var syncResp RuntimeExecutionReceipt
	_ = json.Unmarshal(syncRec.Body.Bytes(), &syncResp)
	storedSync, err := strictRepo.Snapshot(context.Background(), syncResp.ExecutionID)
	// Confirm the row committed as indeterminate in strictRepo despite reqCtx being cancelled.
	if err != nil || storedSync.Status != store.ExecutionRequestStatusIndeterminate {
		t.Fatalf("cancelled sync execution stored state = %+v (err=%v), want durable indeterminate", storedSync, err)
	}

	// Verify Delete and ReleaseIdempotency also succeed under an already-cancelled context via detached write context.
	cancelledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	tempDelID := uuid.New()
	tempRelID := uuid.New()
	_, _, err = strictRepo.ReserveOrReplay(context.Background(), store.ExecutionRequestRecord{
		ExecutionID: tempDelID, PrincipalID: principalID, TokenID: uuid.New(),
		ScopeFingerprint: strings.Repeat("a", 64), Operation: "billing-ops:refundInvoice", OperationKind: store.ExecutionRequestKindApp,
		RequestHash: strings.Repeat("b", 64), ReadHandleHash: strings.Repeat("c", 64), Status: store.ExecutionRequestStatusRunning,
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	})
	// Abort test immediately if seeding the deletion fixture fails.
	if err != nil {
		t.Fatalf("seed tempDelID: %v", err)
	}
	idemHash := strings.Repeat("d", 64)
	_, _, err = strictRepo.ReserveOrReplay(context.Background(), store.ExecutionRequestRecord{
		ExecutionID: tempRelID, PrincipalID: principalID, TokenID: uuid.New(),
		ScopeFingerprint: strings.Repeat("a", 64), Operation: "billing-ops:refundInvoice", OperationKind: store.ExecutionRequestKindApp,
		IdempotencyKeyHash: &idemHash, RequestHash: strings.Repeat("e", 64), ReadHandleHash: strings.Repeat("f", 64),
		Status: store.ExecutionRequestStatusRunning, ExpiresAt: time.Now().UTC().Add(time.Hour),
	})
	// Abort test immediately if seeding the idempotency-release fixture fails.
	if err != nil {
		t.Fatalf("seed tempRelID: %v", err)
	}
	pgReceipts.Delete(cancelledCtx, tempDelID)
	// Detached write context must commit pre-dispatch Delete even when caller ctx is cancelled.
	if _, err := strictRepo.Snapshot(context.Background(), tempDelID); !errors.Is(err, store.ErrExecutionRequestNotFound) {
		t.Fatalf("Delete under cancelled ctx failed to delete row: err=%v", err)
	}
	pgReceipts.ReleaseIdempotency(cancelledCtx, tempRelID)
	relSnap, err := strictRepo.Snapshot(context.Background(), tempRelID)
	// Detached write context must clear idempotency_key_hash even when caller ctx is cancelled.
	if err != nil || relSnap.IdempotencyKeyHash != nil {
		t.Fatalf("ReleaseIdempotency under cancelled ctx failed to clear hash: %+v (err=%v)", relSnap, err)
	}

	// 2. MAJOR #6 & MINOR #7: Transient DB errors on GetForPrincipal return 503 (NOT 404); corrupt CanonicalInput fails closed!
	okResp := doJSON(t, router, http.MethodPost, "/v1/execute", "tok-drain", map[string]string{
		"Idempotency-Key": "valid-for-get-tests",
	}, map[string]any{
		"operation": "billing-ops:refundInvoice",
		"input":     map[string]any{"invoiceId": "inv_ok", "reason": "normal"},
	})
	var okReceipt RuntimeExecutionReceipt
	_ = json.Unmarshal(okResp.Body.Bytes(), &okReceipt)
	okHandleHdr := map[string]string{"X-Execution-Read-Handle": okReceipt.ReadHandle}

	// Inject transient DB error -> BOTH GET and rerun must return 503 runtime_unavailable with retryable:true!
	strictRepo.mu.Lock()
	strictRepo.failGet = errors.New("postgres read timeout")
	strictRepo.mu.Unlock()

	getOutage := doJSON(t, router, http.MethodGet, "/v1/executions/"+okReceipt.ExecutionID.String(), "tok-drain", okHandleHdr, nil)
	// Transient DB read failures on GET must surface retryable 503 rather than masking as 404.
	if getOutage.Code != http.StatusServiceUnavailable || !strings.Contains(getOutage.Body.String(), `"retryable":true`) {
		t.Fatalf("GET on DB outage = %d / %s, want 503 retryable:true", getOutage.Code, getOutage.Body.String())
	}
	rerunOutage := doJSON(t, router, http.MethodPost, "/v1/executions/"+okReceipt.ExecutionID.String()+"/rerun", "tok-drain", map[string]string{
		"X-Execution-Read-Handle": okReceipt.ReadHandle,
		"Idempotency-Key":         "rerun-outage",
	}, map[string]any{})
	// Transient DB read failures on rerun must likewise return retryable 503 rather than 404.
	if rerunOutage.Code != http.StatusServiceUnavailable || !strings.Contains(rerunOutage.Body.String(), `"retryable":true`) {
		t.Fatalf("rerun on DB outage = %d / %s, want 503 retryable:true", rerunOutage.Code, rerunOutage.Body.String())
	}

	// Clear outage and corrupt persisted CanonicalInput -> GetForPrincipal must fail closed (503), never substitute `{}`!
	strictRepo.mu.Lock()
	strictRepo.failGet = nil
	strictRepo.byID[okReceipt.ExecutionID].CanonicalInput = []byte("{corrupted")
	strictRepo.mu.Unlock()
	corruptGet := doJSON(t, router, http.MethodGet, "/v1/executions/"+okReceipt.ExecutionID.String(), "tok-drain", okHandleHdr, nil)
	// Corrupt persisted canonical_input must fail closed instead of substituting an empty object.
	if corruptGet.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET on corrupted canonical_input = %d / %s, want 503 fail-closed", corruptGet.Code, corruptGet.Body.String())
	}

	// 3. MAJOR #5: Prefer: respond-async tracked by handler.Stop(ctx) -> Stop cancels run AND waits for durable indeterminate commit!
	asyncResp := doJSON(t, router, http.MethodPost, "/v1/execute", "tok-drain", map[string]string{
		"Idempotency-Key": "async-drain-key",
		"Prefer":          "respond-async",
	}, map[string]any{
		"operation": "billing-ops:refundInvoice",
		"input":     map[string]any{"invoiceId": "inv_drain", "reason": "shutdown", "waitFor": "async-stop"},
	})
	// Expect async submission to return 202 Accepted before entering background execution.
	if asyncResp.Code != http.StatusAccepted {
		t.Fatalf("async submit = %d / %s, want 202", asyncResp.Code, asyncResp.Body.String())
	}
	var asyncPending RuntimeExecutionReceipt
	_ = json.Unmarshal(asyncResp.Body.Bytes(), &asyncPending)
	<-asyncStarted

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopCancel()
	// Stop must drain the in-flight async execution cleanly within the shutdown deadline.
	if err := handler.Stop(stopCtx); err != nil {
		t.Fatalf("handler.Stop returned error: %v", err)
	}

	// Immediately after Stop returns, the async receipt MUST already be durably committed as indeterminate!
	drainedRec, err := strictRepo.Snapshot(context.Background(), asyncPending.ExecutionID)
	// Confirm Stop waited for the detached-context indeterminate commit before returning.
	if err != nil || drainedRec.Status != store.ExecutionRequestStatusIndeterminate {
		t.Fatalf("async receipt after Stop = %+v (err=%v), want durable indeterminate", drainedRec, err)
	}

	// New async executions submitted after Stop fail closed with 503 and leave no dangling reservation!
	postStopResp := doJSON(t, router, http.MethodPost, "/v1/execute", "tok-drain", map[string]string{
		"Idempotency-Key": "async-after-stop",
		"Prefer":          "respond-async",
	}, map[string]any{
		"operation": "billing-ops:refundInvoice",
		"input":     map[string]any{"invoiceId": "inv_after", "reason": "late"},
	})
	// Post-shutdown async submissions must be rejected fail-closed with 503.
	if postStopResp.Code != http.StatusServiceUnavailable {
		t.Fatalf("async submit after Stop = %d / %s, want 503", postStopResp.Code, postStopResp.Body.String())
	}
}

// TestRuntimeExecutionReceiptStoreCapacityEvictionProtectsActiveAndIndeterminateFences covers MINOR #9:
// proves LRU capacity pressure evicts completed/failed receipts while preserving active and indeterminate fences.
func TestRuntimeExecutionReceiptStoreCapacityEvictionProtectsActiveAndIndeterminateFences(t *testing.T) {
	receiptStore := NewRuntimeExecutionReceiptStore(2, time.Hour, time.Now)
	principalID := uuid.New()

	// Entry 1: oldest entry, settled as indeterminate (MUST NOT be evicted under capacity pressure).
	indetID := uuid.New()
	_, _, err := receiptStore.ReserveOrReplay(context.Background(), &storedRuntimeExecution{
		receipt:          RuntimeExecutionReceipt{ExecutionID: indetID, Operation: "acme:op", Status: runtimeStatusRunning, IdempotencyKey: "k-indet"},
		principalID:      principalID,
		scopeFingerprint: "scope-cap",
		requestHash:      "h-indet",
	})
	// Require clean reservation of the oldest indeterminate fence entry.
	if err != nil {
		t.Fatalf("reserve indet: %v", err)
	}
	receiptStore.Complete(context.Background(), indetID, runtimeStatusIndeterminate, 504, nil, nil, nil, nil, &RuntimeExecutionErrorDetail{Code: "upstream_timeout", Message: "timeout"}, nil, time.Now().UTC())

	// Entry 2: completed entry (eligible for capacity eviction).
	compID := uuid.New()
	_, _, err = receiptStore.ReserveOrReplay(context.Background(), &storedRuntimeExecution{
		receipt:          RuntimeExecutionReceipt{ExecutionID: compID, Operation: "acme:op", Status: runtimeStatusRunning, IdempotencyKey: "k-comp"},
		principalID:      principalID,
		scopeFingerprint: "scope-cap",
		requestHash:      "h-comp",
	})
	// Require clean reservation of the completed receipt entry.
	if err != nil {
		t.Fatalf("reserve comp: %v", err)
	}
	receiptStore.Complete(context.Background(), compID, runtimeStatusCompleted, 200, json.RawMessage(`{"ok":true}`), nil, nil, nil, nil, nil, time.Now().UTC())

	// Entry 3 triggers capacity eviction (cap == 2): compID must be evicted while indetID survives!
	thirdID := uuid.New()
	_, _, err = receiptStore.ReserveOrReplay(context.Background(), &storedRuntimeExecution{
		receipt:          RuntimeExecutionReceipt{ExecutionID: thirdID, Operation: "acme:op", Status: runtimeStatusRunning, IdempotencyKey: "k-third"},
		principalID:      principalID,
		scopeFingerprint: "scope-cap",
		requestHash:      "h-third",
	})
	// Require clean reservation of the capacity-overflow entry.
	if err != nil {
		t.Fatalf("reserve third: %v", err)
	}

	// Eviction must reclaim the completed receipt first when capacity is exceeded.
	if _, ok := receiptStore.Snapshot(context.Background(), compID); ok {
		t.Fatal("expected completed entry to be evicted under capacity pressure")
	}
	// Indeterminate fences must survive capacity eviction to prevent duplicate side effects.
	if _, ok := receiptStore.Snapshot(context.Background(), indetID); !ok {
		t.Fatal("indeterminate fence was evicted under capacity pressure")
	}
	// Newly admitted active running entry must remain stored intact.
	if _, ok := receiptStore.Snapshot(context.Background(), thirdID); !ok {
		t.Fatal("active running entry was unexpectedly missing")
	}
}
