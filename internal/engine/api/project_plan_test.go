package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

type fakePublishedServiceStore struct {
	store.Store
	items map[string]*store.PublishedService
	team  store.Team
}

// GetTeamBySlug returns the configured active team for publish-handler tests.
func (f *fakePublishedServiceStore) GetTeamBySlug(_ context.Context, slug string) (store.Team, error) {
	if f.team.Slug == slug {
		return f.team, nil
	}
	return store.Team{}, store.ErrTeamNotFound
}

// PublishService persists immutable versions in memory and enforces conflict detection.
func (f *fakePublishedServiceStore) PublishService(_ context.Context, svc store.PublishedService) (*store.PublishedService, error) {
	if err := store.ValidatePublishedService(&svc); err != nil {
		return nil, err
	}
	key := svc.ServiceRef + "@" + svc.Version
	if existing, ok := f.items[key]; ok {
		if existing.SourceHash != svc.SourceHash {
			return nil, store.ErrPublishedServiceConflict
		}
		cp := *existing
		return &cp, nil
	}
	cp := svc
	f.items[key] = &cp
	return &cp, nil
}

// GetPublishedService fetches one exact published extension from memory.
func (f *fakePublishedServiceStore) GetPublishedService(_ context.Context, ref, version string) (*store.PublishedService, error) {
	item, ok := f.items[ref+"@"+version]
	if !ok {
		return nil, store.ErrPublishedServiceNotFound
	}
	cp := *item
	return &cp, nil
}

// ListPublishedServices returns all stored extensions optionally filtered by service_ref.
func (f *fakePublishedServiceStore) ListPublishedServices(_ context.Context, ref string) ([]store.PublishedService, error) {
	out := make([]store.PublishedService, 0)
	for _, item := range f.items {
		if ref == "" || item.ServiceRef == ref {
			out = append(out, *item)
		}
	}
	return out, nil
}

// ResolveLatestCompatiblePublishedService returns the first matching extension for unit tests.
func (f *fakePublishedServiceStore) ResolveLatestCompatiblePublishedService(_ context.Context, ref, version string) (*store.PublishedService, error) {
	if version != "" {
		if item, ok := f.items[ref+"@"+version]; ok {
			cp := *item
			return &cp, nil
		}
	}
	for _, item := range f.items {
		if item.ServiceRef == ref {
			cp := *item
			return &cp, nil
		}
	}
	return nil, store.ErrPublishedServiceNotFound
}

// TestPublishedServiceHTTPHandlers validates POST /services/publish and GET /services/published.
func TestPublishedServiceHTTPHandlers(t *testing.T) {
	accountID, teamID := uuid.New(), uuid.New()
	parentSvc, parentVer := uuid.New(), uuid.New()
	extStore := &fakePublishedServiceStore{
		items: map[string]*store.PublishedService{},
		team:  store.Team{ID: teamID, Slug: "platform", Status: store.TeamStatusActive},
	}
	router := newControlTestRouter(accountID)
	router.Post("/services/publish", PublishServiceHandler(extStore))
	router.Get("/services/published", ListPublishedServicesHandler(extStore))

	body, _ := json.Marshal(map[string]any{
		"service_ref":               "acme/billing",
		"version":                   "1.0.0",
		"owner_team":                "platform",
		"parent_service_id":         parentSvc.String(),
		"parent_service_version_id": parentVer.String(),
		"default_headers":           map[string]string{"x-env": "prod"},
		"timeout_ms":                4000,
		"source_hash":               "sha256:abc",
	})
	req := httptest.NewRequest(http.MethodPost, "/services/publish", bytes.NewReader(body))
	req.Header.Set("X-API-Key", "fsk_test")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("publish status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Conflicting source_hash for the same version must return 409 Conflict.
	conflictBody, _ := json.Marshal(map[string]any{
		"service_ref":               "acme/billing",
		"version":                   "1.0.0",
		"owner_team":                "platform",
		"parent_service_id":         parentSvc.String(),
		"parent_service_version_id": parentVer.String(),
		"source_hash":               "sha256:different",
	})
	reqConflict := httptest.NewRequest(http.MethodPost, "/services/publish", bytes.NewReader(conflictBody))
	reqConflict.Header.Set("X-API-Key", "fsk_test")
	recConflict := httptest.NewRecorder()
	router.ServeHTTP(recConflict, reqConflict)
	if recConflict.Code != http.StatusConflict {
		t.Fatalf("conflict status=%d body=%s, want 409", recConflict.Code, recConflict.Body.String())
	}

	// Protected header must be rejected with 400 Bad Request.
	badHeaderBody, _ := json.Marshal(map[string]any{
		"service_ref":               "acme/billing",
		"version":                   "1.0.1",
		"owner_team":                "platform",
		"parent_service_id":         parentSvc.String(),
		"parent_service_version_id": parentVer.String(),
		"default_headers":           map[string]string{"Authorization": "Bearer secret"},
		"source_hash":               "sha256:hdr",
	})
	reqBad := httptest.NewRequest(http.MethodPost, "/services/publish", bytes.NewReader(badHeaderBody))
	reqBad.Header.Set("X-API-Key", "fsk_test")
	recBad := httptest.NewRecorder()
	router.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("protected header status=%d body=%s, want 400", recBad.Code, recBad.Body.String())
	}

	// GET /services/published returns the published extension filtered by service_ref.
	reqList := httptest.NewRequest(http.MethodGet, "/services/published?service_ref=acme/billing", nil)
	reqList.Header.Set("X-API-Key", "fsk_test")
	recList := httptest.NewRecorder()
	router.ServeHTTP(recList, reqList)
	if recList.Code != http.StatusOK || !strings.Contains(recList.Body.String(), `"acme/billing"`) {
		t.Fatalf("list status=%d body=%s", recList.Code, recList.Body.String())
	}

	// Callers lacking catalogue.manage must be denied publish access with 403 Forbidden.
	deniedRouter := chiRouterWithReadOnlyActor(t, accountID)
	deniedRouter.Post("/services/publish", PublishServiceHandler(extStore))
	reqNoPerm := httptest.NewRequest(http.MethodPost, "/services/publish", bytes.NewReader(body))
	reqNoPerm.Header.Set("X-API-Key", "fsk_test")
	recNoPerm := httptest.NewRecorder()
	deniedRouter.ServeHTTP(recNoPerm, reqNoPerm)
	if recNoPerm.Code != http.StatusForbidden {
		t.Fatalf("unauthorized publish status=%d body=%s, want 403", recNoPerm.Code, recNoPerm.Body.String())
	}
}

