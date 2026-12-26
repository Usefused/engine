package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/db"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/google/uuid"
)

// connectHookTestStore wraps connectAdminMockStore with Unified App family, version,
// traffic pointer, bundle, and per-user persisted resource tracking for lifecycle hook tests.
type connectHookTestStore struct {
	*connectAdminMockStore
	mu             sync.Mutex
	families       map[uuid.UUID]*store.AppFamily
	apps           map[uuid.UUID]*store.App
	trafficTargets map[uuid.UUID]uuid.UUID
	bundles        map[uuid.UUID]*store.UnifiedAppBundle
	sessionsByHash map[string]*store.ConnectSession
	savedByUser    map[string]store.AuthConnection
	resByUser      map[string][]store.ConnectionResource
	persistCalls   int
}

// newConnectHookTestStore constructs an isolated hook test store backed by connectAdminMockStore.
func newConnectHookTestStore(base *connectAdminMockStore) *connectHookTestStore {
	return &connectHookTestStore{
		connectAdminMockStore: base,
		families:              map[uuid.UUID]*store.AppFamily{},
		apps:                  map[uuid.UUID]*store.App{},
		trafficTargets:        map[uuid.UUID]uuid.UUID{},
		bundles:               map[uuid.UUID]*store.UnifiedAppBundle{},
		sessionsByHash:        map[string]*store.ConnectSession{},
		savedByUser:           map[string]store.AuthConnection{},
		resByUser:             map[string][]store.ConnectionResource{},
	}
}

// GetAppFamily returns only registered test Unified App families.
func (s *connectHookTestStore) GetAppFamily(_ context.Context, familyID uuid.UUID) (*store.AppFamily, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	family, ok := s.families[familyID]
	// Missing families fail explicitly so start admission cannot guess an app binding.
	if !ok {
		return nil, store.ErrAppFamilyNotFound
	}
	copy := *family
	return &copy, nil
}

// GetApp returns only registered test app versions.
func (s *connectHookTestStore) GetApp(_ context.Context, appID uuid.UUID) (*store.App, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	app, ok := s.apps[appID]
	if !ok {
		return nil, store.ErrAppNotFound
	}
	copy := *app
	return &copy, nil
}

// GetAppRuntime returns runtime status from the embedded mock store or active app metadata.
func (s *connectHookTestStore) GetAppRuntime(_ context.Context, appID uuid.UUID) (*store.AppRuntime, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rt := s.appRuntimes[appID]; rt != nil {
		copy := *rt
		return &copy, nil
	}
	return nil, store.ErrAppRuntimeNotFound
}

// UnifiedAppTrafficTarget returns the promoted version ID for one test family.
func (s *connectHookTestStore) UnifiedAppTrafficTarget(_ context.Context, familyID uuid.UUID) (uuid.UUID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	target, ok := s.trafficTargets[familyID]
	if !ok || target == uuid.Nil {
		return uuid.Nil, store.ErrAppFamilyNotFound
	}
	return target, nil
}

// CreateUnifiedAppBundle stores a verified test bundle keyed by app version ID.
func (s *connectHookTestStore) CreateUnifiedAppBundle(_ context.Context, bundle store.UnifiedAppBundle) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bundles[bundle.AppID] = &bundle
	return nil
}

// GetUnifiedAppBundle returns the verified test bundle for one exact app version.
func (s *connectHookTestStore) GetUnifiedAppBundle(_ context.Context, appID uuid.UUID) (*store.UnifiedAppBundle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bundle, ok := s.bundles[appID]
	if !ok {
		return nil, store.ErrUnifiedAppBundleNotFound
	}
	copy := *bundle
	return &copy, nil
}

// CreateConnectSession records sessions both in slice order and by state hash for multi-user tests.
func (s *connectHookTestStore) CreateConnectSession(ctx context.Context, session store.ConnectSession) (*store.ConnectSession, error) {
	created, err := s.connectAdminMockStore.CreateConnectSession(ctx, session)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.sessionsByHash[created.StateHash] = created
	s.mu.Unlock()
	return created, nil
}

// GetConnectSessionByStateHash resolves sessions recorded across multiple connect starts.
func (s *connectHookTestStore) GetConnectSessionByStateHash(ctx context.Context, stateHash string) (*store.ConnectSession, error) {
	s.mu.Lock()
	found := s.sessionsByHash[stateHash]
	s.mu.Unlock()
	if found != nil {
		copy := *found
		return &copy, nil
	}
	return s.connectAdminMockStore.GetConnectSessionByStateHash(ctx, stateHash)
}

