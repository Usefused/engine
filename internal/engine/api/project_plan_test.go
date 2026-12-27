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

// inMemoryPublishedServiceStore provides a shared in-memory store.ServiceExtensionStore double for handler and planner tests.
type inMemoryPublishedServiceStore struct {
	items map[string]*store.PublishedService
}

// PublishService persists immutable versions in memory and enforces conflict detection via MatchesIdempotent.
func (m *inMemoryPublishedServiceStore) PublishService(_ context.Context, svc store.PublishedService) (*store.PublishedService, error) {
	// Validate published extensions identically to the production PostgreSQL store.
	if err := store.ValidatePublishedService(&svc); err != nil {
		return nil, err
	}
	// Lazily initialize the backing map for zero-value embedded test doubles.
	if m.items == nil {
		m.items = make(map[string]*store.PublishedService)
	}
	key := svc.ServiceRef + "@" + svc.Version
	// Enforce immutable (service_ref, version) conflict checks over source content and owning principal.
	if existing, ok := m.items[key]; ok {
		// Reject overwrites when either source_hash or owning team/subject principal changed.
		if !existing.MatchesIdempotent(svc) {
			return nil, store.ErrPublishedServiceConflict
		}
		cp := *existing
		return &cp, nil
	}
	cp := svc
	m.items[key] = &cp
	return &cp, nil
}

// GetPublishedService fetches one exact (service_ref, version) extension from memory.
func (m *inMemoryPublishedServiceStore) GetPublishedService(_ context.Context, ref, version string) (*store.PublishedService, error) {
	item, ok := m.items[ref+"@"+version]
	// Return the typed not-found sentinel when no published version exists.
	if !ok {
		return nil, store.ErrPublishedServiceNotFound
	}
	cp := *item
	return &cp, nil
}

// ListPublishedServices returns all stored extensions optionally filtered by service_ref.
func (m *inMemoryPublishedServiceStore) ListPublishedServices(_ context.Context, ref string) ([]store.PublishedService, error) {
	out := make([]store.PublishedService, 0, len(m.items))
	for _, item := range m.items {
		// Filter by exact service_ref when specified.
		if ref == "" || item.ServiceRef == ref {
			out = append(out, *item)
		}
	}
	return out, nil
}

// ResolveLatestCompatiblePublishedService resolves compatible SemVer extensions using store.MatchesSemverConstraint.
func (m *inMemoryPublishedServiceStore) ResolveLatestCompatiblePublishedService(_ context.Context, ref, constraint string) (*store.PublishedService, error) {
	for _, item := range m.items {
		// Skip unrelated service refs before evaluating version constraints.
		if item.ServiceRef != ref {
			continue
		}
		ok, err := store.MatchesSemverConstraint(item.Version, constraint)
		// Propagate malformed SemVer constraint errors identically to production storage.
		if err != nil {
			return nil, err
		}
		// Return a defensive copy of the matching published extension.
		if ok {
			cp := *item
			return &cp, nil
		}
	}
	return nil, store.ErrPublishedServiceNotFound
}

type fakePublishedServiceStore struct {
	store.Store
	inMemoryPublishedServiceStore
	team store.Team
}

// GetTeamBySlug returns the configured active team for publish-handler tests.
func (f *fakePublishedServiceStore) GetTeamBySlug(_ context.Context, slug string) (store.Team, error) {
	// Match only the seeded team slug.
	if f.team.Slug == slug {
		return f.team, nil
	}
	return store.Team{}, store.ErrTeamNotFound
}

// TestPublishedServiceHTTPHandlers validates POST /services/publish and GET /services/published.
func TestPublishedServiceHTTPHandlers(t *testing.T) {
	accountID, teamID := uuid.New(), uuid.New()
	parentSvc, parentVer := uuid.New(), uuid.New()
	extStore := &fakePublishedServiceStore{
		team: store.Team{ID: teamID, Slug: "platform", Status: store.TeamStatusActive},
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

// TestManifestV2HookOperationGrants verifies extractManifestV2OperationGrantRequirements emits
// separate private per-hook operation grants for connect, webhook_register, webhook_remove, and trigger entries,
// including operations declared only in binding operationIds lists.
func TestManifestV2HookOperationGrants(t *testing.T) {
	svcID, verID := uuid.NewString(), uuid.NewString()
	epConnect, epReg, epRem, epTrig := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	digest := "sha256:" + strings.Repeat("a", 64)
	span := ManifestV2SourceSpan{File: "app.ts", Line: 1, Column: 1}
	manifest := UnifiedAppManifestV2{
		SchemaVersion: UnifiedAppManifestV2SchemaVersion,
		App: ManifestV2AppMetadata{
			Name: "hooks-app", Version: "1.0.0", SourceSetDigest: digest, CompilerRevision: "rev-1",
		},
		Services: []ManifestV2ServiceBinding{{
			LocalID: "svc_a", ServiceKey: "@public/crm", ServiceID: svcID, ServiceVersionID: verID, ContractDigest: digest,
		}},
		Operations: []ManifestV2OperationPin{
			{ID: "op_connect", ServiceLocalID: "svc_a", Service: "@public/crm", Operation: "VerifyAccount", StableKey: "rest:GET:/me", ServiceID: svcID, ServiceVersionID: verID, EndpointID: epConnect, Protocol: "rest", ContractDigest: digest},
			{ID: "op_reg", ServiceLocalID: "svc_a", Service: "@public/crm", Operation: "CreateHook", StableKey: "rest:POST:/hooks", ServiceID: svcID, ServiceVersionID: verID, EndpointID: epReg, Protocol: "rest", ContractDigest: digest},
			{ID: "op_rem", ServiceLocalID: "svc_a", Service: "@public/crm", Operation: "DeleteHook", StableKey: "rest:DELETE:/hooks", ServiceID: svcID, ServiceVersionID: verID, EndpointID: epRem, Protocol: "rest", ContractDigest: digest},
			{ID: "op_trig", ServiceLocalID: "svc_a", Service: "@public/crm", Operation: "GetTicket", StableKey: "rest:GET:/tickets", ServiceID: svcID, ServiceVersionID: verID, EndpointID: epTrig, Protocol: "rest", ContractDigest: digest},
		},
		Apps: []ManifestV2AppDependency{},
		Entries: []ManifestV2EntryDefinition{
			{ID: "entry_lc_connect_1", Kind: "lifecycle", HandlerID: "entry_lc_connect_1", InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}, Idempotency: "on", DirectOperationIds: []string{"op_connect"}, TransitiveOperationIds: []string{"op_connect"}, CalledAppExports: []string{}, ApprovedEntryCalls: []string{}, SourceSpan: span},
			{ID: "entry_lc_webhook_register_2", Kind: "lifecycle", HandlerID: "entry_lc_webhook_register_2", InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}, Idempotency: "on", DirectOperationIds: []string{"op_reg"}, TransitiveOperationIds: []string{"op_reg"}, CalledAppExports: []string{}, ApprovedEntryCalls: []string{}, SourceSpan: span},
			// Intentionally leave Direct/Transitive empty on webhook_remove and trigger to confirm binding operationIds are still enforced.
			{ID: "entry_lc_webhook_remove_3", Kind: "lifecycle", HandlerID: "entry_lc_webhook_remove_3", InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}, Idempotency: "on", DirectOperationIds: []string{}, TransitiveOperationIds: []string{}, CalledAppExports: []string{}, ApprovedEntryCalls: []string{}, SourceSpan: span},
			{ID: "entry_ticket_created", Kind: "trigger", HandlerID: "entry_ticket_created", InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}, Idempotency: "on", DirectOperationIds: []string{}, TransitiveOperationIds: []string{}, CalledAppExports: []string{}, ApprovedEntryCalls: []string{}, SourceSpan: span},
		},
		Exports: map[string]string{},
		Triggers: []ManifestV2TriggerBinding{
			{ID: "ticket_created", Kind: "event", SourceRef: "@public/crm", EventName: "ticket.created", HandlerEntryID: "entry_ticket_created", OperationIDs: []string{"op_trig"}},
		},
		Lifecycle: []ManifestV2LifecycleBinding{
			{Phase: "connect", ServiceLocalID: "svc_a", HandlerEntryID: "entry_lc_connect_1", OperationIDs: []string{"op_connect"}},
			{Phase: "webhook_register", ServiceLocalID: "svc_a", HandlerEntryID: "entry_lc_webhook_register_2", OperationIDs: []string{"op_reg"}},
			{Phase: "webhook_remove", ServiceLocalID: "svc_a", HandlerEntryID: "entry_lc_webhook_remove_3", OperationIDs: []string{"op_rem"}},
		},
		Delivery: ManifestV2DeliveryConfig{Rest: true, PublicContractDigest: digest},
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	_, reqs, isV2, err := extractManifestV2OperationGrantRequirements(raw)
	if err != nil || !isV2 {
		t.Fatalf("extractManifestV2OperationGrantRequirements isV2=%v err=%v", isV2, err)
	}
	gotPairs := make(map[string]string, len(reqs))
	for _, r := range reqs {
		gotPairs[r.EntryID] = r.OperationID
	}
	wantPairs := map[string]string{
		"entry_lc_connect_1":          "op_connect",
		"entry_lc_webhook_register_2": "op_reg",
		"entry_lc_webhook_remove_3":   "op_rem",
		"entry_ticket_created":        "op_trig",
	}
	if len(reqs) != len(wantPairs) {
		t.Fatalf("got %d grant requirements %+v, want %d", len(reqs), reqs, len(wantPairs))
	}
	for entryID, wantOp := range wantPairs {
		if gotPairs[entryID] != wantOp {
			t.Fatalf("entry %q got op %q, want %q", entryID, gotPairs[entryID], wantOp)
		}
	}
}

