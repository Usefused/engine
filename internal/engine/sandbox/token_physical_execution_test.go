package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/executionappvm"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/google/uuid"
)

// nativeExecSecretStore is a minimal app-free test store that panics if GetAppRuntime is ever invoked,
// proving TokenPhysicalExecutor performs zero AppRuntime or appID lookups.
type nativeExecSecretStore struct {
	store.Store
	store.WorkspaceProfileStore
	mu          sync.Mutex
	secrets     map[uuid.UUID]map[string]store.WorkspaceSecret // bucketID -> keyName -> secret
	connections map[uuid.UUID]*store.AuthConnection            // connID -> connection
	byUser      map[string]*store.AuthConnection               // bucketID|serviceID|endUserRef|authName -> connection
	resources   map[uuid.UUID]*store.ConnectionResource        // connID -> resource
	profiles    map[string]*store.WorkspaceConnectionProfile   // serviceID|serviceVersionID|authType -> profile
	touchedIDs  []uuid.UUID
}

// GetEffectiveWorkspaceProfile returns a configured workspace OAuth flow profile for ordering tests.
func (s *nativeExecSecretStore) GetEffectiveWorkspaceProfile(_ context.Context, serviceID, serviceVersionID uuid.UUID, authType string) (*store.WorkspaceConnectionProfile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := serviceID.String() + "|" + serviceVersionID.String() + "|" + authType
	profile, ok := s.profiles[key]
	// Return nil cleanly when no custom workspace OAuth profile is configured for this service version.
	if !ok {
		return nil, nil
	}
	copied := *profile
	return &copied, nil
}

// ListWorkspaceBindingsForExecution returns no extra workspace connection bindings in unit tests.
func (s *nativeExecSecretStore) ListWorkspaceBindingsForExecution(_ context.Context, _, _, _ uuid.UUID, _, _ string) ([]store.WorkspaceConnectionBinding, error) {
	return nil, nil
}

// GetAppRuntime fails the test immediately to enforce the zero-AppRuntime native execution invariant.
func (s *nativeExecSecretStore) GetAppRuntime(_ context.Context, _ uuid.UUID) (*store.AppRuntime, error) {
	panic("TokenPhysicalExecutor must NEVER invoke GetAppRuntime")
}

// GetFirstCompleteSecretSet returns encrypted secrets from the exact requested bucket only.
func (s *nativeExecSecretStore) GetFirstCompleteSecretSet(_ context.Context, bucketID, _ uuid.UUID, alternatives []store.SecretKeyAlternative) ([]store.WorkspaceSecret, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bucketSecrets := s.secrets[bucketID]
	for _, alt := range alternatives {
		var matched []store.WorkspaceSecret
		complete := true
		for _, reqKey := range alt.Required {
			sec, ok := bucketSecrets[reqKey]
			// Abort this alternative as soon as any required secret key is missing from bucketID.
			if !ok {
				complete = false
				break
			}
			matched = append(matched, sec)
		}
		// Return the first complete static secret alternative in declared priority order.
		if complete {
			return matched, nil
		}
	}
	return nil, nil
}

// GetAuthConnection loads a dynamic end-user OAuth connection strictly within bucketID.
func (s *nativeExecSecretStore) GetAuthConnection(_ context.Context, bucketID, serviceID uuid.UUID, endUserRef, authName string) (*store.AuthConnection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := bucketID.String() + "|" + serviceID.String() + "|" + endUserRef + "|" + authName
	conn := s.byUser[key]
	// Return nil cleanly when the user has not connected this service in bucketID.
	if conn == nil {
		return nil, nil
	}
	copied := *conn
	return &copied, nil
}

// GetAuthConnectionByIDForBuckets loads a fixed OAuth connection strictly inside the allowed bucket list.
func (s *nativeExecSecretStore) GetAuthConnectionByIDForBuckets(_ context.Context, id uuid.UUID, bucketIDs []uuid.UUID) (*store.AuthConnection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	conn, ok := s.connections[id]
	// Unknown connection IDs return nil so fixed-binding lookup fails closed.
	if !ok {
		return nil, nil
	}
	for _, b := range bucketIDs {
		// Admit the connection only when it resides inside one of the authorized buckets.
		if conn.BucketID == b {
			copied := *conn
			return &copied, nil
		}
	}
	return nil, nil
}

// GetConnectionResourceForExecution resolves a connection resource when requested.
func (s *nativeExecSecretStore) GetConnectionResourceForExecution(_ context.Context, connectionID uuid.UUID, resourceID *uuid.UUID) (*store.ConnectionResource, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, ok := s.resources[connectionID]
	// Return zero resources cleanly when no tenant resource is bound to connectionID.
	if !ok {
		return nil, 0, nil
	}
	// Reject explicit mismatched resource IDs fail-closed.
	if resourceID != nil && *resourceID != res.ID {
		return nil, 1, nil
	}
	copied := *res
	return &copied, 1, nil
}

// TouchAuthConnectionLastUsed records last-used updates in memory.
func (s *nativeExecSecretStore) TouchAuthConnectionLastUsed(_ context.Context, id uuid.UUID, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.touchedIDs = append(s.touchedIDs, id)
	return nil
}

