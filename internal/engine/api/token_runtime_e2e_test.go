package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/apptokeninvalidation"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/executionappvm/qjswasm"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// e2eTokenRuntimeStore combines durable execution-token storage, encrypted bucket secrets,
// workspace service contracts, and deployed capability App bundles for full in-process E2E tests.
type e2eTokenRuntimeStore struct {
	*inMemoryExecutionTokenStore
	store.ServiceContractSnapshotStore
	store.ExecutionGrantStore
	mu        sync.Mutex
	grants    map[string]*store.ExecutionGrant
	secrets   map[uuid.UUID]map[string]store.WorkspaceSecret
	services  []store.WorkspaceService
	versions  map[uuid.UUID][]store.WorkspaceServiceVersion
	metadata  map[uuid.UUID]*fusedobject.ServiceMetadata
	endpoints map[uuid.UUID][]fusedobject.Endpoint
	webhooks  map[uuid.UUID][]fusedobject.Webhook
	apps      []sandbox.CapabilityAppSnapshot
}

// GetExecutionGrant resolves a seeded E2E Execution Grant by UUID or name for static token issuance.
func (s *e2eTokenRuntimeStore) GetExecutionGrant(_ context.Context, ref string) (*store.ExecutionGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok := s.grants[ref]
	// Reject unrecognized Grant refs fail-closed.
	if !ok {
		return nil, store.ErrExecutionGrantNotFound
	}
	copied := *g
	return &copied, nil
}

var (
	_ store.ExecutionTokenStore                       = (*e2eTokenRuntimeStore)(nil)
	_ store.ServiceContractSnapshotStore              = (*e2eTokenRuntimeStore)(nil)
	_ store.ServiceContractWebhookSelectionBatchStore = (*e2eTokenRuntimeStore)(nil)
	_ sandbox.CapabilityAppCatalogStore               = (*e2eTokenRuntimeStore)(nil)
)

// GetAppRuntime panics unconditionally to enforce that Fused v1 token runtime paths never query legacy AppRuntime rows.
func (s *e2eTokenRuntimeStore) GetAppRuntime(_ context.Context, _ uuid.UUID) (*store.AppRuntime, error) {
	panic("Fused v1 token runtime must never invoke GetAppRuntime")
}

// GetFirstCompleteSecretSet returns encrypted credentials strictly from the exact requested bucketID.
func (s *e2eTokenRuntimeStore) GetFirstCompleteSecretSet(
	_ context.Context,
	bucketID, _ uuid.UUID,
	alternatives []store.SecretKeyAlternative,
) ([]store.WorkspaceSecret, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bucketSecrets := s.secrets[bucketID]
	for _, alt := range alternatives {
		var matched []store.WorkspaceSecret
		complete := true
		for _, reqKey := range alt.Required {
			sec, ok := bucketSecrets[reqKey]
			// Reject this auth alternative as soon as any required secret key is absent from bucketID.
			if !ok {
				complete = false
				break
			}
			matched = append(matched, sec)
		}
		// Return the first complete secret set found strictly inside bucketID.
		if complete {
			return matched, nil
		}
	}
	return nil, nil
}

// ListWorkspaceBindingsForExecution returns no extra workspace connection bindings for the E2E API-key service.
func (s *e2eTokenRuntimeStore) ListWorkspaceBindingsForExecution(_ context.Context, _, _, _ uuid.UUID, _, _ string) ([]store.WorkspaceConnectionBinding, error) {
	return nil, nil
}

// ListWorkspaceServices returns active workspace services for FlatCatalogResolver resolution.
func (s *e2eTokenRuntimeStore) ListWorkspaceServices(_ context.Context, _ []string) ([]store.WorkspaceService, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]store.WorkspaceService(nil), s.services...), nil
}

// ListWorkspaceServiceVersionsForServices returns enabled workspace service versions grouped by serviceID.
func (s *e2eTokenRuntimeStore) ListWorkspaceServiceVersionsForServices(_ context.Context, ids []uuid.UUID) (map[uuid.UUID][]store.WorkspaceServiceVersion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[uuid.UUID][]store.WorkspaceServiceVersion, len(ids))
	for _, id := range ids {
		out[id] = append([]store.WorkspaceServiceVersion(nil), s.versions[id]...)
	}
	return out, nil
}

// GetServiceContractMetadata returns the compiled ServiceMetadata for one service version.
func (s *e2eTokenRuntimeStore) GetServiceContractMetadata(_ context.Context, _, verID uuid.UUID) (*fusedobject.ServiceMetadata, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	meta, ok := s.metadata[verID]
	// Return standard not-found sentinel when no contract snapshot exists for verID.
	if !ok {
		return nil, store.ErrServiceContractSnapshotNotFound
	}
	copied := *meta
	return &copied, nil
}

// GetServiceContractEndpointByName returns one named endpoint from the compiled service contract.
func (s *e2eTokenRuntimeStore) GetServiceContractEndpointByName(_ context.Context, _, verID uuid.UUID, name string) (*fusedobject.Endpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ep := range s.endpoints[verID] {
		// Match exact operation name case-sensitively per flat-catalog contract rules.
		if ep.Name == name {
			copied := ep
			return &copied, nil
		}
	}
	return nil, store.ErrServiceContractEndpointNotFound
}