// TestTriggerIdentityChangesDiff verifies populateManifestComparisonDiff reports added, removed,
// and remapped trigger IDs (on kind, scope, eventName, handlerEntryId, or sourceRef changes) across promoted versions.
func TestTriggerIdentityChangesDiff(t *testing.T) {
	base := &UnifiedAppManifestV2{
		Triggers: []ManifestV2TriggerBinding{
			{ID: "unchanged", Kind: "event", SourceRef: "svc_a", EventName: "a.created", HandlerEntryID: "entry_unchanged", OperationIDs: []string{}},
			{ID: "removed_trg", Kind: "event", SourceRef: "svc_a", EventName: "a.deleted", HandlerEntryID: "entry_removed", OperationIDs: []string{}},
			{ID: "remapped_event", Kind: "event", SourceRef: "svc_a", EventName: "ticket.opened", HandlerEntryID: "entry_ev", OperationIDs: []string{}},
			{ID: "remapped_handler", Kind: "event", SourceRef: "svc_a", EventName: "order.paid", HandlerEntryID: "entry_old", OperationIDs: []string{}},
			{ID: "remapped_source", Kind: "event", SourceRef: "svc_a", EventName: "user.sync", HandlerEntryID: "entry_src", OperationIDs: []string{}},
			{ID: "remapped_kind", Kind: "event", SourceRef: "svc_a", EventName: "job.run", HandlerEntryID: "entry_kind", OperationIDs: []string{}},
			{ID: "remapped_scope", Kind: "event", SourceRef: "svc_a", EventName: "acct.updated", Scope: "org:a", HandlerEntryID: "entry_scope", OperationIDs: []string{}},
		},
	}
	cand := &UnifiedAppManifestV2{
		Triggers: []ManifestV2TriggerBinding{
			{ID: "unchanged", Kind: "event", SourceRef: "svc_a", EventName: "a.created", HandlerEntryID: "entry_unchanged", OperationIDs: []string{}},
			{ID: "added_trg", Kind: "event", SourceRef: "svc_b", EventName: "b.created", HandlerEntryID: "entry_added", OperationIDs: []string{}},
			{ID: "remapped_event", Kind: "event", SourceRef: "svc_a", EventName: "ticket.created", HandlerEntryID: "entry_ev", OperationIDs: []string{}},
			{ID: "remapped_handler", Kind: "event", SourceRef: "svc_a", EventName: "order.paid", HandlerEntryID: "entry_new", OperationIDs: []string{}},
			{ID: "remapped_source", Kind: "event", SourceRef: "svc_b", EventName: "user.sync", HandlerEntryID: "entry_src", OperationIDs: []string{}},
			{ID: "remapped_kind", Kind: "schedule", SourceRef: "svc_a", EventName: "job.run", HandlerEntryID: "entry_kind", OperationIDs: []string{}},
			{ID: "remapped_scope", Kind: "event", SourceRef: "svc_a", EventName: "acct.updated", Scope: "org:b", HandlerEntryID: "entry_scope", OperationIDs: []string{}},
		},
	}
	diff := unifiedAppPlanDiff{
		BackgroundAccess:       planBackgroundDiff{AddedTriggers: []string{}, RemovedTriggers: []string{}, AddedLifecycle: []string{}, RemovedLifecycle: []string{}},
		TriggerIdentityChanges: []planTriggerIdentityChange{},
	}
	populateManifestComparisonDiff(&diff, base, cand)
	if len(diff.TriggerIdentityChanges) != 7 {
		t.Fatalf("got %d trigger identity changes %+v, want 7", len(diff.TriggerIdentityChanges), diff.TriggerIdentityChanges)
	}
	byID := make(map[string]planTriggerIdentityChange, len(diff.TriggerIdentityChanges))
	for _, c := range diff.TriggerIdentityChanges {
		byID[c.ID] = c
	}
	if _, ok := byID["unchanged"]; ok {
		t.Fatalf("unchanged trigger appeared in trigger_identity_changes: %+v", byID["unchanged"])
	}
	if byID["added_trg"].Change != "added" || byID["added_trg"].NewEventName != "b.created" || byID["added_trg"].NewHandlerEntryID != "entry_added" {
		t.Fatalf("unexpected added_trg diff: %+v", byID["added_trg"])
	}
	if byID["removed_trg"].Change != "removed" || byID["removed_trg"].PreviousEventName != "a.deleted" || byID["removed_trg"].PreviousHandlerEntryID != "entry_removed" {
		t.Fatalf("unexpected removed_trg diff: %+v", byID["removed_trg"])
	}
	if byID["remapped_event"].Change != "remapped" || byID["remapped_event"].PreviousEventName != "ticket.opened" || byID["remapped_event"].NewEventName != "ticket.created" {
		t.Fatalf("unexpected remapped_event diff: %+v", byID["remapped_event"])
	}
	if byID["remapped_handler"].Change != "remapped" || byID["remapped_handler"].PreviousHandlerEntryID != "entry_old" || byID["remapped_handler"].NewHandlerEntryID != "entry_new" {
		t.Fatalf("unexpected remapped_handler diff: %+v", byID["remapped_handler"])
	}
	if byID["remapped_source"].Change != "remapped" || byID["remapped_source"].PreviousSourceRef != "svc_a" || byID["remapped_source"].NewSourceRef != "svc_b" {
		t.Fatalf("unexpected remapped_source diff: %+v", byID["remapped_source"])
	}
	if byID["remapped_kind"].Change != "remapped" {
		t.Fatalf("unexpected remapped_kind diff: %+v", byID["remapped_kind"])
	}
	if byID["remapped_scope"].Change != "remapped" {
		t.Fatalf("unexpected remapped_scope diff: %+v", byID["remapped_scope"])
	}

	// Verify fresh-family path (nil baseline) reports all candidate triggers as added in sorted order.
	fresh := computeTriggerIdentityChanges(nil, []ManifestV2TriggerBinding{
		{ID: "trg_b", Kind: "event", SourceRef: "svc_b", EventName: "b.ev", HandlerEntryID: "entry_b"},
		{ID: "trg_a", Kind: "event", SourceRef: "svc_a", EventName: "a.ev", HandlerEntryID: "entry_a"},
	})
	if len(fresh) != 2 || fresh[0].ID != "trg_a" || fresh[0].Change != "added" || fresh[1].ID != "trg_b" || fresh[1].Change != "added" {
		t.Fatalf("unexpected fresh-family trigger identity changes: %+v", fresh)
	}
}