// encryptTestSecret encrypts a plaintext secret using store's envelope encryption for realistic decryption tests.
func encryptTestSecret(t *testing.T, masterKey []byte, bucketID, serviceID uuid.UUID, keyName, plaintext string) store.WorkspaceSecret {
	t.Helper()
	wrappedDEK, dek, err := store.WrapDEK(masterKey)
	// Abort test setup if DEK wrapping fails.
	if err != nil {
		t.Fatalf("WrapDEK: %v", err)
	}
	encVal, err := store.EncryptWithDEK(dek, plaintext)
	// Abort test setup if secret payload encryption fails.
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

// encryptTestAuthConnection builds an encrypted non-expired OAuth connection row for tests.
func encryptTestAuthConnection(t *testing.T, masterKey []byte, bucketID, serviceID, serviceVersionID uuid.UUID, authName, endUserRef, accessToken string) *store.AuthConnection {
	t.Helper()
	wrappedDEK, dek, err := store.WrapDEK(masterKey)
	// Abort test setup if DEK wrapping fails.
	if err != nil {
		t.Fatalf("WrapDEK: %v", err)
	}
	encAccess, err := store.EncryptWithDEK(dek, accessToken)
	// Abort test setup if access token encryption fails.
	if err != nil {
		t.Fatalf("EncryptWithDEK: %v", err)
	}
	exp := time.Now().UTC().Add(time.Hour)
	return &store.AuthConnection{
		ID:                   uuid.New(),
		BucketID:             bucketID,
		ServiceID:            serviceID,
		ServiceVersionID:     serviceVersionID,
		AuthName:             authName,
		EndUserRef:           endUserRef,
		EncryptedAccessToken: encAccess,
		EncryptedDEK:         wrappedDEK,
		ExpiresAt:            &exp,
	}
}

// stubCapabilityExecutor records calls made to app:fn capabilities and returns configured outputs.
type stubCapabilityExecutor struct {
	mu      sync.Mutex
	calls   []CapabilityEntryRequest
	handler func(ctx context.Context, req CapabilityEntryRequest) (CapabilityEntryResult, error)
}

// ExecuteCapabilityEntry records the invocation and delegates to the test handler.
func (s *stubCapabilityExecutor) ExecuteCapabilityEntry(ctx context.Context, req CapabilityEntryRequest) (CapabilityEntryResult, error) {
	s.mu.Lock()
	s.calls = append(s.calls, req)
	fn := s.handler
	s.mu.Unlock()
	// Delegate to a custom test handler when configured.
	if fn != nil {
		return fn(ctx, req)
	}
	return CapabilityEntryResult{Output: json.RawMessage(`{"ok":true}`), StatusCode: http.StatusOK}, nil
}

// TestTokenPhysicalExecutorNativeAPIKeyDispatchAndBucketPrecedence proves app-free native execution in Go
// resolves exact service bucket overrides, static headers, and encrypted API keys with zero AppRuntime lookups.
func TestTokenPhysicalExecutorNativeAPIKeyDispatchAndBucketPrecedence(t *testing.T) {
	masterKey := []byte("01234567890123456789012345678901")
	defaultBucketID := uuid.New()
	overrideBucketID := uuid.New()
	svcID := uuid.New()
	verID := uuid.New()

	var observedAPIKey, observedHeader, observedPath string
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observedAPIKey = r.Header.Get("X-Acme-Key")
		observedHeader = r.Header.Get("X-Api-Version")
		observedPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"inv_123","amountCents":4200,"status":"paid"}`))
	}))
	defer provider.Close()

	secretStore := &nativeExecSecretStore{
		secrets: map[uuid.UUID]map[string]store.WorkspaceSecret{
			defaultBucketID:  {"acme_key": encryptTestSecret(t, masterKey, defaultBucketID, svcID, "acme_key", "wrong-default-secret")},
			overrideBucketID: {"acme_key": encryptTestSecret(t, masterKey, overrideBucketID, svcID, "acme_key", "override-bucket-secret")},
		},
	}

	metadata := &fusedobject.ServiceMetadata{
		ID:               svcID,
		ServiceVersionID: verID,
		Name:             "Acme Billing",
		BaseURL:          provider.URL,
		DefaultHeaders:   fusedobject.DefaultHeaders{"X-Api-Version": "2026-01"},
		AuthConfigs: fusedobject.AuthConfigs{{
			Name:     "acme_key",
			Type:     "api_key",
			Location: "header",
			KeyName:  "X-Acme-Key",
		}},
	}
	endpoint := &fusedobject.Endpoint{
		ID:     uuid.New(),
		Name:   "getInvoice",
		Method: "GET",
		Path:   "/invoices/{invoiceId}",
		Parameters: fusedobject.Parameters{{
			Name: "invoiceId", In: "path", Required: true, Type: "string",
		}},
		Responses: fusedobject.Responses{
			"200": {
				Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}},
			},
		},
		SecurityRequirements: authrouting.Requirements{{
			Schemes: []authrouting.Requirement{{Scheme: "acme_key"}},
		}},
	}
	resolvedOp := ResolvedFlatOperation{
		Operation:        "acme-billing:getInvoice",
		Kind:             FlatCatalogKindService,
		Target:           "acme-billing",
		Activity:         "getInvoice",
		Version:          "1.0.0",
		ServiceID:        svcID,
		ServiceVersionID: verID,
		ServiceSlug:      "acme-billing",
		ServiceMetadata:  metadata,
		Endpoint:         endpoint,
	}

	executor := NewTokenPhysicalExecutor(secretStore, masterKey, engine.NewDispatcher(), nil)

	// 1. ServiceBuckets["acme-billing"] takes precedence over DefaultBucketID.
	identity := buildTestIdentity(t, store.ExecutionToken{
		DefaultBucketID:   &defaultBucketID,
		ServiceBuckets:    map[string]uuid.UUID{"acme-billing": overrideBucketID},
		AllowedOperations: []string{"acme-billing:getInvoice"},
		BindingMode:       store.ExecutionTokenBindingDynamic,
	})
	res, err := executor.ExecuteTokenNativeOperation(context.Background(), TokenNativeExecutionRequest{
		Identity:  identity,
		Operation: resolvedOp,
		Input:     map[string]any{"invoiceId": "inv_123"},
	})
	if err != nil {
		t.Fatalf("ExecuteTokenNativeOperation() error = %v", err)
	}
	if observedAPIKey != "override-bucket-secret" || observedHeader != "2026-01" || observedPath != "/invoices/inv_123" {
		t.Fatalf("provider saw key=%q header=%q path=%q", observedAPIKey, observedHeader, observedPath)
	}
	if res.StatusCode != http.StatusOK || res.BucketID == nil || *res.BucketID != overrideBucketID {
		t.Fatalf("result status/bucket = %d/%v, want 200/%s", res.StatusCode, res.BucketID, overrideBucketID)
	}

	// 2. Missing bucket for credential-requiring operation fails closed with ErrTokenBucketRequired.
	noBucketID := buildTestIdentity(t, store.ExecutionToken{
		AllowedOperations: []string{"acme-billing:getInvoice"},
		BindingMode:       store.ExecutionTokenBindingDynamic,
	})
	if _, err := executor.ExecuteTokenNativeOperation(context.Background(), TokenNativeExecutionRequest{
		Identity:  noBucketID,
		Operation: resolvedOp,
		Input:     map[string]any{"invoiceId": "inv_123"},
	}); !errors.Is(err, ErrTokenBucketRequired) {
		t.Fatalf("no bucket err = %v, want ErrTokenBucketRequired", err)
	}

	// 3. Conflicting ServiceBuckets[slug] vs ServiceBuckets[serviceID] fails closed with ErrTokenBucketConflict.
	conflictID := buildTestIdentity(t, store.ExecutionToken{
		ServiceBuckets: map[string]uuid.UUID{
			"acme-billing": overrideBucketID,
			svcID.String(): defaultBucketID,
		},
		AllowedOperations: []string{"acme-billing:getInvoice"},
	})
	if _, err := executor.ExecuteTokenNativeOperation(context.Background(), TokenNativeExecutionRequest{
		Identity:  conflictID,
		Operation: resolvedOp,
		Input:     map[string]any{"invoiceId": "inv_123"},
	}); !errors.Is(err, ErrTokenBucketConflict) {
		t.Fatalf("conflict bucket err = %v, want ErrTokenBucketConflict", err)
	}
}

// TestTokenPhysicalExecutorFixedVsDynamicOAuthBinding verifies fixed tokens strip caller endUserRef/resourceId
// and pin fused_execution_token_bindings while dynamic tokens honor validated caller selectors.
func TestTokenPhysicalExecutorFixedVsDynamicOAuthBinding(t *testing.T) {
	masterKey := []byte("01234567890123456789012345678901")
	bucketID := uuid.New()
	svcID := uuid.New()
	verID := uuid.New()

	var observedAuth string
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observedAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer provider.Close()

	connPinned := encryptTestAuthConnection(t, masterKey, bucketID, svcID, verID, "acme_oauth", "cust_pinned", "tok-pinned-42")
	connOther := encryptTestAuthConnection(t, masterKey, bucketID, svcID, verID, "acme_oauth", "cust_attacker", "tok-attacker-99")
	secretStore := &nativeExecSecretStore{
		connections: map[uuid.UUID]*store.AuthConnection{
			connPinned.ID: connPinned,
			connOther.ID:  connOther,
		},
		byUser: map[string]*store.AuthConnection{
			bucketID.String() + "|" + svcID.String() + "|cust_pinned|acme_oauth":   connPinned,
			bucketID.String() + "|" + svcID.String() + "|cust_attacker|acme_oauth": connOther,
		},
	}

	resolvedOp := ResolvedFlatOperation{
		Operation:        "acme-billing:getInvoice",
		Kind:             FlatCatalogKindService,
		Target:           "acme-billing",
		Activity:         "getInvoice",
		Version:          "1.0.0",
		ServiceID:        svcID,
		ServiceVersionID: verID,
		ServiceSlug:      "acme-billing",
		ServiceMetadata: &fusedobject.ServiceMetadata{
			ID:               svcID,
			ServiceVersionID: verID,
			Name:             "Acme Billing",
			BaseURL:          provider.URL,
			AuthConfigs: fusedobject.AuthConfigs{{
				Name: "acme_oauth",
				Type: "oauth2",
			}},
		},
		Endpoint: &fusedobject.Endpoint{
			ID:     uuid.New(),
			Name:   "getInvoice",
			Method: "GET",
			Path:   "/invoices/1",
			Responses: fusedobject.Responses{
				"200": {Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}}},
			},
			SecurityRequirements: authrouting.Requirements{{
				Schemes: []authrouting.Requirement{{Scheme: "acme_oauth"}},
			}},
		},
	}

	executor := NewTokenPhysicalExecutor(secretStore, masterKey, engine.NewDispatcher(), nil)

	// 1. Fixed binding mode strips caller-supplied endUserRef and resourceId unconditionally.
	fixedIdentity := buildTestIdentity(t, store.ExecutionToken{
		DefaultBucketID:   &bucketID,
		AllowedOperations: []string{"acme-billing:getInvoice"},
		BindingMode:       store.ExecutionTokenBindingFixed,
	}, store.ExecutionTokenBinding{
		ServiceID:        svcID,
		AuthName:         "acme_oauth",
		AuthConnectionID: connPinned.ID,
	})
	res, err := executor.ExecuteTokenNativeOperation(context.Background(), TokenNativeExecutionRequest{
		Identity:  fixedIdentity,
		Operation: resolvedOp,
		Selector: TokenExecutionSelector{
			EndUserRef: "cust_attacker",
			ResourceID: uuid.NewString(),
		},
	})
	if err != nil {
		t.Fatalf("fixed binding execute error = %v", err)
	}
	if observedAuth != "Bearer tok-pinned-42" || res.AuthConnectionID == nil || *res.AuthConnectionID != connPinned.ID {
		t.Fatalf("fixed binding sent auth=%q connID=%v, want Bearer tok-pinned-42 / %s", observedAuth, res.AuthConnectionID, connPinned.ID)
	}

	// 2. Fixed binding token missing a binding row for the target service fails closed.
	fixedMissingBinding := buildTestIdentity(t, store.ExecutionToken{
		DefaultBucketID:   &bucketID,
		AllowedOperations: []string{"acme-billing:getInvoice"},
		BindingMode:       store.ExecutionTokenBindingFixed,
	})
	if _, err := executor.ExecuteTokenNativeOperation(context.Background(), TokenNativeExecutionRequest{
		Identity:  fixedMissingBinding,
		Operation: resolvedOp,
		Selector:  TokenExecutionSelector{EndUserRef: "cust_attacker"},
	}); !errors.Is(err, ErrTokenFixedBindingMissing) {
		t.Fatalf("fixed missing binding err = %v, want ErrTokenFixedBindingMissing", err)
	}

	// 3. Dynamic binding mode honors caller endUserRef and rejects non-UUID resourceId.
	dynamicIdentity := buildTestIdentity(t, store.ExecutionToken{
		DefaultBucketID:   &bucketID,
		AllowedOperations: []string{"acme-billing:getInvoice"},
		BindingMode:       store.ExecutionTokenBindingDynamic,
	})
	if _, err := executor.ExecuteTokenNativeOperation(context.Background(), TokenNativeExecutionRequest{
		Identity:  dynamicIdentity,
		Operation: resolvedOp,
		Selector:  TokenExecutionSelector{EndUserRef: "cust_attacker"},
	}); err != nil {
		t.Fatalf("dynamic execute error = %v", err)
	}
	if observedAuth != "Bearer tok-attacker-99" {
		t.Fatalf("dynamic auth = %q, want Bearer tok-attacker-99", observedAuth)
	}
	if _, err := executor.ExecuteTokenNativeOperation(context.Background(), TokenNativeExecutionRequest{
		Identity:  dynamicIdentity,
		Operation: resolvedOp,
		Selector:  TokenExecutionSelector{EndUserRef: "cust_attacker", ResourceID: "not-a-uuid"},
	}); !errors.Is(err, ErrTokenSelectorInvalid) {
		t.Fatalf("invalid resourceId err = %v, want ErrTokenSelectorInvalid", err)
	}
}

// TestTokenRuntimeExecutorSharedQuotaAndCapabilitySanitization verifies shared parent+child concurrency/RPM
// limits under concurrent load and ensures fixed-binding selectors are stripped before CapabilityEntryExecutor.
func TestTokenRuntimeExecutorSharedQuotaAndCapabilitySanitization(t *testing.T) {
	appFamID := uuid.New()
	appID := uuid.New()
	manifest := json.RawMessage(`{
		"schemaVersion": 1,
		"entries": [{
			"name": "refundInvoice",
			"description": "Issue refund",
			"idempotency": "on",
			"inputSchema": { "type": "object" },
			"outputSchema": { "type": "object" }
		}]
	}`)
	catalogFixture := &stubFlatCatalogFixture{
		apps: []CapabilityAppSnapshot{{
			AppFamilyID: appFamID,
			Slug:        "billing-ops",
			Versions:    []CapabilityAppVersionSnapshot{{AppID: appID, Version: "1.0.0", Status: store.AppStatusActive, Bundle: &store.UnifiedAppBundle{AppID: appID, Manifest: manifest}}},
		}},
	}
	resolver := NewFlatCatalogResolverWithSources(catalogFixture, catalogFixture, catalogFixture, catalogFixture, catalogFixture)

	started := make(chan struct{}, 2)
	releaseCh := make(chan struct{})
	var capCalls atomic.Int32
	capExec := &stubCapabilityExecutor{
		handler: func(_ context.Context, req CapabilityEntryRequest) (CapabilityEntryResult, error) {
			capCalls.Add(1)
			// Fixed token callers must never leak EndUserRef or ResourceID into capability executors.
			if req.Identity.BindingMode == store.ExecutionTokenBindingFixed && (req.Selector.EndUserRef != "" || req.Selector.ResourceID != "") {
				return CapabilityEntryResult{}, errors.New("fixed selector leaked to capability executor")
			}
			started <- struct{}{}
			<-releaseCh
			return CapabilityEntryResult{Output: json.RawMessage(`{"refundId":"rf_1"}`), StatusCode: http.StatusOK}, nil
		},
	}

	limiter := auth.NewTokenQuotaLimiter()
	runtimeExec := NewTokenRuntimeExecutor(resolver, nil, capExec, limiter)

	parentID := uuid.New()
	parentCon := 1
	childRPM := 2
	childA := buildTestIdentity(t, store.ExecutionToken{
		ID:                uuid.New(),
		ParentTokenID:     &parentID,
		AllowedOperations: []string{"billing-ops:refundInvoice"},
		BindingMode:       store.ExecutionTokenBindingFixed,
		RateLimitRPM:      &childRPM,
	})
	childA.ParentConcurrencyLimit = &parentCon
	childB := buildTestIdentity(t, store.ExecutionToken{
		ID:                uuid.New(),
		ParentTokenID:     &parentID,
		AllowedOperations: []string{"billing-ops:refundInvoice"},
		BindingMode:       store.ExecutionTokenBindingFixed,
		RateLimitRPM:      &childRPM,
	})
	childB.ParentConcurrencyLimit = &parentCon

	// Start childA so the shared parent concurrency limit (1) is occupied.
	errCh := make(chan error, 1)
	go func() {
		_, err := runtimeExec.Execute(context.Background(), TokenExecuteRequest{
			Identity:  childA,
			Operation: "billing-ops:refundInvoice",
			Selector:  TokenExecutionSelector{EndUserRef: "attacker", ResourceID: uuid.NewString()},
		})
		errCh <- err
	}()
	<-started

	// Concurrent childB under the same parent must be rejected with ErrTokenConcurrencyLimitExceeded.
	if _, err := runtimeExec.Execute(context.Background(), TokenExecuteRequest{
		Identity:  childB,
		Operation: "billing-ops:refundInvoice",
	}); !errors.Is(err, auth.ErrTokenConcurrencyLimitExceeded) {
		t.Fatalf("concurrent childB err = %v, want ErrTokenConcurrencyLimitExceeded", err)
	}

	close(releaseCh)
	if err := <-errCh; err != nil {
		t.Fatalf("childA execute error = %v", err)
	}
	if capCalls.Load() != 1 {
		t.Fatalf("capability calls = %d, want 1", capCalls.Load())
	}

	// Private/ungranted operation fails closed with ErrTokenOperationForbidden.
	if _, err := runtimeExec.Execute(context.Background(), TokenExecuteRequest{
		Identity:  childA,
		Operation: "acme-billing:createRefund",
	}); !errors.Is(err, ErrTokenOperationForbidden) {
		t.Fatalf("ungranted op err = %v, want ErrTokenOperationForbidden", err)
	}
}

// TestResolveTokenServiceBucketQualifiedCaseConflictAndNilFailClosed covers Finding #5:
//   - "@provider/<slug>" and bare slug keys both resolve cleanly regardless of case.
//   - Disagreements between qualified, bare, mixed-case, or UUID keys fail closed with ErrTokenBucketConflict.
//   - Matched keys mapping to uuid.Nil fail closed and NEVER fall back to DefaultBucketID.
func TestResolveTokenServiceBucketQualifiedCaseConflictAndNilFailClosed(t *testing.T) {
	svcID := uuid.New()
	bucketA := uuid.New()
	bucketB := uuid.New()
	defaultBucket := uuid.New()

	// 1. Exact provider-qualified "@acme/acme-billing" key matches raw ServiceSlug.
	idQualified := buildTestIdentity(t, store.ExecutionToken{
		DefaultBucketID: &defaultBucket,
		ServiceBuckets:  map[string]uuid.UUID{"@acme/acme-billing": bucketA},
	})
	got, err := ResolveTokenServiceBucket(idQualified, "@acme/acme-billing", svcID)
	// Confirm provider-qualified override beats DefaultBucketID.
	if err != nil || got != bucketA {
		t.Fatalf("qualified override = (%s, %v), want %s", got, err, bucketA)
	}

	// 2. Mixed-case bare key "ACME-BILLING" matches "@acme/acme-billing" via case normalization.
	idBareCase := buildTestIdentity(t, store.ExecutionToken{
		DefaultBucketID: &defaultBucket,
		ServiceBuckets:  map[string]uuid.UUID{"ACME-BILLING": bucketA},
	})
	got, err = ResolveTokenServiceBucket(idBareCase, "@acme/acme-billing", svcID)
	// Confirm case-normalized bare override resolves cleanly.
	if err != nil || got != bucketA {
		t.Fatalf("case-normalized bare override = (%s, %v), want %s", got, err, bucketA)
	}

	// 3. Disagreement between "@acme/acme-billing" and bare "acme-billing" fails closed with ErrTokenBucketConflict.
	idQualVsBare := buildTestIdentity(t, store.ExecutionToken{
		ServiceBuckets: map[string]uuid.UUID{
			"@acme/acme-billing": bucketA,
			"acme-billing":       bucketB,
		},
	})
	// Confirm qualified vs bare disagreement never silently picks one.
	if _, err := ResolveTokenServiceBucket(idQualVsBare, "@acme/acme-billing", svcID); !errors.Is(err, ErrTokenBucketConflict) {
		t.Fatalf("qualified vs bare conflict err = %v, want ErrTokenBucketConflict", err)
	}

	// 4. Case-duplicate conflict ("ACME-BILLING" vs "acme-billing") fails closed with ErrTokenBucketConflict.
	idCaseConflict := buildTestIdentity(t, store.ExecutionToken{
		ServiceBuckets: map[string]uuid.UUID{
			"ACME-BILLING": bucketA,
			"acme-billing": bucketB,
		},
	})
	// Confirm case-colliding keys with distinct buckets fail closed.
	if _, err := ResolveTokenServiceBucket(idCaseConflict, "@acme/acme-billing", svcID); !errors.Is(err, ErrTokenBucketConflict) {
		t.Fatalf("case conflict err = %v, want ErrTokenBucketConflict", err)
	}

	// 5. Explicit uuid.Nil override fails closed with ErrTokenBucketRequired and NEVER falls back to DefaultBucketID.
	idNilOverride := buildTestIdentity(t, store.ExecutionToken{
		DefaultBucketID: &defaultBucket,
		ServiceBuckets:  map[string]uuid.UUID{"@acme/acme-billing": uuid.Nil},
	})
	// Confirm matched uuid.Nil never falls back to DefaultBucketID.
	if _, err := ResolveTokenServiceBucket(idNilOverride, "@acme/acme-billing", svcID); !errors.Is(err, ErrTokenBucketRequired) {
		t.Fatalf("uuid.Nil override err = %v, want ErrTokenBucketRequired", err)
	}

	// 6. Disagreement between non-nil qualified key and uuid.Nil bare key fails closed with ErrTokenBucketConflict.
	idMixedNil := buildTestIdentity(t, store.ExecutionToken{
		DefaultBucketID: &defaultBucket,
		ServiceBuckets: map[string]uuid.UUID{
			"@acme/acme-billing": bucketA,
			"acme-billing":       uuid.Nil,
		},
	})
	// Confirm mixed valid + uuid.Nil matching keys deterministically return ErrTokenBucketConflict.
	if _, err := ResolveTokenServiceBucket(idMixedNil, "@acme/acme-billing", svcID); !errors.Is(err, ErrTokenBucketConflict) {
		t.Fatalf("valid vs uuid.Nil conflict err = %v, want ErrTokenBucketConflict", err)
	}
}

// TestTokenPhysicalExecutorFixedBypassOAuthProfileOrderAndNonAnonymousGuard covers Findings #4 and #11:
//   - Fixed tokens with pinned service bindings reject static auth_type/auth_name bypass selectors and route via pinned OAuth on dual-auth endpoints.
//   - Workspace OAuth profile runs BEFORE applyTokenBindingSelector so profile.AuthName resolves the pinned binding.
//   - Capability App executions validate BindingMode and dynamic EndUserRef/ResourceID uniformly before invoking CapabilityEntryExecutor.
//   - Endpoints with len(SecurityRequirements)==0 && len(AuthConfigs)>0 fail closed instead of skipping credential resolution.
func TestTokenPhysicalExecutorFixedBypassOAuthProfileOrderAndNonAnonymousGuard(t *testing.T) {
	masterKey := []byte("01234567890123456789012345678901")
	bucketID := uuid.New()
	svcID := uuid.New()
	verID := uuid.New()

	var observedAuth, observedAPIKey string
	var providerHits atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		providerHits.Add(1)
		observedAuth = r.Header.Get("Authorization")
		observedAPIKey = r.Header.Get("X-Acme-Key")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer provider.Close()

	connPinned := encryptTestAuthConnection(t, masterKey, bucketID, svcID, verID, "oauth_v2", "cust_42", "tok-oauth-v2-pinned")
	profileSnapshot, _ := json.Marshal(map[string]any{"auth_name": "oauth_v2", "oauth2_flow": "authorization_code"})
	secretStore := &nativeExecSecretStore{
		secrets: map[uuid.UUID]map[string]store.WorkspaceSecret{
			bucketID: {"acme_key": encryptTestSecret(t, masterKey, bucketID, svcID, "acme_key", "static-bucket-key")},
		},
		connections: map[uuid.UUID]*store.AuthConnection{connPinned.ID: connPinned},
		profiles: map[string]*store.WorkspaceConnectionProfile{
			svcID.String() + "|" + verID.String() + "|oauth": {
				ServiceID:        svcID,
				ServiceVersionID: verID,
				AuthType:         "oauth",
				ProfileSnapshot:  profileSnapshot,
			},
		},
	}

	dualAuthMeta := &fusedobject.ServiceMetadata{
		ID:               svcID,
		ServiceVersionID: verID,
		Name:             "Acme Dual Auth",
		BaseURL:          provider.URL,
		AuthConfigs: fusedobject.AuthConfigs{
			{Name: "acme_key", Type: "api_key", Location: "header", KeyName: "X-Acme-Key"},
			{Name: "oauth_v1", Type: "oauth2", OAuth2Flows: fusedobject.OAuth2Flows{"authorization_code": {}, "client_credentials": {}}},
			{Name: "oauth_v2", Type: "oauth2", OAuth2Flows: fusedobject.OAuth2Flows{"authorization_code": {}, "client_credentials": {}}},
		},
	}
	// Static api_key appears FIRST in SecurityRequirements ahead of oauth_v1 and oauth_v2.
	dualAuthEndpoint := &fusedobject.Endpoint{
		ID:        uuid.New(),
		Name:      "getInvoice",
		Method:    "GET",
		Path:      "/invoices/1",
		Responses: fusedobject.Responses{"200": {Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}}}},
		SecurityRequirements: authrouting.Requirements{
			{Schemes: []authrouting.Requirement{{Scheme: "acme_key"}}},
			{Schemes: []authrouting.Requirement{{Scheme: "oauth_v1"}}},
			{Schemes: []authrouting.Requirement{{Scheme: "oauth_v2"}}},
		},
	}
	dualOp := ResolvedFlatOperation{
		Operation:        "acme-billing:getInvoice",
		Kind:             FlatCatalogKindService,
		Target:           "acme-billing",
		Activity:         "getInvoice",
		Version:          "1.0.0",
		ServiceID:        svcID,
		ServiceVersionID: verID,
		ServiceSlug:      "acme-billing",
		ServiceMetadata:  dualAuthMeta,
		Endpoint:         dualAuthEndpoint,
	}

	executor := NewTokenPhysicalExecutor(secretStore, masterKey, engine.NewDispatcher(), nil)
	fixedIdentity := buildTestIdentity(t, store.ExecutionToken{
		DefaultBucketID:   &bucketID,
		AllowedOperations: []string{"acme-billing:getInvoice"},
		BindingMode:       store.ExecutionTokenBindingFixed,
	}, store.ExecutionTokenBinding{
		ServiceID:        svcID,
		AuthName:         "oauth_v2",
		AuthConnectionID: connPinned.ID,
	})

	// 1. Fixed token rejects caller selector trying to switch to static auth_type="api_key".
	if _, err := executor.ExecuteTokenNativeOperation(context.Background(), TokenNativeExecutionRequest{
		Identity:  fixedIdentity,
		Operation: dualOp,
		Selector:  TokenExecutionSelector{AuthType: "api_key"},
	}); !errors.Is(err, ErrTokenSelectorInvalid) {
		t.Fatalf("fixed static auth_type bypass err = %v, want ErrTokenSelectorInvalid", err)
	}

	// 2. Fixed token rejects caller selector trying to switch to static auth_name="acme_key" or unpinned "oauth_v1".
	if _, err := executor.ExecuteTokenNativeOperation(context.Background(), TokenNativeExecutionRequest{
		Identity:  fixedIdentity,
		Operation: dualOp,
		Selector:  TokenExecutionSelector{AuthName: "acme_key"},
	}); !errors.Is(err, ErrTokenSelectorInvalid) {
		t.Fatalf("fixed static auth_name bypass err = %v, want ErrTokenSelectorInvalid", err)
	}
	if _, err := executor.ExecuteTokenNativeOperation(context.Background(), TokenNativeExecutionRequest{
		Identity:  fixedIdentity,
		Operation: dualOp,
		Selector:  TokenExecutionSelector{AuthName: "oauth_v1"},
	}); !errors.Is(err, ErrTokenSelectorInvalid) {
		t.Fatalf("fixed unpinned oauth auth_name err = %v, want ErrTokenSelectorInvalid", err)
	}

	// 3. With empty caller selector on multi-flow dual-auth service, workspace OAuth profile ("oauth_v2") runs BEFORE
	// applyTokenBindingSelector so the fixed token binds cleanly to connPinned without falling back to static acme_key.
	res, err := executor.ExecuteTokenNativeOperation(context.Background(), TokenNativeExecutionRequest{
		Identity:  fixedIdentity,
		Operation: dualOp,
	})
	// Verify pinned OAuth connection was used and static API key header was NOT injected.
	if err != nil || observedAuth != "Bearer tok-oauth-v2-pinned" || observedAPIKey != "" || res.AuthConnectionID == nil || *res.AuthConnectionID != connPinned.ID {
		t.Fatalf("profile-ordered fixed execute = (%+v, %v) auth=%q apiKey=%q", res, err, observedAuth, observedAPIKey)
	}

	// 4. Finding #11: endpoint with len(SecurityRequirements)==0 && len(AuthConfigs)>0 MUST fail closed instead of dispatching unauthenticated.
	malformedOp := dualOp
	malformedOp.Endpoint = &fusedobject.Endpoint{
		ID:                   uuid.New(),
		Name:                 "getInvoice",
		Method:               "GET",
		Path:                 "/invoices/1",
		Responses:            fusedobject.Responses{"200": {Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}}}},
		SecurityRequirements: nil,
	}
	hitsBefore := providerHits.Load()
	dynamicIdentity := buildTestIdentity(t, store.ExecutionToken{
		DefaultBucketID:   &bucketID,
		AllowedOperations: []string{"acme-billing:getInvoice"},
		BindingMode:       store.ExecutionTokenBindingDynamic,
	})
	// Confirm non-anonymous endpoint with empty SecurityRequirements fails closed before reaching provider.
	if _, err := executor.ExecuteTokenNativeOperation(context.Background(), TokenNativeExecutionRequest{
		Identity:  dynamicIdentity,
		Operation: malformedOp,
	}); err == nil {
		t.Fatal("len(SecurityRequirements)==0 && len(AuthConfigs)>0 succeeded, want fail-closed auth contract error")
	}
	// Verify zero upstream HTTP requests occurred on the malformed contract.
	if providerHits.Load() != hitsBefore {
		t.Fatalf("malformed non-anonymous endpoint reached provider (%d hits)", providerHits.Load()-hitsBefore)
	}

	// 5. Capability App path validates BindingMode and dynamic EndUserRef/ResourceID uniformly before invoking CapabilityEntryExecutor.
	appID := uuid.New()
	manifest := json.RawMessage(`{"schemaVersion":1,"entries":{"refundInvoice":{"idempotency":"on","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":[]}}}`)
	catalogFixture := &stubFlatCatalogFixture{
		apps: []CapabilityAppSnapshot{{
			AppFamilyID: uuid.New(),
			Slug:        "billing-ops",
			Versions:    []CapabilityAppVersionSnapshot{{AppID: appID, Version: "1.0.0", Status: store.AppStatusActive, Bundle: &store.UnifiedAppBundle{AppID: appID, Manifest: manifest}}},
		}},
	}
	capStub := &stubCapabilityExecutor{}
	rtExec := NewTokenRuntimeExecutor(
		NewFlatCatalogResolverWithSources(catalogFixture, catalogFixture, catalogFixture, catalogFixture, catalogFixture),
		executor,
		capStub,
		auth.NewTokenQuotaLimiter(),
	)
	capDynID := buildTestIdentity(t, store.ExecutionToken{
		AllowedOperations: []string{"billing-ops:refundInvoice"},
		BindingMode:       store.ExecutionTokenBindingDynamic,
	})
	// Reject invalid ResourceID (non-UUID and uuid.Nil) on capability path before reaching CapabilityEntryExecutor.
	if _, err := rtExec.Execute(context.Background(), TokenExecuteRequest{
		Identity:  capDynID,
		Operation: "billing-ops:refundInvoice",
		Selector:  TokenExecutionSelector{ResourceID: uuid.Nil.String()},
	}); !errors.Is(err, ErrTokenSelectorInvalid) {
		t.Fatalf("capability uuid.Nil ResourceID err = %v, want ErrTokenSelectorInvalid", err)
	}
	// Reject control characters in EndUserRef on capability path before reaching CapabilityEntryExecutor.
	if _, err := rtExec.Execute(context.Background(), TokenExecuteRequest{
		Identity:  capDynID,
		Operation: "billing-ops:refundInvoice",
		Selector:  TokenExecutionSelector{EndUserRef: "cust\r\n42"},
	}); !errors.Is(err, ErrTokenSelectorInvalid) {
		t.Fatalf("capability control-char EndUserRef err = %v, want ErrTokenSelectorInvalid", err)
	}
	// Reject invalid BindingMode on capability path fail-closed with ErrTokenBindingModeInvalid.
	capBadMode := capDynID
	capBadMode.BindingMode = store.ExecutionTokenBindingMode("bogus")
	if _, err := rtExec.Execute(context.Background(), TokenExecuteRequest{
		Identity:  capBadMode,
		Operation: "billing-ops:refundInvoice",
	}); !errors.Is(err, ErrTokenBindingModeInvalid) {
		t.Fatalf("capability invalid BindingMode err = %v, want ErrTokenBindingModeInvalid", err)
	}
	// Confirm rejected capability calls never invoked CapabilityEntryExecutor.
	if len(capStub.calls) != 0 {
		t.Fatalf("invalid capability selectors invoked CapabilityEntryExecutor %d times, want 0", len(capStub.calls))
	}
}

// TestVerifiedActorRejectsRuntimeEndUserRefOverride verifies B2 Vector B across selector validation,
// physical binding application, and Capability App guest selector merging.
func TestVerifiedActorRejectsRuntimeEndUserRefOverride(t *testing.T) {
	svcID := uuid.New()
	actorIdentity := buildTestIdentity(t, store.ExecutionToken{
		AllowedOperations: []string{"acme-billing:getInvoice"},
		BindingMode:       store.ExecutionTokenBindingDynamic,
	})
	actorIdentity.VerifiedActorFingerprint = "sha256-verified-alice"

	// 1. ValidateAndSanitizeTokenSelectorForIdentity rejects any caller EndUserRef override on verified-actor tokens.
	if _, err := ValidateAndSanitizeTokenSelectorForIdentity(actorIdentity, TokenExecutionSelector{EndUserRef: "user_bob"}); !errors.Is(err, ErrTokenSelectorInvalid) {
		t.Fatalf("ValidateAndSanitizeTokenSelectorForIdentity(end_user_ref) err = %v, want ErrTokenSelectorInvalid", err)
	}
	// Empty EndUserRef is permitted (e.g. static API-key endpoints).
	if _, err := ValidateAndSanitizeTokenSelectorForIdentity(actorIdentity, TokenExecutionSelector{}); err != nil {
		t.Fatalf("ValidateAndSanitizeTokenSelectorForIdentity(empty) unexpected err = %v", err)
	}

	// 2. mergeAndSanitizeCapabilitySelector rejects QuickJS guest EndUserRef override on verified-actor tokens.
	if _, err := mergeAndSanitizeCapabilitySelector(actorIdentity, TokenExecutionSelector{}, &executionappvm.CatalogCallSelector{
		EndUserRef: "user_bob",
	}); !errors.Is(err, ErrTokenSelectorInvalid) {
		t.Fatalf("mergeAndSanitizeCapabilitySelector(guest end_user_ref) err = %v, want ErrTokenSelectorInvalid", err)
	}

	// 3. applyTokenBindingSelector allows static API-key endpoints while failing closed on connected OAuth endpoints without a sealed binding.
	staticAuths := fusedobject.AuthConfigs{{Name: "api_key", Type: "api_key", Location: "header", KeyName: "X-Key"}}
	staticReqs := authrouting.Requirements{{Schemes: []authrouting.Requirement{{Scheme: "api_key"}}}}
	credsStatic := map[string]any{"fused_end_user_ref": "should-be-stripped"}
	if err := applyTokenBindingSelector(actorIdentity, svcID, staticAuths, staticReqs, TokenExecutionSelector{}, credsStatic); err != nil {
		t.Fatalf("applyTokenBindingSelector static endpoint err = %v", err)
	}
	if _, leaked := credsStatic["fused_end_user_ref"]; leaked {
		t.Fatal("expected fused_end_user_ref to be stripped for verified-actor identity")
	}

	oauthAuths := fusedobject.AuthConfigs{{Name: "oauth2", Type: "oauth2", OAuth2Flows: fusedobject.OAuth2Flows{"authorization_code": {}}}}
	oauthReqs := authrouting.Requirements{{Schemes: []authrouting.Requirement{{Scheme: "oauth2"}}}}
	if err := applyTokenBindingSelector(actorIdentity, svcID, oauthAuths, oauthReqs, TokenExecutionSelector{}, map[string]any{}); !errors.Is(err, ErrTokenFixedBindingMissing) {
		t.Fatalf("applyTokenBindingSelector unconnected OAuth err = %v, want ErrTokenFixedBindingMissing", err)
	}
}
