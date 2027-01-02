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
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/retrypolicy"
	"github.com/google/uuid"
)

// publishedServiceTestStore extends nativeExecSecretStore with an in-memory ServiceExtensionStore
// so live executor tests verify fused_published_services overlays and cache invalidation end-to-end.
type publishedServiceTestStore struct {
	*nativeExecSecretStore
	published   []store.PublishedService
	resolveErr  error
	resolveHits atomic.Int32
}

// PublishService stores a validated PublishedService in memory for sandbox tests.
func (s *publishedServiceTestStore) PublishService(_ context.Context, svc store.PublishedService) (*store.PublishedService, error) {
	if err := store.ValidatePublishedService(&svc); err != nil {
		return nil, err
	}
	s.published = append(s.published, svc)
	copied := svc
	return &copied, nil
}

// GetPublishedService fetches an exact (service_ref, version) entry from memory.
func (s *publishedServiceTestStore) GetPublishedService(_ context.Context, serviceRef, version string) (*store.PublishedService, error) {
	for i := range s.published {
		if s.published[i].ServiceRef == serviceRef && s.published[i].Version == version {
			copied := s.published[i]
			return &copied, nil
		}
	}
	return nil, store.ErrPublishedServiceNotFound
}

// ListPublishedServices returns all in-memory published services matching optional serviceRef.
func (s *publishedServiceTestStore) ListPublishedServices(_ context.Context, serviceRef string) ([]store.PublishedService, error) {
	out := make([]store.PublishedService, 0, len(s.published))
	for _, item := range s.published {
		// Return all rows when filter is empty, otherwise match exact ref.
		if serviceRef == "" || item.ServiceRef == serviceRef {
			out = append(out, item)
		}
	}
	return out, nil
}

// ResolveLatestCompatiblePublishedService resolves the latest in-memory entry matching serviceRef.
func (s *publishedServiceTestStore) ResolveLatestCompatiblePublishedService(ctx context.Context, serviceRef, _ string) (*store.PublishedService, error) {
	items, err := s.ListPublishedServices(ctx, serviceRef)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, store.ErrPublishedServiceNotFound
	}
	copied := items[len(items)-1]
	return &copied, nil
}

// ResolvePublishedServiceForParent counts lookups and selects the matching published extension for a parent version.
func (s *publishedServiceTestStore) ResolvePublishedServiceForParent(
	_ context.Context,
	parentServiceID, parentServiceVersionID uuid.UUID,
	serviceSlug string,
) (*store.PublishedService, error) {
	s.resolveHits.Add(1)
	// Return injected database error when testing fail-closed behavior.
	if s.resolveErr != nil {
		return nil, s.resolveErr
	}
	var matching []store.PublishedService
	for _, item := range s.published {
		// Match strictly against exact (parent_service_id, parent_service_version_id).
		if item.ParentServiceID == parentServiceID && item.ParentServiceVersionID == parentServiceVersionID {
			matching = append(matching, item)
		}
	}
	chosen, ok := store.SelectPublishedServiceForParent(matching, serviceSlug)
	// Return ErrPublishedServiceNotFound cleanly when no extension targets this parent version.
	if !ok {
		return nil, store.ErrPublishedServiceNotFound
	}
	return chosen, nil
}