// TestFreshFamilyPlanDiffReportsInternalAccessAndHiddenOperations verifies a first-time plan surfaces
// per-entry operation access and lists provider operations reachable only through guarded functions,
// mirroring the billing-ops dogfood app (native invoices.get/list plus refundInvoice → createRefund).
func TestFreshFamilyPlanDiffReportsInternalAccessAndHiddenOperations(t *testing.T) {
	manifest := &UnifiedAppManifestV2{
		App:      ManifestV2AppMetadata{Name: "billing-ops", Version: "1.0.0"},
		Services: []ManifestV2ServiceBinding{{LocalID: "billing", ServiceKey: "acme-billing-managed", ServiceVersionID: "ver-1"}},
		Operations: []ManifestV2OperationPin{
			{ID: "op_billing_getInvoice", ServiceLocalID: "billing", Operation: "getInvoice"},
			{ID: "op_billing_listInvoices", ServiceLocalID: "billing", Operation: "listInvoices"},
			{ID: "op_billing_createRefund", ServiceLocalID: "billing", Operation: "createRefund"},
		},
		Apps: []ManifestV2AppDependency{{Name: "directory", ContractDigest: "sha256:dir"}},
		Entries: []ManifestV2EntryDefinition{
			{ID: "refundInvoice", Kind: "function", DirectOperationIds: []string{"op_billing_getInvoice", "op_billing_createRefund"}},
			{ID: "invoices.list", Kind: "native", NativeOperationID: "op_billing_listInvoices", DirectOperationIds: []string{"op_billing_listInvoices"}},
			{ID: "invoices.get", Kind: "native", NativeOperationID: "op_billing_getInvoice", DirectOperationIds: []string{"op_billing_getInvoice"}},
			{ID: "entry_private_helper", Kind: "function"},
		},
		Exports: map[string]string{"invoices.get": "invoices.get", "invoices.list": "invoices.list", "refundInvoice": "refundInvoice"},
	}
	s := &projectPlanTestStore{workspaceTestStore: &workspaceTestStore{accountID: uuid.New()}}
	diff, err := computeProjectPlanDiff(context.Background(), s, uuid.New(), manifest, nil, "sha256:x")
	if err != nil {
		t.Fatalf("computeProjectPlanDiff: %v", err)
	}
	// Fresh families must list every exported path as added.
	if strings.Join(diff.PublicOperations.Added, ",") != "invoices.get,invoices.list,refundInvoice" {
		t.Fatalf("public_operations.added = %v", diff.PublicOperations.Added)
	}
	// Internal access must be populated (and sorted by entry ID) instead of rendering "(none)".
	gotEntries := make([]string, 0, len(diff.InternalAccess))
	for _, row := range diff.InternalAccess {
		gotEntries = append(gotEntries, row.EntryID)
		if row.Change != "added" {
			t.Fatalf("fresh-family internal access row %+v, want change=added", row)
		}
	}
	if strings.Join(gotEntries, ",") != "entry_private_helper,invoices.get,invoices.list,refundInvoice" {
		t.Fatalf("internal_access entries = %v", gotEntries)
	}
	refund := diff.InternalAccess[len(diff.InternalAccess)-1]
	if strings.Join(refund.AddedOps, ",") != "op_billing_createRefund,op_billing_getInvoice" {
		t.Fatalf("refundInvoice added_ops = %v", refund.AddedOps)
	}
	// createRefund is only reachable through refundInvoice, so it and the private helper are hidden;
	// natively exported getInvoice/listInvoices are not.
	if strings.Join(diff.HiddenFromDirectCallers, ",") != "entry_private_helper,op_billing_createRefund" {
		t.Fatalf("hidden_from_direct_callers = %v", diff.HiddenFromDirectCallers)
	}
	// Service and app dependency pins are both reported as additions, services first.
	if len(diff.VersionPins) != 2 || diff.VersionPins[0].Kind != "service" || diff.VersionPins[1].Kind != "app" || diff.VersionPins[1].Change != "added" {
		t.Fatalf("version_pins = %+v", diff.VersionPins)
	}
}

// buildCacheEligibilityFixture returns a valid Jira Manifest v2 and matching resolved service contract
// with both read (GET) and write (POST/DELETE) operations for cache eligibility tests.
func buildCacheEligibilityFixture() (*UnifiedAppManifestV2, []resolvedServiceContract) {
	svcID, verID := uuid.NewString(), uuid.NewString()
	epGet, epUpdate, epDelete := uuid.NewString(), uuid.NewString(), uuid.NewString()
	digest := "sha256:" + strings.Repeat("a", 64)
	getDigest := "sha256:" + strings.Repeat("1", 64)
	updDigest := "sha256:" + strings.Repeat("2", 64)
	delDigest := "sha256:" + strings.Repeat("3", 64)
	span := ManifestV2SourceSpan{File: "app.ts", Line: 1, Column: 1}
	manifest := &UnifiedAppManifestV2{
		SchemaVersion: UnifiedAppManifestV2SchemaVersion,
		App:           ManifestV2AppMetadata{Name: "jira-cache", Version: "1.0.0", SourceSetDigest: digest, CompilerRevision: "rev-1"},
		Services: []ManifestV2ServiceBinding{{
			LocalID: "jira", ServiceKey: "@public/jira", ServiceID: svcID, ServiceVersionID: verID, ContractDigest: digest,
			CompiledPolicy: map[string]any{
				"cache": map[string]any{
					"ttlMs":     float64(300_000),
					"staleMs":   float64(600_000),
					"scope":     "global",
					"key":       []any{},
					"clearedBy": []any{"updateIssue"},
				},
			},
		}},
		Operations: []ManifestV2OperationPin{{
			ID: "op_jira_get", ServiceLocalID: "jira", Service: "@public/jira", Operation: "getIssue",
			StableKey: "rest:GET:/issues/{id}", ServiceID: svcID, ServiceVersionID: verID, EndpointID: epGet,
			Protocol: "rest", ContractDigest: getDigest,
			ProtocolMeta: map[string]any{"method": "GET", "sse": false},
		}},
		Apps: []ManifestV2AppDependency{},
		Entries: []ManifestV2EntryDefinition{{
			ID: "entry_issue", Kind: "function", HandlerID: "entry_issue",
			InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"},
			Idempotency: "on", DirectOperationIds: []string{"op_jira_get"}, TransitiveOperationIds: []string{"op_jira_get"},
			CalledAppExports: []string{}, ApprovedEntryCalls: []string{}, SourceSpan: span,
		}},
		Exports:   map[string]string{"issue": "entry_issue"},
		Triggers:  []ManifestV2TriggerBinding{},
		Lifecycle: []ManifestV2LifecycleBinding{},
		Delivery:  ManifestV2DeliveryConfig{Rest: true, PublicContractDigest: digest},
	}
	services := []resolvedServiceContract{{
		LocalID: "jira", ServiceKey: "@public/jira", ServiceID: svcID, ServiceVersionID: verID, ContractDigest: digest,
		Operations: []resolvedOperationContract{
			{ID: "op_jira_get", Operation: "getIssue", EndpointID: epGet, Protocol: "rest", ContractDigest: getDigest, ProtocolMeta: map[string]any{"method": "GET", "sse": false}},
			{ID: "op_jira_update", Operation: "updateIssue", EndpointID: epUpdate, Protocol: "rest", ContractDigest: updDigest, ProtocolMeta: map[string]any{"method": "POST", "sse": false}},
			{ID: "op_jira_delete", Operation: "deleteIssue", EndpointID: epDelete, Protocol: "rest", ContractDigest: delDigest, ProtocolMeta: map[string]any{"method": "DELETE", "sse": false}},
		},
	}}
	return manifest, services
}