// chiRouterWithReadOnlyActor mounts a middleware attaching an actor with only workspace.read.
func chiRouterWithReadOnlyActor(t *testing.T, accountID uuid.UUID) chi.Router {
	t.Helper()
	router := chi.NewRouter()
	wsID := uuid.New()
	snap, err := appPermissionTestSnapshot(1, accesscontrol.Grant{
		Permission: accesscontrol.PermissionWorkspaceRead,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: wsID},
	})
	if err != nil {
		t.Fatal(err)
	}
	actor := accesscontrol.Actor{
		AccountID: accountID, WorkspaceID: wsID, SubjectID: uuid.New(), CredentialID: uuid.New(),
		Kind: accesscontrol.SubjectUser, Authorization: snap,
	}
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(accesscontrol.ContextWithActor(r.Context(), actor)))
		})
	})
	return router
}

// TestProjectPlanEnvelopeValidation verifies every structural, security, limit, and migration guard.
func TestProjectPlanEnvelopeValidation(t *testing.T) {
	validFiles := []ProjectSourceFile{{Path: "fused/apps/demo.ts", Content: `export const ok = true;`}}
	validHash := ComputeCanonicalProjectSourceHash(validFiles)

	// Valid envelope passes and preserves recomputed canonical digest.
	if _, err := validateProjectEnvelope(&ProjectSourceEnvelope{
		Version: ProjectEnvelopeVersion, EntryPath: "fused/apps/demo.ts", Files: validFiles, SourceHash: validHash,
	}); err != nil {
		t.Fatalf("valid envelope rejected: %v", err)
	}

	// Omitted source_hash must be rejected loudly rather than filled in silently.
	if _, err := validateProjectEnvelope(&ProjectSourceEnvelope{
		Version: ProjectEnvelopeVersion, EntryPath: "fused/apps/demo.ts", Files: validFiles,
	}); err == nil {
		t.Fatal("missing source_hash accepted")
	}

	// Hash mismatch must fail loudly.
	if _, err := validateProjectEnvelope(&ProjectSourceEnvelope{
		Version: ProjectEnvelopeVersion, EntryPath: "fused/apps/demo.ts", Files: validFiles, SourceHash: "sha256:wrong",
	}); err == nil {
		t.Fatal("mismatched source_hash accepted")
	}

	// Unsafe/traversal/backslash/absolute/unsorted paths must be rejected.
	for _, badPath := range []string{"../escape.ts", "/abs.ts", "dir\\file.ts", "./dot.ts", strings.Repeat("a", MaxProjectPathBytes+1) + ".ts"} {
		files := []ProjectSourceFile{{Path: badPath, Content: "x"}}
		if _, err := validateProjectEnvelope(&ProjectSourceEnvelope{Version: 2, EntryPath: badPath, Files: files, SourceHash: ComputeCanonicalProjectSourceHash(files)}); err == nil {
			t.Fatalf("unsafe path %q accepted", badPath)
		}
	}

	// Unused unreachable file must be rejected.
	unused := []ProjectSourceFile{
		{Path: "fused/apps/demo.ts", Content: "export const a = 1;"},
		{Path: "fused/apps/unused.ts", Content: "export const b = 2;"},
	}
	if _, err := validateProjectEnvelope(&ProjectSourceEnvelope{Version: 2, EntryPath: "fused/apps/demo.ts", Files: unused, SourceHash: ComputeCanonicalProjectSourceHash(unused)}); err == nil {
		t.Fatal("unused unreachable file accepted")
	}

	// Import depth exceeding MaxProjectGraphDepth (16) must be rejected.
	deepFiles := make([]ProjectSourceFile, 0, MaxProjectGraphDepth+2)
	for i := 0; i <= MaxProjectGraphDepth+1; i++ {
		name := fmt.Sprintf("f%02d.ts", i)
		content := "export const leaf = 1;"
		if i <= MaxProjectGraphDepth {
			content = fmt.Sprintf(`import { leaf } from "./f%02d"; export { leaf };`, i+1)
		}
		deepFiles = append(deepFiles, ProjectSourceFile{Path: name, Content: content})
	}
	if _, err := validateProjectEnvelope(&ProjectSourceEnvelope{Version: 2, EntryPath: "f00.ts", Files: deepFiles, SourceHash: ComputeCanonicalProjectSourceHash(deepFiles)}); err == nil {
		t.Fatal("import graph depth > 16 accepted")
	}

	// AST cross-check rejects unreachable files even when regex sees a commented-out relative import.
	commented := map[string]string{
		"fused/apps/demo.ts":   `// import "./unused";` + "\nexport const ok = true;",
		"fused/apps/unused.ts": "export const hidden = 1;",
	}
	if err := validateDiscoveredImportGraph("fused/apps/demo.ts", commented, map[string][]string{"fused/apps/demo.ts": {}}); err == nil {
		t.Fatal("AST cross-check accepted unreachable file referenced only in comment")
	}
	// Multi-file projects with a nil AST import map must fail closed instead of bypassing reachability.
	if err := validateDiscoveredImportGraph("fused/apps/demo.ts", commented, nil); err == nil {
		t.Fatal("AST cross-check failed open when imports map was nil for multi-file project")
	}

	// Legacy inline config and mutually exclusive project+config requests must return 400 with migration hint.
	router := newControlTestRouter(uuid.New())
	router.Post("/unified-app-config/plan", UnifiedAppConfigPlanHandler(&mockConfigStore{}, &workspaceTestStore{}, nil))
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"v1 inline config", `{"config":{"apiVersion":"fused/v1","kind":"unified_app","source":"buildUnifiedApp({})"}}`, "export default app(...)"},
		{"both project and config", `{"project":{"version":2,"entry_path":"a.ts","files":[{"path":"a.ts","content":"x"}],"source_hash":"sha256:x"},"config":{}}`, "mutually exclusive"},
	} {
		req := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", strings.NewReader(tc.body))
		req.Header.Set("X-API-Key", "fsk_test")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("%s: status=%d body=%s, want 400 containing %q", tc.name, rec.Code, rec.Body.String(), tc.want)
		}
	}
}

