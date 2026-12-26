package api

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
)

type attachedExecutionFixture struct {
	*capabilityRouteStore
	target  store.AppRuntime
	binding models.UnifiedAppBinding
}

// GetAppRuntime exposes only the selected target to catch accidental consumer-scope execution.
func (f *attachedExecutionFixture) GetAppRuntime(_ context.Context, id uuid.UUID) (*store.AppRuntime, error) {
	// Arbitrary aliases must never widen the target lookup.
	if id != f.target.AppID {
		return nil, store.ErrAppNotFound
	}
	return &f.target, nil
}

// ResolveUnifiedAppBindings is unused by execution but satisfies the same storage contract as planning.
func (f *attachedExecutionFixture) ResolveUnifiedAppBindings(context.Context, uuid.UUID, map[string]models.UnifiedAppReference) ([]models.UnifiedAppBinding, error) {
	return []models.UnifiedAppBinding{f.binding}, nil
}

// ReadUnifiedAppBindings supplies the immutable consumer's reviewed delegation.
func (f *attachedExecutionFixture) ReadUnifiedAppBindings(context.Context, uuid.UUID, uuid.UUID) ([]models.UnifiedAppBinding, error) {
	return []models.UnifiedAppBinding{f.binding}, nil
}

// newAttachedExecutionFixture constructs a REST server, pinned target unified-app fixture,
// and consumer runtime identity shared by attached-app execution tests.
func newAttachedExecutionFixture(t *testing.T) (*EngineGRPCServer, *attachedExecutionFixture, auth.RuntimeIdentity) {
	t.Helper()
	server, targetID := newRESTPhysicalServer(&restRuntimeTestDouble{})
	base := server.store.(*grpcRuntimeStore)
	familyID := uuid.New()
	manifest := makeTestManifestV2(t, testManifestV2Options{
		Name:       "attached-app",
		Version:    "1.0.0",
		ExportPath: "lookup.run",
		EntryID:    "entry_lookup",
		Operations: []ManifestV2OperationPin{{
			ID:               "op_create_issue",
			ServiceLocalID:   "svc_crm",
			Service:          "crm",
			Operation:        "createIssue",
			ServiceID:        "11111111-1111-4111-8111-111111111111",
			ServiceVersionID: "22222222-2222-4222-8222-222222222222",
			EndpointID:       "33333333-3333-4333-8333-333333333333",
		}},
	})
	bundleJS := makeTestBundleV2(manifest, "attached-app", "1.0.0", "lookup.run", "entry_lookup", `return {value:args.input.value};`)
	bundle := store.UnifiedAppBundle{AppID: targetID, SourceHash: "sha256:test", BundleJS: bundleJS, Manifest: manifest}
	digest := store.UnifiedAppBundleDigest([]byte(bundle.BundleJS))
	fixture := &attachedExecutionFixture{
		capabilityRouteStore: &capabilityRouteStore{Store: base, bundle: bundle, activeAppID: targetID},
		target:               store.AppRuntime{AppID: targetID, AccountID: base.accountID, AppFamilyID: familyID, Kind: store.AppKindUnifiedApp, Status: store.AppStatusActive, Version: "1.0.0", BundleDigest: digest},
		binding:              models.UnifiedAppBinding{Alias: "lookup", AppID: targetID, AppFamilyID: familyID, SourceHash: bundle.SourceHash, BundleDigest: digest},
	}
	server.store = fixture
	consumer := auth.RuntimeIdentity{
		AccountID:   base.accountID,
		AppID:       uuid.New(),
		AppFamilyID: uuid.New(),
		TokenID:     uuid.New(),
		PrincipalID: uuid.New(),
		Kind:        store.AppKindSDK,
		TokenPolicy: store.AppTokenPolicy{AllowAll: true},
	}
	return server, fixture, consumer
}

// TestUnifiedAppAttachmentExecution records real authored execution under the target with consumer-token attribution.
func TestUnifiedAppAttachmentExecution(t *testing.T) {
	requireCapabilityWorkerForDarwin(t)
	server, fixture, consumer := newAttachedExecutionFixture(t)
	targetID := fixture.target.AppID
	result, err := server.ExecuteAttachedUnifiedApp(context.Background(), consumer, "lookup", json.RawMessage(`{"value":"works"}`))
	// A successful call must use the durable executor, including its terminal output and trace identity.
	if err != nil {
		t.Fatal(err)
	}
	var envelope capabilityExecutionEnvelope
	// Returned execution payloads must conform to the capability execution envelope contract.
	if err := json.Unmarshal(result, &envelope); err != nil {
		t.Fatal(err)
	}
	// Delegated execution must retain both the caller's token attribution and durable principal identity.
	if envelope.Status != "succeeded" || string(envelope.Output) != `{"value":"works"}` || fixture.record.AppID != targetID || fixture.record.AppTokenID != consumer.TokenID || fixture.record.PrincipalID != consumer.PrincipalID {
		t.Fatalf("result=%s record=%+v", result, fixture.record)
	}
	fixture.activeAppID = uuid.New()
	// Promotion revokes new traffic to the old pinned target without replaying the call.
	if _, err := server.ExecuteAttachedUnifiedApp(context.Background(), consumer, "lookup", json.RawMessage(`{}`)); err == nil {
		t.Fatal("promoted-away target executed")
	}
}

// principalCapturingAttachmentStore intercepts reservation before any sandbox worker starts
// so delegated principal propagation can be verified without host isolation requirements.
type principalCapturingAttachmentStore struct {
	*attachedExecutionFixture
	captured store.ExecutionResult
	called   bool
	err      error
}

// CreateExecutionResult captures the delegated reservation record and stops execution before worker spawn.
func (s *principalCapturingAttachmentStore) CreateExecutionResult(_ context.Context, record store.ExecutionResult) error {
	s.captured = record
	s.called = true
	return s.err
}