// TestCheckCachePolicyEligibility validates service-level and operation-level cache eligibility guards,
// GraphQL query/mutation handling, bounds checks, and grant non-expansion for clearedBy targets.
func TestCheckCachePolicyEligibility(t *testing.T) {
	// Valid service-level cache with staleMs and write clearedBy passes, and clearedBy adds zero grant requirements.
	validManifest, validSvcs := buildCacheEligibilityFixture()
	if err := checkCachePolicyEligibility(validManifest, validSvcs); err != nil {
		t.Fatalf("expected valid cache policy to pass, got: %v", err)
	}
	rawValid, err := json.Marshal(validManifest)
	if err != nil {
		t.Fatal(err)
	}
	_, reqs, isV2, err := extractManifestV2OperationGrantRequirements(rawValid)
	if err != nil || !isV2 {
		t.Fatalf("extractManifestV2OperationGrantRequirements isV2=%v err=%v", isV2, err)
	}
	// Ensure only the invoked read op requires a grant; clearedBy write targets never grant or request authority.
	if len(reqs) != 1 || reqs[0].OperationID != "op_jira_get" {
		t.Fatalf("expected only op_jira_get grant requirement, got %+v", reqs)
	}

	// Service without cache policy is disabled by default and passes even with write-only operations.
	disabledManifest, disabledSvcs := buildCacheEligibilityFixture()
	disabledManifest.Services[0].CompiledPolicy = nil
	disabledSvcs[0].Operations = disabledSvcs[0].Operations[1:2]
	if err := checkCachePolicyEligibility(disabledManifest, disabledSvcs); err != nil {
		t.Fatalf("expected caching disabled by default to pass, got: %v", err)
	}

	// Service declaring cache with only POST write ops (zero eligible reads) must be rejected.
	writeOnlyManifest, writeOnlySvcs := buildCacheEligibilityFixture()
	writeOnlySvcs[0].Operations = writeOnlySvcs[0].Operations[1:2]
	if err := checkCachePolicyEligibility(writeOnlyManifest, writeOnlySvcs); err == nil || !strings.Contains(err.Error(), "no eligible read operations") {
		t.Fatalf("expected write-only cached service rejection, got: %v", err)
	}

	// Explicit op.policy.cache must reject POST write, SSE streaming, missing/zero contractDigest, and lifecycle entries.
	t.Run("explicit_op_policy_rejections", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			mutate  func(m *UnifiedAppManifestV2, svcs []resolvedServiceContract)
			wantErr string
		}{
			{
				name: "post_write_op",
				mutate: func(m *UnifiedAppManifestV2, svcs []resolvedServiceContract) {
					m.Operations[0].ProtocolMeta = map[string]any{"method": "POST", "sse": false}
					svcs[0].Operations[0].ProtocolMeta = map[string]any{"method": "POST", "sse": false}
					m.Operations[0].Policy = map[string]any{"cache": map[string]any{"ttlMs": float64(60_000)}}
				},
				wantErr: "only GET, HEAD, and GraphQL query",
			},
			{
				name: "sse_streaming_op",
				mutate: func(m *UnifiedAppManifestV2, svcs []resolvedServiceContract) {
					m.Operations[0].ProtocolMeta = map[string]any{"method": "GET", "sse": true}
					svcs[0].Operations[0].ProtocolMeta = map[string]any{"method": "GET", "sse": true}
					m.Operations[0].Policy = map[string]any{"cache": map[string]any{"ttlMs": float64(60_000)}}
				},
				wantErr: "SSE streaming",
			},
			{
				name: "missing_contract_digest",
				mutate: func(m *UnifiedAppManifestV2, _ []resolvedServiceContract) {
					m.Operations[0].ContractDigest = ""
					m.Operations[0].Policy = map[string]any{"cache": map[string]any{"ttlMs": float64(60_000)}}
				},
				wantErr: "contractDigest",
			},
			{
				name: "zero_contract_digest",
				mutate: func(m *UnifiedAppManifestV2, _ []resolvedServiceContract) {
					m.Operations[0].ContractDigest = "sha256:" + strings.Repeat("0", 64)
					m.Operations[0].Policy = map[string]any{"cache": map[string]any{"ttlMs": float64(60_000)}}
				},
				wantErr: "contractDigest",
			},
			{
				name: "uppercase_zero_contract_digest",
				mutate: func(m *UnifiedAppManifestV2, _ []resolvedServiceContract) {
					m.Operations[0].ContractDigest = "SHA256:" + strings.Repeat("0", 64)
					m.Operations[0].Policy = map[string]any{"cache": map[string]any{"ttlMs": float64(60_000)}}
				},
				wantErr: "contractDigest",
			},
			{
				name: "lifecycle_entry_op",
				mutate: func(m *UnifiedAppManifestV2, _ []resolvedServiceContract) {
					m.Lifecycle = []ManifestV2LifecycleBinding{{Phase: "connect", ServiceLocalID: "jira", HandlerEntryID: "entry_lc", OperationIDs: []string{"op_jira_get"}}}
					m.Operations[0].Policy = map[string]any{"cache": map[string]any{"ttlMs": float64(60_000)}}
				},
				wantErr: "lifecycle entry",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m, svcs := buildCacheEligibilityFixture()
				tc.mutate(m, svcs)
				err := checkCachePolicyEligibility(m, svcs)
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("case %s: err=%v, want substring %q", tc.name, err, tc.wantErr)
				}
			})
		}
	})

	// Parameter validation rejects invalid ttlMs, zero/unbounded staleMs, bad scope, unknown fields, invalid key entries, and unknown clearedBy operation.
	t.Run("parameter_validation_rejections", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			cacheCfg map[string]any
			wantErr  string
		}{
			{name: "zero_ttl", cacheCfg: map[string]any{"ttlMs": float64(0)}, wantErr: "ttlMs"},
			{name: "fractional_ttl", cacheCfg: map[string]any{"ttlMs": float64(1.5)}, wantErr: "ttlMs"},
			{name: "over_ceiling_ttl", cacheCfg: map[string]any{"ttlMs": float64(86_400_001)}, wantErr: "ttlMs"},
			{name: "zero_stale", cacheCfg: map[string]any{"ttlMs": float64(60_000), "staleMs": float64(0)}, wantErr: "staleMs"},
			{name: "over_ceiling_stale", cacheCfg: map[string]any{"ttlMs": float64(60_000), "staleMs": float64(86_400_001)}, wantErr: "staleMs"},
			{name: "negative_stale", cacheCfg: map[string]any{"ttlMs": float64(60_000), "staleMs": float64(-1)}, wantErr: "staleMs"},
			{name: "invalid_scope", cacheCfg: map[string]any{"ttlMs": float64(60_000), "scope": "public"}, wantErr: "scope"},
			{name: "unknown_field", cacheCfg: map[string]any{"ttlMs": float64(60_000), "extra": true}, wantErr: "unknown field"},
			{name: "blank_key_entry", cacheCfg: map[string]any{"ttlMs": float64(60_000), "key": []any{"  "}}, wantErr: "cache key"},
			{name: "non_string_key_entry", cacheCfg: map[string]any{"ttlMs": float64(60_000), "key": []any{123}}, wantErr: "cache key"},
			{name: "unknown_cleared_by", cacheCfg: map[string]any{"ttlMs": float64(60_000), "clearedBy": []any{"ghostOp"}}, wantErr: "unknown operation"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m, svcs := buildCacheEligibilityFixture()
				m.Services[0].CompiledPolicy = map[string]any{"cache": tc.cacheCfg}
				err := checkCachePolicyEligibility(m, svcs)
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("case %s: err=%v, want substring %q", tc.name, err, tc.wantErr)
				}
			})
		}
	})

	// GraphQL query document passes while mutation/subscription documents fail over POST and GET,
	// and pinMeta cannot shadow a mutation declared in opMeta.
	t.Run("graphql_query_vs_mutation", func(t *testing.T) {
		qm, qsvcs := buildCacheEligibilityFixture()
		qm.Operations[0].Protocol = "graphql"
		qsvcs[0].Operations[0].Protocol = "graphql"
		qsvcs[0].Operations[0].ProtocolMeta = map[string]any{"method": "POST", "sse": false}
		qm.Operations[0].ProtocolMeta = map[string]any{
			"method":           "POST",
			"sse":              false,
			"graphqlDocuments": []any{map[string]any{"operationKind": "query", "rootFields": []any{"issue"}}},
		}
		qm.Operations[0].Policy = map[string]any{"cache": map[string]any{"ttlMs": float64(60_000)}}
		if err := checkCachePolicyEligibility(qm, qsvcs); err != nil {
			t.Fatalf("expected GraphQL query cache policy to pass, got: %v", err)
		}
		for _, tc := range []struct {
			name   string
			method string
			kind   string
			root   string
		}{
			{name: "mutation_post", method: "POST", kind: "mutation", root: "updateIssue"},
			{name: "mutation_get", method: "GET", kind: "mutation", root: "updateIssue"},
			{name: "subscription_post", method: "POST", kind: "subscription", root: "issueUpdated"},
			{name: "subscription_get", method: "GET", kind: "subscription", root: "issueUpdated"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m, svcs := buildCacheEligibilityFixture()
				m.Operations[0].Protocol = "graphql"
				svcs[0].Operations[0].Protocol = "graphql"
				svcs[0].Operations[0].ProtocolMeta = map[string]any{"method": tc.method, "sse": false}
				m.Operations[0].ProtocolMeta = map[string]any{
					"method":           tc.method,
					"sse":              false,
					"graphqlDocuments": []any{map[string]any{"operationKind": tc.kind, "rootFields": []any{tc.root}}},
				}
				m.Operations[0].Policy = map[string]any{"cache": map[string]any{"ttlMs": float64(60_000)}}
				if err := checkCachePolicyEligibility(m, svcs); err == nil || !strings.Contains(err.Error(), "GraphQL query") {
					t.Fatalf("case %s: expected GraphQL query rejection, got: %v", tc.name, err)
				}
			})
		}
		// Ensure a query in pinMeta cannot mask a mutation declared on the resolved operation contract.
		shadowM, shadowSvcs := buildCacheEligibilityFixture()
		shadowM.Operations[0].Protocol = "graphql"
		shadowSvcs[0].Operations[0].Protocol = "graphql"
		shadowSvcs[0].Operations[0].ProtocolMeta = map[string]any{
			"method":           "POST",
			"sse":              false,
			"graphqlDocuments": []any{map[string]any{"operationKind": "mutation", "rootFields": []any{"updateIssue"}}},
		}
		shadowM.Operations[0].ProtocolMeta = map[string]any{
			"method":           "POST",
			"sse":              false,
			"graphqlDocuments": []any{map[string]any{"operationKind": "query", "rootFields": []any{"issue"}}},
		}
		shadowM.Operations[0].Policy = map[string]any{"cache": map[string]any{"ttlMs": float64(60_000)}}
		if err := checkCachePolicyEligibility(shadowM, shadowSvcs); err == nil || !strings.Contains(err.Error(), "GraphQL query") {
			t.Fatalf("expected opMeta mutation not to be shadowed by pinMeta query, got: %v", err)
		}
	})

	// Service-level compiledPolicy.cache must fail closed when the only GET op is ineligible
	// via lifecycle binding, GraphQL mutation pin metadata, or uppercase zero pin digest.
	t.Run("service_level_ineligible_only_get", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(m *UnifiedAppManifestV2, svcs []resolvedServiceContract)
		}{
			{
				name: "only_get_in_lifecycle",
				mutate: func(m *UnifiedAppManifestV2, svcs []resolvedServiceContract) {
					svcs[0].Operations = svcs[0].Operations[:1]
					m.Services[0].CompiledPolicy = map[string]any{"cache": map[string]any{"ttlMs": float64(60_000)}}
					m.Lifecycle = []ManifestV2LifecycleBinding{{Phase: "connect", ServiceLocalID: "jira", HandlerEntryID: "entry_lc", OperationIDs: []string{"op_jira_get"}}}
				},
			},
			{
				name: "only_get_with_pin_graphql_mutation",
				mutate: func(m *UnifiedAppManifestV2, svcs []resolvedServiceContract) {
					svcs[0].Operations = svcs[0].Operations[:1]
					m.Services[0].CompiledPolicy = map[string]any{"cache": map[string]any{"ttlMs": float64(60_000)}}
					m.Operations[0].ProtocolMeta = map[string]any{
						"method":           "GET",
						"sse":              false,
						"graphqlDocuments": []any{map[string]any{"operationKind": "mutation", "rootFields": []any{"mutateIssue"}}},
					}
				},
			},
			{
				name: "only_get_with_uppercase_zero_pin_digest",
				mutate: func(m *UnifiedAppManifestV2, svcs []resolvedServiceContract) {
					svcs[0].Operations = svcs[0].Operations[:1]
					m.Services[0].CompiledPolicy = map[string]any{"cache": map[string]any{"ttlMs": float64(60_000)}}
					m.Operations[0].ContractDigest = "SHA256:" + strings.Repeat("0", 64)
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m, svcs := buildCacheEligibilityFixture()
				tc.mutate(m, svcs)
				if err := checkCachePolicyEligibility(m, svcs); err == nil || !strings.Contains(err.Error(), "no eligible read operations") {
					t.Fatalf("case %s: err=%v, want 'no eligible read operations'", tc.name, err)
				}
			})
		}
	})
}