// TestValidateCompiledExecutionPinsV2DetectsTamperedEntryEdges ensures both the union
// AND every entry's direct/transitive edges are verified against QuickJS inspection output.
func TestValidateCompiledExecutionPinsV2DetectsTamperedEntryEdges(t *testing.T) {
	svcID, verID, ep1, ep2 := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	analyzedRaw := makeTestManifestV2(t, testManifestV2Options{
		Operations: []ManifestV2OperationPin{
			{ID: "op_1", ServiceLocalID: "svc_a", Service: "svc", Operation: "read", ServiceID: svcID, ServiceVersionID: verID, EndpointID: ep1},
			{ID: "op_2", ServiceLocalID: "svc_a", Service: "svc", Operation: "write", ServiceID: svcID, ServiceVersionID: verID, EndpointID: ep2},
		},
	})
	analyzed, err := ParseUnifiedAppManifestV2(analyzedRaw)
	if err != nil {
		t.Fatal(err)
	}
	admitted := []compilerBundleSelection{
		{Service: "svc", Operation: "read", ServiceID: svcID, ServiceVersionID: verID, EndpointID: ep1},
		{Service: "svc", Operation: "write", ServiceID: svcID, ServiceVersionID: verID, EndpointID: ep2},
	}
	// Matching manifest passes cleanly.
	if err := validateCompiledExecutionPinsV2(analyzedRaw, admitted, analyzed); err != nil {
		t.Fatalf("matching manifest rejected: %v", err)
	}
	// Tampering with an entry's directOperationIds (even while keeping the union identical!) must fail.
	tampered := *analyzed
	tampered.Entries = append([]ManifestV2EntryDefinition(nil), analyzed.Entries...)
	tampered.Entries[0].DirectOperationIds = []string{"op_1"}
	tampered.Entries[0].TransitiveOperationIds = []string{"op_2"}
	tamperedRaw, _ := json.Marshal(tampered)
	if err := validateCompiledExecutionPinsV2(tamperedRaw, admitted, analyzed); err == nil {
		t.Fatal("tampered entry edge was accepted")
	}
	// Nil analyzed baseline must fail closed.
	if err := validateCompiledExecutionPinsV2(analyzedRaw, admitted, nil); err == nil {
		t.Fatal("nil analyzed manifest was accepted")
	}
	// Swapping op_1 <-> op_2 IDs while preserving the operation union must fail.
	swapped := *analyzed
	swapped.Operations = append([]ManifestV2OperationPin(nil), analyzed.Operations...)
	swapped.Operations[0].ID = "op_2"
	swapped.Operations[1].ID = "op_1"
	swappedRaw, _ := json.Marshal(swapped)
	if err := validateCompiledExecutionPinsV2(swappedRaw, admitted, analyzed); err == nil {
		t.Fatal("swapped op IDs were accepted")
	}
	// Tampering with triggers, lifecycle, recovery, snapshot, kind, or calledAppExports must fail.
	for _, tc := range []struct {
		name   string
		mutate func(m *UnifiedAppManifestV2)
	}{
		{"entry kind", func(m *UnifiedAppManifestV2) { m.Entries[0].Kind = "trigger" }},
		{"calledAppExports", func(m *UnifiedAppManifestV2) { m.Entries[0].CalledAppExports = []string{"dep.run"} }},
		{"approvedEntryCalls", func(m *UnifiedAppManifestV2) { m.Entries[0].ApprovedEntryCalls = []string{"other"} }},
		{"snapshot", func(m *UnifiedAppManifestV2) {
			m.Entries[0].Snapshot = true
			m.Entries[0].Recovery = &ManifestV2RecoveryPolicy{Mode: "automatic", MaxAttempts: 2, BackoffSeconds: 1}
		}},
		{"triggers", func(m *UnifiedAppManifestV2) {
			m.Triggers = []ManifestV2TriggerBinding{{ID: "t1", Kind: "webhook", SourceRef: "svc_a", HandlerEntryID: m.Entries[0].ID, OperationIDs: []string{"op_1"}}}
		}},
		{"lifecycle", func(m *UnifiedAppManifestV2) {
			m.Lifecycle = []ManifestV2LifecycleBinding{{Phase: "onConnect", ServiceLocalID: "svc_a", HandlerEntryID: m.Entries[0].ID}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copyM := *analyzed
			copyM.Entries = append([]ManifestV2EntryDefinition(nil), analyzed.Entries...)
			tc.mutate(&copyM)
			raw, _ := json.Marshal(copyM)
			if err := validateCompiledExecutionPinsV2(raw, admitted, analyzed); err == nil {
				t.Fatalf("tampered %s was accepted", tc.name)
			}
		})
	}
}

// TestMajorVersionCompatibleStrictSemver verifies caret lower bounds match store resolution rules.
func TestMajorVersionCompatibleStrictSemver(t *testing.T) {
	cases := []struct {
		actual     string
		constraint string
		want       bool
	}{
		{"1.0.0", "^1.2.0", false},
		{"1.1.9", "^1.2.0", false},
		{"1.2.0", "^1.2.0", true},
		{"1.2.3", "^1.2.0", true},
		{"2.0.0", "^1.2.0", false},
		{"1.5.0", "1.x", true},
		{"2.0.0", "1.x", false},
	}
	for _, tc := range cases {
		if got := majorVersionCompatible(tc.actual, tc.constraint); got != tc.want {
			t.Fatalf("majorVersionCompatible(%q, %q) = %v, want %v", tc.actual, tc.constraint, got, tc.want)
		}
	}
}

// TestCompilerPassPreservesUnderlyingError verifies runDiscoverPass and runAnalyzePass
// propagate 503/504/context errors when stdout is empty or non-JSON.
func TestCompilerPassPreservesUnderlyingError(t *testing.T) {
	prev := runCompilerPass
	t.Cleanup(func() { runCompilerPass = prev })
	sentinel := workspaceConfigHTTPError{status: http.StatusGatewayTimeout, message: "unified app compiler timed out"}
	runCompilerPass = func(_ context.Context, _ string, _ []byte) ([]byte, error) {
		return nil, sentinel
	}
	var got workspaceConfigHTTPError
	if _, err := runDiscoverPass(context.Background(), map[string]string{"a.ts": ""}, "a.ts", nil); !errors.As(err, &got) || got.status != http.StatusGatewayTimeout || got.message != sentinel.message {
		t.Fatalf("runDiscoverPass err = %v, want %v", err, sentinel)
	}
	got = workspaceConfigHTTPError{}
	if _, _, err := runAnalyzePass(context.Background(), map[string]string{"a.ts": ""}, "a.ts", nil, nil, nil); !errors.As(err, &got) || got.status != http.StatusGatewayTimeout || got.message != sentinel.message {
		t.Fatalf("runAnalyzePass err = %v, want %v", err, sentinel)
	}
	// Partial JSON stdout without error diagnostics must still preserve passErr instead of degrading to 400.
	runCompilerPass = func(_ context.Context, _ string, _ []byte) ([]byte, error) {
		return []byte(`{}`), sentinel
	}
	got = workspaceConfigHTTPError{}
	if _, err := runDiscoverPass(context.Background(), map[string]string{"a.ts": ""}, "a.ts", nil); !errors.As(err, &got) || got.status != http.StatusGatewayTimeout || got.message != sentinel.message {
		t.Fatalf("runDiscoverPass partial JSON err = %v, want %v", err, sentinel)
	}
	got = workspaceConfigHTTPError{}
	if _, _, err := runAnalyzePass(context.Background(), map[string]string{"a.ts": ""}, "a.ts", nil, nil, nil); !errors.As(err, &got) || got.status != http.StatusGatewayTimeout || got.message != sentinel.message {
		t.Fatalf("runAnalyzePass partial JSON err = %v, want %v", err, sentinel)
	}
}

// TestProjectPlanPropagatesStoreErrors verifies resolveProjectServices and computeProjectPlanDiff
// fail explicitly with 503 on database errors instead of masking them as 400 or falling back silently.
func TestProjectPlanPropagatesStoreErrors(t *testing.T) {
	dbErr := errors.New("postgres down")
	discovery := &compilerDiscoverResult{
		Services: []compilerServiceRef{{Ref: "acme/crm", Version: "^1.0.0"}},
	}
	svcID, verID := uuid.New(), uuid.New()
	cases := []struct {
		name      string
		configure func(*failingProjectStore)
	}{
		{
			name:      "published service lookup",
			configure: func(f *failingProjectStore) { f.resolvePublishedErr = dbErr },
		},
		{
			name: "published parent version label",
			configure: func(f *failingProjectStore) {
				f.published = &store.PublishedService{
					ServiceRef:             "acme/crm",
					Version:                "1.0.0",
					ParentServiceID:        svcID,
					ParentServiceVersionID: verID,
				}
				f.versionsErr = dbErr
			},
		},
		{
			name: "resolve workspace service IDs",
			configure: func(f *failingProjectStore) {
				f.resolvePublishedErr = store.ErrPublishedServiceNotFound
				f.resolveIDsErr = dbErr
			},
		},
		{
			name: "latest activated service version",
			configure: func(f *failingProjectStore) {
				f.resolvePublishedErr = store.ErrPublishedServiceNotFound
				f.resolvedIDs = map[string]uuid.UUID{"acme/crm": svcID}
				f.listServicesErr = dbErr
			},
		},
		{
			name: "list service contract metadata",
			configure: func(f *failingProjectStore) {
				f.resolvePublishedErr = store.ErrPublishedServiceNotFound
				f.resolvedIDs = map[string]uuid.UUID{"acme/crm": svcID}
				f.activeServices = []store.WorkspaceService{{ServiceID: svcID, ServiceVersionID: verID, Version: "1.0.0"}}
				f.endpointsErr = nil
				f.metadataErr = dbErr
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &failingProjectStore{
				workspaceTestStore: &workspaceTestStore{accountID: uuid.New()},
				err:                dbErr,
				endpointsErr:       dbErr,
			}
			tc.configure(s)
			_, _, _, _, err := resolveProjectServices(context.Background(), s, discovery)
			var httpErr workspaceConfigHTTPError
			if !errors.As(err, &httpErr) || httpErr.status != http.StatusServiceUnavailable {
				t.Fatalf("resolveProjectServices(%s) err = %v, want 503", tc.name, err)
			}
		})
	}
	s := &failingProjectStore{
		workspaceTestStore: &workspaceTestStore{accountID: uuid.New()},
		err:                dbErr,
	}
	manifest := &UnifiedAppManifestV2{App: ManifestV2AppMetadata{Name: "demo", Version: "1.0.0"}}
	if _, err := computeProjectPlanDiff(context.Background(), s, uuid.New(), manifest, nil, "sha256:x"); err == nil {
		t.Fatal("expected computeProjectPlanDiff to propagate ListAppFamilies error")
	}
}

// TestPersistProjectPlanRequiresBucketForServiceCalls verifies service-backed plans fail at plan
// time with 400 when bucket is omitted rather than failing later during apply.
func TestPersistProjectPlanRequiresBucketForServiceCalls(t *testing.T) {
	manifest := &UnifiedAppManifestV2{App: ManifestV2AppMetadata{Name: "demo", Version: "1.0.0"}}
	selections := []models.SDKSelection{{SchemaVersion: models.AppSelectionSchemaVersion, ServiceID: uuid.New(), ServiceVersionID: uuid.New()}}
	_, err := persistProjectPlan(
		context.Background(),
		&mockConfigStore{},
		&workspaceTestStore{accountID: uuid.New()},
		accesscontrol.Actor{},
		configOwner{},
		"demo",
		nil,
		UnifiedAppPlanRequest{Bucket: "   "},
		manifest,
		&compilerAnalyzeResult{},
		&compilerBundleResult{BundleDigest: "sha256:b", Code: "export default {};"},
		json.RawMessage(`{}`),
		selections,
		nil,
		nil,
		1,
		nil,
		"",
		nil,
	)
	var httpErr workspaceConfigHTTPError
	if !errors.As(err, &httpErr) || httpErr.status != http.StatusBadRequest {
		t.Fatalf("persistProjectPlan err = %v, want 400 Bad Request", err)
	}
}

// TestCheckStepRecoveryEligibilityNestedAppCalls verifies plan-time rejection for
// explicit stepRecovery/snapshot on nested app callers and warning details on downgrades.
func TestCheckStepRecoveryEligibilityNestedAppCalls(t *testing.T) {
	// Return a heap-allocated bool pointer for optional Manifest v2 stepRecovery fields.
	boolPtr := func(v bool) *bool { return &v }
	// Explicit stepRecovery: true or snapshot: true with nested app calls must fail at plan time.
	for _, tc := range []struct {
		name  string
		entry ManifestV2EntryDefinition
	}{
		{
			name: "explicit stepRecovery true with CalledAppExports",
			entry: ManifestV2EntryDefinition{
				ID:               "entry_nested_step",
				Kind:             "function",
				StepRecovery:     boolPtr(true),
				CalledAppExports: []string{"dir.lookup"},
			},
		},
		{
			name: "explicit snapshot true with CalledAppExports",
			entry: ManifestV2EntryDefinition{
				ID:               "entry_nested_snap",
				Kind:             "function",
				Snapshot:         true,
				CalledAppExports: []string{"dir.lookup"},
			},
		},
		{
			name: "stepRecovery false with snapshot true and CalledAppExports",
			entry: ManifestV2EntryDefinition{
				ID:               "entry_nested_false_snap",
				Kind:             "function",
				StepRecovery:     boolPtr(false),
				Snapshot:         true,
				CalledAppExports: []string{"dir.lookup"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest := &UnifiedAppManifestV2{Entries: []ManifestV2EntryDefinition{tc.entry}}
			_, err := checkStepRecoveryEligibility(manifest, nil)
			if err == nil || !strings.Contains(err.Error(), "nested app exports") || !strings.Contains(err.Error(), "dir.lookup") {
				t.Fatalf("checkStepRecoveryEligibility(%s) err = %v, want error mentioning nested app exports and dir.lookup", tc.name, err)
			}
		})
	}

	// Implicit downgrade with CalledAppExports emits step_recovery_disabled noting nested app calls.
	downgraded := &UnifiedAppManifestV2{
		Entries: []ManifestV2EntryDefinition{
			{
				ID:               "entry_downgraded",
				Kind:             "function",
				StepRecovery:     boolPtr(false),
				Snapshot:         false,
				CalledAppExports: []string{"dir.lookup"},
			},
			{
				ID:           "entry_manual_off",
				Kind:         "function",
				StepRecovery: boolPtr(false),
				Snapshot:     false,
			},
		},
	}
	warnings, err := checkStepRecoveryEligibility(downgraded, nil)
	if err != nil {
		t.Fatalf("unexpected error for disabled entries: %v", err)
	}
	if len(warnings) != 2 {
		t.Fatalf("got %d warnings, want 2: %+v", len(warnings), warnings)
	}
	nestedMsg, _ := warnings[0]["message"].(string)
	if warnings[0]["code"] != "step_recovery_disabled" || !strings.Contains(nestedMsg, "nested app exports") || !strings.Contains(nestedMsg, "dir.lookup") {
		t.Fatalf("unexpected nested downgrade warning: %+v", warnings[0])
	}
	manualMsg, _ := warnings[1]["message"].(string)
	if warnings[1]["code"] != "step_recovery_disabled" || !strings.Contains(manualMsg, "explicitly disables") {
		t.Fatalf("unexpected explicit opt-out warning: %+v", warnings[1])
	}
}

// TestResolveReplayEntryRejectsMissingExplicitEntryID ensures an explicit recorded EntryID
// missing from a single-export manifest returns ErrUnifiedAppExportNotFound instead of falling through.
func TestResolveReplayEntryRejectsMissingExplicitEntryID(t *testing.T) {
	raw := makeTestManifestV2(t, testManifestV2Options{})
	manifest, err := ParseUnifiedAppManifestV2(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resolveReplayEntry(raw, manifest, &store.ExecutionResult{EntryID: "entry_missing"}); !errors.Is(err, ErrUnifiedAppExportNotFound) {
		t.Fatalf("resolveReplayEntry err = %v, want ErrUnifiedAppExportNotFound", err)
	}
}

var (
	_ store.ServiceExtensionStore             = (*failingProjectStore)(nil)
	_ store.ServiceContractMetadataBatchStore = (*failingProjectStore)(nil)
)

type failingProjectStore struct {
	*workspaceTestStore
	store.ServiceExtensionStore
	err                 error
	published           *store.PublishedService
	resolvePublishedErr error
	versionsErr         error
	resolvedIDs         map[string]uuid.UUID
	resolveIDsErr       error
	activeServices      []store.WorkspaceService
	listServicesErr     error
	endpointsErr        error
	metadataErr         error
}

// ResolveLatestCompatiblePublishedService simulates a published service lookup or outage for error-propagation tests.
func (f *failingProjectStore) ResolveLatestCompatiblePublishedService(_ context.Context, _, _ string) (*store.PublishedService, error) {
	if f.resolvePublishedErr != nil {
		return nil, f.resolvePublishedErr
	}
	if f.published != nil {
		return f.published, nil
	}
	return nil, f.err
}

// ListWorkspaceServiceVersionsForServices simulates version-label outages for published services.
func (f *failingProjectStore) ListWorkspaceServiceVersionsForServices(_ context.Context, _ []uuid.UUID) (map[uuid.UUID][]store.WorkspaceServiceVersion, error) {
	return nil, f.versionsErr
}

// ResolveWorkspaceServiceIDsByKeys simulates service key lookup failures or seeded IDs.
func (f *failingProjectStore) ResolveWorkspaceServiceIDsByKeys(_ context.Context, _ []string) (map[string]uuid.UUID, error) {
	if f.resolveIDsErr != nil {
		return nil, f.resolveIDsErr
	}
	return f.resolvedIDs, nil
}

// ListWorkspaceServices simulates workspace service catalog outages or seeded active versions.
func (f *failingProjectStore) ListWorkspaceServices(_ context.Context, _ []string) ([]store.WorkspaceService, error) {
	if f.listServicesErr != nil {
		return nil, f.listServicesErr
	}
	return f.activeServices, nil
}

// ListServiceContractEndpointsForSelections satisfies the contract store type assertion in tests.
func (f *failingProjectStore) ListServiceContractEndpointsForSelections(_ context.Context, _ []store.ServiceContractEndpointSelection, _ []string) ([]store.ServiceContractEndpointMatch, error) {
	if f.endpointsErr != nil {
		return nil, f.endpointsErr
	}
	return nil, nil
}

// ListServiceContractMetadata simulates metadata lookup outages for digest error-propagation tests.
func (f *failingProjectStore) ListServiceContractMetadata(_ context.Context, _ []store.ServiceContractMetadataRef) (map[store.ServiceContractMetadataRef]*fusedobject.ServiceMetadata, error) {
	return nil, f.metadataErr
}

// ListAppFamilies simulates a database outage for diff error-propagation tests.
func (f *failingProjectStore) ListAppFamilies(_ context.Context, _ uuid.UUID, _ string, _, _ int) ([]store.AppFamily, int, error) {
	return nil, 0, f.err
}

// TestProjectPlan3PassEndToEndWithVendoredCompiler drives the real vendored 3-pass compiler
// and QuickJS WASM inspector against a multi-file v2 app project.
func TestProjectPlan3PassEndToEndWithVendoredCompiler(t *testing.T) {
	requireCompileIsolation(t)
	t.Setenv("FUSED_EXECUTION_COMPILER", "../../../runtime/execution/dist/src/cli.js")

	files := []ProjectSourceFile{
		{
			Path: "fused/apps/demo.ts",
			Content: `import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";
import { formatGreeting } from "./helper";

export default app("demo-v2", { version: "1.0.0", team: "platform" }, () => {
  const greet = useFunction({
    input: z.object({ name: z.string() }),
    output: z.object({ message: z.string() }),
    async execute({ input }) {
      return { message: formatGreeting(input.name) };
    },
  });
  return { greeting: { say: greet } };
});`,
		},
		{
			Path:    "fused/apps/helper.ts",
			Content: `export function formatGreeting(name: string): string { return "Hello, " + name; }`,
		},
	}
	hash := ComputeCanonicalProjectSourceHash(files)
	env := &ProjectSourceEnvelope{
		Version:    ProjectEnvelopeVersion,
		EntryPath:  "fused/apps/demo.ts",
		Files:      files,
		SourceHash: hash,
	}
	accountID := uuid.New()
	teamID := uuid.New()
	ws := &projectPlanTestStore{
		workspaceTestStore: &workspaceTestStore{accountID: accountID, workspaceID: uuid.New()},
		team:               store.Team{ID: teamID, Slug: "platform", Status: store.TeamStatusActive},
		allowGrants:        true,
	}
	configs := &mockConfigStore{}
	router := newControlTestRouter(accountID)
	router.Post("/unified-app-config/plan", UnifiedAppConfigPlanHandler(configs, ws, nil))

	body, _ := json.Marshal(map[string]any{
		"source_hash": hash,
		"owner_team":  "platform",
		"project":     env,
	})
	req := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", bytes.NewReader(body))
	req.Header.Set("X-API-Key", "fsk_test")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("3-pass plan status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		PlanID         string               `json:"plan_id"`
		SourceHash     string               `json:"source_hash"`
		ManifestDigest string               `json:"manifest_digest"`
		BundleDigest   string               `json:"bundle_digest"`
		Manifest       UnifiedAppManifestV2 `json:"manifest"`
		Diff           unifiedAppPlanDiff   `json:"diff"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode plan response: %v", err)
	}
	if resp.PlanID == "" || resp.SourceHash != hash || resp.ManifestDigest == "" || resp.BundleDigest == "" {
		t.Fatalf("incomplete plan response: %+v", resp)
	}
	if resp.Manifest.Exports["greeting.say"] == "" {
		t.Fatalf("missing exported operation greeting.say in manifest: %+v", resp.Manifest.Exports)
	}
	if len(resp.Diff.PublicOperations.Added) != 1 || resp.Diff.PublicOperations.Added[0] != "greeting.say" {
		t.Fatalf("unexpected plan diff: %+v", resp.Diff)
	}

	// Denied operation grants must return 403 operation_grant_denied with ZERO plan persisted.
	ws.allowGrants = false
	deniedConfigs := &mockConfigStore{}
	deniedRouter := newControlTestRouter(accountID)
	deniedRouter.Post("/unified-app-config/plan", UnifiedAppConfigPlanHandler(deniedConfigs, ws, nil))
	reqDenied := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", bytes.NewReader(body))
	reqDenied.Header.Set("X-API-Key", "fsk_test")
	recDenied := httptest.NewRecorder()
	deniedRouter.ServeHTTP(recDenied, reqDenied)
	if recDenied.Code != http.StatusForbidden || !strings.Contains(recDenied.Body.String(), "operation_grant_denied") || deniedConfigs.createdPlan != nil {
		t.Fatalf("denied grant status=%d body=%s createdPlan=%v", recDenied.Code, recDenied.Body.String(), deniedConfigs.createdPlan)
	}
}

type projectPlanTestStore struct {
	*workspaceTestStore
	team        store.Team
	allowGrants bool
}

// GetTeamBySlug returns the configured active test team.
func (s *projectPlanTestStore) GetTeamBySlug(_ context.Context, slug string) (store.Team, error) {
	if s.team.Slug == slug {
		return s.team, nil
	}
	return store.Team{}, store.ErrTeamNotFound
}

// ListAppFamilies returns no existing families so the test exercises fresh-family diffing.
func (s *projectPlanTestStore) ListAppFamilies(_ context.Context, _ uuid.UUID, _ string, _, _ int) ([]store.AppFamily, int, error) {
	return nil, 0, nil
}

// CheckOperationGrants models allow/deny decisions for 3-pass planner unit tests.
func (s *projectPlanTestStore) CheckOperationGrants(
	_ context.Context,
	_, _ uuid.UUID,
	_, _ *uuid.UUID,
	reqs []store.OperationGrantRequirement,
) (*store.OperationGrantCheckResult, error) {
	if s.allowGrants {
		return &store.OperationGrantCheckResult{Allowed: true, ApprovalRevision: 1}, nil
	}
	return &store.OperationGrantCheckResult{
		Allowed: false,
		Missing: []store.MissingOperationGrant{{
			EntryID:            "entry_greeting_say",
			OperationID:        "op_mock",
			ServiceID:          uuid.New(),
			StableOperationKey: "rest:GET:/mock",
			MissingOn:          store.MissingGrantOnActor,
			SourceSpan:         "fused/apps/demo.ts:6:17",
		}},
	}, nil
}