// TestExecuteAttachedUnifiedAppPropagatesPrincipalID verifies delegated cross-app runs carry
// the caller's durable PrincipalID into the child execution reservation without skipping on macOS.
func TestExecuteAttachedUnifiedAppPropagatesPrincipalID(t *testing.T) {
	server, fixture, consumer := newAttachedExecutionFixture(t)
	targetID := fixture.target.AppID
	familyID := fixture.target.AppFamilyID
	stopErr := errors.New("stop after reservation capture")
	captureStore := &principalCapturingAttachmentStore{attachedExecutionFixture: fixture, err: stopErr}
	server.store = captureStore

	_, err := server.ExecuteAttachedUnifiedApp(context.Background(), consumer, "lookup", json.RawMessage(`{"value":"hello"}`))
	// Returning the sentinel reservation error must cause delegated execution to fail closed.
	if err == nil {
		t.Fatal("expected ExecuteAttachedUnifiedApp to fail when reservation returns sentinel error")
	}
	// Ensure execution reached durable reservation before aborting.
	if !captureStore.called {
		t.Fatal("expected CreateExecutionResult to be called for delegated execution")
	}
	// Delegated cross-app reservation must target the pinned child app and family.
	if captureStore.captured.AppID != targetID || captureStore.captured.AppFamilyID != familyID {
		t.Fatalf("delegated target mismatch: app=%v family=%v, want app=%v family=%v", captureStore.captured.AppID, captureStore.captured.AppFamilyID, targetID, familyID)
	}
	// Delegated reservation must retain the caller's token ID for audit attribution.
	if captureStore.captured.AppTokenID != consumer.TokenID {
		t.Fatalf("delegated AppTokenID = %v, want %v", captureStore.captured.AppTokenID, consumer.TokenID)
	}
	// Delegated reservation must retain the caller's durable principal for checkpointing and token rotation.
	if captureStore.captured.PrincipalID != consumer.PrincipalID {
		t.Fatalf("delegated PrincipalID = %v, want %v", captureStore.captured.PrincipalID, consumer.PrincipalID)
	}
}

type multiVersionAppRecord struct {
	app     store.App
	runtime store.AppRuntime
	bundle  store.UnifiedAppBundle
}

// multiVersionAttachmentStore models multi-version Unified App families with live traffic promotion pointers
// so cross-app `useApp("support@2")` tests can promote target versions without re-planning the caller.
type multiVersionAttachmentStore struct {
	*capabilityRouteStore
	apps          map[uuid.UUID]multiVersionAppRecord
	activeByFam   map[uuid.UUID]uuid.UUID
	bindingsByApp map[uuid.UUID][]models.UnifiedAppBinding
}

// UnifiedAppTrafficTarget returns the currently promoted app version ID for familyID.
func (s *multiVersionAttachmentStore) UnifiedAppTrafficTarget(_ context.Context, familyID uuid.UUID) (uuid.UUID, error) {
	id, ok := s.activeByFam[familyID]
	// Return family-not-found when no promotion pointer has been registered for familyID.
	if !ok {
		return uuid.Nil, store.ErrAppFamilyNotFound
	}
	return id, nil
}

// IsUnifiedAppTrafficTarget reports whether appID is currently the active traffic target of its family.
func (s *multiVersionAttachmentStore) IsUnifiedAppTrafficTarget(_ context.Context, appID uuid.UUID) (bool, error) {
	rec, ok := s.apps[appID]
	// Unknown app versions never receive traffic.
	if !ok {
		return false, nil
	}
	return s.activeByFam[rec.runtime.AppFamilyID] == appID, nil
}

// GetApp returns the immutable store.App row for appID.
func (s *multiVersionAttachmentStore) GetApp(_ context.Context, appID uuid.UUID) (*store.App, error) {
	rec, ok := s.apps[appID]
	// Reject lookups for unregistered app versions.
	if !ok {
		return nil, store.ErrAppNotFound
	}
	copied := rec.app
	return &copied, nil
}

// GetAppRuntime returns the runtime scope row for appID.
func (s *multiVersionAttachmentStore) GetAppRuntime(_ context.Context, appID uuid.UUID) (*store.AppRuntime, error) {
	rec, ok := s.apps[appID]
	// Reject runtime lookups for unregistered app versions.
	if !ok {
		return nil, store.ErrAppNotFound
	}
	copied := rec.runtime
	return &copied, nil
}

// GetUnifiedAppBundle returns the sealed Manifest v2 bundle for appID.
func (s *multiVersionAttachmentStore) GetUnifiedAppBundle(_ context.Context, appID uuid.UUID) (*store.UnifiedAppBundle, error) {
	rec, ok := s.apps[appID]
	// Reject bundle reads for unregistered app versions.
	if !ok {
		return nil, store.ErrUnifiedAppBundleNotFound
	}
	copied := rec.bundle
	return &copied, nil
}

// ResolveUnifiedAppBindings satisfies store.UnifiedAppAttachmentStore for test completeness.
func (s *multiVersionAttachmentStore) ResolveUnifiedAppBindings(_ context.Context, _ uuid.UUID, _ map[string]models.UnifiedAppReference) ([]models.UnifiedAppBinding, error) {
	return nil, nil
}

// ReadUnifiedAppBindings returns the applied cross-app bindings pinned to consumer appID.
func (s *multiVersionAttachmentStore) ReadUnifiedAppBindings(_ context.Context, accountID, appID uuid.UUID) ([]models.UnifiedAppBinding, error) {
	rec, ok := s.apps[appID]
	// Enforce account isolation on consumer binding reads.
	if !ok || rec.runtime.AccountID != accountID {
		return nil, store.ErrAppNotFound
	}
	return append([]models.UnifiedAppBinding(nil), s.bindingsByApp[appID]...), nil
}