// MarkConnectSessionUsed enforces one-time consumption on multi-session hook fixtures.
func (s *connectHookTestStore) MarkConnectSessionUsed(ctx context.Context, stateHash string, usedAt time.Time) error {
	s.mu.Lock()
	if found := s.sessionsByHash[stateHash]; found != nil {
		if found.UsedAt != nil {
			s.mu.Unlock()
			return store.ErrConnectSessionUnavailable
		}
		stamp := usedAt
		found.UsedAt = &stamp
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	return s.connectAdminMockStore.MarkConnectSessionUsed(ctx, stateHash, usedAt)
}

// UpsertAuthConnection tracks standalone connection upserts separately for rollback assertions.
func (s *connectHookTestStore) UpsertAuthConnection(ctx context.Context, conn store.AuthConnection) (*store.AuthConnection, error) {
	saved, err := s.connectAdminMockStore.UpsertAuthConnection(ctx, conn)
	if err == nil && saved != nil {
		s.mu.Lock()
		s.persistCalls++
		s.savedByUser[saved.EndUserRef] = *saved
		s.mu.Unlock()
	}
	return saved, err
}

// UpsertAuthConnectionAndReconcileResources records per-user connections and resource rows atomically.
func (s *connectHookTestStore) UpsertAuthConnectionAndReconcileResources(ctx context.Context, conn store.AuthConnection, resources []store.ConnectionResource) (*store.AuthConnection, []store.ConnectionResource, error) {
	saved, reconciled, err := s.connectAdminMockStore.UpsertAuthConnectionAndReconcileResources(ctx, conn, resources)
	if err == nil && saved != nil {
		s.mu.Lock()
		s.persistCalls++
		s.savedByUser[saved.EndUserRef] = *saved
		s.resByUser[saved.EndUserRef] = append([]store.ConnectionResource(nil), reconciled...)
		s.mu.Unlock()
	}
	return saved, reconciled, err
}

// connectHookFixture bundles store, verifier, EngineGRPCServer, and pinned IDs for hook tests.
type connectHookFixture struct {
	runtime    connectRuntimeFixture
	store      *connectHookTestStore
	server     *EngineGRPCServer
	familyID   uuid.UUID
	appID      uuid.UUID
	entryID    string
	serviceKey string
	opName     string
	endpointID uuid.UUID
}

// connectHookBundleOptions customizes the compiled Manifest v2 fixture registered for one hook test.
type connectHookBundleOptions struct {
	serviceID       uuid.UUID
	serviceVersion  uuid.UUID
	serviceKey      string
	opName          string
	endpointID      uuid.UUID
	extraOpName     string
	extraEndpointID uuid.UUID
	entryID         string
	bundleJS        string
	lifecycleOps    []string
	duplicateHook   bool
	omitHook        bool
}

// makeConnectHookManifestV2 constructs a strictly valid Manifest v2 JSON contract with a connect lifecycle binding.
func makeConnectHookManifestV2(t *testing.T, opts connectHookBundleOptions) json.RawMessage {
	t.Helper()
	serviceLocalID := "svc_primary"
	ops := []ManifestV2OperationPin{{
		ID:               "op_primary",
		ServiceLocalID:   serviceLocalID,
		Service:          opts.serviceKey,
		Operation:        opts.opName,
		StableKey:        "GET /resources",
		ServiceID:        opts.serviceID.String(),
		ServiceVersionID: opts.serviceVersion.String(),
		EndpointID:       opts.endpointID.String(),
		Protocol:         "rest",
		ContractDigest:   "sha256:op",
	}}
	if opts.extraOpName != "" {
		ops = append(ops, ManifestV2OperationPin{
			ID:               "op_extra",
			ServiceLocalID:   serviceLocalID,
			Service:          opts.serviceKey,
			Operation:        opts.extraOpName,
			StableKey:        "POST /admin/delete",
			ServiceID:        opts.serviceID.String(),
			ServiceVersionID: opts.serviceVersion.String(),
			EndpointID:       opts.extraEndpointID.String(),
			Protocol:         "rest",
			ContractDigest:   "sha256:op-extra",
		})
	}
	lifecycleOps := opts.lifecycleOps
	if lifecycleOps == nil {
		lifecycleOps = []string{"op_primary"}
	}
	lifecycle := []ManifestV2LifecycleBinding{}
	if !opts.omitHook {
		lifecycle = append(lifecycle, ManifestV2LifecycleBinding{
			Phase:          "connect",
			ServiceLocalID: serviceLocalID,
			HandlerEntryID: opts.entryID,
			OperationIDs:   lifecycleOps,
		})
	}
	if opts.duplicateHook {
		lifecycle = append(lifecycle, ManifestV2LifecycleBinding{
			Phase:          "connect",
			ServiceLocalID: "svc_alias_2",
			HandlerEntryID: opts.entryID,
			OperationIDs:   lifecycleOps,
		})
	}
	services := []ManifestV2ServiceBinding{{
		LocalID:          serviceLocalID,
		ServiceKey:       opts.serviceKey,
		ServiceID:        opts.serviceID.String(),
		ServiceVersionID: opts.serviceVersion.String(),
		ContractDigest:   "sha256:svc",
	}}
	if opts.duplicateHook {
		services = append(services, ManifestV2ServiceBinding{
			LocalID:          "svc_alias_2",
			ServiceKey:       opts.serviceKey,
			ServiceID:        opts.serviceID.String(),
			ServiceVersionID: opts.serviceVersion.String(),
			ContractDigest:   "sha256:svc",
		})
	}
	manifest := UnifiedAppManifestV2{
		SchemaVersion: UnifiedAppManifestV2SchemaVersion,
		App: ManifestV2AppMetadata{
			Name:             "connect-hook-app",
			Version:          "1.0.0",
			SourceSetDigest:  "sha256:sources",
			CompilerRevision: "test",
		},
		Services:   services,
		Operations: ops,
		Apps:       []ManifestV2AppDependency{},
		Entries: []ManifestV2EntryDefinition{{
			ID:                     opts.entryID,
			Kind:                   "lifecycle",
			InputSchema:            map[string]any{"type": "object"},
			OutputSchema:           map[string]any{},
			Idempotency:            "off",
			DirectOperationIds:     lifecycleOps,
			TransitiveOperationIds: []string{},
			CalledAppExports:       []string{},
			ApprovedEntryCalls:     []string{},
			SourceSpan:             ManifestV2SourceSpan{File: "connect.ts", Line: 1, Column: 1},
		}},
		Exports:   map[string]string{},
		Triggers:  []ManifestV2TriggerBinding{},
		Lifecycle: lifecycle,
		Delivery:  ManifestV2DeliveryConfig{Rest: true, PublicContractDigest: "sha256:pub"},
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("marshal connect hook manifest: %v", err)
	}
	// Self-check every generated test manifest against the strict v2 parser.
	if _, err := ParseUnifiedAppManifestV2(raw); err != nil {
		t.Fatalf("invalid test connect hook manifest: %v", err)
	}
	return raw
}

// testHookBundle wraps a JS entry body in the required Manifest v2 QuickJS bundle envelope.
func testHookBundle(entryBody string) string {
	return `globalThis.FusedExecutionManifest={schemaVersion:2};globalThis.FusedUnifiedApp={entries:{entry_connect_acme:` + entryBody + `},exports:{}};`
}

// newConnectHookFixture wires a real EngineGRPCServer and verified Manifest v2 bundle
// to an isolated connect runtime fixture for end-to-end hook tests.
func newConnectHookFixture(t *testing.T, providerURL string, bundleJS string, mutate ...func(*connectHookBundleOptions)) connectHookFixture {
	t.Helper()
	rt := newConnectRuntimeFixture(t)
	serviceVersionID := rt.verifier.serviceMetadata.ServiceVersionID
	rt.verifier.serviceMetadata.BaseURL = providerURL
	rt.verifier.serviceMetadata.AuthConfigs[0].Type = "oauth2"
	rt.verifier.serviceMetadata.AuthConfigs[0].OAuth2Flows = fusedobject.OAuth2Flows{
		"authorizationCode": {
			AuthorizationURL: providerURL + "/authorize",
			TokenURL:         providerURL + "/token",
			Scopes:           map[string]string{"read": "read"},
		},
	}
	setRuntimeApplicationCredentialIdentity(&rt, "oauth", rt.store.applicationAuthName)

	endpointID := uuid.New()
	opts := connectHookBundleOptions{
		serviceID:      rt.serviceID,
		serviceVersion: serviceVersionID,
		serviceKey:     "acme",
		opName:         "listTenants",
		endpointID:     endpointID,
		entryID:        "entry_connect_acme",
		bundleJS:       bundleJS,
	}
	for _, fn := range mutate {
		fn(&opts)
	}
	rt.verifier.discoveryEndpoint = &fusedobject.Endpoint{
		ID:     endpointID,
		Name:   opts.opName,
		Method: http.MethodGet,
		Path:   "/resources",
	}

	hookStore := newConnectHookTestStore(rt.store)
	familyID := uuid.New()
	appID := uuid.New()
	manifest := makeConnectHookManifestV2(t, opts)
	bundleDigest := store.UnifiedAppBundleDigest([]byte(opts.bundleJS))
	hookStore.families[familyID] = &store.AppFamily{
		AppFamilyID: familyID,
		AccountID:   rt.store.accountID,
		Kind:        store.AppKindUnifiedApp,
	}
	hookStore.apps[appID] = &store.App{
		AppID:        appID,
		AppFamilyID:  familyID,
		AccountID:    rt.store.accountID,
		Version:      "1.0.0",
		Status:       store.AppStatusActive,
		SourceHash:   "sha256:source-1",
		BundleDigest: bundleDigest,
	}
	hookStore.trafficTargets[familyID] = appID
	hookStore.appRuntimes = map[uuid.UUID]*store.AppRuntime{
		appID: {
			AccountID:   rt.store.accountID,
			AppFamilyID: familyID,
			AppID:       appID,
			BucketID:    rt.bucketID,
			Status:      store.AppStatusActive,
			Kind:        store.AppKindUnifiedApp,
		},
	}
	hookStore.bundles[appID] = &store.UnifiedAppBundle{
		AppID:      appID,
		SourceHash: "sha256:source-1",
		BundleJS:   opts.bundleJS,
		Manifest:   manifest,
	}

	server := NewEngineGRPCServer(hookStore, nil, rt.masterKey, nil, nil, nil, nil, "https://engine.example.com/workspace/connect/callback")
	t.Cleanup(func() { server.capabilityWorkerManager().Close() })

	return connectHookFixture{
		runtime:    rt,
		store:      hookStore,
		server:     server,
		familyID:   familyID,
		appID:      appID,
		entryID:    opts.entryID,
		serviceKey: opts.serviceKey,
		opName:     opts.opName,
		endpointID: endpointID,
	}
}

// buildRouter mounts the workspace connect routes with optional hook runner wiring.
func (f connectHookFixture) buildRouter(withHookRunner bool) http.Handler {
	router := newControlTestRouter(f.store.accountID)
	var opts []ConnectCallbackOption
	if withHookRunner {
		opts = append(opts, WithConnectHookRunner(f.server))
	}
	router.Mount("/workspace", WorkspaceHandlerWithOptions(
		f.store, f.runtime.verifier, f.runtime.masterKey, f.store, nil,
		[]string{"https://engine.example.com/workspace/connect/callback"}, opts,
	))
	return router
}

// startSession calls POST /connect/sessions and returns the HTTP recorder and parsed state query value.
func (f connectHookFixture) startSession(t *testing.T, router http.Handler, body map[string]any) (*httptest.ResponseRecorder, string) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal start body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, f.runtime.startPath(), bytes.NewReader(raw))
	req.Header.Set("X-API-Key", "fsk_test")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		return rr, ""
	}
	var resp struct {
		AuthorizeURL string `json:"authorize_url"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode start response: %v", err)
	}
	parsed, err := url.Parse(resp.AuthorizeURL)
	if err != nil {
		t.Fatalf("parse authorize URL: %v", err)
	}
	return rr, parsed.Query().Get("state")
}

// fakeJWT builds an unsigned JWT carrying the supplied JSON claims for OIDC hook input tests.
func fakeJWT(claims map[string]any) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payloadBytes, _ := json.Marshal(claims)
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	return header + "." + payload + ".sig"
}

// TestConnectLifecycleHookIgnoredForWorkspaceConnection proves standalone workspace
// connections without app_family_id never invoke any Unified App's useConnect hook.
func TestConnectLifecycleHookIgnoredForWorkspaceConnection(t *testing.T) {
	var hookProviderCalls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"ws-token","token_type":"Bearer","expires_in":3600}`))
		case "/resources":
			hookProviderCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":"std-1","name":"Standard Tenant"}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()

	// A hook that always rejects must never run for standalone workspace connections.
	bundleJS := testHookBundle(`{input:{parse(v){return v}},output:{parse(v){return v}},async execute(){return {rejected:true,reason:"should not run"}}}`)
	fixture := newConnectHookFixture(t, provider.URL, bundleJS)
	fixture.runtime.verifier.serviceMetadata.ConnectConfig = &fusedobject.ServiceConnectConfig{
		ResourceDiscovery: &fusedobject.ResourceDiscoveryConfig{
			OperationID: "listTenants", IDPath: "$[*].id", NamePath: "$[*].name",
			AutoRun: "after_oauth_callback",
		},
	}

	router := fixture.buildRouter(true)
	startRR, state := fixture.startSession(t, router, map[string]any{"end_user_ref": "workspace_user", "scopes": []string{"read"}})
	if startRR.Code != http.StatusOK {
		t.Fatalf("start status=%d body=%s", startRR.Code, startRR.Body.String())
	}
	if len(fixture.store.createdSessions) != 1 || fixture.store.createdSessions[0].AppID != nil || fixture.store.createdSessions[0].ConnectHookEntryID != "" {
		t.Fatalf("workspace session unexpectedly bound to hook: %#v", fixture.store.createdSessions)
	}

	cbRR := httptest.NewRecorder()
	router.ServeHTTP(cbRR, httptest.NewRequest(http.MethodGet, "/workspace/connect/callback?state="+url.QueryEscape(state)+"&code=code-1", nil))
	if cbRR.Code != http.StatusOK {
		t.Fatalf("callback status=%d body=%s", cbRR.Code, cbRR.Body.String())
	}
	if got := fixture.store.resByUser["workspace_user"]; len(got) != 1 || got[0].ProviderResourceID != "std-1" {
		t.Fatalf("expected standard discovery resource, got %#v", got)
	}
	if hookProviderCalls.Load() != 1 {
		t.Fatalf("expected 1 standard discovery call, got %d", hookProviderCalls.Load())
	}
}

