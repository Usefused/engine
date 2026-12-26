package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// TestSDKConfigGeneratesPackageUnifiedAppV2 verifies kind: sdk stays unchanged while v2 unified_app checks SDKLanguages.
func TestSDKConfigGeneratesPackageUnifiedAppV2(t *testing.T) {
	falseVal := false
	trueVal := true
	if !sdkConfigGeneratesPackage(sdkConfigDocument{Kind: "sdk"}) {
		t.Fatal("kind: sdk with omitted generate must generate a package")
	}
	if sdkConfigGeneratesPackage(sdkConfigDocument{Kind: "sdk", Generate: &falseVal}) {
		t.Fatal("kind: sdk with generate: false must skip packaging")
	}
	if !sdkConfigGeneratesPackage(sdkConfigDocument{Kind: "sdk", Generate: &trueVal}) {
		t.Fatal("kind: sdk with generate: true must generate a package")
	}
	if sdkConfigGeneratesPackage(sdkConfigDocument{Kind: "unified_app"}) {
		t.Fatal("kind: unified_app without SDKLanguages must skip packaging")
	}
	if !sdkConfigGeneratesPackage(sdkConfigDocument{Kind: "unified_app", SDKLanguages: []string{"typescript"}}) {
		t.Fatal("kind: unified_app with SDKLanguages must generate packages")
	}
}

// TestBuildPublicAppSDKArtifactOperationsPublicOnly verifies private entries and EntryID never leak to Registry.
func TestBuildPublicAppSDKArtifactOperationsPublicOnly(t *testing.T) {
	manifest := &UnifiedAppManifestV2{
		Entries: []ManifestV2EntryDefinition{
			{ID: "entry_public_b", Kind: "handler", Description: "Create invoice", InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}},
			{ID: "entry_public_a", Kind: "native", NativeOperationID: "op_native", Description: "Get customer", InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}},
			{ID: "entry_private", Kind: "handler", Description: "Slack alert", InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}},
		},
		Exports: map[string]string{
			"invoices.create": "entry_public_b",
			"customers.get":   "entry_public_a",
		},
	}
	ops, err := buildPublicAppSDKArtifactOperations(manifest)
	if err != nil {
		t.Fatalf("buildPublicAppSDKArtifactOperations: %v", err)
	}
	if len(ops) != 2 {
		t.Fatalf("expected 2 public operations, got %d", len(ops))
	}
	if ops[0].ExportPath != "customers.get" || ops[1].ExportPath != "invoices.create" {
		t.Fatalf("expected sorted export paths, got %+v", ops)
	}
	for _, op := range ops {
		if op.EntryID != "" {
			t.Fatalf("EntryID leaked into public projection: %q", op.EntryID)
		}
	}
}

// TestBuildPublicAppSDKArtifactOperationsPreservesNativeProviderSchemas proves H2 concrete provider
// input/output JSON Schemas and descriptions on kind: "native" entries reach Registry v2 SDK staging intact.
func TestBuildPublicAppSDKArtifactOperationsPreservesNativeProviderSchemas(t *testing.T) {
	manifest := &UnifiedAppManifestV2{
		Entries: []ManifestV2EntryDefinition{
			{
				ID:                "entry_jira_get_issue",
				Kind:              "native",
				NativeOperationID: "op_jira_getIssue",
				Description:       "Fetch one Jira issue by key",
				Idempotency:       "on",
				InputSchema: map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"issueIdOrKey"},
					"properties": map[string]any{
						"issueIdOrKey": map[string]any{"type": "string"},
						"expand":       map[string]any{"type": "string"},
					},
				},
				OutputSchema: map[string]any{
					"type":     "object",
					"required": []string{"id", "key"},
					"properties": map[string]any{
						"id":  map[string]any{"type": "string"},
						"key": map[string]any{"type": "string"},
					},
				},
			},
		},
		Exports: map[string]string{
			"jira.getIssue": "entry_jira_get_issue",
		},
	}
	ops, err := buildPublicAppSDKArtifactOperations(manifest)
	// Fail immediately if projecting the native entry produces a validation error.
	if err != nil {
		t.Fatalf("buildPublicAppSDKArtifactOperations: %v", err)
	}
	// Expect exactly one projected public operation matching the native export path and description.
	if len(ops) != 1 || ops[0].ExportPath != "jira.getIssue" || ops[0].Description != "Fetch one Jira issue by key" {
		t.Fatalf("unexpected projected native operations: %+v", ops)
	}
	var gotIn, gotOut map[string]any
	// Decode both projected JSON Schemas to confirm provider fields were not collapsed to empty objects.
	if err := json.Unmarshal(ops[0].InputSchema, &gotIn); err != nil {
		t.Fatalf("unmarshal InputSchema: %v", err)
	}
	if err := json.Unmarshal(ops[0].OutputSchema, &gotOut); err != nil {
		t.Fatalf("unmarshal OutputSchema: %v", err)
	}
	inProps, _ := gotIn["properties"].(map[string]any)
	outProps, _ := gotOut["properties"].(map[string]any)
	// Verify concrete parameter and 2xx response properties survived projection 1-for-1.
	if inProps["issueIdOrKey"] == nil || inProps["expand"] == nil || outProps["id"] == nil || outProps["key"] == nil {
		t.Fatalf("provider schema properties lost during artifact projection: in=%v out=%v", gotIn, gotOut)
	}
}