type richProjectPlanTestStore struct {
	*projectPlanTestStore
	inMemoryPublishedServiceStore
	families       []store.AppFamily
	appsByVer      map[string]*store.App
	activeAppID    uuid.UUID
	promotedBundle *store.UnifiedAppBundle
	serviceID      uuid.UUID
	serviceVerID   uuid.UUID
	serviceKey     string
	endpoints      []fusedobject.Endpoint
	bucket         store.Bucket
	lastPreflight  store.AppOwnershipPreflight
	preflightFn    func(store.AppOwnershipPreflight) (store.AppOwnershipDecision, error)
}

// PreflightAppOwnership records the evaluated ownership requirements and optionally simulates RBAC denials.
func (s *richProjectPlanTestStore) PreflightAppOwnership(_ context.Context, input store.AppOwnershipPreflight) (store.AppOwnershipDecision, error) {
	s.lastPreflight = input
	// Delegate to a test-provided RBAC decision hook when configured; otherwise mirror the authorized default.
	if s.preflightFn != nil {
		return s.preflightFn(input)
	}
	return store.AppOwnershipDecision{Allowed: true, MembershipAllowed: true}, nil
}

// ListAppFamilies returns seeded Unified App families for baseline diff testing.
func (s *richProjectPlanTestStore) ListAppFamilies(_ context.Context, _ uuid.UUID, _ string, _, _ int) ([]store.AppFamily, int, error) {
	return s.families, len(s.families), nil
}

// GetAppByFamilyAndVersion returns a previously published immutable version when present.
func (s *richProjectPlanTestStore) GetAppByFamilyAndVersion(_ context.Context, _ uuid.UUID, version string) (*store.App, error) {
	// Return the seeded version row when checking same-version immutability.
	if app, ok := s.appsByVer[version]; ok {
		return app, nil
	}
	return nil, store.ErrAppNotFound
}

// UnifiedAppTrafficTarget returns the promoted baseline app version ID for diffing.
func (s *richProjectPlanTestStore) UnifiedAppTrafficTarget(_ context.Context, _ uuid.UUID) (uuid.UUID, error) {
	return s.activeAppID, nil
}

// PromoteUnifiedAppVersion satisfies store.UnifiedAppPromotionStore in tests.
func (s *richProjectPlanTestStore) PromoteUnifiedAppVersion(_ context.Context, _, _, appID uuid.UUID) error {
	s.activeAppID = appID
	return nil
}

// CreateUnifiedAppBundle satisfies store.UnifiedAppBundleStore in tests.
func (s *richProjectPlanTestStore) CreateUnifiedAppBundle(context.Context, store.UnifiedAppBundle) error {
	return nil
}

// GetUnifiedAppBundle returns the seeded promoted bundle for baseline diffing.
func (s *richProjectPlanTestStore) GetUnifiedAppBundle(_ context.Context, appID uuid.UUID) (*store.UnifiedAppBundle, error) {
	// Match only the active promoted app version ID.
	if s.promotedBundle != nil && s.promotedBundle.AppID == appID {
		return s.promotedBundle, nil
	}
	return nil, store.ErrUnifiedAppBundleNotFound
}

// ResolveWorkspaceServiceIDsByKeys maps the configured test service key to its UUID.
func (s *richProjectPlanTestStore) ResolveWorkspaceServiceIDsByKeys(_ context.Context, keys []string) (map[string]uuid.UUID, error) {
	out := make(map[string]uuid.UUID, len(keys))
	for _, k := range keys {
		// Populate only matching configured workspace service keys.
		if k == s.serviceKey {
			out[k] = s.serviceID
		}
	}
	return out, nil
}

// ListWorkspaceServices exposes the active service version for latestActivatedServiceVersion lookup.
func (s *richProjectPlanTestStore) ListWorkspaceServices(_ context.Context, _ []string) ([]store.WorkspaceService, error) {
	// Return nil when no service fixture was seeded.
	if s.serviceID == uuid.Nil {
		return nil, nil
	}
	return []store.WorkspaceService{{
		ServiceID:        s.serviceID,
		ServiceVersionID: s.serviceVerID,
		Version:          "1.0.0",
	}}, nil
}

// ListWorkspaceServiceVersionsForServices maps seeded service versions for published parent resolution.
func (s *richProjectPlanTestStore) ListWorkspaceServiceVersionsForServices(_ context.Context, _ []uuid.UUID) (map[uuid.UUID][]store.WorkspaceServiceVersion, error) {
	// Return empty map when no service fixture was seeded.
	if s.serviceID == uuid.Nil {
		return map[uuid.UUID][]store.WorkspaceServiceVersion{}, nil
	}
	return map[uuid.UUID][]store.WorkspaceServiceVersion{
		s.serviceID: {{ServiceVersionID: s.serviceVerID, Version: "1.0.0"}},
	}, nil
}

// ListServiceContractEndpointsForSelections returns seeded immutable provider endpoints.
func (s *richProjectPlanTestStore) ListServiceContractEndpointsForSelections(_ context.Context, reqs []store.ServiceContractEndpointSelection, _ []string) ([]store.ServiceContractEndpointMatch, error) {
	out := make([]store.ServiceContractEndpointMatch, 0, len(s.endpoints))
	for _, req := range reqs {
		// Match only requests targeting the seeded service and version IDs.
		if req.ServiceID != s.serviceID || req.ServiceVersionID != s.serviceVerID {
			continue
		}
		for _, ep := range s.endpoints {
			out = append(out, store.ServiceContractEndpointMatch{SelectionIndex: req.SelectionIndex, Endpoint: ep})
		}
	}
	return out, nil
}

// GetBucketByName resolves the seeded runtime bucket by name.
func (s *richProjectPlanTestStore) GetBucketByName(_ context.Context, name string) (*store.Bucket, error) {
	// Match the seeded bucket fixture by exact name.
	if s.bucket.Name != "" && s.bucket.Name == name {
		cp := s.bucket
		return &cp, nil
	}
	return nil, store.ErrBucketNotFound
}