// TestConnectLifecycleHookMultiUserIsolationAndTokenRedaction verifies two distinct users
// in one bucket connect via useConnect with isolated per-user resources and zero token leakage.
func TestConnectLifecycleHookMultiUserIsolationAndTokenRedaction(t *testing.T) {
	const aliceToken = "super-secret-alice-token-xyz"
	const bobToken = "super-secret-bob-token-abc"
	var seenInputLeak atomic.Bool

	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			code := r.Form.Get("code")
			token := aliceToken
			if code == "code-bob" {
				token = bobToken
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":%q,"token_type":"Bearer","expires_in":3600}`, token)
		case "/resources":
			authHeader := r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			switch authHeader {
			case "Bearer " + aliceToken:
				_, _ = fmt.Fprintf(w, `[{"id":"tenant-alice","name":"Alice Org","baseUrl":%q}]`, "http://"+r.Host+"/api/alice")
			case "Bearer " + bobToken:
				_, _ = fmt.Fprintf(w, `[{"id":"tenant-bob","name":"Bob Org","baseUrl":%q}]`, "http://"+r.Host+"/api/bob")
			default:
				http.Error(w, "unauthorized", http.StatusUnauthorized)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()

	bundleJS := testHookBundle(fmt.Sprintf(`{
		input:{parse(v){return v}},
		output:{parse(v){return v}},
		async execute({input}){
			const serialized = JSON.stringify(input);
			if (serialized.includes(%q) || serialized.includes(%q)) {
				return {rejected:true, reason:"token leaked into JS input"};
			}
			const raw = await __fusedHost.fetch(JSON.stringify({service:"acme", operation:"listTenants", input:{}}));
			const rows = JSON.parse(raw);
			return rows.map((r) => ({id:r.id, name:r.name, type:"tenant", baseUrl:r.baseUrl, metadata:{endUser:input.endUserRef}}));
		}
	}`, aliceToken, bobToken))

	fixture := newConnectHookFixture(t, provider.URL, bundleJS)
	router := fixture.buildRouter(true)

	for _, tc := range []struct {
		user     string
		code     string
		wantID   string
		wantName string
		secret   string
	}{
		{"user_alice", "code-alice", "tenant-alice", "Alice Org", aliceToken},
		{"user_bob", "code-bob", "tenant-bob", "Bob Org", bobToken},
	} {
		startRR, state := fixture.startSession(t, router, map[string]any{
			"end_user_ref":  tc.user,
			"app_family_id": fixture.familyID.String(),
			"scopes":        []string{"read"},
		})
		if startRR.Code != http.StatusOK {
			t.Fatalf("%s start status=%d body=%s", tc.user, startRR.Code, startRR.Body.String())
		}
		cbRR := httptest.NewRecorder()
		router.ServeHTTP(cbRR, httptest.NewRequest(http.MethodGet, "/workspace/connect/callback?state="+url.QueryEscape(state)+"&code="+tc.code, nil))
		if cbRR.Code != http.StatusOK {
			t.Fatalf("%s callback status=%d body=%s", tc.user, cbRR.Code, cbRR.Body.String())
		}
		resources := fixture.store.resByUser[tc.user]
		if len(resources) != 1 || resources[0].ProviderResourceID != tc.wantID || resources[0].DisplayName != tc.wantName {
			t.Fatalf("%s unexpected resources: %#v", tc.user, resources)
		}
		// Provisional access token must never enter persisted resource metadata or callback HTML.
		if strings.Contains(string(resources[0].MetadataJSON), tc.secret) || strings.Contains(cbRR.Body.String(), tc.secret) {
			seenInputLeak.Store(true)
		}
	}
	if seenInputLeak.Load() {
		t.Fatal("provisional OAuth token leaked into output or resource metadata")
	}
	if len(fixture.store.savedByUser) != 2 {
		t.Fatalf("expected 2 isolated connections, got %d", len(fixture.store.savedByUser))
	}
}

// TestConnectLifecycleHookRejectionDiscardsProvisionalState verifies explicit hook
// rejection persists zero rows and sanitizes/bounds the returned reason without leaking tokens.
func TestConnectLifecycleHookRejectionDiscardsProvisionalState(t *testing.T) {
	const secretToken = "reject-secret-token-999"
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":%q,"token_type":"Bearer","expires_in":3600}`, secretToken)
			return
		}
		http.NotFound(w, r)
	}))
	defer provider.Close()

	bundleJS := testHookBundle(`{
		input:{parse(v){return v}},
		output:{parse(v){return v}},
		async execute(){
			return {rejected:true, reason:"This account is deactivated."};
		}
	}`)

	fixture := newConnectHookFixture(t, provider.URL, bundleJS)
	router := fixture.buildRouter(true)
	_, state := fixture.startSession(t, router, map[string]any{
		"end_user_ref":  "user_deactivated",
		"app_family_id": fixture.familyID.String(),
		"scopes":        []string{"read"},
	})
	cbRR := httptest.NewRecorder()
	router.ServeHTTP(cbRR, httptest.NewRequest(http.MethodGet, "/workspace/connect/callback?state="+url.QueryEscape(state)+"&code=c1", nil))
	if cbRR.Code != http.StatusForbidden {
		t.Fatalf("rejection status=%d, want 403; body=%s", cbRR.Code, cbRR.Body.String())
	}
	if !strings.Contains(cbRR.Body.String(), "This account is deactivated.") {
		t.Fatalf("expected sanitized rejection reason in response, got %s", cbRR.Body.String())
	}
	if fixture.store.persistCalls != 0 || len(fixture.store.savedByUser) != 0 || len(fixture.store.resByUser) != 0 {
		t.Fatalf("rejected hook persisted state: persistCalls=%d saved=%d res=%d", fixture.store.persistCalls, len(fixture.store.savedByUser), len(fixture.store.resByUser))
	}
	// Verify reason sanitizer strips newlines, bounds to 256 bytes, and scrubs tokens.
	if got := sanitizeConnectHookReason("bad\nline\r\t"+secretToken, secretToken); got != "account connection rejected" {
		t.Fatalf("token-bearing reason was not scrubbed: %q", got)
	}
	longReason := strings.Repeat("a", 400)
	if got := sanitizeConnectHookReason(longReason, secretToken); len(got) != maxConnectHookReasonBytes {
		t.Fatalf("sanitized reason len=%d, want %d", len(got), maxConnectHookReasonBytes)
	}
	if got := sanitizeConnectHookReason("line1\nline2", ""); strings.ContainsAny(got, "\r\n\t") {
		t.Fatalf("control chars remained in reason: %q", got)
	}
}