// TestExportedNativeOperationBindingsSkipsPrivateServices proves only exported native ops receive generation pins.
func TestExportedNativeOperationBindingsSkipsPrivateServices(t *testing.T) {
	stripeVersionID := uuid.New()
	slackVersionID := uuid.New()
	manifest := &UnifiedAppManifestV2{
		Operations: []ManifestV2OperationPin{
			{ID: "op_stripe", ServiceVersionID: stripeVersionID.String()},
			{ID: "op_slack", ServiceVersionID: slackVersionID.String()},
		},
		Entries: []ManifestV2EntryDefinition{
			{ID: "e_native", Kind: "native", NativeOperationID: "op_stripe"},
			{ID: "e_handler", Kind: "handler", DirectOperationIds: []string{"op_slack"}},
		},
		Exports: map[string]string{
			"stripe.listCharges": "e_native",
			"alerts.notify":      "e_handler",
		},
	}
	bindings := []sdkContractBinding{
		{ServiceVersionID: stripeVersionID, Version: "1.0.0"},
		{ServiceVersionID: slackVersionID, Version: "2.0.0"},
	}
	pinned := exportedNativeOperationBindings(manifest, bindings)
	if len(pinned) != 1 || pinned[0].ServiceVersionID != stripeVersionID {
		t.Fatalf("expected only stripe native binding to be pinned, got %+v", pinned)
	}
}

// recordingArtifactProxy fakes Registry /app-sdk-artifacts/ endpoints and records calls.
type recordingArtifactProxy struct {
	mu           sync.Mutex
	genCalls     []models.AppSDKArtifactGenerationRequest
	deletedAppID []uuid.UUID
	failLang     string
	zipBytes     map[string][]byte
	return404    bool
}