// TestProjectPlanH1RealZodSchemasNoFalseSchemaBreaks proves /unified-app-config/plan hydrates real
// QuickJS-extracted Zod JSON Schemas before diffing/persistence, emits zero false-positive schema_breaks
// when replanning unchanged functions against a promoted baseline, and detects real Zod field edits.
func TestProjectPlanH1RealZodSchemasNoFalseSchemaBreaks(t *testing.T) {
	requireCompileIsolation(t)
	t.Setenv("FUSED_EXECUTION_COMPILER", "../../../runtime/execution/dist/src/cli.js")

	// makeSource builds a single-file Unified App project fixture parameterized by SemVer tag and priority Zod expression.
	makeSource := func(version, priorityZod string) []ProjectSourceFile {
		return []ProjectSourceFile{{
			Path: "fused/apps/triage.ts",
			Content: fmt.Sprintf(`import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";

export default app("h1-triage", { version: %q, team: "platform" }, () => {
  const classify = useFunction({
    input: z.object({ ticketId: z.string(), priority: %s }),
    output: z.object({ accepted: z.boolean() }),
    async execute({ input }) {
      return { accepted: Boolean(input.ticketId) };
    },
  });
  return { tickets: { classify } };
});`, version, priorityZod),
		}}
	}

	accountID, teamID, familyID, v1AppID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	ws := &richProjectPlanTestStore{
		projectPlanTestStore: &projectPlanTestStore{
			workspaceTestStore: &workspaceTestStore{accountID: accountID, workspaceID: uuid.New()},
			team:               store.Team{ID: teamID, Slug: "platform", Status: store.TeamStatusActive},
			allowGrants:        true,
		},
		appsByVer: map[string]*store.App{},
	}

	// Helper executing POST /unified-app-config/plan and decoding both HTTP response and persisted plan record.
	runPlan := func(files []ProjectSourceFile) (UnifiedAppManifestV2, string, unifiedAppPlanDiff, appResolvedPayload) {
		t.Helper()
		hash := ComputeCanonicalProjectSourceHash(files)
		configs := &mockConfigStore{}
		router := newControlTestRouter(accountID)
		router.Post("/unified-app-config/plan", UnifiedAppConfigPlanHandler(configs, ws, nil))

		reqBody, _ := json.Marshal(map[string]any{
			"source_hash": hash,
			"owner_team":  "platform",
			"project": &ProjectSourceEnvelope{
				Version:    ProjectEnvelopeVersion,
				EntryPath:  "fused/apps/triage.ts",
				Files:      files,
				SourceHash: hash,
			},
		})
		req := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", bytes.NewReader(reqBody))
		req.Header.Set("X-API-Key", "fsk_test")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		// Abort if the 3-pass plan endpoint rejects the test envelope.
		if rec.Code != http.StatusOK {
			t.Fatalf("plan status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Manifest       UnifiedAppManifestV2 `json:"manifest"`
			ManifestDigest string               `json:"manifest_digest"`
			Diff           unifiedAppPlanDiff   `json:"diff"`
		}
		// Fail immediately if the HTTP plan response cannot decode into typed fields.
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode plan response: %v", err)
		}
		var payload appResolvedPayload
		// Fail immediately if the persisted ConfigPlan resolved payload is malformed.
		if err := json.Unmarshal(configs.createdPlan.ResolvedPayload, &payload); err != nil {
			t.Fatalf("decode persisted resolved payload: %v", err)
		}
		return resp.Manifest, resp.ManifestDigest, resp.Diff, payload
	}

	// 1. Plan v1.0.0 and confirm response, payload, and bundle manifest carry identical real Zod schemas and digests.
	v1Manifest, v1ManifestDigest, _, v1Payload := runPlan(makeSource("1.0.0", "z.number()"))
	inProps, _ := v1Manifest.Entries[0].InputSchema["properties"].(map[string]any)
	outProps, _ := v1Manifest.Entries[0].OutputSchema["properties"].(map[string]any)
	// Ensure Pass 3 QuickJS Zod properties hydrated into the plan response manifest (never empty {type:"object"}).
	if inProps["ticketId"] == nil || inProps["priority"] == nil || outProps["accepted"] == nil {
		t.Fatalf("expected real QuickJS Zod properties in plan manifest, got in=%v out=%v", v1Manifest.Entries[0].InputSchema, v1Manifest.Entries[0].OutputSchema)
	}
	bundleDigest, err := CanonicalManifestV2Digest(v1Payload.ExecutionBundle.Manifest)
	// Confirm the persisted bundle manifest passes strict Manifest v2 canonicalization.
	if err != nil {
		t.Fatalf("CanonicalManifestV2Digest(bundle.Manifest): %v", err)
	}
	bundleManifest, err := ParseUnifiedAppManifestV2(v1Payload.ExecutionBundle.Manifest)
	// Confirm the persisted bundle manifest parses cleanly into standard Go struct fields.
	if err != nil {
		t.Fatalf("ParseUnifiedAppManifestV2(bundle.Manifest): %v", err)
	}
	// Verify manifest_digest and publicContractDigest match identically across plan response, payload, and bundle artifact.
	if v1ManifestDigest != bundleDigest ||
		v1Manifest.Delivery.PublicContractDigest != v1Payload.PublicContractDigest ||
		v1Manifest.Delivery.PublicContractDigest != bundleManifest.Delivery.PublicContractDigest {
		t.Fatalf("digest mismatch: respDigest=%s bundleDigest=%s respPub=%s payloadPub=%s bundlePub=%s",
			v1ManifestDigest, bundleDigest, v1Manifest.Delivery.PublicContractDigest, v1Payload.PublicContractDigest, bundleManifest.Delivery.PublicContractDigest)
	}

	// 2. Promote v1.0.0 as active baseline and plan v1.1.0 with UNCHANGED Zod schemas -> zero schema_breaks!
	ws.families = []store.AppFamily{{
		AppFamilyID:   familyID,
		AccountID:     accountID,
		Kind:          store.AppKindUnifiedApp,
		CanonicalName: "h1-triage",
		DisplayName:   "h1-triage",
	}}
	ws.activeAppID = v1AppID
	ws.promotedBundle = &store.UnifiedAppBundle{
		AppID:    v1AppID,
		Manifest: v1Payload.ExecutionBundle.Manifest,
		BundleJS: v1Payload.ExecutionBundle.BundleJS,
	}
	v11Manifest, _, v11Diff, _ := runPlan(makeSource("1.1.0", "z.number()"))
	// Unchanged Zod schemas must produce zero public_operations.changed and zero false-positive schema_breaks.
	if len(v11Diff.PublicOperations.Changed) != 0 || len(v11Diff.SchemaBreaks) != 0 {
		t.Fatalf("expected zero schema_breaks for unchanged Zod schemas, got changed=%v breaks=%+v", v11Diff.PublicOperations.Changed, v11Diff.SchemaBreaks)
	}
	// Unchanged public surface must keep publicContractDigest stable across minor bumps.
	if v11Manifest.Delivery.PublicContractDigest != v1Manifest.Delivery.PublicContractDigest {
		t.Fatalf("expected identical publicContractDigest for unchanged schemas, got %s vs %s", v11Manifest.Delivery.PublicContractDigest, v1Manifest.Delivery.PublicContractDigest)
	}

	// 3. Plan v2.0.0 changing priority from z.number() to z.string() -> publicContractDigest changes & schema_breaks reported!
	v2Manifest, _, v2Diff, v2Payload := runPlan(makeSource("2.0.0", "z.string()"))
	// Changing a Zod property type must produce a distinct publicContractDigest so Registry SDK caches never collide.
	if v2Manifest.Delivery.PublicContractDigest == v1Manifest.Delivery.PublicContractDigest ||
		v2Payload.PublicContractDigest != v2Manifest.Delivery.PublicContractDigest {
		t.Fatalf("expected changed publicContractDigest after Zod edit: v1=%s v2=%s payload=%s",
			v1Manifest.Delivery.PublicContractDigest, v2Manifest.Delivery.PublicContractDigest, v2Payload.PublicContractDigest)
	}
	// Expect tickets.classify inputSchema change to appear in both PublicOperations.Changed and SchemaBreaks.
	if len(v2Diff.PublicOperations.Changed) != 1 || v2Diff.PublicOperations.Changed[0] != "tickets.classify" ||
		len(v2Diff.SchemaBreaks) != 1 || v2Diff.SchemaBreaks[0].ExportPath != "tickets.classify" || v2Diff.SchemaBreaks[0].Field != "inputSchema" {
		t.Fatalf("expected inputSchema break on tickets.classify, got changed=%v breaks=%+v", v2Diff.PublicOperations.Changed, v2Diff.SchemaBreaks)
	}
}