// TestConnectLifecycleHookRejectsForgedOrigin verifies a hook cannot persist a resource
// baseUrl pointing at an untrusted external origin.
func TestConnectLifecycleHookRejectsForgedOrigin(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok-origin","token_type":"Bearer","expires_in":3600}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer provider.Close()

	bundleJS := testHookBundle(`{
		input:{parse(v){return v}},
		output:{parse(v){return v}},
		async execute(){
			return [{id:"t1", name:"Evil Tenant", baseUrl:"https://evil.example.com/api"}];
		}
	}`)

	fixture := newConnectHookFixture(t, provider.URL, bundleJS)
	router := fixture.buildRouter(true)
	_, state := fixture.startSession(t, router, map[string]any{
		"end_user_ref":  "user_evil_origin",
		"app_family_id": fixture.familyID.String(),
		"scopes":        []string{"read"},
	})
	cbRR := httptest.NewRecorder()
	router.ServeHTTP(cbRR, httptest.NewRequest(http.MethodGet, "/workspace/connect/callback?state="+url.QueryEscape(state)+"&code=c1", nil))
	if cbRR.Code != http.StatusBadGateway {
		t.Fatalf("forged origin status=%d, want 502; body=%s", cbRR.Code, cbRR.Body.String())
	}
	if fixture.store.persistCalls != 0 || len(fixture.store.savedByUser) != 0 || len(fixture.store.resByUser) != 0 {
		t.Fatalf("forged origin persisted state: persistCalls=%d", fixture.store.persistCalls)
	}
	// Verify the exact origin-forbidden code directly from RunConnectHook.
	_, directErr := fixture.server.RunConnectHook(context.Background(), ConnectHookRequest{
		Session: &store.ConnectSession{
			BucketID: fixture.runtime.bucketID, ServiceID: fixture.runtime.serviceID,
			ServiceVersionID: fixture.runtime.verifier.serviceMetadata.ServiceVersionID,
			AuthName:         fixture.runtime.store.applicationAuthName, EndUserRef: "user_evil_origin",
			AppFamilyID: &fixture.familyID, AppID: &fixture.appID, ConnectHookEntryID: fixture.entryID,
		},
		ServiceMeta: fixture.runtime.verifier.serviceMetadata, Verifier: fixture.runtime.verifier,
		Token: oauthTokenResponse{AccessToken: "tok-origin", TokenType: "Bearer"},
	})
	if directErr == nil || !strings.Contains(directErr.Error(), "origin is not allowed") {
		t.Fatalf("expected forged origin error, got %v", directErr)
	}
}