// Forward handles simulated Registry artifact generate, download, and delete requests.
func (p *recordingArtifactProxy) Forward(w http.ResponseWriter, r *http.Request, _ string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/app-sdk-artifacts/generate":
		var req models.AppSDKArtifactGenerationRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		p.genCalls = append(p.genCalls, req)
		if p.failLang != "" && req.TargetLanguage == p.failLang {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"code":"generator_failed"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(models.AppSDKArtifactGenerationResult{
			JobID:                "job-" + req.TargetLanguage,
			AppFamilyID:          req.AppFamilyID,
			AppID:                req.AppID,
			PublicContractDigest: req.PublicContractDigest,
			GeneratorVersion:     req.GeneratorVersion,
			TargetLanguage:       req.TargetLanguage,
			Status:               models.SDKGenerationStatusComplete,
		})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/app-sdk-artifacts/") && strings.HasSuffix(r.URL.Path, "/download"):
		if p.return404 {
			p.return404 = false
			w.WriteHeader(http.StatusNotFound)
			return
		}
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		lang := parts[2]
		data := p.zipBytes[lang]
		if len(data) == 0 {
			data = []byte("PK-zip-" + lang)
		}
		w.Header().Set("Content-Type", "application/zip")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/app-sdk-artifacts/"):
		idStr := strings.TrimPrefix(r.URL.Path, "/app-sdk-artifacts/")
		if id, err := uuid.Parse(idStr); err == nil {
			p.deletedAppID = append(p.deletedAppID, id)
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// ForwardAndInspect satisfies Forwarder for unit tests.
func (p *recordingArtifactProxy) ForwardAndInspect(w http.ResponseWriter, r *http.Request, prefix string, _ func(*http.Response, []byte)) {
	p.Forward(w, r, prefix)
}

// TestStageAppSDKArtifactsCompensationAndSuccess proves partial failure cleans up staged siblings and success returns verified checksums.
func TestStageAppSDKArtifactsCompensationAndSuccess(t *testing.T) {
	sum := sha256.Sum256([]byte("public-contract"))
	digest := "sha256:" + hex.EncodeToString(sum[:])
	manifest := json.RawMessage(`{
		"schemaVersion":2,
		"app":{"name":"billing","version":"1.0.0","sourceSetDigest":"` + digest + `","compilerRevision":"rev-1"},
		"services":[],
		"operations":[],
		"apps":[],
		"entries":[{"id":"e1","kind":"function","handlerId":"h1","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"idempotency":"required","directOperationIds":[],"transitiveOperationIds":[],"calledAppExports":[],"approvedEntryCalls":[],"sourceSpan":{"file":"app.ts","line":1,"column":1}}],
		"exports":{"billing.charge":"e1"},
		"triggers":[],
		"lifecycle":[],
		"delivery":{"rest":true,"sdk":{"languages":["ts","py"]},"publicContractDigest":"` + digest + `"}
	}`)
	planID, familyID, appID := uuid.New(), uuid.New(), uuid.New()
	payload := appResolvedPayload{
		Name: "billing", Version: "1.0.0",
		SDKLanguages:         []string{"ts", "py"},
		PublicContractDigest: digest,
		DefaultEngineURL:     "https://engine.example.com",
	}
	bundle := &store.UnifiedAppBundle{AppID: appID, Manifest: manifest}

	// Failure on second language must trigger best-effort DELETE compensation.
	failProxy := &recordingArtifactProxy{failLang: "typescript"}
	_, err := stageAppSDKArtifactsForApply(context.Background(), failProxy, "", planID, familyID, appID, payload, bundle)
	if err == nil {
		t.Fatal("expected error when typescript artifact fails")
	}
	if len(failProxy.deletedAppID) != 1 || failProxy.deletedAppID[0] != appID {
		t.Fatalf("expected DELETE compensation for %s, got %v", appID, failProxy.deletedAppID)
	}

	// Success case stages sorted deduped languages with planID:language idempotency keys and verified SHA-256.
	okProxy := &recordingArtifactProxy{zipBytes: map[string][]byte{"python": []byte("py-zip"), "typescript": []byte("ts-zip")}}
	artifacts, err := stageAppSDKArtifactsForApply(context.Background(), okProxy, "", planID, familyID, appID, payload, bundle)
	if err != nil {
		t.Fatalf("stageAppSDKArtifactsForApply failed unexpectedly: %v", err)
	}
	if len(artifacts) != 2 {
		t.Fatalf("expected 2 artifacts, got %d", len(artifacts))
	}
	if okProxy.genCalls[0].IdempotencyKey != planID.String()+":python" || okProxy.genCalls[1].IdempotencyKey != planID.String()+":typescript" {
		t.Fatalf("unexpected idempotency keys: %q, %q", okProxy.genCalls[0].IdempotencyKey, okProxy.genCalls[1].IdempotencyKey)
	}
	wantPyHash := sha256.Sum256([]byte("py-zip"))
	if artifacts[0].ChecksumSHA256 == nil || *artifacts[0].ChecksumSHA256 != hex.EncodeToString(wantPyHash[:]) {
		t.Fatalf("python checksum mismatch: %v", artifacts[0].ChecksumSHA256)
	}
}

type artifactDownloadTestStore struct {
	store.Store
	app       *store.App
	family    *store.AppFamily
	artifacts []store.AppSDKArtifact
	bundle    *store.UnifiedAppBundle
}

// GetApp returns the seeded unified app fixture.
func (s *artifactDownloadTestStore) GetApp(_ context.Context, appID uuid.UUID) (*store.App, error) {
	if s.app != nil && s.app.AppID == appID {
		return s.app, nil
	}
	return nil, store.ErrAppNotFound
}

// GetAppFamily returns the seeded unified app family fixture.
func (s *artifactDownloadTestStore) GetAppFamily(_ context.Context, familyID uuid.UUID) (*store.AppFamily, error) {
	if s.family != nil && s.family.AppFamilyID == familyID {
		return s.family, nil
	}
	return nil, store.ErrAppFamilyNotFound
}

// ListAppSDKArtifacts returns seeded artifact rows.
func (s *artifactDownloadTestStore) ListAppSDKArtifacts(_ context.Context, appID uuid.UUID) ([]store.AppSDKArtifact, error) {
	if s.app != nil && s.app.AppID == appID {
		return s.artifacts, nil
	}
	return nil, nil
}

// ListAppSDKArtifactsByAppIDs returns seeded artifacts grouped by app ID.
func (s *artifactDownloadTestStore) ListAppSDKArtifactsByAppIDs(_ context.Context, appIDs []uuid.UUID) (map[uuid.UUID][]store.AppSDKArtifact, error) {
	out := make(map[uuid.UUID][]store.AppSDKArtifact, len(appIDs))
	if s.app == nil {
		return out, nil
	}
	for _, id := range appIDs {
		if s.app.AppID == id {
			out[id] = s.artifacts
		}
	}
	return out, nil
}

// GetAppSDKArtifact looks up one artifact row by language.
func (s *artifactDownloadTestStore) GetAppSDKArtifact(_ context.Context, appID uuid.UUID, language string) (*store.AppSDKArtifact, error) {
	for i := range s.artifacts {
		if s.artifacts[i].AppID == appID && s.artifacts[i].TargetLanguage == language {
			return &s.artifacts[i], nil
		}
	}
	return nil, store.ErrAppSDKArtifactNotFound
}

// UpsertAppSDKArtifactsTx is a no-op stub for interface compliance.
func (s *artifactDownloadTestStore) UpsertAppSDKArtifactsTx(context.Context, pgx.Tx, []store.AppSDKArtifact) error {
	return nil
}

// ListAppSDKArtifactLeaseRenewals returns nil for download unit tests.
func (s *artifactDownloadTestStore) ListAppSDKArtifactLeaseRenewals(context.Context, uuid.UUID, string, int) ([]models.AppSDKArtifactLeaseRenewal, error) {
	return nil, nil
}

// CreateUnifiedAppBundle satisfies store.UnifiedAppBundleStore for cache-miss regen unit tests.
func (s *artifactDownloadTestStore) CreateUnifiedAppBundle(context.Context, store.UnifiedAppBundle) error {
	return nil
}

// GetUnifiedAppBundle returns the seeded bundle for cache-miss regen tests.
func (s *artifactDownloadTestStore) GetUnifiedAppBundle(_ context.Context, appID uuid.UUID) (*store.UnifiedAppBundle, error) {
	if s.bundle != nil && s.bundle.AppID == appID {
		return s.bundle, nil
	}
	return nil, store.ErrUnifiedAppBundleNotFound
}

// TestUnifiedAppSDKDownloadLanguageSelectionAndRegen verifies defaulting, 400 disambiguation, streaming, and bounded 404 regen.
func TestUnifiedAppSDKDownloadLanguageSelectionAndRegen(t *testing.T) {
	accountID, familyID, appID := uuid.New(), uuid.New(), uuid.New()
	sum := sha256.Sum256([]byte("public-contract"))
	digest := "sha256:" + hex.EncodeToString(sum[:])
	pySum := sha256.Sum256([]byte("PY-ZIP"))
	chk := hex.EncodeToString(pySum[:])
	sz := int64(len("PY-ZIP"))
	manifest := json.RawMessage(`{
		"schemaVersion":2,
		"app":{"name":"billing","version":"1.0.0","sourceSetDigest":"` + digest + `","compilerRevision":"rev-1"},
		"services":[],
		"operations":[],
		"apps":[],
		"entries":[{"id":"e1","kind":"function","handlerId":"h1","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"idempotency":"required","directOperationIds":[],"transitiveOperationIds":[],"calledAppExports":[],"approvedEntryCalls":[],"sourceSpan":{"file":"app.ts","line":1,"column":1}}],
		"exports":{"billing.charge":"e1"},
		"triggers":[],
		"lifecycle":[],
		"delivery":{"rest":true,"sdk":{"languages":["python","typescript"]},"publicContractDigest":"` + digest + `"}
	}`)
	// Seed a two-language unified app with a matching python zip checksum for cache-miss regeneration verification.
	st := &artifactDownloadTestStore{
		app:    &store.App{AppID: appID, AppFamilyID: familyID, AccountID: accountID, ExpectedFamilyKind: store.AppKindUnifiedApp},
		family: &store.AppFamily{AppFamilyID: familyID, AccountID: accountID, Kind: store.AppKindUnifiedApp},
		bundle: &store.UnifiedAppBundle{AppID: appID, Manifest: manifest},
		artifacts: []store.AppSDKArtifact{
			{AppID: appID, AppFamilyID: familyID, TargetLanguage: "python", PublicContractDigest: digest, GeneratorVersion: models.AppSDKArtifactGeneratorVersion, Status: "ready", ChecksumSHA256: &chk, SizeBytes: &sz},
			{AppID: appID, AppFamilyID: familyID, TargetLanguage: "typescript", PublicContractDigest: digest, GeneratorVersion: models.AppSDKArtifactGeneratorVersion, Status: "ready", ChecksumSHA256: &chk, SizeBytes: &sz},
		},
	}
	proxy := &recordingArtifactProxy{zipBytes: map[string][]byte{"python": []byte("PY-ZIP")}}
	router := chi.NewRouter()
	router.Get("/sdks/{app_id}/download", SDKPackageDownloadHandler(st, proxy, nil, "https://engine.example.com"))
	actor := accesscontrol.Actor{AccountID: accountID, SubjectID: uuid.New(), Kind: accesscontrol.SubjectUser}

	// Omitted language with >1 artifact must return 400 listing available languages.
	req := httptest.NewRequest(http.MethodGet, "/sdks/"+appID.String()+"/download", nil)
	req = req.WithContext(accesscontrol.ContextWithActor(req.Context(), actor))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "python") || !strings.Contains(rec.Body.String(), "typescript") {
		t.Fatalf("expected 400 listing python and typescript, got %d: %s", rec.Code, rec.Body.String())
	}

	// Explicit ?language=python with Registry 404 triggers one bounded regen and streams bytes.
	proxy.return404 = true
	req = httptest.NewRequest(http.MethodGet, "/sdks/"+appID.String()+"/download?language=python", nil)
	req = req.WithContext(accesscontrol.ContextWithActor(req.Context(), actor))
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "PY-ZIP" {
		t.Fatalf("expected 200 PY-ZIP after regen, got %d: %q", rec.Code, rec.Body.String())
	}
	if len(proxy.genCalls) != 1 || proxy.genCalls[0].TargetLanguage != "python" || proxy.genCalls[0].DefaultEngineURL != "https://engine.example.com" {
		t.Fatalf("expected exactly one bounded python regen call with engine URL, got %+v", proxy.genCalls)
	}

	// Single artifact defaults cleanly when ?language is omitted.
	st.artifacts = st.artifacts[:1]
	req = httptest.NewRequest(http.MethodGet, "/sdks/"+appID.String()+"/download", nil)
	req = req.WithContext(accesscontrol.ContextWithActor(req.Context(), actor))
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "PY-ZIP" {
		t.Fatalf("expected default single-artifact download 200 PY-ZIP, got %d: %q", rec.Code, rec.Body.String())
	}

	// Checksum mismatch after regeneration must fail closed with HTTP 502.
	proxy.return404 = true
	badHash := strings.Repeat("0", 64)
	st.artifacts[0].ChecksumSHA256 = &badHash
	req = httptest.NewRequest(http.MethodGet, "/sdks/"+appID.String()+"/download?language=python", nil)
	req = req.WithContext(accesscontrol.ContextWithActor(req.Context(), actor))
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on regenerated checksum mismatch, got %d: %s", rec.Code, rec.Body.String())
	}

	// Non-ready artifact rows must be rejected with HTTP 409 before download or regeneration.
	st.artifacts[0].Status = store.AppSDKArtifactRowStatusPending
	req = httptest.NewRequest(http.MethodGet, "/sdks/"+appID.String()+"/download?language=python", nil)
	req = req.WithContext(accesscontrol.ContextWithActor(req.Context(), actor))
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for pending artifact row, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestGraphQLAppSDKArtifactsFieldAndPolicy verifies sdk_artifacts exposes exact JSON keys and passes policy validation.
func TestGraphQLAppSDKArtifactsFieldAndPolicy(t *testing.T) {
	accountID, familyID, appID := uuid.New(), uuid.New(), uuid.New()
	now := time.Now().UTC().Truncate(time.Second)
	chk := strings.Repeat("a", 64)
	sz := int64(123)
	ws := &workspaceTestStore{
		accountID: accountID,
		mockScopes: map[uuid.UUID]*store.AppRuntime{
			appID: {
				AccountID: accountID, AppFamilyID: familyID, AppID: appID,
				Kind: store.AppKindUnifiedApp, Name: "billing", Version: "1.0.0",
				CreatedAt: now,
			},
		},
	}
	st := &graphQLArtifactTestStore{
		appSelectionGraphQLTestStore: &appSelectionGraphQLTestStore{
			artifactReferenceGraphQLTestStore: &artifactReferenceGraphQLTestStore{workspaceTestStore: ws},
			item: store.AppCatalogItem{
				AppFamilyID: familyID, AppID: appID,
				Kind: store.AppKindUnifiedApp, Name: "billing", Version: "1.0.0",
				Status: store.AppStatusActive, CreatedAt: now,
			},
		},
		artifacts: []store.AppSDKArtifact{{
			AppID: appID, AppFamilyID: familyID, AccountID: accountID,
			TargetLanguage: "typescript", Status: "ready",
			GeneratorVersion: models.AppSDKArtifactGeneratorVersion,
			ChecksumSHA256:   &chk, SizeBytes: &sz, FailureCode: "", ReadyAt: &now,
		}},
	}
	schema, err := newMCPGraphQLSchema(nil, st, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("newMCPGraphQLSchema: %v", err)
	}
	if err := validateGraphQLAuthorizationPolicy(&schema, engineGraphQLPolicy); err != nil {
		t.Fatalf("validateGraphQLAuthorizationPolicy: %v", err)
	}
	h := withGraphQLTestOwner(t, st.appSelectionGraphQLTestStore, mcpGraphQLHandler(schema, graphQLAuthorizationResources{store: st, configStore: &mockConfigStore{}}))
	data := doMCPGraphQLRequest(t, h, `query { app(app_id: "`+appID.String()+`") { app_id sdk_artifacts { language status generator_version checksum_sha256 size_bytes failure_code ready_at } } }`)
	appData, _ := data["app"].(map[string]any)
	rawArtifacts, _ := appData["sdk_artifacts"].([]any)
	if len(rawArtifacts) != 1 {
		t.Fatalf("expected 1 sdk_artifact, got %#v", data)
	}
	item := rawArtifacts[0].(map[string]any)
	if item["language"] != "typescript" || item["status"] != "ready" || item["checksum_sha256"] != chk || item["size_bytes"] != float64(123) {
		t.Fatalf("unexpected sdk_artifact payload: %+v", item)
	}
}

type graphQLArtifactTestStore struct {
	*appSelectionGraphQLTestStore
	artifacts []store.AppSDKArtifact
}

// ListAppSDKArtifacts returns the seeded artifact slice for GraphQL tests.
func (s *graphQLArtifactTestStore) ListAppSDKArtifacts(context.Context, uuid.UUID) ([]store.AppSDKArtifact, error) {
	return s.artifacts, nil
}

// ListAppSDKArtifactsByAppIDs returns the seeded artifact slice grouped by each requested app ID.
func (s *graphQLArtifactTestStore) ListAppSDKArtifactsByAppIDs(_ context.Context, appIDs []uuid.UUID) (map[uuid.UUID][]store.AppSDKArtifact, error) {
	out := make(map[uuid.UUID][]store.AppSDKArtifact, len(appIDs))
	for _, id := range appIDs {
		out[id] = s.artifacts
	}
	return out, nil
}

// GetAppSDKArtifact satisfies AppSDKArtifactStore for GraphQL tests.
func (s *graphQLArtifactTestStore) GetAppSDKArtifact(context.Context, uuid.UUID, string) (*store.AppSDKArtifact, error) {
	return nil, store.ErrAppSDKArtifactNotFound
}

// UpsertAppSDKArtifactsTx satisfies AppSDKArtifactStore for GraphQL tests.
func (s *graphQLArtifactTestStore) UpsertAppSDKArtifactsTx(context.Context, pgx.Tx, []store.AppSDKArtifact) error {
	return nil
}

// ListAppSDKArtifactLeaseRenewals satisfies AppSDKArtifactStore for GraphQL tests.
func (s *graphQLArtifactTestStore) ListAppSDKArtifactLeaseRenewals(context.Context, uuid.UUID, string, int) ([]models.AppSDKArtifactLeaseRenewal, error) {
	return nil, nil
}