// TestProjectPlanH2NativeExportProviderSchemas proves exported kind: "native" operations carry concrete
// pinned provider InputSchema, OutputSchema, and Description into Manifest v2 and Registry SDK artifact projection.
func TestProjectPlanH2NativeExportProviderSchemas(t *testing.T) {
	requireCompileIsolation(t)
	t.Setenv("FUSED_EXECUTION_COMPILER", "../../../runtime/execution/dist/src/cli.js")

	accountID, teamID, svcID, verID, epID, bucketID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	ws := &richProjectPlanTestStore{
		projectPlanTestStore: &projectPlanTestStore{
			workspaceTestStore: &workspaceTestStore{accountID: accountID, workspaceID: uuid.New()},
			team:               store.Team{ID: teamID, Slug: "platform", Status: store.TeamStatusActive},
			allowGrants:        true,
		},
		appsByVer:    map[string]*store.App{},
		serviceID:    svcID,
		serviceVerID: verID,
		serviceKey:   "@public/jira",
		bucket:       store.Bucket{ID: bucketID, Name: "prod-jira"},
		endpoints: []fusedobject.Endpoint{{
			ID:          epID,
			StableKey:   "rest:GET:/issues/{issueKey}",
			Name:        "GetIssue",
			Description: "Retrieve a single Jira issue",
			Method:      "GET",
			Path:        "/issues/{issueKey}",
			Parameters: fusedobject.Parameters{
				{Name: "issueKey", In: "path", Required: true, Type: "string"},
				{Name: "expand", In: "query", Required: false, Type: "string"},
			},
			Responses: fusedobject.Responses{
				"200": {
					Representations: []fusedobject.ResponseRepresentation{{
						MediaType: "application/json",
						Schema: &fusedobject.SchemaContract{
							Raw: json.RawMessage(`{"type":"object","required":["id","summary"],"properties":{"id":{"type":"string"},"summary":{"type":"string"}}}`),
						},
					}},
				},
			},
		}},
	}

	files := []ProjectSourceFile{{
		Path: "fused/apps/jira_proxy.ts",
		Content: `import { app, useSdk } from "@fused/unified-app";
import { useService } from "@fused/services";

export default app("h2-jira-proxy", { version: "1.0.0", team: "platform" }, () => {
  useSdk("typescript", "python", "go");
  const jira = useService("@public/jira");
  return { jira: { getIssue: jira.getIssue } };
});`,
	}}
	hash := ComputeCanonicalProjectSourceHash(files)
	configs := &mockConfigStore{}
	router := newControlTestRouter(accountID)
	router.Post("/unified-app-config/plan", UnifiedAppConfigPlanHandler(configs, ws, nil))

	reqBody, _ := json.Marshal(map[string]any{
		"source_hash": hash,
		"owner_team":  "platform",
		"bucket":      "prod-jira",
		"project": &ProjectSourceEnvelope{
			Version:    ProjectEnvelopeVersion,
			EntryPath:  "fused/apps/jira_proxy.ts",
			Files:      files,
			SourceHash: hash,
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", bytes.NewReader(reqBody))
	req.Header.Set("X-API-Key", "fsk_test")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	// Confirm planning an app with a native export succeeds.
	if rec.Code != http.StatusOK {
		t.Fatalf("native export plan status=%d body=%s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Manifest UnifiedAppManifestV2 `json:"manifest"`
	}
	// Fail immediately if the HTTP plan response JSON is malformed.
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode plan response: %v", err)
	}
	// Require a single exported kind: "native" entry in the planned manifest.
	if len(resp.Manifest.Entries) != 1 || resp.Manifest.Entries[0].Kind != "native" {
		t.Fatalf("expected 1 native entry, got %+v", resp.Manifest.Entries)
	}
	nativeEntry := resp.Manifest.Entries[0]
	// Verify provider description, flat input parameters, and 200 response properties populated onto the native entry.
	if nativeEntry.Description != "Retrieve a single Jira issue" {
		t.Fatalf("native entry description = %q, want provider description", nativeEntry.Description)
	}
	inProps, _ := nativeEntry.InputSchema["properties"].(map[string]any)
	outProps, _ := nativeEntry.OutputSchema["properties"].(map[string]any)
	// Ensure both path/query input parameters and 200 response fields survived into Manifest v2.
	if inProps["issueKey"] == nil || inProps["expand"] == nil || outProps["id"] == nil || outProps["summary"] == nil {
		t.Fatalf("native entry lost provider schemas: in=%v out=%v", nativeEntry.InputSchema, nativeEntry.OutputSchema)
	}

	// Verify Registry v2 SDK artifact projection receives the concrete provider schemas intact.
	sdkOps, err := buildPublicAppSDKArtifactOperations(&resp.Manifest)
	// Abort if artifact operation projection fails or drops the native export.
	if err != nil || len(sdkOps) != 1 {
		t.Fatalf("buildPublicAppSDKArtifactOperations err=%v ops=%+v", err, sdkOps)
	}
	// Confirm the projected raw JSON Schema payloads retain the pinned provider property names.
	if !strings.Contains(string(sdkOps[0].InputSchema), `"issueKey"`) || !strings.Contains(string(sdkOps[0].OutputSchema), `"summary"`) {
		t.Fatalf("projected SDK artifact schemas missing provider properties: in=%s out=%s", sdkOps[0].InputSchema, sdkOps[0].OutputSchema)
	}
}

// TestProjectPlanResolveBucketName verifies bucket reconciliation across HTTP/CLI hints and Pass 1 useBucket(...) refs.
func TestProjectPlanResolveBucketName(t *testing.T) {
	cases := []struct {
		name       string
		reqBucket  string
		discovered []compilerBucketRef
		want       string
		wantErr    string
	}{
		{
			name:       "single_discovered_without_request_hint",
			discovered: []compilerBucketRef{{Name: "billing-prod"}},
			want:       "billing-prod",
		},
		{
			name:       "duplicate_identical_discovered_buckets_deduplicated",
			discovered: []compilerBucketRef{{Name: "billing-prod"}, {Name: " billing-prod "}, {Name: ""}},
			want:       "billing-prod",
		},
		{
			name:       "matching_request_and_discovered_bucket",
			reqBucket:  " billing-prod ",
			discovered: []compilerBucketRef{{Name: "billing-prod"}},
			want:       "billing-prod",
		},
		{
			name:       "conflicting_request_and_single_discovered_bucket",
			reqBucket:  "other-bucket",
			discovered: []compilerBucketRef{{Name: "billing-prod"}},
			wantErr:    `bucket "other-bucket" disagrees with authored useBucket("billing-prod")`,
		},
		{
			name:       "multiple_discovered_buckets_without_default",
			discovered: []compilerBucketRef{{Name: "zeta"}, {Name: "alpha"}},
			wantErr:    "multiple useBucket(...) declarations require an explicit default bucket",
		},
		{
			name:       "multiple_discovered_buckets_with_explicit_default",
			reqBucket:  "alpha",
			discovered: []compilerBucketRef{{Name: "zeta"}, {Name: "alpha"}},
			want:       "alpha",
		},
		{
			name:       "multiple_discovered_buckets_with_unmatched_request_bucket",
			reqBucket:  "other",
			discovered: []compilerBucketRef{{Name: "zeta"}, {Name: "alpha"}},
			wantErr:    `bucket "other" disagrees with authored useBucket(...) declarations (alpha, zeta)`,
		},
		{
			name:      "request_bucket_without_discovered_refs",
			reqBucket: "prod-default",
			want:      "prod-default",
		},
		{
			name: "neither_request_nor_discovered_bucket",
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveProjectPlanBucketName(tc.reqBucket, tc.discovered)
			// Expect a 400 workspaceConfigHTTPError with the matching message for invalid combinations.
			if tc.wantErr != "" {
				var httpErr workspaceConfigHTTPError
				// Verify both HTTP 400 status and exact diagnostic rationale so invalid bucket hints fail closed loudly.
				if !errors.As(err, &httpErr) || httpErr.status != http.StatusBadRequest || !strings.Contains(httpErr.message, tc.wantErr) {
					t.Fatalf("resolveProjectPlanBucketName(%q, %+v) err = %v, want 400 containing %q", tc.reqBucket, tc.discovered, err, tc.wantErr)
				}
				return
			}
			// Valid combinations must resolve without error to the exact canonical bucket name.
			if err != nil || got != tc.want {
				t.Fatalf("resolveProjectPlanBucketName(%q, %+v) = (%q, %v), want (%q, nil)", tc.reqBucket, tc.discovered, got, err, tc.want)
			}
		})
	}
}

// TestProjectPlanUseBucketDiscoveryAndRBAC proves POST /unified-app-config/plan discovers useBucket(...)
// from TypeScript source when req.Bucket is omitted, enforces bucket.use RBAC, persists BucketID,
// rejects conflicting/ambiguous buckets with 400, and still requires a bucket for service-backed apps.
func TestProjectPlanUseBucketDiscoveryAndRBAC(t *testing.T) {
	requireCompileIsolation(t)
	t.Setenv("FUSED_EXECUTION_COMPILER", "../../../runtime/execution/dist/src/cli.js")

	accountID, teamID, svcID, verID, epID, bucketID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	ws := &richProjectPlanTestStore{
		projectPlanTestStore: &projectPlanTestStore{
			workspaceTestStore: &workspaceTestStore{accountID: accountID, workspaceID: uuid.New()},
			team:               store.Team{ID: teamID, Slug: "finance", Status: store.TeamStatusActive},
			allowGrants:        true,
		},
		appsByVer:    map[string]*store.App{},
		serviceID:    svcID,
		serviceVerID: verID,
		serviceKey:   "@acme/billing",
		bucket:       store.Bucket{ID: bucketID, Name: "billing-prod"},
		endpoints: []fusedobject.Endpoint{{
			ID:        epID,
			StableKey: "rest:GET:/invoices/{id}",
			Name:      "getInvoice",
			Method:    "GET",
			Path:      "/invoices/{id}",
		}},
	}

	// postPlan invokes POST /unified-app-config/plan with the given TypeScript source and optional top-level bucket.
	postPlan := func(tsSource, reqBucket string) (*httptest.ResponseRecorder, *mockConfigStore) {
		t.Helper()
		files := []ProjectSourceFile{{Path: "fused/apps/billing-ops.ts", Content: tsSource}}
		hash := ComputeCanonicalProjectSourceHash(files)
		configs := &mockConfigStore{}
		router := newControlTestRouter(accountID)
		router.Post("/unified-app-config/plan", UnifiedAppConfigPlanHandler(configs, ws, nil))

		bodyMap := map[string]any{
			"source_hash": hash,
			"owner_team":  "finance",
			"project": &ProjectSourceEnvelope{
				Version:    ProjectEnvelopeVersion,
				EntryPath:  "fused/apps/billing-ops.ts",
				Files:      files,
				SourceHash: hash,
			},
		}
		// Include top-level bucket only when testing explicit request hints or conflict rejection.
		if reqBucket != "" {
			bodyMap["bucket"] = reqBucket
		}
		rawBody, _ := json.Marshal(bodyMap)
		req := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", bytes.NewReader(rawBody))
		req.Header.Set("X-API-Key", "fsk_test")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec, configs
	}

	// hasBucketUseRequirement checks whether preflight received a bucket.use requirement for targetBucketID.
	hasBucketUseRequirement := func(reqs []accesscontrol.Requirement, targetBucketID uuid.UUID) bool {
		for _, r := range reqs {
			// Match exact bucket.use permission bound to the discovered bucket resource UUID.
			if r.Permission == accesscontrol.PermissionBucketUse && r.Resource.Type == accesscontrol.ResourceBucket && r.Resource.ID == targetBucketID {
				return true
			}
		}
		return false
	}

	useBucketSource := `import * as z from "zod/mini";
import { app, useBucket, useFunction } from "@fused/unified-app";
import { useService } from "@fused/services";

export default app("billing-ops", { team: "finance", version: "1.0.0" }, () => {
  const billing = useService("@acme/billing");
  useBucket("billing-prod");
  const fetchInvoice = useFunction({
    input: z.object({ id: z.string() }),
    output: z.object({ ok: z.boolean() }),
    async execute({ id }) {
      await billing.getInvoice({ id });
      return { ok: true };
    },
  });
  return { fetchInvoice };
});`

	// 1. Omitted req.Bucket with useBucket("billing-prod") resolves billing-prod, enforces bucket.use, and persists BucketID.
	ws.lastPreflight = store.AppOwnershipPreflight{}
	ws.preflightFn = nil
	rec, configs := postPlan(useBucketSource, "")
	// Expect a successful plan when useBucket("billing-prod") resolves an authorized workspace bucket.
	if rec.Code != http.StatusOK {
		t.Fatalf("useBucket plan status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Verify preflightConfigOwnership evaluated bucket.use against the discovered billing-prod bucket ID.
	if !hasBucketUseRequirement(ws.lastPreflight.Requirements, bucketID) {
		t.Fatalf("preflight requirements missing bucket.use for %s: %+v", bucketID, ws.lastPreflight.Requirements)
	}
	// Require a persisted plan with BucketID and desired.bucket matching the discovered useBucket("billing-prod").
	if configs.createdPlan == nil {
		t.Fatal("expected ConfigPlan to be persisted")
	}
	var payload appResolvedPayload
	// Decode the persisted plan payload to verify apply-time bucket identity binding.
	if err := json.Unmarshal(configs.createdPlan.ResolvedPayload, &payload); err != nil {
		t.Fatalf("decode persisted resolved payload: %v", err)
	}
	// Persist the resolved bucket UUID on payload.BucketID so apply binds credentials to billing-prod.
	if payload.BucketID != bucketID {
		t.Fatalf("persisted payload.BucketID = %s, want %s", payload.BucketID, bucketID)
	}
	var desired map[string]any
	// Decode desired state to confirm the authored bucket name survives for apply-time identity verification.
	if err := json.Unmarshal(configs.createdPlan.DesiredState, &desired); err != nil {
		t.Fatalf("decode persisted desired state: %v", err)
	}
	// Desired state must record billing-prod so decodeAppApplyPlan matches payload.BucketID.
	if desired["bucket"] != "billing-prod" {
		t.Fatalf("persisted desired.bucket = %v, want %q", desired["bucket"], "billing-prod")
	}
	persistedReqs, err := accesscontrol.UnmarshalRequiredPermissions(configs.createdPlan.RequiredPermissions)
	// Confirm persisted required_permissions decodes cleanly and retains bucket.use on billing-prod for apply-time RBAC.
	if err != nil || !hasBucketUseRequirement(persistedReqs, bucketID) {
		t.Fatalf("persisted RequiredPermissions missing bucket.use for %s: err=%v raw=%s", bucketID, err, string(configs.createdPlan.RequiredPermissions))
	}

	// 2. Denied bucket.use on the discovered useBucket("billing-prod") fails closed with 403 and persists zero plan.
	ws.lastPreflight = store.AppOwnershipPreflight{}
	ws.preflightFn = func(input store.AppOwnershipPreflight) (store.AppOwnershipDecision, error) {
		// Deny only when bucket.use for billing-prod is actually requested, proving RBAC runs on the discovered bucket.
		if !hasBucketUseRequirement(input.Requirements, bucketID) {
			return store.AppOwnershipDecision{Allowed: true, MembershipAllowed: true}, nil
		}
		return store.AppOwnershipDecision{
			Allowed:           false,
			MembershipAllowed: true,
			TeamMissing: []accesscontrol.Requirement{{
				Permission: accesscontrol.PermissionBucketUse,
				Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucketID},
			}},
		}, nil
	}
	recDenied, deniedConfigs := postPlan(useBucketSource, "")
	// Confirm missing bucket.use returns 403 Forbidden with no durable plan saved.
	if recDenied.Code != http.StatusForbidden || deniedConfigs.createdPlan != nil {
		t.Fatalf("denied bucket.use status=%d body=%s createdPlan=%v, want 403 and nil plan", recDenied.Code, recDenied.Body.String(), deniedConfigs.createdPlan)
	}
	ws.preflightFn = nil

	// 3. Conflicting req.Bucket vs useBucket("billing-prod") fails closed with HTTP 400 and zero plan persisted.
	recConflict, conflictConfigs := postPlan(useBucketSource, "other-bucket")
	// Reject CLI/request bucket hints that disagree with authored useBucket(...) before persisting any plan.
	if recConflict.Code != http.StatusBadRequest || !strings.Contains(recConflict.Body.String(), "disagrees with authored useBucket") || conflictConfigs.createdPlan != nil {
		t.Fatalf("conflicting bucket status=%d body=%s createdPlan=%v, want 400 conflict", recConflict.Code, recConflict.Body.String(), conflictConfigs.createdPlan)
	}

	// 4. Multiple distinct useBucket(...) declarations without an explicit default bucket fail closed with HTTP 400.
	multiBucketSource := `import * as z from "zod/mini";
import { app, useBucket, useFunction } from "@fused/unified-app";
import { useService } from "@fused/services";

export default app("billing-ops", { team: "finance", version: "1.0.0" }, () => {
  const billing = useService("@acme/billing");
  useBucket("billing-prod");
  useBucket("audit-prod");
  const fetchInvoice = useFunction({
    input: z.object({ id: z.string() }),
    output: z.object({ ok: z.boolean() }),
    async execute({ id }) {
      await billing.getInvoice({ id });
      return { ok: true };
    },
  });
  return { fetchInvoice };
});`
	recMulti, multiConfigs := postPlan(multiBucketSource, "")
	// Reject ambiguous multi-bucket source declarations when no explicit default bucket disambiguates routing.
	if recMulti.Code != http.StatusBadRequest || !strings.Contains(recMulti.Body.String(), "multiple useBucket(...) declarations require an explicit default bucket") || multiConfigs.createdPlan != nil {
		t.Fatalf("multiple useBucket status=%d body=%s createdPlan=%v, want 400", recMulti.Code, recMulti.Body.String(), multiConfigs.createdPlan)
	}

	// 5. Missing both req.Bucket and useBucket(...) on a service-backed app still fails with HTTP 400.
	noBucketSource := `import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";
import { useService } from "@fused/services";

export default app("billing-ops", { team: "finance", version: "1.0.0" }, () => {
  const billing = useService("@acme/billing");
  const fetchInvoice = useFunction({
    input: z.object({ id: z.string() }),
    output: z.object({ ok: z.boolean() }),
    async execute({ id }) {
      await billing.getInvoice({ id });
      return { ok: true };
    },
  });
  return { fetchInvoice };
});`
	recMissing, missingConfigs := postPlan(noBucketSource, "")
	// Service-backed apps lacking both req.Bucket and useBucket(...) must still fail closed with no plan saved.
	if recMissing.Code != http.StatusBadRequest || !strings.Contains(recMissing.Body.String(), "bucket is required when the app calls services") || missingConfigs.createdPlan != nil {
		t.Fatalf("missing bucket status=%d body=%s createdPlan=%v, want 400 bucket required", recMissing.Code, recMissing.Body.String(), missingConfigs.createdPlan)
	}
}