// TestPublishedServiceRuntimePoliciesEnforcedOnNativeAndCapabilityCalls verifies that published service
// default_headers, timeout_ms, retry_config, cache(ttl, { stale, clearedBy }), and per-operation overrides
// take effect on both ExecuteTokenNativeOperation (POST /v1/execute) and executeManifestAuthorizedNativeOperation
// (Capability App fused.call(...)) while querying the store at most once per call.
func TestPublishedServiceRuntimePoliciesEnforcedOnNativeAndCapabilityCalls(t *testing.T) {
	var getInvoiceHits atomic.Int32
	var listInvoicesHits atomic.Int32
	var slowOpHits atomic.Int32
	var observedProfileHeader atomic.Value
	var observedOpHeader atomic.Value

	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observedProfileHeader.Store(r.Header.Get("X-Billing-Profile"))
		observedOpHeader.Store(r.Header.Get("X-Op-Tier"))
		w.Header().Set("Content-Type", "application/json")
		// Dispatch each test endpoint cleanly.
		switch r.URL.Path {
		case "/invoice":
			n := getInvoiceHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"invoice_id": "inv_1", "hit": n})
		case "/refund":
			_ = json.NewEncoder(w).Encode(map[string]any{"refunded": true})
		case "/invoices":
			n := listInvoicesHits.Add(1)
			// Return transient 503 on first attempt to prove published per-op retry(2) succeeds on attempt 2.
			if n == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "temporary"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []string{"inv_1"}, "attempt": n})
		case "/slow":
			slowOpHits.Add(1)
			// Sleep past published per-operation 80ms timeout override to verify execution_timeout enforcement.
			select {
			case <-time.After(400 * time.Millisecond):
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			case <-r.Context().Done():
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer provider.Close()

	accountID := uuid.New()
	serviceID := uuid.New()
	serviceVersionID := uuid.New()
	bucketID := uuid.New()
	teamID := uuid.New()
	masterKey := bytes.Repeat([]byte{0x55}, 32)

	pubStore := &publishedServiceTestStore{
		nativeExecSecretStore: &nativeExecSecretStore{
			secrets: map[uuid.UUID]map[string]store.WorkspaceSecret{
				bucketID: {
					"api_key": encryptTestSecret(t, masterKey, bucketID, serviceID, "api_key", "live-api-key"),
				},
			},
		},
		published: []store.PublishedService{{
			ServiceRef:             "acme-billing-managed",
			Version:                "1.0.1",
			OwnerTeamID:            &teamID,
			ParentServiceID:        serviceID,
			ParentServiceVersionID: serviceVersionID,
			DefaultHeaders: map[string]string{
				"X-Billing-Profile": "managed",
			},
			TimeoutMs: models.IntPtr(5000),
			OperationPolicies: map[string]map[string]any{
				"getInvoice": {
					"defaultHeaders": map[string]string{"X-Op-Tier": "gold"},
					"cache": map[string]any{
						"ttlMs":     60_000,
						"staleMs":   120_000,
						"scope":     "tenant",
						"clearedBy": []string{"createRefund"},
					},
				},
				"listInvoices": {
					"retry": map[string]any{"attempts": 2},
				},
				"slowOp": {
					"timeoutMs": 80,
				},
			},
			SourceHash: "sha256:acme-billing-v101",
		}},
	}

	metadata := &fusedobject.ServiceMetadata{
		ID:               serviceID,
		ServiceVersionID: serviceVersionID,
		BaseURL:          provider.URL,
		AuthConfigs: fusedobject.AuthConfigs{
			{Name: "api_key", Type: "api_key", Location: "header", KeyName: "X-API-Key"},
		},
	}
	makeEndpoint := func(name, method, path string) *fusedobject.Endpoint {
		return &fusedobject.Endpoint{
			ID:     uuid.New(),
			Name:   name,
			Method: method,
			Path:   path,
			Responses: fusedobject.Responses{
				"200": {Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}}},
			},
			SecurityRequirements: authrouting.Requirements{{
				Schemes: []authrouting.Requirement{{Scheme: "api_key"}},
			}},
		}
	}
	epGetInvoice := makeEndpoint("getInvoice", http.MethodGet, "/invoice")
	epCreateRefund := makeEndpoint("createRefund", http.MethodPost, "/refund")
	epListInvoices := makeEndpoint("listInvoices", http.MethodGet, "/invoices")
	epSlowOp := makeEndpoint("slowOp", http.MethodGet, "/slow")

	exec := NewTokenPhysicalExecutor(pubStore, masterKey, engine.NewDispatcher(), nil, accountID)
	opCache := NewOperationCache(OperationCacheConfig{
		Store:     newFakeOperationCacheStore(),
		MasterKey: masterKey,
	})
	exec.SetOperationCache(opCache)
	exec.SetCachePolicyResolver(NewPublishedServiceCachePolicyResolver(pubStore))

	identity := buildTestIdentity(t, store.ExecutionToken{
		DefaultBucketID: &bucketID,
		AllowedOperations: []string{
			"acme-billing:getInvoice",
			"acme-billing:createRefund",
			"acme-billing:listInvoices",
			"acme-billing:slowOp",
		},
		BindingMode: store.ExecutionTokenBindingFixed,
	})

	makeReq := func(op string, ep *fusedobject.Endpoint) TokenNativeExecutionRequest {
		return TokenNativeExecutionRequest{
			Identity: identity,
			Operation: ResolvedFlatOperation{
				Operation:        "acme-billing:" + op,
				Kind:             FlatCatalogKindService,
				Activity:         op,
				ServiceSlug:      "acme-billing",
				ServiceID:        serviceID,
				ServiceVersionID: serviceVersionID,
				ServiceMetadata:  metadata,
				Endpoint:         ep,
			},
			Input:     map[string]any{},
			Transport: "http",
		}
	}

	// 1. Native read miss fetches upstream once, sends published default_headers + per-op defaultHeaders, and populates cache.
	res1, err := exec.ExecuteTokenNativeOperation(context.Background(), makeReq("getInvoice", epGetInvoice))
	if err != nil {
		t.Fatalf("first getInvoice failed: %v", err)
	}
	if getInvoiceHits.Load() != 1 {
		t.Fatalf("getInvoiceHits = %d, want 1", getInvoiceHits.Load())
	}
	if got := observedProfileHeader.Load(); got != "managed" {
		t.Fatalf("X-Billing-Profile header = %v, want managed", got)
	}
	if got := observedOpHeader.Load(); got != "gold" {
		t.Fatalf("X-Op-Tier header = %v, want gold", got)
	}
	// Single-request context caching guarantees strictly 1 store lookup even though both overlay and cache resolver ran.
	if pubStore.resolveHits.Load() != 1 {
		t.Fatalf("resolveHits = %d, want 1 (shared between overlay and cache resolver)", pubStore.resolveHits.Load())
	}

	// 2. Capability App fused.call(...) path hits the exact same published read cache with zero upstream HTTP dispatch!
	capRes, capDispatched, err := executeManifestAuthorizedNativeOperation(context.Background(), exec, makeReq("getInvoice", epGetInvoice))
	if err != nil {
		t.Fatalf("capability getInvoice failed: %v", err)
	}
	if capDispatched || getInvoiceHits.Load() != 1 || string(capRes.Output) != string(res1.Output) {
		t.Fatalf("expected capability cache hit without upstream dispatch; dispatched=%v hits=%d out=%s", capDispatched, getInvoiceHits.Load(), string(capRes.Output))
	}

	// 3. Mutating createRefund via Capability App fused.call(...) triggers clearedBy invalidation of getInvoice!
	_, refundDispatched, err := executeManifestAuthorizedNativeOperation(context.Background(), exec, makeReq("createRefund", epCreateRefund))
	if err != nil || !refundDispatched {
		t.Fatalf("capability createRefund failed: dispatched=%v err=%v", refundDispatched, err)
	}

	// 4. Subsequent native getInvoice misses cache and fetches fresh hit=2 from upstream.
	res3, err := exec.ExecuteTokenNativeOperation(context.Background(), makeReq("getInvoice", epGetInvoice))
	if err != nil {
		t.Fatalf("post-invalidation getInvoice failed: %v", err)
	}
	if getInvoiceHits.Load() != 2 || !strings.Contains(string(res3.Output), `"hit":2`) {
		t.Fatalf("expected cache miss hit=2 after clearedBy write, got hits=%d out=%s", getInvoiceHits.Load(), string(res3.Output))
	}

	// 5. Published per-operation retry(2) retries transient 503 on listInvoices and succeeds on attempt 2.
	listRes, err := exec.ExecuteTokenNativeOperation(context.Background(), makeReq("listInvoices", epListInvoices))
	if err != nil {
		t.Fatalf("listInvoices retry failed: %v", err)
	}
	if listInvoicesHits.Load() != 2 || !strings.Contains(string(listRes.Output), `"attempt":2`) {
		t.Fatalf("expected 2 attempts via published retry policy, got hits=%d out=%s", listInvoicesHits.Load(), string(listRes.Output))
	}

	// 6. Published per-operation timeoutMs (80ms) terminates slowOp with execution_timeout.
	_, timeoutErr := exec.ExecuteTokenNativeOperation(context.Background(), makeReq("slowOp", epSlowOp))
	var execTimeout *executionTimeoutError
	if !errors.As(timeoutErr, &execTimeout) || execTimeout.TimeoutMs != 80 {
		t.Fatalf("expected execution_timeout(80ms), got %v", timeoutErr)
	}

	// 7. Store failure during published service lookup fails closed rather than silently bypassing policy.
	pubStore.resolveErr = errors.New("db unavailable")
	if _, err := exec.ExecuteTokenNativeOperation(context.Background(), makeReq("getInvoice", epGetInvoice)); err == nil {
		t.Fatal("expected fail-closed error when ServiceExtensionStore fails")
	}
}