// registerSealedTestVersion registers one sealed Manifest v2 app version in s and optionally promotes it.
func registerSealedTestVersion(
	t *testing.T,
	s *multiVersionAttachmentStore,
	accountID, familyID, appID uuid.UUID,
	version, sourceHash, bundleJS string,
	manifestRaw json.RawMessage,
	promote bool,
) multiVersionAppRecord {
	t.Helper()
	manifestDigest, err := CanonicalManifestV2Digest(manifestRaw)
	// Require every synthetic version fixture to pass strict Manifest v2 validation.
	if err != nil {
		t.Fatalf("CanonicalManifestV2Digest(%s): %v", version, err)
	}
	bundleDigest := store.UnifiedAppBundleDigest([]byte(bundleJS))
	approvalRaw, approvalDigest, err := SealUnifiedAppApprovalRecord(UnifiedAppApprovalRecord{
		SchemaVersion:    UnifiedAppManifestV2SchemaVersion,
		ManifestDigest:   manifestDigest,
		BundleDigest:     bundleDigest,
		SourceSetDigest:  "sha256:" + strings.Repeat("a", 64),
		LockDigest:       "sha256:" + strings.Repeat("b", 64),
		CompilerRevision: "fused-compiler-v2.0.0",
		OwnerType:        "team",
		OwnerID:          "team-support",
		ApprovalRevision: 1,
		Grants:           []UnifiedAppApprovalGrant{},
	})
	// Abort if sealing the synthetic version approval record fails.
	if err != nil {
		t.Fatalf("SealUnifiedAppApprovalRecord(%s): %v", version, err)
	}
	rec := multiVersionAppRecord{
		app: store.App{
			AppID:        appID,
			AccountID:    accountID,
			AppFamilyID:  familyID,
			Version:      version,
			SourceHash:   sourceHash,
			BundleDigest: bundleDigest,
			Status:       store.AppStatusActive,
		},
		runtime: store.AppRuntime{
			AppID:        appID,
			AccountID:    accountID,
			AppFamilyID:  familyID,
			Kind:         store.AppKindUnifiedApp,
			Status:       store.AppStatusActive,
			Version:      version,
			BundleDigest: bundleDigest,
		},
		bundle: store.UnifiedAppBundle{
			AppID:          appID,
			SourceHash:     sourceHash,
			BundleJS:       bundleJS,
			Manifest:       manifestRaw,
			ApprovalRecord: approvalRaw,
			ApprovalDigest: approvalDigest,
		},
	}
	s.apps[appID] = rec
	// Advance the family's active traffic target only when requested.
	if promote {
		s.activeByFam[familyID] = appID
	}
	return rec
}

// buildSupportTargetBundle builds a Manifest v2 JSON and QuickJS bundle for a multi-export `support` app version.
func buildSupportTargetBundle(
	t *testing.T,
	version string,
	exports map[string]string,
	entries []map[string]any,
	publicDigestTag string,
) (json.RawMessage, string, string) {
	t.Helper()
	publicDigest := "sha256:" + strings.Repeat(publicDigestTag, 64)[:64]
	doc := map[string]any{
		"schemaVersion": 2,
		"app": map[string]any{
			"name":             "support",
			"version":          version,
			"sourceSetDigest":  "sha256:" + strings.Repeat("1", 64),
			"compilerRevision": "fused-compiler-v2.0.0",
		},
		"services":   []any{},
		"operations": []any{},
		"apps":       []any{},
		"entries":    entries,
		"exports":    exports,
		"triggers":   []any{},
		"lifecycle":  []any{},
		"delivery": map[string]any{
			"rest":                 true,
			"publicContractDigest": publicDigest,
		},
	}
	manifestRaw, err := json.Marshal(doc)
	// Fail fast if the synthetic target manifest cannot serialize.
	if err != nil {
		t.Fatalf("marshal support manifest %s: %v", version, err)
	}
	exportsJS, _ := json.Marshal(exports)
	var jsEntries []string
	for _, entry := range entries {
		id, _ := entry["id"].(string)
		jsEntries = append(jsEntries, id+`: {
			input: { parse(v) { return v; } },
			output: { parse(v) { return v; } },
			async execute(args) { return { ticket: String(args.input.ticket || ""), servedBy: `+`"`+version+`"`+`, entry: `+`"`+id+`"`+` }; }
		}`)
	}
	bundleJS := `globalThis.FusedExecutionManifest = ` + string(manifestRaw) + `;
globalThis.FusedUnifiedApp = {
	name: "support",
	version: "` + version + `",
	entries: { ` + strings.Join(jsEntries, ", ") + ` },
	exports: ` + string(exportsJS) + `
};`
	return manifestRaw, bundleJS, publicDigest
}

// buildCallerWithSupportDepManifest constructs a caller Unified App Manifest v2 declaring `useApp("support@2")`.
func buildCallerWithSupportDepManifest(
	t *testing.T,
	supportFamilyID uuid.UUID,
	versionConstraint, lockedContractDigest string,
	calledExports []string,
) (json.RawMessage, string) {
	t.Helper()
	calledAppExports := make([]string, 0, len(calledExports))
	for _, exp := range calledExports {
		calledAppExports = append(calledAppExports, "support_dep."+exp)
	}
	doc := map[string]any{
		"schemaVersion": 2,
		"app": map[string]any{
			"name":             "incident-bot",
			"version":          "1.0.0",
			"sourceSetDigest":  "sha256:" + strings.Repeat("2", 64),
			"compilerRevision": "fused-compiler-v2.0.0",
		},
		"services":   []any{},
		"operations": []any{},
		"apps": []any{
			map[string]any{
				"localId":           "support_dep",
				"name":              "support",
				"targetFamilyId":    supportFamilyID.String(),
				"versionConstraint": versionConstraint,
				"contractDigest":    lockedContractDigest,
				"calledExports":     calledExports,
			},
		},
		"entries": []any{
			map[string]any{
				"id":                     "entry_dispatch",
				"kind":                   "function",
				"handlerId":              "entry_dispatch",
				"inputSchema":            map[string]any{"type": "object"},
				"outputSchema":           map[string]any{"type": "object"},
				"idempotency":            "on",
				"directOperationIds":     []string{},
				"transitiveOperationIds": []string{},
				"calledAppExports":       calledAppExports,
				"approvedEntryCalls":     []string{},
				"sourceSpan":             map[string]any{"file": "fused/apps/incident-bot.ts", "line": 1, "column": 1},
			},
		},
		"exports":   map[string]string{"dispatch": "entry_dispatch"},
		"triggers":  []any{},
		"lifecycle": []any{},
		"delivery": map[string]any{
			"rest":                 true,
			"publicContractDigest": "sha256:" + strings.Repeat("c", 64),
		},
	}
	manifestRaw, err := json.Marshal(doc)
	// Abort if the caller manifest fixture fails JSON encoding.
	if err != nil {
		t.Fatalf("marshal caller manifest: %v", err)
	}
	bundleJS := makeTestBundleV2(manifestRaw, "incident-bot", "1.0.0", "dispatch", "entry_dispatch", `return args.input;`)
	return manifestRaw, bundleJS
}