// ListServiceContractOperations returns all compiled operations for one service version.
func (s *e2eTokenRuntimeStore) ListServiceContractOperations(_ context.Context, _, verID uuid.UUID) ([]fusedobject.Endpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	eps, ok := s.endpoints[verID]
	// Return standard not-found sentinel when the service version has no contract snapshot.
	if !ok {
		return nil, store.ErrServiceContractSnapshotNotFound
	}
	return append([]fusedobject.Endpoint(nil), eps...), nil
}

// ListServiceContractWebhooksForSelections returns inbound provider webhook schemas for catalog projection.
func (s *e2eTokenRuntimeStore) ListServiceContractWebhooksForSelections(_ context.Context, selections []store.ServiceContractWebhookSelection) ([]store.ServiceContractWebhookMatch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var matches []store.ServiceContractWebhookMatch
	for _, sel := range selections {
		for _, wh := range s.webhooks[sel.ServiceVersionID] {
			matches = append(matches, store.ServiceContractWebhookMatch{
				SelectionIndex: sel.SelectionIndex,
				Webhook:        wh,
			})
		}
	}
	return matches, nil
}

// ListCapabilityApps exposes deployed capability App snapshots to FlatCatalogResolver.
func (s *e2eTokenRuntimeStore) ListCapabilityApps(_ context.Context) ([]sandbox.CapabilityAppSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sandbox.CapabilityAppSnapshot(nil), s.apps...), nil
}

// e2eExecutionTokenRevoker mirrors ExecutionTokenRevokerService ordering: commit DB cascade revocation,
// then synchronously invoke the real FanoutInvalidator(validator, mcpHandler, eventStreamHandler).
type e2eExecutionTokenRevoker struct {
	repo        store.ExecutionTokenRepository
	invalidator apptokeninvalidation.Invalidator
}

// RevokeToken commits parent+child cascade revocation in storage before invoking local fanout teardown.
func (r *e2eExecutionTokenRevoker) RevokeToken(ctx context.Context, tokenID uuid.UUID) (*store.ExecutionTokenRevocation, error) {
	rev, err := r.repo.RevokeToken(ctx, tokenID)
	// Never evict caches or close live streams when storage revocation fails.
	if err != nil {
		return nil, err
	}
	r.invalidator.InvalidateToken(rev.TokenID)
	return rev, nil
}

// encryptE2EBucketSecret encrypts a plaintext API key using store envelope encryption for realistic decryption.
func encryptE2EBucketSecret(t *testing.T, masterKey []byte, bucketID, serviceID uuid.UUID, keyName, plaintext string) store.WorkspaceSecret {
	t.Helper()
	wrappedDEK, dek, err := store.WrapDEK(masterKey)
	// Abort setup if DEK wrapping fails unexpectedly.
	if err != nil {
		t.Fatalf("WrapDEK: %v", err)
	}
	encVal, err := store.EncryptWithDEK(dek, plaintext)
	// Abort setup if value encryption fails unexpectedly.
	if err != nil {
		t.Fatalf("EncryptWithDEK: %v", err)
	}
	return store.WorkspaceSecret{
		ID:             uuid.New(),
		BucketID:       bucketID,
		ServiceID:      serviceID,
		KeyName:        keyName,
		EncryptedValue: encVal,
		EncryptedDEK:   wrappedDEK,
	}
}

// fakeAcmeBillingServer encapsulates a realistic loopback Acme Billing API verifying X-Acme-Key from billing-prod.
type fakeAcmeBillingServer struct {
	server        *httptest.Server
	listHits      atomic.Int32
	getHits       atomic.Int32
	refundHits    atomic.Int32
	mu            sync.Mutex
	lastRefundReq map[string]any
}