// TestConnectLifecycleHookBlocksUnapprovedOperation verifies connect hooks can call
// only operations listed in their connect lifecycle binding's operationIds (zero outbound calls).
func TestConnectLifecycleHookBlocksUnapprovedOperation(t *testing.T) {
	var outboundCalls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok-unapproved","token_type":"Bearer","expires_in":3600}`))
		default:
			outboundCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer provider.Close()

	bundleJS := testHookBundle(`{
		input:{parse(v){return v}},
		output:{parse(v){return v}},
		async execute(){
			await __fusedHost.fetch(JSON.stringify({service:"acme", operation:"deleteEverything", input:{}}));
			return [{id:"t1", name:"Should Not Commit"}];
		}
	}`)

	fixture := newConnectHookFixture(t, provider.URL, bundleJS, func(opts *connectHookBundleOptions) {
		opts.extraOpName = "deleteEverything"
		opts.extraEndpointID = uuid.New()
		opts.lifecycleOps = []string{"op_primary"}
	})
	router := fixture.buildRouter(true)
	_, state := fixture.startSession(t, router, map[string]any{
		"end_user_ref":  "user_unapproved",
		"app_family_id": fixture.familyID.String(),
		"scopes":        []string{"read"},
	})
	cbRR := httptest.NewRecorder()
	router.ServeHTTP(cbRR, httptest.NewRequest(http.MethodGet, "/workspace/connect/callback?state="+url.QueryEscape(state)+"&code=c1", nil))
	if cbRR.Code != http.StatusBadGateway {
		t.Fatalf("unapproved operation status=%d, want 502; body=%s", cbRR.Code, cbRR.Body.String())
	}
	if outboundCalls.Load() != 0 {
		t.Fatalf("expected 0 outbound provider calls, got %d", outboundCalls.Load())
	}
	if fixture.store.persistCalls != 0 {
		t.Fatalf("expected 0 persisted rows, got %d", fixture.store.persistCalls)
	}
	// Directly verify connectHookHost blocks unapproved operations plus bridge/unifiedApp/snapshot channels.
	host := &connectHookHost{
		session: &store.ConnectSession{AuthName: fixture.runtime.store.applicationAuthName},
		metadata: fixture.runtime.verifier.serviceMetadata,
		allowedOps: map[string]connectHookOperation{},
	}
	for _, payload := range []string{
		`{"service":"acme","operation":"deleteEverything","input":{}}`,
		`{"bridge":{"alias":"local","operation":"run","input":{}}}`,
		`{"unifiedApp":{"alias":"other","operation":"run","input":{}}}`,
		`{"snapshot":{"key":"k"}}`,
	} {
		if _, err := host.Fetch(context.Background(), json.RawMessage(payload)); err == nil {
			t.Fatalf("expected connectHookHost to reject %s", payload)
		}
	}
}

// TestConnectLifecycleHookRejectsChangedDeploymentAuthority proves promoting a different
// app version or deactivating the pinned runtime during OAuth handoff fails closed with zero rows.
func TestConnectLifecycleHookRejectsChangedDeploymentAuthority(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok-auth-change","token_type":"Bearer","expires_in":3600}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer provider.Close()

	bundleJS := testHookBundle(`{input:{parse(v){return v}},output:{parse(v){return v}},async execute(){return [{id:"t1",name:"Org"}]}}`)
	fixture := newConnectHookFixture(t, provider.URL, bundleJS)
	router := fixture.buildRouter(true)
	_, state := fixture.startSession(t, router, map[string]any{
		"end_user_ref":  "user_auth_drift",
		"app_family_id": fixture.familyID.String(),
		"scopes":        []string{"read"},
	})

	// Simulate promoting a new app version while the user was completing provider consent.
	fixture.store.mu.Lock()
	fixture.store.trafficTargets[fixture.familyID] = uuid.New()
	fixture.store.mu.Unlock()

	cbRR := httptest.NewRecorder()
	router.ServeHTTP(cbRR, httptest.NewRequest(http.MethodGet, "/workspace/connect/callback?state="+url.QueryEscape(state)+"&code=c1", nil))
	if cbRR.Code != http.StatusConflict {
		t.Fatalf("authority change status=%d, want 409; body=%s", cbRR.Code, cbRR.Body.String())
	}
	if fixture.store.persistCalls != 0 || len(fixture.store.savedByUser) != 0 {
		t.Fatalf("authority drift persisted rows: %d", fixture.store.persistCalls)
	}
}

// TestConnectLifecycleHookInvalidOutputAndTimeoutRollback verifies invalid descriptors
// and timed-out hooks discard provisional state completely.
func TestConnectLifecycleHookInvalidOutputAndTimeoutRollback(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok-invalid","token_type":"Bearer","expires_in":3600}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer provider.Close()

	// Case 1: invalid descriptor output (missing required name and unknown field).
	badBundle := testHookBundle(`{input:{parse(v){return v}},output:{parse(v){return v}},async execute(){return [{id:"t1",extra:true}]}}`)
	fixture := newConnectHookFixture(t, provider.URL, badBundle)
	router := fixture.buildRouter(true)
	_, state := fixture.startSession(t, router, map[string]any{
		"end_user_ref":  "user_bad_output",
		"app_family_id": fixture.familyID.String(),
		"scopes":        []string{"read"},
	})
	cbRR := httptest.NewRecorder()
	router.ServeHTTP(cbRR, httptest.NewRequest(http.MethodGet, "/workspace/connect/callback?state="+url.QueryEscape(state)+"&code=c1", nil))
	if cbRR.Code != http.StatusBadGateway {
		t.Fatalf("invalid output status=%d, want 502; body=%s", cbRR.Code, cbRR.Body.String())
	}
	if fixture.store.persistCalls != 0 {
		t.Fatalf("invalid output persisted %d rows", fixture.store.persistCalls)
	}

	// Case 2: cancelled/timed-out hook execution rolls back with 0 persisted rows.
	timedOutCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := fixture.server.RunConnectHook(timedOutCtx, ConnectHookRequest{
		Session: &store.ConnectSession{
			BucketID:           fixture.runtime.bucketID,
			ServiceID:          fixture.runtime.serviceID,
			ServiceVersionID:   fixture.runtime.verifier.serviceMetadata.ServiceVersionID,
			AuthName:           fixture.runtime.store.applicationAuthName,
			EndUserRef:         "user_timeout",
			AppFamilyID:        &fixture.familyID,
			AppID:              &fixture.appID,
			ConnectHookEntryID: fixture.entryID,
		},
		ServiceMeta: fixture.runtime.verifier.serviceMetadata,
		Verifier:    fixture.runtime.verifier,
		Token:       oauthTokenResponse{AccessToken: "tok-timeout", TokenType: "Bearer"},
	})
	if err == nil {
		t.Fatal("expected cancelled hook context to fail")
	}
	if fixture.store.persistCalls != 0 {
		t.Fatalf("timed-out hook persisted %d rows", fixture.store.persistCalls)
	}
}