// supportFunctionEntry builds one Manifest v2 function entry descriptor for support test fixtures.
func supportFunctionEntry(id string, inputSchema, outputSchema map[string]any) map[string]any {
	return map[string]any{
		"id":                     id,
		"kind":                   "function",
		"handlerId":              id,
		"inputSchema":            inputSchema,
		"outputSchema":           outputSchema,
		"idempotency":            "on",
		"directOperationIds":     []string{},
		"transitiveOperationIds": []string{},
		"calledAppExports":       []string{},
		"approvedEntryCalls":     []string{},
		"sourceSpan":             map[string]any{"file": "fused/apps/support.ts", "line": 1, "column": 1},
	}
}

// TestUnifiedAppAttachmentFollowsCompatibleMajorPromotion proves a caller compiled against
// `useApp("support@2")` (`2.0.0`) seamlessly routes to `support` `2.1.0` after promotion without
// re-applying the caller, enforces `calledExports`, and isolates child context from caller policies/buckets.
func TestUnifiedAppAttachmentFollowsCompatibleMajorPromotion(t *testing.T) {
	requireCapabilityWorkerForDarwin(t)
	capturedRuntime := &contextCapturingPhysicalRuntime{}
	server, _ := newRESTPhysicalServer(&capturedRuntime.restRuntimeTestDouble)
	server.restRuntime = capturedRuntime
	base := server.store.(*grpcRuntimeStore)

	supportFamilyID := uuid.New()
	callerFamilyID := uuid.New()
	v200ID := uuid.New()
	v210ID := uuid.New()
	callerAppID := uuid.New()

	mvStore := &multiVersionAttachmentStore{
		capabilityRouteStore: &capabilityRouteStore{Store: base},
		apps:                 make(map[uuid.UUID]multiVersionAppRecord),
		activeByFam:          make(map[uuid.UUID]uuid.UUID),
		bindingsByApp:        make(map[uuid.UUID][]models.UnifiedAppBinding),
	}
	server.store = mvStore

	baseInSchema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"ticket": map[string]any{"type": "string"}},
		"required":   []string{"ticket"},
	}
	baseOutSchema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"ticket": map[string]any{"type": "string"}, "servedBy": map[string]any{"type": "string"}},
		"required":   []string{"ticket", "servedBy"},
	}

	// Register and promote support 2.0.0 with two exports: tickets.escalate (approved) and tickets.secretAdmin (unapproved).
	m200, js200, digest200 := buildSupportTargetBundle(
		t,
		"2.0.0",
		map[string]string{"tickets.escalate": "fn_escalate", "tickets.secretAdmin": "fn_admin"},
		[]map[string]any{
			supportFunctionEntry("fn_escalate", baseInSchema, baseOutSchema),
			supportFunctionEntry("fn_admin", baseInSchema, baseOutSchema),
		},
		"2",
	)
	rec200 := registerSealedTestVersion(t, mvStore, base.accountID, supportFamilyID, v200ID, "2.0.0", "sha256:support-200", js200, m200, true)

	// Register caller 1.0.0 compiled against support@2 (2.0.0) calling ONLY `tickets.escalate`.
	callerManifest, callerJS := buildCallerWithSupportDepManifest(t, supportFamilyID, "@2", digest200, []string{"tickets.escalate"})
	registerSealedTestVersion(t, mvStore, base.accountID, callerFamilyID, callerAppID, "1.0.0", "sha256:caller-100", callerJS, callerManifest, true)
	mvStore.bindingsByApp[callerAppID] = []models.UnifiedAppBinding{{
		Alias:        "support_dep",
		Name:         "support",
		Version:      "2.0.0",
		AppID:        v200ID,
		AppFamilyID:  supportFamilyID,
		SourceHash:   rec200.bundle.SourceHash,
		BundleDigest: rec200.runtime.BundleDigest,
	}}

	callerIdentity := auth.RuntimeIdentity{
		AccountID:   base.accountID,
		AppFamilyID: callerFamilyID,
		AppID:       callerAppID,
		TokenID:     uuid.New(),
		PrincipalID: uuid.New(),
		AppVersion:  "1.0.0",
		Kind:        store.AppKindUnifiedApp,
		Status:      store.AppStatusActive,
		TokenPolicy: store.AppTokenPolicy{AllowAll: true},
	}

	// 1. Initial call via "<localId>:<exportPath>" routes to support 2.0.0.
	res200, err := server.ExecuteAttachedUnifiedApp(context.Background(), callerIdentity, "support_dep:tickets.escalate", json.RawMessage(`{"ticket":"INC-100"}`))
	if err != nil {
		t.Fatalf("ExecuteAttachedUnifiedApp against 2.0.0 failed: %v", err)
	}
	var env200 capabilityExecutionEnvelope
	if err := json.Unmarshal(res200, &env200); err != nil {
		t.Fatalf("unmarshal 2.0.0 envelope: %v", err)
	}
	if env200.Status != "succeeded" || env200.Version != "2.0.0" || !strings.Contains(string(env200.Output), `"servedBy":"2.0.0"`) {
		t.Fatalf("unexpected 2.0.0 envelope: %+v output=%s", env200, string(env200.Output))
	}
	if mvStore.record.AppID != v200ID || mvStore.record.PrincipalID != callerIdentity.PrincipalID || mvStore.record.AppTokenID != callerIdentity.TokenID {
		t.Fatalf("unexpected 2.0.0 execution record attribution: %+v", mvStore.record)
	}

	// 2. Calling an export NOT listed in dep.CalledExports (`tickets.secretAdmin`) MUST fail closed even though support exports it.
	if _, unapprovedErr := server.ExecuteAttachedUnifiedApp(context.Background(), callerIdentity, "support_dep:tickets.secretAdmin", json.RawMessage(`{"ticket":"INC-999"}`)); unapprovedErr == nil || !strings.Contains(unapprovedErr.Error(), "not approved in caller manifest calledExports") {
		t.Fatalf("expected unapproved export rejection, got err=%v", unapprovedErr)
	}

	// 3. Deploy and promote support 2.1.0 (compatible optional input field + new sibling export `tickets.list`, changing publicContractDigest) WITHOUT touching caller!
	v210InSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"ticket": map[string]any{"type": "string"},
			"note":   map[string]any{"type": "string"},
		},
		"required": []string{"ticket"},
	}
	m210, js210, _ := buildSupportTargetBundle(
		t,
		"2.1.0",
		map[string]string{
			"tickets.escalate":    "fn_escalate",
			"tickets.secretAdmin": "fn_admin",
			"tickets.list":        "fn_list",
		},
		[]map[string]any{
			supportFunctionEntry("fn_escalate", v210InSchema, baseOutSchema),
			supportFunctionEntry("fn_admin", baseInSchema, baseOutSchema),
			supportFunctionEntry("fn_list", baseInSchema, baseOutSchema),
		},
		"5",
	)
	registerSealedTestVersion(t, mvStore, base.accountID, supportFamilyID, v210ID, "2.1.0", "sha256:support-210", js210, m210, true)

	// 4. Caller seamlessly executes against promoted 2.1.0 using both `<localId>:<exportPath>` and `<name>:<exportPath>`!
	for _, selector := range []string{"support_dep:tickets.escalate", "support:tickets.escalate"} {
		res210, callErr := server.ExecuteAttachedUnifiedApp(context.Background(), callerIdentity, selector, json.RawMessage(`{"ticket":"INC-210"}`))
		if callErr != nil {
			t.Fatalf("ExecuteAttachedUnifiedApp(%s) after 2.1.0 promotion failed: %v", selector, callErr)
		}
		var env210 capabilityExecutionEnvelope
		if err := json.Unmarshal(res210, &env210); err != nil {
			t.Fatalf("unmarshal 2.1.0 envelope: %v", err)
		}
		if env210.Status != "succeeded" || env210.Version != "2.1.0" || !strings.Contains(string(env210.Output), `"servedBy":"2.1.0"`) {
			t.Fatalf("selector %s: expected 2.1.0 execution, got env=%+v output=%s", selector, env210, string(env210.Output))
		}
		if mvStore.record.AppID != v210ID || mvStore.record.PrincipalID != callerIdentity.PrincipalID {
			t.Fatalf("selector %s: expected execution against v210ID=%s with caller principal, got %+v", selector, v210ID, mvStore.record)
		}
	}

	// 5. Verify target-family bucket and policy isolation on a native target export: caller's bucket and headers never leak into child.
	v211ID := uuid.New()
	svcID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	verID := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	epID := uuid.MustParse("33333333-3333-4333-8333-333333333333")
	nativeDoc := map[string]any{
		"schemaVersion": 2,
		"app": map[string]any{
			"name":             "support",
			"version":          "2.1.1",
			"sourceSetDigest":  "sha256:" + strings.Repeat("7", 64),
			"compilerRevision": "fused-compiler-v2.0.0",
		},
		"services": []any{
			map[string]any{
				"localId":          "svc_crm",
				"serviceKey":       "crm",
				"serviceId":        svcID.String(),
				"serviceVersionId": verID.String(),
				"contractDigest":   "sha256:" + strings.Repeat("8", 64),
				"defaultHeaders":   map[string]string{"X-Support-Child": "child-211"},
			},
		},
		"operations": []any{
			map[string]any{
				"id":               "op_esc",
				"serviceLocalId":   "svc_crm",
				"service":          "crm",
				"operation":        "createIssue",
				"stableKey":        "rest:POST:/issues",
				"serviceId":        svcID.String(),
				"serviceVersionId": verID.String(),
				"endpointId":       epID.String(),
				"protocol":         "rest",
				"contractDigest":   "sha256:" + strings.Repeat("9", 64),
			},
		},
		"apps": []any{},
		"entries": []any{
			map[string]any{
				"id":                     "entry_native_esc",
				"kind":                   "native",
				"nativeOperationId":      "op_esc",
				"inputSchema":            v210InSchema,
				"outputSchema":           baseOutSchema,
				"idempotency":            "on",
				"directOperationIds":     []string{"op_esc"},
				"transitiveOperationIds": []string{"op_esc"},
				"calledAppExports":       []string{},
				"approvedEntryCalls":     []string{},
				"sourceSpan":             map[string]any{"file": "fused/apps/support.ts", "line": 1, "column": 1},
			},
		},
		"exports":   map[string]string{"tickets.escalate": "entry_native_esc"},
		"triggers":  []any{},
		"lifecycle": []any{},
		"delivery": map[string]any{
			"rest":                 true,
			"publicContractDigest": "sha256:" + strings.Repeat("6", 64),
		},
	}
	m211, _ := json.Marshal(nativeDoc)
	js211 := `globalThis.FusedExecutionManifest = ` + string(m211) + `;
globalThis.FusedUnifiedApp = { name: "support", version: "2.1.1", entries: { entry_native_esc: { kind: "native", nativeOperationId: "op_esc" } }, exports: { "tickets.escalate": "entry_native_esc" } };`
	registerSealedTestVersion(t, mvStore, base.accountID, supportFamilyID, v211ID, "2.1.1", "sha256:support-211", js211, m211, true)

	callerBucket := uuid.New()
	poisonedCtx := sandbox.WithUnifiedAppBucket(context.Background(), callerIdentity.AppID, &callerBucket)
	poisonedCtx = sandbox.ContextWithManifestOperationExecutionPolicy(poisonedCtx, &sandbox.ManifestOperationExecutionPolicy{
		AppID:          callerIdentity.AppID,
		BucketRef:      "caller-private-bucket",
		DefaultHeaders: map[string]string{"X-Caller-Private": "must-not-leak"},
	})
	if _, err := server.ExecuteAttachedUnifiedApp(poisonedCtx, callerIdentity, "support_dep:tickets.escalate", json.RawMessage(`{"ticket":"INC-211"}`)); err != nil {
		t.Fatalf("ExecuteAttachedUnifiedApp against native 2.1.1 failed: %v", err)
	}
	if capturedRuntime.lastPolicy == nil || capturedRuntime.lastPolicy.AppID != v211ID || capturedRuntime.lastPolicy.BucketRef != "" || capturedRuntime.lastPolicy.DefaultHeaders["X-Support-Child"] != "child-211" || capturedRuntime.lastPolicy.DefaultHeaders["X-Caller-Private"] != "" {
		t.Fatalf("child native policy leaked caller state or missed child headers: %+v", capturedRuntime.lastPolicy)
	}
}