// startFakeAcmeBillingServer launches the loopback Acme Billing provider implementing list, get, and refund routes.
func startFakeAcmeBillingServer(t *testing.T, expectedAPIKey string) *fakeAcmeBillingServer {
	t.Helper()
	fake := &fakeAcmeBillingServer{}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Reject any call that does not carry the exact decrypted API key from the billing-prod bucket.
		if r.Header.Get("X-Acme-Key") != expectedAPIKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_api_key"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// Serve the three Acme Billing OpenAPI paths matching fused-demo/fused/specs/acme-billing.yaml.
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/invoices":
			fake.listHits.Add(1)
			_, _ = w.Write([]byte(`{"items":[{"id":"inv_open_1","amountCents":1500,"status":"open"},{"id":"inv_open_2","amountCents":2500,"status":"open"}]}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/invoices/") && !strings.HasSuffix(r.URL.Path, "/refund"):
			fake.getHits.Add(1)
			invoiceID := strings.TrimPrefix(r.URL.Path, "/v1/invoices/")
			_, _ = fmt.Fprintf(w, `{"id":%q,"customerEmail":"billing@acme.test","amountCents":7500,"status":"paid"}`, invoiceID)
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/invoices/") && strings.HasSuffix(r.URL.Path, "/refund"):
			fake.refundHits.Add(1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			fake.mu.Lock()
			fake.lastRefundReq = body
			fake.mu.Unlock()
			_, _ = w.Write([]byte(`{"refundId":"re_e2e_9001","status":"succeeded"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not_found"}`))
		}
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

// buildE2EAcmeBillingStore seeds the billing-prod bucket, Acme Billing OpenAPI contract, and real billing-ops WASM bundle.
func buildE2EAcmeBillingStore(
	t *testing.T,
	qjsEng *qjswasm.Engine,
	masterKey []byte,
	acmeBaseURL, acmeSecret string,
) (*e2eTokenRuntimeStore, uuid.UUID, uuid.UUID) {
	t.Helper()
	billingProdBucket := store.Bucket{ID: uuid.New(), Name: "billing-prod", IsDefault: true}
	acmeServiceID := uuid.New()
	acmeVersionID := uuid.New()
	billingOpsFamilyID := uuid.New()
	billingOpsAppID := uuid.New()

	bundleBytes, err := os.ReadFile(filepath.Join("..", "executionappvm", "testdata", "billing_ops.bundle.js"))
	// Require the real compiler-built billing_ops.bundle.js fixture for end-to-end QuickJS WASM execution.
	if err != nil {
		t.Fatalf("read billing_ops.bundle.js: %v", err)
	}
	manifest, err := qjsEng.InspectCapabilityAppSource(context.Background(), bundleBytes)
	// Inspect the real bundle inside QuickJS WASM to obtain its sealed v1 CapabilityAppManifest.
	if err != nil {
		t.Fatalf("InspectCapabilityAppSource(billing_ops): %v", err)
	}
	manifestRaw, err := json.Marshal(manifest)
	// Abort setup if manifest serialization fails unexpectedly.
	if err != nil {
		t.Fatalf("marshal billing_ops manifest: %v", err)
	}

	baseTokenStore := newInMemoryExecutionTokenStore(billingProdBucket)
	baseTokenStore.registerService(acmeServiceID, "acme-billing")

	apiKeyAuth := fusedobject.AuthConfigs{{
		Name:     "acme_api_key",
		Type:     "api_key",
		Location: "header",
		KeyName:  "X-Acme-Key",
	}}
	apiKeyReq := authrouting.Requirements{{Schemes: []authrouting.Requirement{{Scheme: "acme_api_key"}}}}

	e2eStore := &e2eTokenRuntimeStore{
		inMemoryExecutionTokenStore: baseTokenStore,
		grants:                      map[string]*store.ExecutionGrant{},
		secrets: map[uuid.UUID]map[string]store.WorkspaceSecret{
			billingProdBucket.ID: {
				"acme_api_key": encryptE2EBucketSecret(t, masterKey, billingProdBucket.ID, acmeServiceID, "acme_api_key", acmeSecret),
			},
		},
		services: []store.WorkspaceService{{
			ServiceID:   acmeServiceID,
			ServiceSlug: "acme-billing",
		}},
		versions: map[uuid.UUID][]store.WorkspaceServiceVersion{
			acmeServiceID: {{
				ID:               uuid.New(),
				ServiceID:        acmeServiceID,
				Version:          "1.0.0",
				ServiceVersionID: acmeVersionID,
				Status:           "active",
			}},
		},
		metadata: map[uuid.UUID]*fusedobject.ServiceMetadata{
			acmeVersionID: {
				ID:               acmeServiceID,
				ServiceVersionID: acmeVersionID,
				Name:             "Acme Billing",
				BaseURL:          acmeBaseURL,
				AuthConfigs:      apiKeyAuth,
			},
		},
		endpoints: map[uuid.UUID][]fusedobject.Endpoint{
			acmeVersionID: {
				{
					ID:          uuid.New(),
					Name:        "listInvoices",
					Description: "List customer invoices.",
					Method:      "GET",
					Path:        "/v1/invoices",
					Parameters:  fusedobject.Parameters{{Name: "status", In: "query", Required: false, Type: "string"}},
					Responses: fusedobject.Responses{
						"200": {Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}}},
					},
					SecurityRequirements: apiKeyReq,
				},
				{
					ID:          uuid.New(),
					Name:        "getInvoice",
					Description: "Get one invoice by ID.",
					Method:      "GET",
					Path:        "/v1/invoices/{invoiceId}",
					Parameters:  fusedobject.Parameters{{Name: "invoiceId", In: "path", Required: true, Type: "string"}},
					Responses: fusedobject.Responses{
						"200": {Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}}},
					},
					SecurityRequirements: apiKeyReq,
				},
				{
					ID:          uuid.New(),
					Name:        "createRefund",
					Description: "Issue a refund for an invoice.",
					Method:      "POST",
					Path:        "/v1/invoices/{invoiceId}/refund",
					Parameters:  fusedobject.Parameters{{Name: "invoiceId", In: "path", Required: true, Type: "string"}},
					RequestContent: &fusedobject.RequestContent{
						Required:         true,
						PayloadParameter: "body",
						DefaultMediaType: "application/json",
						Representations: []fusedobject.RequestRepresentation{{
							MediaType:     "application/json",
							Serialization: fusedobject.RequestSerializationJSON,
						}},
					},
					Responses: fusedobject.Responses{
						"200": {Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}}},
					},
					SecurityRequirements: apiKeyReq,
				},
			},
		},
		webhooks: map[uuid.UUID][]fusedobject.Webhook{
			acmeVersionID: {{
				Name:        "invoice.paid",
				Description: "Emitted when an Acme Billing invoice is paid.",
			}},
		},
		apps: []sandbox.CapabilityAppSnapshot{{
			AppFamilyID: billingOpsFamilyID,
			Slug:        "billing-ops",
			Versions: []sandbox.CapabilityAppVersionSnapshot{{
				AppID:   billingOpsAppID,
				Version: "1.0.0",
				Status:  store.AppStatusActive,
				Bundle: &store.UnifiedAppBundle{
					AppID:    billingOpsAppID,
					BundleJS: string(bundleBytes),
					Manifest: manifestRaw,
				},
			}},
		}},
	}
	return e2eStore, billingProdBucket.ID, acmeServiceID
}