// TestApplyPublishedServiceExecutionOverlaySecurityGuards verifies protected headers and unsafe POST retries fail closed.
func TestApplyPublishedServiceExecutionOverlaySecurityGuards(t *testing.T) {
	base := &fusedobject.ServiceMetadata{
		ID:               uuid.New(),
		ServiceVersionID: uuid.New(),
	}
	postEp := &fusedobject.Endpoint{
		ID:     uuid.New(),
		Name:   "createRefund",
		Method: http.MethodPost,
	}

	// Protected header in published service must fail closed even if inserted bypassing store validation.
	_, err := ApplyPublishedServiceExecutionOverlay(base, postEp, &store.PublishedService{
		DefaultHeaders: map[string]string{"Authorization": "Bearer leaked"},
	}, "")
	if err == nil || !strings.Contains(err.Error(), "protected header") {
		t.Fatalf("expected protected header rejection, got %v", err)
	}

	// Shorthand retry(2) on POST without an Idempotency-Key must fail closed.
	_, err = ApplyPublishedServiceExecutionOverlay(base, postEp, &store.PublishedService{
		OperationPolicies: map[string]map[string]any{
			"createRefund": {"retry": map[string]any{"attempts": 2}},
		},
	}, "")
	if err == nil || !strings.Contains(err.Error(), "Idempotency-Key") {
		t.Fatalf("expected Idempotency-Key rejection for POST retry, got %v", err)
	}

	// Shorthand retry(2) on POST succeeds when a runtime idempotencyKey is supplied.
	overridden, err := ApplyPublishedServiceExecutionOverlay(base, postEp, &store.PublishedService{
		OperationPolicies: map[string]map[string]any{
			"createRefund": {"retry": map[string]any{"attempts": 2}},
		},
	}, "idem-123")
	if err != nil {
		t.Fatalf("expected POST retry with runtime idempotencyKey to succeed, got %v", err)
	}
	if overridden.RetryConfig == nil || overridden.RetryConfig.Rules[0].Predicates.IdempotencyKey.Requirement != retrypolicy.IdempotencyKeyRequired {
		t.Fatalf("unexpected compiled POST retry config: %#v", overridden.RetryConfig)
	}

	// Defense-in-depth: auth-smuggling headers, ${...} templates, inline secrets, and within-layer
	// duplicate casings must fail closed at execution overlay time even if store validation was bypassed.
	defenseCases := []struct {
		name      string
		pub       *store.PublishedService
		secretVal string
	}{
		{
			name: "auth smuggling default header",
			pub:  &store.PublishedService{DefaultHeaders: map[string]string{"X-API-Key": "plain-tag"}},
		},
		{
			name: "auth smuggling op header",
			pub: &store.PublishedService{
				OperationPolicies: map[string]map[string]any{
					"createRefund": {"defaultHeaders": map[string]any{"x-auth-token": "plain-tag"}},
				},
			},
		},
		{
			name: "auth smuggling access token header",
			pub:  &store.PublishedService{DefaultHeaders: map[string]string{"X-Access-Token": "plain-tag"}},
		},
		{
			name: "template placeholder in static default header",
			pub:  &store.PublishedService{DefaultHeaders: map[string]string{"X-Region": "${bucket.values.REGION}"}},
		},
		{
			name: "template placeholder in static op header",
			pub: &store.PublishedService{
				OperationPolicies: map[string]map[string]any{
					"createRefund": {"defaultHeaders": map[string]any{"X-Region": "${resource.region}"}},
				},
			},
		},
		{
			name:      "inline stripe secret in default header",
			pub:       &store.PublishedService{DefaultHeaders: map[string]string{"X-Custom": "sk_live_51H234567890abcdef"}},
			secretVal: "sk_live_51H234567890abcdef",
		},
		{
			name: "inline fused token secret in op header",
			pub: &store.PublishedService{
				OperationPolicies: map[string]map[string]any{
					"createRefund": {"defaultHeaders": map[string]any{"X-Custom": "fused-tok-abc123def4567890"}},
				},
			},
			secretVal: "fused-tok-abc123def4567890",
		},
		{
			name: "duplicate case-insensitive op header map[string]any",
			pub: &store.PublishedService{
				OperationPolicies: map[string]map[string]any{
					"createRefund": {"defaultHeaders": map[string]any{"X-Tier": "gold", "x-tier": "silver"}},
				},
			},
		},
		{
			name: "duplicate case-insensitive op header map[string]string",
			pub: &store.PublishedService{
				OperationPolicies: map[string]map[string]any{
					"createRefund": {"defaultHeaders": map[string]string{"X-Tier": "gold", "x-tier": "silver"}},
				},
			},
		},
		{
			name: "duplicate case-insensitive default header",
			pub:  &store.PublishedService{DefaultHeaders: map[string]string{"X-Profile": "a", "x-profile": "b"}},
		},
	}
	for _, tc := range defenseCases {
		t.Run(tc.name, func(t *testing.T) {
			_, overlayErr := ApplyPublishedServiceExecutionOverlay(base, postEp, tc.pub, "")
			// Every disallowed header pattern must fail closed at runtime overlay construction.
			if overlayErr == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			// Never echo inline secret literals in runtime overlay error messages.
			if tc.secretVal != "" && strings.Contains(overlayErr.Error(), tc.secretVal) {
				t.Fatalf("overlay error leaked secret literal: %v", overlayErr)
			}
		})
	}

	// Cross-layer case-insensitive override (base -> service -> op) must remain allowed when each layer has unique keys.
	baseWithHeader := &fusedobject.ServiceMetadata{
		ID:               uuid.New(),
		ServiceVersionID: uuid.New(),
		DefaultHeaders:   fusedobject.DefaultHeaders{"X-Tenant": "base"},
	}
	layered, err := ApplyPublishedServiceExecutionOverlay(baseWithHeader, postEp, &store.PublishedService{
		DefaultHeaders: map[string]string{"x-tenant": "service"},
		OperationPolicies: map[string]map[string]any{
			"createRefund": {"defaultHeaders": map[string]any{"X-TENANT": "op"}},
		},
	}, "")
	// Distinct casings across different precedence layers override cleanly without triggering duplicate errors.
	if err != nil {
		t.Fatalf("expected cross-layer case-insensitive override to succeed, got %v", err)
	}
	if len(layered.DefaultHeaders) != 1 || layered.DefaultHeaders["X-TENANT"] != "op" {
		t.Fatalf("unexpected cross-layer merged headers: %#v", layered.DefaultHeaders)
	}
}