// contextCapturingPhysicalRuntime records the active ManifestOperationExecutionPolicy seen at physical dispatch.
type contextCapturingPhysicalRuntime struct {
	restRuntimeTestDouble
	lastPolicy *sandbox.ManifestOperationExecutionPolicy
}

// ExecuteResolvedPhysicalJSON captures the context-attached ManifestOperationExecutionPolicy before delegating.
func (r *contextCapturingPhysicalRuntime) ExecuteResolvedPhysicalJSON(
	ctx context.Context,
	identity auth.RuntimeIdentity,
	op sandbox.ResolvedPhysicalOperation,
	req sandbox.PhysicalExecutionRequest,
) (sandbox.PhysicalExecutionResult, error) {
	r.lastPolicy = sandbox.ManifestOperationExecutionPolicyFromContext(ctx)
	return r.restRuntimeTestDouble.ExecuteResolvedPhysicalJSON(ctx, identity, op, req)
}

// TestUnifiedAppAttachmentRejectsIncompatibleMajorAndRemovedExport verifies cross-app `useApp("support@2")`
// fails closed when `support` promotes `3.0.0` (major break), `1.9.0` (downgrade), removes a called export,
// or introduces a breaking input schema requirement on a called export.
func TestUnifiedAppAttachmentRejectsIncompatibleMajorAndRemovedExport(t *testing.T) {
	requireCapabilityWorkerForDarwin(t)
	server, _ := newRESTPhysicalServer(&restRuntimeTestDouble{})
	base := server.store.(*grpcRuntimeStore)

	supportFamilyID := uuid.New()
	callerFamilyID := uuid.New()
	v200ID := uuid.New()
	callerAppID := uuid.New()

	mvStore := &multiVersionAttachmentStore{
		capabilityRouteStore: &capabilityRouteStore{Store: base},
		apps:                 make(map[uuid.UUID]multiVersionAppRecord),
		activeByFam:          make(map[uuid.UUID]uuid.UUID),
		bindingsByApp:        make(map[uuid.UUID][]models.UnifiedAppBinding),
	}
	server.store = mvStore

	baseInSchema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"ticket": map[string]any{"type": "string"}},
		"required":   []string{"ticket"},
	}
	baseOutSchema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"ticket": map[string]any{"type": "string"}},
		"required":   []string{"ticket"},
	}
	m200, js200, digest200 := buildSupportTargetBundle(
		t,
		"2.0.0",
		map[string]string{"tickets.escalate": "fn_escalate"},
		[]map[string]any{supportFunctionEntry("fn_escalate", baseInSchema, baseOutSchema)},
		"2",
	)
	rec200 := registerSealedTestVersion(t, mvStore, base.accountID, supportFamilyID, v200ID, "2.0.0", "sha256:support-200", js200, m200, true)

	callerManifest, callerJS := buildCallerWithSupportDepManifest(t, supportFamilyID, "@2", digest200, []string{"tickets.escalate"})
	registerSealedTestVersion(t, mvStore, base.accountID, callerFamilyID, callerAppID, "1.0.0", "sha256:caller-100", callerJS, callerManifest, true)
	mvStore.bindingsByApp[callerAppID] = []models.UnifiedAppBinding{{
		Alias:        "support_dep",
		Name:         "support",
		Version:      "2.0.0",
		AppID:        v200ID,
		AppFamilyID:  supportFamilyID,
		SourceHash:   rec200.bundle.SourceHash,
		BundleDigest: rec200.runtime.BundleDigest,
	}}

	callerIdentity := auth.RuntimeIdentity{
		AccountID:   base.accountID,
		AppFamilyID: callerFamilyID,
		AppID:       callerAppID,
		TokenID:     uuid.New(),
		PrincipalID: uuid.New(),
		AppVersion:  "1.0.0",
		Kind:        store.AppKindUnifiedApp,
		Status:      store.AppStatusActive,
		TokenPolicy: store.AppTokenPolicy{AllowAll: true},
	}

	// 1. Promoting support 3.0.0 (incompatible major bump) must fail closed.
	v300ID := uuid.New()
	m300, js300, _ := buildSupportTargetBundle(
		t,
		"3.0.0",
		map[string]string{"tickets.escalate": "fn_escalate"},
		[]map[string]any{supportFunctionEntry("fn_escalate", baseInSchema, baseOutSchema)},
		"3",
	)
	registerSealedTestVersion(t, mvStore, base.accountID, supportFamilyID, v300ID, "3.0.0", "sha256:support-300", js300, m300, true)
	if _, err := server.ExecuteAttachedUnifiedApp(context.Background(), callerIdentity, "support_dep:tickets.escalate", json.RawMessage(`{"ticket":"INC-300"}`)); err == nil || !strings.Contains(err.Error(), `incompatible with constraint "@2"`) {
		t.Fatalf("expected major version mismatch error for 3.0.0, got %v", err)
	}

	// 2. Promoting support 1.9.0 (prior major line) must likewise fail closed.
	v190ID := uuid.New()
	m190, js190, _ := buildSupportTargetBundle(
		t,
		"1.9.0",
		map[string]string{"tickets.escalate": "fn_escalate"},
		[]map[string]any{supportFunctionEntry("fn_escalate", baseInSchema, baseOutSchema)},
		"1",
	)
	registerSealedTestVersion(t, mvStore, base.accountID, supportFamilyID, v190ID, "1.9.0", "sha256:support-190", js190, m190, true)
	if _, err := server.ExecuteAttachedUnifiedApp(context.Background(), callerIdentity, "support_dep:tickets.escalate", json.RawMessage(`{"ticket":"INC-190"}`)); err == nil || !strings.Contains(err.Error(), `incompatible with constraint "@2"`) {
		t.Fatalf("expected major version mismatch error for 1.9.0, got %v", err)
	}

	// 3. Promoting support 2.2.0 that removes `tickets.escalate` must fail closed.
	v220ID := uuid.New()
	m220, js220, _ := buildSupportTargetBundle(
		t,
		"2.2.0",
		map[string]string{"tickets.archive": "fn_archive"},
		[]map[string]any{supportFunctionEntry("fn_archive", baseInSchema, baseOutSchema)},
		"4",
	)
	registerSealedTestVersion(t, mvStore, base.accountID, supportFamilyID, v220ID, "2.2.0", "sha256:support-220", js220, m220, true)
	if _, err := server.ExecuteAttachedUnifiedApp(context.Background(), callerIdentity, "support_dep:tickets.escalate", json.RawMessage(`{"ticket":"INC-220"}`)); err == nil || !strings.Contains(err.Error(), `removed required export "tickets.escalate"`) {
		t.Fatalf("expected removed-export error for 2.2.0, got %v", err)
	}

	// 4. Promoting support 2.3.0 with a breaking new required input field on `tickets.escalate` must fail closed.
	v230ID := uuid.New()
	breakingInSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"ticket":   map[string]any{"type": "string"},
			"severity": map[string]any{"type": "number"},
		},
		"required": []string{"ticket", "severity"},
	}
	m230, js230, _ := buildSupportTargetBundle(
		t,
		"2.3.0",
		map[string]string{"tickets.escalate": "fn_escalate"},
		[]map[string]any{supportFunctionEntry("fn_escalate", breakingInSchema, baseOutSchema)},
		"9",
	)
	registerSealedTestVersion(t, mvStore, base.accountID, supportFamilyID, v230ID, "2.3.0", "sha256:support-230", js230, m230, true)
	// Confirm adding a new required input property is rejected fail-closed.
	if _, err := server.ExecuteAttachedUnifiedApp(context.Background(), callerIdentity, "support_dep:tickets.escalate", json.RawMessage(`{"ticket":"INC-230"}`)); err == nil || !strings.Contains(err.Error(), `incompatible schema change on export "tickets.escalate"`) {
		t.Fatalf("expected breaking-schema error for 2.3.0, got %v", err)
	}

	// 5. Union `"type"` compatibility: widening input `"string"` -> `["string", "null"]` is backward-compatible,
	// whereas widening output `"string"` -> `["string", "null"]` or malformed `"type": 123` fails closed!
	v240ID := uuid.New()
	widenedInputSchema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"ticket": map[string]any{"type": []string{"string", "null"}}},
		"required":   []string{"ticket"},
	}
	m240, js240, _ := buildSupportTargetBundle(
		t,
		"2.4.0",
		map[string]string{"tickets.escalate": "fn_escalate"},
		[]map[string]any{supportFunctionEntry("fn_escalate", widenedInputSchema, baseOutSchema)},
		"a",
	)
	registerSealedTestVersion(t, mvStore, base.accountID, supportFamilyID, v240ID, "2.4.0", "sha256:support-240", js240, m240, true)
	// Input type widening (`string` -> `["string", "null"]`) keeps existing string callers working.
	if _, err := server.ExecuteAttachedUnifiedApp(context.Background(), callerIdentity, "support_dep:tickets.escalate", json.RawMessage(`{"ticket":"INC-240"}`)); err != nil {
		t.Fatalf("expected widened union input type in 2.4.0 to succeed, got %v", err)
	}

	v250ID := uuid.New()
	widenedOutputSchema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"ticket": map[string]any{"type": []string{"string", "null"}}},
		"required":   []string{"ticket"},
	}
	m250, js250, _ := buildSupportTargetBundle(
		t,
		"2.5.0",
		map[string]string{"tickets.escalate": "fn_escalate"},
		[]map[string]any{supportFunctionEntry("fn_escalate", baseInSchema, widenedOutputSchema)},
		"b",
	)
	registerSealedTestVersion(t, mvStore, base.accountID, supportFamilyID, v250ID, "2.5.0", "sha256:support-250", js250, m250, true)
	// Output type widening (`string` -> `["string", "null"]`) breaks callers expecting non-null strings and must fail closed.
	if _, err := server.ExecuteAttachedUnifiedApp(context.Background(), callerIdentity, "support_dep:tickets.escalate", json.RawMessage(`{"ticket":"INC-250"}`)); err == nil || !strings.Contains(err.Error(), `incompatible schema change on export "tickets.escalate"`) {
		t.Fatalf("expected widened union output type in 2.5.0 to fail closed, got %v", err)
	}

	// 6. Missing baseline bundle when publicContractDigest changed must fail closed instead of skipping schema comparison!
	delete(mvStore.apps, v200ID)
	registerSealedTestVersion(t, mvStore, base.accountID, supportFamilyID, v240ID, "2.4.0", "sha256:support-240", js240, m240, true)
	if _, err := server.ExecuteAttachedUnifiedApp(context.Background(), callerIdentity, "support_dep:tickets.escalate", json.RawMessage(`{"ticket":"INC-240"}`)); err == nil || !strings.Contains(err.Error(), "baseline bundle is unavailable") {
		t.Fatalf("expected missing baseline bundle error when publicContractDigest changed, got %v", err)
	}
}