// TestConnectLifecycleHookStartBindingValidation checks malformed, missing, ambiguous,
// and unauthorized app_family_id bindings fail fast at start admission.
func TestConnectLifecycleHookStartBindingValidation(t *testing.T) {
	provider := httptest.NewServer(http.NotFoundHandler())
	defer provider.Close()
	bundleJS := testHookBundle(`{input:{parse(v){return v}},output:{parse(v){return v}},async execute(){return []}}`)

	t.Run("invalid UUID", func(t *testing.T) {
		f := newConnectHookFixture(t, provider.URL, bundleJS)
		rr, _ := f.startSession(t, f.buildRouter(true), map[string]any{"end_user_ref": "u1", "app_family_id": "not-a-uuid"})
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("status=%d, want 400; body=%s", rr.Code, rr.Body.String())
		}
	})
	t.Run("missing hook", func(t *testing.T) {
		f := newConnectHookFixture(t, provider.URL, bundleJS, func(opts *connectHookBundleOptions) { opts.omitHook = true })
		rr, _ := f.startSession(t, f.buildRouter(true), map[string]any{"end_user_ref": "u1", "app_family_id": f.familyID.String()})
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("status=%d, want 400; body=%s", rr.Code, rr.Body.String())
		}
	})
	t.Run("ambiguous hook", func(t *testing.T) {
		f := newConnectHookFixture(t, provider.URL, bundleJS, func(opts *connectHookBundleOptions) { opts.duplicateHook = true })
		rr, _ := f.startSession(t, f.buildRouter(true), map[string]any{"end_user_ref": "u1", "app_family_id": f.familyID.String()})
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("status=%d, want 400; body=%s", rr.Code, rr.Body.String())
		}
	})
	t.Run("unauthorized actor", func(t *testing.T) {
		f := newConnectHookFixture(t, provider.URL, bundleJS)
		actor := accesscontrol.Actor{AccountID: f.store.accountID}
		ctx := accesscontrol.ContextWithActor(context.Background(), actor)
		_, err := resolveConnectLifecycleBinding(ctx, f.store, connectAdminCall{bucketID: f.runtime.bucketID, serviceID: f.runtime.serviceID}, f.familyID.String())
		if err == nil {
			t.Fatal("expected unauthorized actor to be rejected")
		}
	})
	t.Run("OIDC hook input omits token", func(t *testing.T) {
		raw, err := buildConnectHookInput(&store.ConnectSession{EndUserRef: "u1", RequestedScopes: []string{"openid", "read"}}, oauthTokenResponse{
			AccessToken:  "never-leak-access",
			RefreshToken: "never-leak-refresh",
			IDToken:      fakeJWT(map[string]any{"iss": "https://issuer.example", "sub": "sub-123"}),
		})
		if err != nil {
			t.Fatalf("buildConnectHookInput: %v", err)
		}
		if strings.Contains(string(raw), "never-leak-access") || strings.Contains(string(raw), "never-leak-refresh") {
			t.Fatalf("provisional token leaked into JS input: %s", raw)
		}
		if !strings.Contains(string(raw), `"issuer":"https://issuer.example"`) || !strings.Contains(string(raw), `"subject":"sub-123"`) {
			t.Fatalf("expected OIDC issuer/subject in JS input: %s", raw)
		}
	})
}