// doE2EJSON sends one HTTP request against the live E2E Engine server and returns status, headers, and raw body.
func doE2EJSON(t *testing.T, client *http.Client, method, url string, headers map[string]string, payload any) (int, http.Header, []byte) {
	t.Helper()
	var bodyReader io.Reader
	// Serialize JSON payload only when a request body is provided.
	if payload != nil {
		encoded, err := json.Marshal(payload)
		// Abort test if test payload fails serialization.
		if err != nil {
			t.Fatalf("marshal %s %s payload: %v", method, url, err)
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, url, bodyReader)
	// Abort test if request construction fails.
	if err != nil {
		t.Fatalf("NewRequest %s %s: %v", method, url, err)
	}
	// Attach JSON Content-Type whenever sending a JSON body.
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	// Abort test on unexpected transport failure against the local test server.
	if err != nil {
		t.Fatalf("HTTP %s %s failed: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	// Abort test if response body cannot be read cleanly.
	if err != nil {
		t.Fatalf("read %s %s response: %v", method, url, err)
	}
	return resp.StatusCode, resp.Header, raw
}

// waitForCondition polls check until it returns true or timeout elapses, avoiding fixed sleeps in E2E assertions.
func waitForCondition(t *testing.T, timeout time.Duration, desc string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		// Return immediately as soon as the expected asynchronous state is observed.
		if check() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

// TestFusedV1TokenRuntimeEndToEndLifecycle verifies the entire Fused v1 token-centric runtime
// in-process with real QuickJS WASM, real Go Dispatcher, real FlatCatalogResolver, real CachedExecutionTokenValidator,
// real TokenQuotaLimiter, real TokenMCPHandler, real EventStreamHandler, and real FanoutInvalidator.
func TestFusedV1TokenRuntimeEndToEndLifecycle(t *testing.T) {
	accountID := uuid.New()
	workspaceID := uuid.New()
	masterKey := []byte("01234567890123456789012345678901")
	const acmeSecret = "acme-billing-prod-key-e2e"

	qjsEng, err := qjswasm.NewEngine(context.Background(), 4)
	// Abort immediately when the embedded QuickJS WASM engine fails to start.
	if err != nil {
		t.Fatalf("qjswasm.NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = qjsEng.Close(context.Background()) })

	fakeAcme := startFakeAcmeBillingServer(t, acmeSecret)
	e2eStore, billingProdBucketID, acmeServiceID := buildE2EAcmeBillingStore(t, qjsEng, masterKey, fakeAcme.server.URL, acmeSecret)

	// Wire ALL real production runtime components identically to cmd/engine/cmd/start.go.
	validator := auth.NewExecutionTokenValidator(e2eStore.ExecutionTokens())
	quotaLimiter := auth.NewTokenQuotaLimiter()
	flatCatalog := sandbox.NewFlatCatalogResolver(e2eStore, accountID)
	tokenPhysical := sandbox.NewTokenPhysicalExecutor(e2eStore, masterKey, engine.NewDispatcher(), nil, accountID)
	tokenCapability := sandbox.NewTokenCapabilityExecutor(qjsEng, flatCatalog, tokenPhysical)
	runtimeExecutor := sandbox.NewTokenRuntimeExecutor(flatCatalog, tokenPhysical, tokenCapability, quotaLimiter)
	mcpHandler := sandbox.NewTokenMCPHandler(validator, runtimeExecutor)
	t.Cleanup(mcpHandler.Close)

	eventBroker := newInMemoryEventBroker()
	eventStreamHandler := NewEventStreamHandler(EventStreamConfig{
		AccountID:         accountID,
		Validator:         validator,
		ServiceResolver:   NewStoreEventStreamServiceResolver(e2eStore),
		Broker:            eventBroker,
		KeepaliveInterval: 5 * time.Second,
	})
	// CRITICAL ORDERING: validator MUST be first so cache eviction precedes MCP and SSE hub teardown.
	fanoutInvalidator := apptokeninvalidation.NewFanoutInvalidator(validator, mcpHandler, eventStreamHandler)
	revoker := &e2eExecutionTokenRevoker{
		repo:        e2eStore.ExecutionTokens(),
		invalidator: fanoutInvalidator,
	}

	router := chi.NewRouter()
	// Control routes accept a control actor ONLY when explicitly authenticated via X-Control-Actor.
	router.Group(func(controlRouter chi.Router) {
		controlRouter.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Attach control actor with token.manage and bucket.use only when X-Control-Actor is provided.
				if r.Header.Get("X-Control-Actor") == "admin" {
					snap, _ := accesscontrol.NewAuthorizationSnapshot(1,
						accesscontrol.Grant{Permission: accesscontrol.PermissionTokenManage, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}},
						accesscontrol.Grant{Permission: accesscontrol.PermissionTokenRead, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}},
						accesscontrol.Grant{Permission: accesscontrol.PermissionBucketUse, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: billingProdBucketID}},
					)
					actor := accesscontrol.Actor{
						AccountID:     accountID,
						WorkspaceID:   workspaceID,
						SubjectID:     uuid.New(),
						Kind:          accesscontrol.SubjectUser,
						Authorization: snap,
					}
					r = r.WithContext(accesscontrol.ContextWithActor(r.Context(), actor))
				}
				next.ServeHTTP(w, r)
			})
		})
		MountExecutionGrantControlRoutes(controlRouter, ExecutionGrantControlDeps{Store: e2eStore})
		MountExecutionTokenControlRoutes(controlRouter, e2eStore, revoker)
	})
	MountExecutionTokenRuntimeRoutes(router, e2eStore, validator)
	MountTokenRuntimeRoutes(router, TokenRuntimeHandlerDeps{
		Validator: validator,
		Executor:  runtimeExecutor,
	})
	sandbox.MountTokenMCPRoutes(router, mcpHandler)
	MountEventStreamRoutes(router, eventStreamHandler)

	engineSrv := httptest.NewServer(router)
	defer engineSrv.Close()
	client := engineSrv.Client()
	controlHeaders := map[string]string{"X-Control-Actor": "admin"}

	// Step 1: Seed an approved Execution Grant allowing static tokens + delegation, then mint root static token via POST /v1/grants/{id}/tokens.
	grantID := uuid.New()
	seededGrant := &store.ExecutionGrant{
		ID:              grantID,
		PrincipalID:     uuid.New(),
		Name:            "billing-parent-grant",
		ApprovalStatus:  store.ExecutionGrantApproved,
		GrantRev:        1,
		DefaultBucketID: &billingProdBucketID,
		AllowedOperations: []string{
			"acme-billing:getInvoice",
			"acme-billing:listInvoices",
			"billing-ops:refundInvoice",
			"billing-ops:summarizeOpenInvoices",
		},
		AllowedEvents:     []string{"acme-billing:invoice.paid"},
		AllowedTransports: []string{auth.ExecutionTransportRuntime, auth.ExecutionTransportMCP, auth.ExecutionTransportWebhooks},
		BindingMode:       store.ExecutionTokenBindingDynamic,
		ActorMode:         store.ExecutionGrantActorNone,
		DefaultTTLSec:     900,
		MaxTTLSec:         3600,
		AllowStaticTokens: true,
		CanDelegate:       true,
	}
	e2eStore.mu.Lock()
	e2eStore.grants[grantID.String()] = seededGrant
	e2eStore.grants[seededGrant.Name] = seededGrant
	e2eStore.mu.Unlock()

	status, _, body := doE2EJSON(t, client, http.MethodPost, engineSrv.URL+"/v1/grants/"+grantID.String()+"/tokens", controlHeaders, GrantStaticTokenCreateRequest{
		Name: "billing-parent-root",
	})
	if status != http.StatusCreated {
		t.Fatalf("step 1 mint root token = %d / %s, want 201", status, body)
	}
	var parentResp ExecutionTokenResponse
	if err := json.Unmarshal(body, &parentResp); err != nil {
		t.Fatalf("unmarshal parent token response: %v", err)
	}
	if parentResp.ID == uuid.Nil || !strings.HasPrefix(parentResp.Token, auth.RootExecutionTokenPrefix) {
		t.Fatalf("unexpected parent token response: id=%s token=%q", parentResp.ID, parentResp.Token)
	}

	// Step 2: Mint depth-1 Substitute Token via POST /v1/tokens/substitute authenticated strictly by parent Bearer token.
	rpm10 := 10
	status, _, body = doE2EJSON(t, client, http.MethodPost, engineSrv.URL+"/v1/tokens/substitute", map[string]string{
		"Authorization": "Bearer " + parentResp.Token,
	}, ExecutionTokenSubstituteRequest{
		Name:         "billing-sub-agent",
		Allow:        []string{"acme-billing:getInvoice", "billing-ops:refundInvoice"},
		Transports:   []string{auth.ExecutionTransportRuntime, auth.ExecutionTransportMCP},
		RateLimitRPM: &rpm10,
	})
	if status != http.StatusCreated {
		t.Fatalf("step 2 mint substitute token = %d / %s, want 201", status, body)
	}
	var subResp ExecutionTokenResponse
	if err := json.Unmarshal(body, &subResp); err != nil {
		t.Fatalf("unmarshal substitute token response: %v", err)
	}
	if subResp.ID == uuid.Nil || !strings.HasPrefix(subResp.Token, auth.SubstituteExecutionTokenPrefix) ||
		subResp.ParentTokenID == nil || *subResp.ParentTokenID != parentResp.ID {
		t.Fatalf("unexpected substitute token response: %+v", subResp)
	}
	subHeaders := map[string]string{"Authorization": "Bearer " + subResp.Token}

	// Step 3: Verify depth-2 substitute attempt returns 403 token_delegation_forbidden.
	status, _, body = doE2EJSON(t, client, http.MethodPost, engineSrv.URL+"/v1/tokens/substitute", subHeaders, ExecutionTokenSubstituteRequest{
		Name:       "billing-grandchild-denied",
		Allow:      []string{"acme-billing:getInvoice"},
		Transports: []string{auth.ExecutionTransportRuntime},
	})
	if status != http.StatusForbidden || !strings.Contains(string(body), "token_delegation_forbidden") {
		t.Fatalf("step 3 depth-2 substitute = %d / %s, want 403 token_delegation_forbidden", status, body)
	}

	// Step 4: Call GET /v1/catalog with substitute token -> ONLY acme-billing:getInvoice & billing-ops:refundInvoice.
	status, _, body = doE2EJSON(t, client, http.MethodGet, engineSrv.URL+"/v1/catalog", subHeaders, nil)
	if status != http.StatusOK {
		t.Fatalf("step 4 GET /v1/catalog = %d / %s, want 200", status, body)
	}
	var catalogResp sandbox.CatalogResponse
	if err := json.Unmarshal(body, &catalogResp); err != nil {
		t.Fatalf("unmarshal catalog response: %v", err)
	}
	if len(catalogResp.Operations) != 2 ||
		catalogResp.Operations[0].Operation != "acme-billing:getInvoice" ||
		catalogResp.Operations[1].Operation != "billing-ops:refundInvoice" {
		t.Fatalf("step 4 unexpected catalog operations: %+v", catalogResp.Operations)
	}
	if strings.Contains(string(body), "createRefund") || strings.Contains(string(body), "listInvoices") || strings.Contains(string(body), "summarizeOpenInvoices") {
		t.Fatalf("step 4 catalog leaked private or ungranted operations: %s", body)
	}

	// Step 5: Call POST /v1/execute (acme-billing:getInvoice) -> hits fake Acme Billing directly in Go (zero JS workers).
	status, _, body = doE2EJSON(t, client, http.MethodPost, engineSrv.URL+"/v1/execute", subHeaders, map[string]any{
		"operation": "acme-billing:getInvoice",
		"input":     map[string]any{"invoiceId": "inv_100"},
	})
	if status != http.StatusOK {
		t.Fatalf("step 5 native execute = %d / %s, want 200", status, body)
	}
	var nativeReceipt RuntimeExecutionReceipt
	if err := json.Unmarshal(body, &nativeReceipt); err != nil {
		t.Fatalf("unmarshal native receipt: %v", err)
	}
	if nativeReceipt.Status != runtimeStatusCompleted || nativeReceipt.Kind != string(sandbox.FlatCatalogKindService) ||
		!strings.Contains(string(nativeReceipt.Output), `"id":"inv_100"`) {
		t.Fatalf("step 5 unexpected native receipt: %+v output=%s", nativeReceipt, nativeReceipt.Output)
	}
	// Verify internal control-plane identifiers are never exposed on runtime execution responses.
	var nativeRaw map[string]any
	if err := json.Unmarshal(body, &nativeRaw); err != nil {
		t.Fatalf("unmarshal native receipt raw JSON: %v", err)
	}
	for _, hiddenField := range []string{"bucket_id", "grant_id", "token_id", "parent_token_id", "auth_connection_id"} {
		if _, leaked := nativeRaw[hiddenField]; leaked {
			t.Fatalf("step 5 native receipt leaked internal field %q: %s", hiddenField, body)
		}
	}
	// Confirm native service execution bypassed QuickJS WASM completely.
	if fakeAcme.getHits.Load() != 1 || tokenCapability.CacheStats().Compiles != 0 {
		t.Fatalf("step 5 expected 1 direct provider hit and 0 JS compiles, got hits=%d compiles=%d",
			fakeAcme.getHits.Load(), tokenCapability.CacheStats().Compiles)
	}

	// Step 6: Call POST /v1/execute (billing-ops:refundInvoice) -> REAL QuickJS WASM + privilege attenuation + read_handle.
	capHeaders := map[string]string{
		"Authorization":   "Bearer " + subResp.Token,
		"Idempotency-Key": "e2e-refund-inv-100",
	}
	status, _, body = doE2EJSON(t, client, http.MethodPost, engineSrv.URL+"/v1/execute", capHeaders, map[string]any{
		"operation": "billing-ops:refundInvoice",
		"input":     map[string]any{"invoiceId": "inv_100", "reason": "duplicate billing"},
	})
	if status != http.StatusOK {
		t.Fatalf("step 6 capability execute = %d / %s, want 200", status, body)
	}
	var capReceipt RuntimeExecutionReceipt
	if err := json.Unmarshal(body, &capReceipt); err != nil {
		t.Fatalf("unmarshal capability receipt: %v", err)
	}
	if capReceipt.Status != runtimeStatusCompleted || capReceipt.Kind != string(sandbox.FlatCatalogKindApp) ||
		capReceipt.ReadHandle == "" {
		t.Fatalf("step 6 unexpected capability receipt metadata: %+v", capReceipt)
	}
	// Verify internal control-plane identifiers are never exposed on capability execution responses.
	var capRaw map[string]any
	if err := json.Unmarshal(body, &capRaw); err != nil {
		t.Fatalf("unmarshal capability receipt raw JSON: %v", err)
	}
	for _, hiddenField := range []string{"bucket_id", "grant_id", "token_id", "parent_token_id", "auth_connection_id"} {
		if _, leaked := capRaw[hiddenField]; leaked {
			t.Fatalf("step 6 capability receipt leaked internal field %q: %s", hiddenField, body)
		}
	}
	var refundOut map[string]any
	if err := json.Unmarshal(capReceipt.Output, &refundOut); err != nil {
		t.Fatalf("unmarshal refundInvoice output: %v (%s)", err, capReceipt.Output)
	}
	if refundOut["invoiceId"] != "inv_100" || refundOut["customerEmail"] != "billing@acme.test" ||
		refundOut["refundId"] != "re_e2e_9001" || refundOut["status"] != "succeeded" {
		t.Fatalf("step 6 unexpected Zod-validated refund output: %+v", refundOut)
	}
	fakeAcme.mu.Lock()
	refundAmount := fakeAcme.lastRefundReq["amountCents"]
	fakeAcme.mu.Unlock()
	if fakeAcme.getHits.Load() != 2 || fakeAcme.refundHits.Load() != 1 || refundAmount != float64(7500) {
		t.Fatalf("step 6 expected attenuated getInvoice+createRefund(amount=7500), got get=%d refund=%d amount=%v",
			fakeAcme.getHits.Load(), fakeAcme.refundHits.Load(), refundAmount)
	}
	// Verify the minted read_handle retrieves the exact completed receipt via GET /v1/executions/{id}.
	readStatus, _, readBody := doE2EJSON(t, client, http.MethodGet,
		engineSrv.URL+"/v1/executions/"+capReceipt.ExecutionID.String(),
		map[string]string{
			"Authorization":           "Bearer " + subResp.Token,
			"X-Execution-Read-Handle": capReceipt.ReadHandle,
		}, nil)
	if readStatus != http.StatusOK || !strings.Contains(string(readBody), `"re_e2e_9001"`) {
		t.Fatalf("step 6 GET /v1/executions/{id} = %d / %s, want 200 with refund receipt", readStatus, readBody)
	}

	// Step 7: Call POST /v1/execute (acme-billing:createRefund) directly -> 403 token_operation_forbidden.
	status, _, body = doE2EJSON(t, client, http.MethodPost, engineSrv.URL+"/v1/execute", subHeaders, map[string]any{
		"operation": "acme-billing:createRefund",
		"input":     map[string]any{"invoiceId": "inv_100", "body": map[string]any{"reason": "direct bypass", "amountCents": 7500}},
	})
	if status != http.StatusForbidden || !strings.Contains(string(body), "token_operation_forbidden") {
		t.Fatalf("step 7 direct createRefund = %d / %s, want 403 token_operation_forbidden", status, body)
	}
	if fakeAcme.refundHits.Load() != 1 {
		t.Fatalf("step 7 direct forbidden call hit upstream createRefund: hits=%d", fakeAcme.refundHits.Load())
	}

	// Step 8: Connect via POST /mcp (initialize -> search_docs -> execute billing-ops:refundInvoice & deny createRefund).
	status, hdrs, body := doE2EJSON(t, client, http.MethodPost, engineSrv.URL+"/mcp", subHeaders, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": "2025-03-26"},
	})
	if status != http.StatusOK {
		t.Fatalf("step 8 MCP initialize = %d / %s, want 200", status, body)
	}
	mcpSessionID := hdrs.Get("Mcp-Session-Id")
	if mcpSessionID == "" || !mcpHandler.HasSession(mcpSessionID) {
		t.Fatalf("step 8 expected active Mcp-Session-Id, got %q", mcpSessionID)
	}
	mcpSessionHeaders := map[string]string{
		"Authorization":  "Bearer " + subResp.Token,
		"Mcp-Session-Id": mcpSessionID,
	}

	// MCP search_docs exposes only granted operations and hides private createRefund.
	status, _, body = doE2EJSON(t, client, http.MethodPost, engineSrv.URL+"/mcp", mcpSessionHeaders, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params":  map[string]any{"name": "search_docs", "arguments": map[string]any{}},
	})
	if status != http.StatusOK || !strings.Contains(string(body), "acme-billing:getInvoice") ||
		!strings.Contains(string(body), "billing-ops:refundInvoice") || strings.Contains(string(body), "createRefund") {
		t.Fatalf("step 8 MCP search_docs = %d / %s", status, body)
	}

	// MCP execute billing-ops:refundInvoice reuses cached QuickJS bytecode (zero recompilation) and returns refund JSON.
	status, _, body = doE2EJSON(t, client, http.MethodPost, engineSrv.URL+"/mcp", mcpSessionHeaders, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "execute",
			"arguments": map[string]any{
				"operation":       "billing-ops:refundInvoice",
				"input":           map[string]any{"invoiceId": "inv_200", "reason": "mcp refund"},
				"idempotency_key": "mcp-refund-inv-200",
			},
		},
	})
	if status != http.StatusOK || !strings.Contains(string(body), "re_e2e_9001") || !strings.Contains(string(body), "inv_200") {
		t.Fatalf("step 8 MCP execute refundInvoice = %d / %s", status, body)
	}
	if stats := tokenCapability.CacheStats(); stats.Compiles != 1 || stats.Hits < 1 {
		t.Fatalf("step 8 expected cached WASM Program reuse across HTTP+MCP, got %+v", stats)
	}

	// MCP execute private acme-billing:createRefund is denied with 403 and zero upstream hits.
	status, _, body = doE2EJSON(t, client, http.MethodPost, engineSrv.URL+"/mcp", mcpSessionHeaders, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "execute",
			"arguments": map[string]any{
				"operation": "acme-billing:createRefund",
				"input":     map[string]any{"invoiceId": "inv_200", "body": map[string]any{"reason": "denied"}},
			},
		},
	})
	if status != http.StatusForbidden || fakeAcme.refundHits.Load() != 2 {
		t.Fatalf("step 8 MCP direct createRefund = %d (refundHits=%d), want 403 / 2", status, fakeAcme.refundHits.Load())
	}

	// Step 9: Open live SSE stream on GET /v1/events/stream with parent token, verify live event delivery,
	// then revoke parent via DELETE /v1/tokens/{id} and prove immediate teardown of BOTH parent SSE AND child MCP + 401s.
	sseCtx, sseCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer sseCancel()
	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, engineSrv.URL+"/v1/events/stream", nil)
	if err != nil {
		t.Fatalf("step 9 build SSE request: %v", err)
	}
	sseReq.Header.Set("Authorization", "Bearer "+parentResp.Token)
	sseResp, err := client.Do(sseReq)
	if err != nil {
		t.Fatalf("step 9 connect GET /v1/events/stream: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK || !strings.HasPrefix(sseResp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("step 9 SSE response = %d ct=%q, want 200 text/event-stream", sseResp.StatusCode, sseResp.Header.Get("Content-Type"))
	}

	sseReader := bufio.NewReader(sseResp.Body)
	firstLine, err := sseReader.ReadString('\n')
	if err != nil || !strings.Contains(firstLine, ": connected") {
		t.Fatalf("step 9 expected initial ': connected' SSE comment, got %q (err=%v)", firstLine, err)
	}
	// Publish one bucket-isolated acme-billing:invoice.paid event and verify live delivery before revocation.
	paidSubject, err := messaging.BuildBucketWebhookSubject(accountID, billingProdBucketID, acmeServiceID, messaging.DefaultBucketWebhookName, "invoice.paid")
	if err != nil {
		t.Fatalf("step 9 BuildBucketWebhookSubject: %v", err)
	}
	eventBroker.Publish(EventStreamMessage{
		ID:         "evt_e2e_1",
		Subject:    paidSubject,
		Data:       []byte(`{"invoiceId":"inv_100","status":"paid"}`),
		ReceivedAt: time.Now().UTC(),
	})
	var receivedEvent strings.Builder
	for range 6 {
		line, readErr := sseReader.ReadString('\n')
		if readErr != nil {
			t.Fatalf("step 9 read SSE event frame: %v", readErr)
		}
		receivedEvent.WriteString(line)
		// Stop once the SSE frame's JSON data line has been read.
		if strings.HasPrefix(line, "data:") {
			break
		}
	}
	if !strings.Contains(receivedEvent.String(), "event: invoice.paid") ||
		!strings.Contains(receivedEvent.String(), `"service_slug":"acme-billing"`) ||
		!strings.Contains(receivedEvent.String(), billingProdBucketID.String()) ||
		!strings.Contains(receivedEvent.String(), `"inv_100"`) {
		t.Fatalf("step 9 unexpected SSE event frame: %s", receivedEvent.String())
	}

	// Drain remaining SSE stream concurrently so we observe immediate EOF when parent token is revoked.
	sseClosed := make(chan error, 1)
	go func() {
		_, copyErr := io.Copy(io.Discard, sseReader)
		sseClosed <- copyErr
	}()

	// Revoke root parent token via DELETE /v1/tokens/{parentID}.
	status, _, body = doE2EJSON(t, client, http.MethodDelete, engineSrv.URL+"/v1/tokens/"+parentResp.ID.String(), controlHeaders, nil)
	if status != http.StatusNoContent {
		t.Fatalf("step 9 DELETE /v1/tokens/{parentID} = %d / %s, want 204", status, body)
	}

	// Verify parent SSE stream terminates immediately upon parent revocation.
	select {
	case copyErr := <-sseClosed:
		// EOF (nil from io.Copy) confirms the server closed the SSE handler cleanly.
		if copyErr != nil {
			t.Fatalf("step 9 SSE stream exited with unexpected error: %v", copyErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("step 9 parent SSE stream did not terminate immediately after parent token revocation")
	}
	waitForCondition(t, 2*time.Second, "SSE hub active stream count == 0", func() bool {
		return eventStreamHandler.ActiveStreamCount() == 0
	})

	// Verify active child MCP session terminated immediately upon parent revocation.
	if mcpHandler.HasSession(mcpSessionID) {
		t.Fatal("step 9 child MCP session survived parent token revocation")
	}

	// Verify subsequent substitute calls on BOTH POST /v1/execute and POST /mcp immediately return 401.
	status, _, body = doE2EJSON(t, client, http.MethodPost, engineSrv.URL+"/v1/execute", subHeaders, map[string]any{
		"operation": "acme-billing:getInvoice",
		"input":     map[string]any{"invoiceId": "inv_100"},
	})
	if status != http.StatusUnauthorized {
		t.Fatalf("step 9 post-revocation /v1/execute = %d / %s, want 401", status, body)
	}

	status, _, body = doE2EJSON(t, client, http.MethodPost, engineSrv.URL+"/mcp", mcpSessionHeaders, map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "ping",
	})
	if status != http.StatusUnauthorized {
		t.Fatalf("step 9 post-revocation /mcp (with session) = %d / %s, want 401", status, body)
	}

	status, _, body = doE2EJSON(t, client, http.MethodPost, engineSrv.URL+"/mcp", subHeaders, map[string]any{
		"jsonrpc": "2.0",
		"id":      6,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": "2025-03-26"},
	})
	if status != http.StatusUnauthorized {
		t.Fatalf("step 9 post-revocation /mcp (fresh initialize) = %d / %s, want 401", status, body)
	}
}