// TestUnifiedAppAttachmentWildcardChecksBaselineSchema verifies that legacy single-export wildcard
// `"*"` dependencies still enforce baseline input/output schema compatibility and sole-export
// unambiguity whenever a promoted target version changes publicContractDigest.
func TestUnifiedAppAttachmentWildcardChecksBaselineSchema(t *testing.T) {
	requireCapabilityWorkerForDarwin(t)
	server, _ := newRESTPhysicalServer(&restRuntimeTestDouble{})
	base := server.store.(*grpcRuntimeStore)

	supportFamilyID := uuid.New()
	callerFamilyID := uuid.New()
	v200ID := uuid.New()
	callerAppID := uuid.New()

	mvStore := &multiVersionAttachmentStore{
		capabilityRouteStore: &capabilityRouteStore{Store: base},
		apps:                 make(map[uuid.UUID]multiVersionAppRecord),
		activeByFam:          make(map[uuid.UUID]uuid.UUID),
		bindingsByApp:        make(map[uuid.UUID][]models.UnifiedAppBinding),
	}
	server.store = mvStore

	baseInSchema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"ticket": map[string]any{"type": "string"}},
		"required":   []string{"ticket"},
	}
	baseOutSchema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"ticket": map[string]any{"type": "string"}, "servedBy": map[string]any{"type": "string"}},
		"required":   []string{"ticket", "servedBy"},
	}
	m200, js200, digest200 := buildSupportTargetBundle(
		t,
		"2.0.0",
		map[string]string{"tickets.escalate": "fn_escalate"},
		[]map[string]any{supportFunctionEntry("fn_escalate", baseInSchema, baseOutSchema)},
		"2",
	)
	rec200 := registerSealedTestVersion(t, mvStore, base.accountID, supportFamilyID, v200ID, "2.0.0", "sha256:support-wc-200", js200, m200, true)

	// Register caller compiled with wildcard calledExports: ["*"] (from legacy fused.callApp(alias, input)).
	callerManifest, callerJS := buildCallerWithSupportDepManifest(t, supportFamilyID, "@2", digest200, []string{"*"})
	registerSealedTestVersion(t, mvStore, base.accountID, callerFamilyID, callerAppID, "1.0.0", "sha256:caller-wc-100", callerJS, callerManifest, true)
	mvStore.bindingsByApp[callerAppID] = []models.UnifiedAppBinding{{
		Alias:        "support_dep",
		Name:         "support",
		Version:      "2.0.0",
		AppID:        v200ID,
		AppFamilyID:  supportFamilyID,
		SourceHash:   rec200.bundle.SourceHash,
		BundleDigest: rec200.runtime.BundleDigest,
	}}

	callerIdentity := auth.RuntimeIdentity{
		AccountID:   base.accountID,
		AppFamilyID: callerFamilyID,
		AppID:       callerAppID,
		TokenID:     uuid.New(),
		PrincipalID: uuid.New(),
		AppVersion:  "1.0.0",
		Kind:        store.AppKindUnifiedApp,
		Status:      store.AppStatusActive,
		TokenPolicy: store.AppTokenPolicy{AllowAll: true},
	}

	// 1. Compatible 2.1.0 promotion (optional input field, single export, new digest) must succeed via wildcard "*".
	v210ID := uuid.New()
	compatInSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"ticket": map[string]any{"type": "string"},
			"note":   map[string]any{"type": "string"},
		},
		"required": []string{"ticket"},
	}
	m210, js210, _ := buildSupportTargetBundle(
		t,
		"2.1.0",
		map[string]string{"tickets.escalate": "fn_escalate"},
		[]map[string]any{supportFunctionEntry("fn_escalate", compatInSchema, baseOutSchema)},
		"5",
	)
	registerSealedTestVersion(t, mvStore, base.accountID, supportFamilyID, v210ID, "2.1.0", "sha256:support-wc-210", js210, m210, true)
	res210, err := server.ExecuteAttachedUnifiedApp(context.Background(), callerIdentity, "support_dep", json.RawMessage(`{"ticket":"INC-210"}`))
	// Compatible sole-export promotion must continue routing bare wildcard alias calls to 2.1.0.
	if err != nil {
		t.Fatalf("expected compatible wildcard 2.1.0 promotion to succeed, got %v", err)
	}
	var env210 capabilityExecutionEnvelope
	// Decode the returned envelope to verify execution routed to the promoted 2.1.0 target.
	if err := json.Unmarshal(res210, &env210); err != nil || env210.Status != "succeeded" || env210.Version != "2.1.0" {
		t.Fatalf("unexpected wildcard 2.1.0 envelope: err=%v env=%+v", err, env210)
	}

	// 2. Breaking 2.2.0 input schema (new required input property on sole export) must fail closed even on wildcard "*".
	v220ID := uuid.New()
	breakingInSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"ticket":   map[string]any{"type": "string"},
			"severity": map[string]any{"type": "number"},
		},
		"required": []string{"ticket", "severity"},
	}
	m220, js220, _ := buildSupportTargetBundle(
		t,
		"2.2.0",
		map[string]string{"tickets.escalate": "fn_escalate"},
		[]map[string]any{supportFunctionEntry("fn_escalate", breakingInSchema, baseOutSchema)},
		"6",
	)
	registerSealedTestVersion(t, mvStore, base.accountID, supportFamilyID, v220ID, "2.2.0", "sha256:support-wc-220", js220, m220, true)
	// Confirm breaking sole-export input schema change is rejected fail-closed on wildcard "*".
	if _, err := server.ExecuteAttachedUnifiedApp(context.Background(), callerIdentity, "support_dep", json.RawMessage(`{"ticket":"INC-220"}`)); err == nil || !strings.Contains(err.Error(), `incompatible schema change on export "*"`) {
		t.Fatalf("expected wildcard breaking input schema error for 2.2.0, got %v", err)
	}

	// 3. Breaking 2.3.0 output schema (widening string to ["string", "null"] on sole export) must fail closed.
	v230ID := uuid.New()
	breakingOutSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"ticket":   map[string]any{"type": []string{"string", "null"}},
			"servedBy": map[string]any{"type": "string"},
		},
		"required": []string{"ticket", "servedBy"},
	}
	m230, js230, _ := buildSupportTargetBundle(
		t,
		"2.3.0",
		map[string]string{"tickets.escalate": "fn_escalate"},
		[]map[string]any{supportFunctionEntry("fn_escalate", baseInSchema, breakingOutSchema)},
		"7",
	)
	registerSealedTestVersion(t, mvStore, base.accountID, supportFamilyID, v230ID, "2.3.0", "sha256:support-wc-230", js230, m230, true)
	// Confirm breaking sole-export output schema widening is rejected fail-closed on wildcard "*".
	if _, err := server.ExecuteAttachedUnifiedApp(context.Background(), callerIdentity, "support_dep", json.RawMessage(`{"ticket":"INC-230"}`)); err == nil || !strings.Contains(err.Error(), `incompatible schema change on export "*"`) {
		t.Fatalf("expected wildcard breaking output schema error for 2.3.0, got %v", err)
	}

	// 4. Multi-export baseline with changed publicContractDigest must fail closed rather than picking an arbitrary baseline export.
	m200Multi, js200Multi, _ := buildSupportTargetBundle(
		t,
		"2.0.0",
		map[string]string{"tickets.escalate": "fn_escalate", "tickets.other": "fn_other"},
		[]map[string]any{
			supportFunctionEntry("fn_escalate", baseInSchema, baseOutSchema),
			supportFunctionEntry("fn_other", baseInSchema, baseOutSchema),
		},
		"2",
	)
	registerSealedTestVersion(t, mvStore, base.accountID, supportFamilyID, v200ID, "2.0.0", "sha256:support-wc-200-multi", js200Multi, m200Multi, false)
	mvStore.activeByFam[supportFamilyID] = v210ID
	// Confirm ambiguous baseline exports fail closed when verifying wildcard "*" promotions.
	if _, err := server.ExecuteAttachedUnifiedApp(context.Background(), callerIdentity, "support_dep", json.RawMessage(`{"ticket":"INC-240"}`)); err == nil || !strings.Contains(err.Error(), "baseline version does not expose a single unambiguous export") {
		t.Fatalf("expected ambiguous baseline export error for wildcard, got %v", err)
	}
}