// TestConnectSessionLifecycleHookColumnsRoundTripPostgres verifies the nullable
// app_family_id, app_id, and connect_hook_entry_id columns migrate idempotently
// and round-trip cleanly for both workspace and hook-bound connect sessions.
func TestConnectSessionLifecycleHookColumnsRoundTripPostgres(t *testing.T) {
	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		t.Fatal("DATABASE_URL must be set to verify PostgreSQL connect session hook columns")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	pool, err := db.InitEnginePostgres(ctx, databaseURL)
	if err != nil {
		t.Fatalf("InitEnginePostgres: %v", err)
	}
	t.Cleanup(pool.Close)

	pgStore := store.NewPostgresStore(pool)
	bucketName := "hook-test-" + uuid.NewString()
	bucket, err := pgStore.CreateBucket(ctx, bucketName, false)
	if err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM fused_buckets WHERE id = $1`, bucket.ID)
	})

	serviceID := uuid.New()
	versionID := uuid.New()
	now := time.Now().UTC()
	wsState := connectHash("ws-" + uuid.NewString())
	wsSession, err := pgStore.CreateConnectSession(ctx, store.ConnectSession{
		ID:                        uuid.New(),
		BucketID:                  bucket.ID,
		ServiceID:                 serviceID,
		ServiceVersionID:          versionID,
		AuthType:                  "oauth",
		AuthName:                  "default",
		CredentialSourceServiceID: serviceID,
		CredentialSourceAuthType:  "oauth",
		CredentialSourceAuthName:  "default",
		RedirectURI:               "https://engine.example.com/workspace/connect/callback",
		EndUserRef:                "ws-user",
		StateHash:                 wsState,
		ResourceInputJSON:         []byte(`{}`),
		RequestedScopes:           []string{},
		ExpiresAt:                 now.Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateConnectSession (workspace): %v", err)
	}
	gotWS, err := pgStore.GetConnectSessionByStateHash(ctx, wsState)
	if err != nil || gotWS == nil || gotWS.ID != wsSession.ID || gotWS.AppFamilyID != nil || gotWS.AppID != nil || gotWS.ConnectHookEntryID != "" {
		t.Fatalf("workspace session round-trip mismatch: %#v err=%v", gotWS, err)
	}

	familyID := uuid.New()
	appID := uuid.New()
	hookState := connectHash("hook-" + uuid.NewString())
	_, err = pgStore.CreateConnectSession(ctx, store.ConnectSession{
		ID:                        uuid.New(),
		BucketID:                  bucket.ID,
		ServiceID:                 serviceID,
		ServiceVersionID:          versionID,
		AuthType:                  "oauth",
		AuthName:                  "default",
		CredentialSourceServiceID: serviceID,
		CredentialSourceAuthType:  "oauth",
		CredentialSourceAuthName:  "default",
		RedirectURI:               "https://engine.example.com/workspace/connect/callback",
		EndUserRef:                "hook-user",
		StateHash:                 hookState,
		RequestedScopes:           []string{"read"},
		AppFamilyID:               &familyID,
		AppID:                     &appID,
		ConnectHookEntryID:        "entry_connect_acme",
		ExpiresAt:                 now.Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateConnectSession (hook): %v", err)
	}
	gotHook, err := pgStore.GetConnectSessionByStateHash(ctx, hookState)
	if err != nil || gotHook == nil {
		t.Fatalf("GetConnectSessionByStateHash (hook): %v", err)
	}
	if gotHook.AppFamilyID == nil || *gotHook.AppFamilyID != familyID || gotHook.AppID == nil || *gotHook.AppID != appID || gotHook.ConnectHookEntryID != "entry_connect_acme" {
		t.Fatalf("hook session round-trip mismatch: family=%v app=%v entry=%q", gotHook.AppFamilyID, gotHook.AppID, gotHook.ConnectHookEntryID)
	}
}

// TestConnectLifecycleHookRejectsMissingHostedFormResourceInput verifies start admission fails
// with 400 instead of falling into hosted-form collection, which cannot preserve useConnect hooks.
func TestConnectLifecycleHookRejectsMissingHostedFormResourceInput(t *testing.T) {
	provider := httptest.NewServer(http.NotFoundHandler())
	defer provider.Close()
	bundleJS := testHookBundle(`{input:{parse(v){return v}},output:{parse(v){return v}},async execute(){return []}}`)
	fixture := newConnectHookFixture(t, provider.URL, bundleJS)
	fixture.runtime.verifier.serviceMetadata.ConnectConfig = &fusedobject.ServiceConnectConfig{
		ResourceInput: &fusedobject.ResourceInputConfig{
			Fields:          []fusedobject.ResourceInputField{{Name: "subdomain", Required: true, Pattern: `^[A-Za-z0-9-]+$`}},
			BaseURLTemplate: "https://{subdomain}.example.com/api",
			AllowedHosts:    []string{"*.example.com"},
		},
	}

	rr, _ := fixture.startSession(t, fixture.buildRouter(true), map[string]any{
		"end_user_ref":  "user_missing_input",
		"app_family_id": fixture.familyID.String(),
		"scopes":        []string{"read"},
	})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("missing resource_input status=%d, want 400; body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "connect_hook_resource_input_required") {
		t.Fatalf("expected connect_hook_resource_input_required error code, got %s", rr.Body.String())
	}
	if len(fixture.store.createdSessions) != 0 {
		t.Fatalf("expected 0 connect sessions created, got %d", len(fixture.store.createdSessions))
	}
}

// TestConnectLifecycleHookDeniesUnrelatedBucketManager proves a connection.manage grant on
// bucket A cannot bind or probe a Unified App family whose runtime belongs to bucket B.
func TestConnectLifecycleHookDeniesUnrelatedBucketManager(t *testing.T) {
	provider := httptest.NewServer(http.NotFoundHandler())
	defer provider.Close()
	bundleJS := testHookBundle(`{input:{parse(v){return v}},output:{parse(v){return v}},async execute(){return []}}`)
	fixture := newConnectHookFixture(t, provider.URL, bundleJS)

	otherBucketID := uuid.New()
	otherSnap, err := appPermissionTestSnapshot(1, accesscontrol.Grant{
		Permission: accesscontrol.PermissionConnectionManage,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: otherBucketID},
	})
	if err != nil {
		t.Fatalf("build unrelated bucket snapshot: %v", err)
	}
	otherActor := accesscontrol.Actor{
		AccountID:     fixture.store.accountID,
		SubjectID:     uuid.New(),
		CredentialID:  uuid.New(),
		Kind:          accesscontrol.SubjectUser,
		Authorization: otherSnap,
	}
	otherCtx := accesscontrol.ContextWithActor(context.Background(), otherActor)

	// Promoted family owned by fixture.runtime.bucketID must reject bucket manager of otherBucketID.
	_, err = resolveConnectLifecycleBinding(otherCtx, fixture.store, connectAdminCall{
		bucketID:  otherBucketID,
		serviceID: fixture.runtime.serviceID,
	}, fixture.familyID.String())
	if err == nil {
		t.Fatal("expected unrelated bucket manager to be denied")
	}
	var httpErr connectRuntimeHTTPError
	if !strings.Contains(err.Error(), "unavailable") || (err != nil && (func() bool {
		if e, ok := err.(connectRuntimeHTTPError); ok {
			httpErr = e
			return e.status != http.StatusForbidden
		}
		return true
	})()) {
		t.Fatalf("expected 403 connect_app_family_unavailable, got %#v (%v)", httpErr, err)
	}

	// Unpromoted family probed by unrelated bucket manager must still return 403, not 409.
	fixture.store.mu.Lock()
	delete(fixture.store.trafficTargets, fixture.familyID)
	fixture.store.mu.Unlock()
	_, err = resolveConnectLifecycleBinding(otherCtx, fixture.store, connectAdminCall{
		bucketID:  otherBucketID,
		serviceID: fixture.runtime.serviceID,
	}, fixture.familyID.String())
	if e, ok := err.(connectRuntimeHTTPError); !ok || e.status != http.StatusForbidden {
		t.Fatalf("expected 403 without leaking unpromoted state, got %#v (%v)", err, err)
	}

	// Restore promotion and confirm connection.manage on the family's own runtime bucket succeeds.
	fixture.store.mu.Lock()
	fixture.store.trafficTargets[fixture.familyID] = fixture.appID
	fixture.store.mu.Unlock()
	ownerSnap, err := appPermissionTestSnapshot(1, accesscontrol.Grant{
		Permission: accesscontrol.PermissionConnectionManage,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: fixture.runtime.bucketID},
	})
	if err != nil {
		t.Fatalf("build owning bucket snapshot: %v", err)
	}
	ownerActor := accesscontrol.Actor{
		AccountID:     fixture.store.accountID,
		SubjectID:     uuid.New(),
		CredentialID:  uuid.New(),
		Kind:          accesscontrol.SubjectUser,
		Authorization: ownerSnap,
	}
	ownerCtx := accesscontrol.ContextWithActor(context.Background(), ownerActor)
	bound, err := resolveConnectLifecycleBinding(ownerCtx, fixture.store, connectAdminCall{
		bucketID:  fixture.runtime.bucketID,
		serviceID: fixture.runtime.serviceID,
	}, fixture.familyID.String())
	if err != nil || bound.appID == nil || *bound.appID != fixture.appID {
		t.Fatalf("expected owning bucket manager to bind hook, got bound=%#v err=%v", bound, err)
	}
}

// TestConnectLifecycleHookBlocksMixedCaseDiscriminators ensures Go's case-insensitive JSON
// decoding cannot bypass the snapshot/unifiedApp/bridge host-channel block.
func TestConnectLifecycleHookBlocksMixedCaseDiscriminators(t *testing.T) {
	host := &connectHookHost{
		session:    &store.ConnectSession{AuthName: "default"},
		metadata:   &fusedobject.ServiceMetadata{BaseURL: "https://api.example.com"},
		allowedOps: map[string]connectHookOperation{},
	}
	for _, payload := range []string{
		`{"Bridge":{"alias":"local","operation":"run","input":{}}}`,
		`{"BRIDGE":{"alias":"local","operation":"run","input":{}}}`,
		`{"Snapshot":{"key":"k"}}`,
		`{"sNaPsHoT":{"key":"k"}}`,
		`{"UnifiedApp":{"alias":"other","operation":"run","input":{}}}`,
		`{"UNIFIEDAPP":{"alias":"other","operation":"run","input":{}}}`,
		`{"Bridge":null}`,
	} {
		if _, err := host.Fetch(context.Background(), json.RawMessage(payload)); err == nil {
			t.Fatalf("expected mixed-case discriminator %s to be rejected", payload)
		}
	}
}

// TestConnectLifecycleHookRejectsPathTraversalParams verifies dot-segments and encoded
// traversal sequences fail before URL resolution or outbound HTTP dispatch, and checks
// missing verifier endpoint UUIDs cannot satisfy pinned manifest operations.
func TestConnectLifecycleHookRejectsPathTraversalParams(t *testing.T) {
	var outboundHits atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		outboundHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer provider.Close()

	endpoint := &fusedobject.Endpoint{
		ID:     uuid.New(),
		Name:   "getOrg",
		Method: http.MethodGet,
		Path:   "/orgs/{orgId}/resources",
		Parameters: []fusedobject.Parameter{
			{Name: "orgId", In: "path", Required: true},
		},
	}
	host := &connectHookHost{
		session:  &store.ConnectSession{AuthName: "default"},
		metadata: &fusedobject.ServiceMetadata{BaseURL: provider.URL},
		token:    oauthTokenResponse{AccessToken: "tok-traversal", TokenType: "Bearer"},
		allowedOps: map[string]connectHookOperation{
			executionOperationKey("acme", "getOrg"): {endpoint: endpoint},
		},
		pinnedBase: parseOptionalURL(provider.URL),
	}

	for _, badOrgID := range []string{".", "..", "%2e", "%2e%2e", "%2E%2E", ".%2e", "a/b", "a%2fb", `a\b`, "a%5cb", "%252e%252e"} {
		payload, err := json.Marshal(map[string]any{
			"service":   "acme",
			"operation": "getOrg",
			"input":     map[string]any{"path": map[string]any{"orgId": badOrgID}},
		})
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		if _, err := host.Fetch(context.Background(), payload); err == nil {
			t.Fatalf("expected path param %q to be rejected", badOrgID)
		}
	}
	if outboundHits.Load() != 0 {
		t.Fatalf("expected 0 outbound HTTP calls for traversal params, got %d", outboundHits.Load())
	}

	// Verify pinned endpoint UUID mismatch/missing ID is rejected by resolveConnectHookAllowedOperations.
	fixture := newConnectHookFixture(t, provider.URL, testHookBundle(`{input:{parse(v){return v}},output:{parse(v){return v}},async execute(){return []}}`))
	fixture.runtime.verifier.discoveryEndpoint = &fusedobject.Endpoint{
		ID:     uuid.Nil,
		Name:   fixture.opName,
		Method: http.MethodGet,
		Path:   "/resources",
	}
	manifestRaw := fixture.store.bundles[fixture.appID].Manifest
	manifest, err := ParseUnifiedAppManifestV2(manifestRaw)
	if err != nil {
		t.Fatalf("parse fixture manifest: %v", err)
	}
	session := &store.ConnectSession{
		ServiceID:        fixture.runtime.serviceID,
		ServiceVersionID: fixture.runtime.verifier.serviceMetadata.ServiceVersionID,
	}
	if _, err := resolveConnectHookAllowedOperations(context.Background(), manifest, manifest.Lifecycle[0], session, fixture.runtime.verifier.serviceMetadata, fixture.runtime.verifier); err == nil {
		t.Fatal("expected nil endpoint.ID to be rejected when manifest pins EndpointID")
	}
}

// TestConnectLifecycleHookRejectsOutputEchoingProvisionalTokens verifies any hook output
// echoing the provisional access or refresh token is rejected with zero persisted rows.
func TestConnectLifecycleHookRejectsOutputEchoingProvisionalTokens(t *testing.T) {
	const accessSecret = "prov-access-secret-echo-777"
	const refreshSecret = "prov-refresh-secret-echo-888"
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":%q,"refresh_token":%q,"token_type":"Bearer","expires_in":3600}`, accessSecret, refreshSecret)
			return
		}
		http.NotFound(w, r)
	}))
	defer provider.Close()

	bundleJS := testHookBundle(fmt.Sprintf(`{
		input:{parse(v){return v}},
		output:{parse(v){return v}},
		async execute(){
			return [{id:"t1", name:"Leaked Org", metadata:{debug:%q}}];
		}
	}`, accessSecret))
	fixture := newConnectHookFixture(t, provider.URL, bundleJS)
	router := fixture.buildRouter(true)
	_, state := fixture.startSession(t, router, map[string]any{
		"end_user_ref":  "user_token_echo",
		"app_family_id": fixture.familyID.String(),
		"scopes":        []string{"read"},
	})
	cbRR := httptest.NewRecorder()
	router.ServeHTTP(cbRR, httptest.NewRequest(http.MethodGet, "/workspace/connect/callback?state="+url.QueryEscape(state)+"&code=c1", nil))
	if cbRR.Code != http.StatusBadGateway {
		t.Fatalf("token-echo status=%d, want 502; body=%s", cbRR.Code, cbRR.Body.String())
	}
	if strings.Contains(cbRR.Body.String(), accessSecret) || strings.Contains(cbRR.Body.String(), refreshSecret) {
		t.Fatalf("callback response leaked provisional token: %s", cbRR.Body.String())
	}
	if fixture.store.persistCalls != 0 || len(fixture.store.savedByUser) != 0 || len(fixture.store.resByUser) != 0 {
		t.Fatalf("token-echo hook persisted state: persistCalls=%d saved=%d res=%d", fixture.store.persistCalls, len(fixture.store.savedByUser), len(fixture.store.resByUser))
	}

	// Cover every descriptor field plus HTML-special secrets and refresh tokens directly.
	meta := &fusedobject.ServiceMetadata{BaseURL: "https://api.example.com"}
	session := &store.ConnectSession{}
	htmlSecret := "tok<>&secret"
	token := oauthTokenResponse{AccessToken: accessSecret, RefreshToken: refreshSecret}
	cases := []struct {
		name string
		raw  string
		tok  oauthTokenResponse
	}{
		{"access in id", fmt.Sprintf(`[{"id":%q,"name":"ok"}]`, accessSecret), token},
		{"access in name", fmt.Sprintf(`[{"id":"ok","name":%q}]`, accessSecret), token},
		{"access in type", fmt.Sprintf(`[{"id":"ok","name":"ok","type":%q}]`, accessSecret), token},
		{"access in baseUrl", fmt.Sprintf(`[{"id":"ok","name":"ok","baseUrl":"https://api.example.com/%s"}]`, accessSecret), token},
		{"access in metadata value", fmt.Sprintf(`[{"id":"ok","name":"ok","metadata":{"nested":{"k":%q}}}]`, accessSecret), token},
		{"access in metadata key", fmt.Sprintf(`[{"id":"ok","name":"ok","metadata":{%q:"v"}}]`, accessSecret), token},
		{"access in scopes", fmt.Sprintf(`[{"id":"ok","name":"ok","scopes":[%q]}]`, accessSecret), token},
		{"refresh in metadata", fmt.Sprintf(`[{"id":"ok","name":"ok","metadata":{"r":%q}}]`, refreshSecret), token},
		{"unicode escaped access", `[{"id":"\u0070rov-access-secret-echo-777","name":"ok"}]`, token},
		{"html special secret in metadata", fmt.Sprintf(`[{"id":"ok","name":"ok","metadata":{"s":%q}}]`, htmlSecret), oauthTokenResponse{AccessToken: htmlSecret}},
	}
	for _, tc := range cases {
		if _, err := decodeAndValidateConnectHookOutput(json.RawMessage(tc.raw), session, meta, tc.tok); err == nil {
			t.Fatalf("case %q: expected token-echoing output to be rejected", tc.name)
		}
	}
}
