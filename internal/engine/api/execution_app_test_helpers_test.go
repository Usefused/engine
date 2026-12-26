package api

import (
	"context"
	"encoding/json"
	"fmt"
	goruntime "runtime"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type unifiedAppBundleControlStore struct {
	store.Store
	app      store.App
	family   store.AppFamily
	endpoint fusedobject.Endpoint
}

// GetApp returns only the exact version owned by this control fixture.
func (fixture *unifiedAppBundleControlStore) GetApp(_ context.Context, appID uuid.UUID) (*store.App, error) {
	// A wrong app identity must never inherit fixture authorization.
	if appID != fixture.app.AppID {
		return nil, store.ErrAppNotFound
	}
	return &fixture.app, nil
}

// GetAppFamily returns the immutable delivery kind for this test version.
func (fixture *unifiedAppBundleControlStore) GetAppFamily(_ context.Context, familyID uuid.UUID) (*store.AppFamily, error) {
	// Only the version's own family can establish Unified App delivery.
	if familyID != fixture.family.AppFamilyID {
		return nil, store.ErrAppFamilyNotFound
	}
	return &fixture.family, nil
}

// requireCapabilityWorkerForDarwin skips process-dependent API tests only when macOS forbids nested isolation.
func requireCapabilityWorkerForDarwin(t *testing.T) {
	t.Helper()
	// Linux CI must prove the production namespace path works; macOS local sandboxes may forbid nesting.
	if goruntime.GOOS == "darwin" && !sandbox.IsCapabilityWorkerAvailable(context.Background()) {
		t.Skip("nested capability worker isolation is unavailable on this Darwin host")
	}
}

// newUnifiedAppBundleControlFixture builds one active Unified App version with a single exact selected service operation.
func newUnifiedAppBundleControlFixture(t *testing.T) (*unifiedAppBundleControlStore, chi.Router) {
	t.Helper()
	accountID, familyID, appID := uuid.New(), uuid.New(), uuid.New()
	serviceID, versionID, endpointID := uuid.New(), uuid.New(), uuid.New()
	selections, err := json.Marshal([]models.SDKSelection{{
		ServiceID: serviceID, ServiceVersionID: versionID, SchemaVersion: models.AppSelectionSchemaVersion,
		EndpointIDs: []uuid.UUID{endpointID},
	}})
	// The fixture must use the same versioned scope codec as production app rows.
	if err != nil {
		t.Fatal(err)
	}
	fixture := &unifiedAppBundleControlStore{
		app: store.App{AppID: appID, AppFamilyID: familyID, AccountID: accountID, SourceHash: "sha256:source", Status: store.AppStatusActive,
			ScopeSchemaVersion: models.AppScopeSchemaVersion, Selections: selections},
		family:   store.AppFamily{AppFamilyID: familyID, AccountID: accountID, Kind: store.AppKindUnifiedApp},
		endpoint: fusedobject.Endpoint{ID: endpointID, Name: "customers.create"},
	}
	return fixture, newControlTestRouter(accountID)
}

// testManifestV2Options configures a valid minimal Manifest v2 fixture for unit and integration tests.
type testManifestV2Options struct {
	Name              string
	Version           string
	ExportPath        string
	EntryID           string
	EntryKind         string
	NativeOperationID string
	Input             map[string]any
	Output            map[string]any
	Searchable        []string
	Recovery          *ManifestV2RecoveryPolicy
	Snapshot          bool
	Operations        []ManifestV2OperationPin
}

// makeTestManifestV2 builds a strictly valid Manifest v2 JSON document with optional operations and durability metadata.
func makeTestManifestV2(t *testing.T, opts testManifestV2Options) json.RawMessage {
	t.Helper()
	name := opts.Name
	// Default the fixture name so minimal test manifests remain valid without repeating boilerplate.
	if name == "" {
		name = "test-app"
	}
	version := opts.Version
	// Default to 1.0.0 so tests specify versions only when exercising SemVer or promotion behavior.
	if version == "" {
		version = "1.0.0"
	}
	exportPath := opts.ExportPath
	// Default to a single public export path matching ordinary minimal v2 fixtures.
	if exportPath == "" {
		exportPath = "main.run"
	}
	entryID := opts.EntryID
	// Default the internal entry ID so export resolution tests can distinguish public vs private names.
	if entryID == "" {
		entryID = "entry_execute"
	}
	input := opts.Input
	// Default input schema to an open JSON object when a test omits custom input validation.
	if input == nil {
		input = map[string]any{"type": "object"}
	}
	output := opts.Output
	// Default output schema to an open JSON object when a test omits custom output validation.
	if output == nil {
		output = map[string]any{"type": "object"}
	}
	services := []ManifestV2ServiceBinding{}
	seenSvc := map[string]bool{}
	ops := make([]ManifestV2OperationPin, 0, len(opts.Operations))
	opIDs := make([]string, 0, len(opts.Operations))
	for i, op := range opts.Operations {
		// Assign deterministic defaults so callers only specify fields relevant to their assertion.
		if op.ID == "" {
			op.ID = fmt.Sprintf("op_%d", i)
		}
		if op.ServiceLocalID == "" {
			op.ServiceLocalID = "svc_" + op.Service
		}
		if op.StableKey == "" {
			op.StableKey = fmt.Sprintf("rest:POST:/%s/%s", op.Service, op.Operation)
		}
		if op.Protocol == "" {
			op.Protocol = "rest"
		}
		if op.ContractDigest == "" {
			op.ContractDigest = "sha256:" + strings.Repeat("b", 64)
		}
		// Emit each distinct service binding once even when multiple operations pin the same local service.
		if !seenSvc[op.ServiceLocalID] {
			seenSvc[op.ServiceLocalID] = true
			services = append(services, ManifestV2ServiceBinding{
				LocalID:          op.ServiceLocalID,
				ServiceKey:       op.Service,
				ServiceID:        op.ServiceID,
				ServiceVersionID: op.ServiceVersionID,
				ContractDigest:   "sha256:" + strings.Repeat("c", 64),
			})
		}
		ops = append(ops, op)
		opIDs = append(opIDs, op.ID)
	}
	entryKind := opts.EntryKind
	// Default fixtures to function entries unless a test explicitly requests a native export.
	if entryKind == "" {
		entryKind = "function"
	}
	handlerID := entryID
	// Native entries dispatch purely in Go and carry no JS handler ID.
	if entryKind == "native" {
		handlerID = ""
	}
	manifest := UnifiedAppManifestV2{
		SchemaVersion: UnifiedAppManifestV2SchemaVersion,
		App: ManifestV2AppMetadata{
			Name:             name,
			Version:          version,
			SourceSetDigest:  "sha256:" + strings.Repeat("a", 64),
			CompilerRevision: "fused-compiler-v2.0.0",
		},
		Services: services,
		Operations: ops,
		Apps:     []ManifestV2AppDependency{},
		Entries: []ManifestV2EntryDefinition{{
			ID:                     entryID,
			Kind:                   entryKind,
			HandlerID:              handlerID,
			NativeOperationID:      opts.NativeOperationID,
			InputSchema:            input,
			OutputSchema:           output,
			Searchable:             opts.Searchable,
			Idempotency:            "on",
			Recovery:               opts.Recovery,
			Snapshot:               opts.Snapshot,
			DirectOperationIds:     opIDs,
			TransitiveOperationIds: []string{},
			CalledAppExports:       []string{},
			ApprovedEntryCalls:     []string{},
			SourceSpan:             ManifestV2SourceSpan{File: "app.ts", Line: 1, Column: 1},
		}},
		Exports:   map[string]string{exportPath: entryID},
		Triggers:  []ManifestV2TriggerBinding{},
		Lifecycle: []ManifestV2LifecycleBinding{},
		Delivery: ManifestV2DeliveryConfig{
			Rest:                 true,
			PublicContractDigest: "sha256:" + strings.Repeat("d", 64),
		},
	}
	raw, err := json.Marshal(manifest)
	// Abort immediately when a fixture manifest cannot be serialized as valid JSON.
	if err != nil {
		t.Fatalf("marshal test manifest v2: %v", err)
	}
	// Verify every generated fixture passes strict production Manifest v2 validation.
	if _, err := ParseUnifiedAppManifestV2(raw); err != nil {
		t.Fatalf("generated test manifest v2 invalid: %v", err)
	}
	return raw
}

// makeTestBundleV2 wraps an entry execute body into a valid v2 QuickJS bundle carrying FusedExecutionManifest.
func makeTestBundleV2(manifest json.RawMessage, name, version, exportPath, entryID, executeBody string) string {
	return fmt.Sprintf(
		`globalThis.FusedExecutionManifest=%s;globalThis.FusedUnifiedApp={name:%q,version:%q,entries:{%q:{input:{parse(v){return v}},output:{parse(v){return v}},async execute(args){%s}}},exports:{%q:%q}};`,
		string(manifest), name, version, entryID, executeBody, exportPath, entryID,
	)
}

// compileV2TestSource compiles a v2 app(...) source snippet using the repository's built execution compiler.
func compileV2TestSource(t *testing.T, ctx context.Context, source string, pins []executionCompilerSelection, bridgeGroups ...[]models.BridgeBinding) (*executionPlanArtifact, error) {
	t.Helper()
	// Package tests execute from internal/engine/api rather than the repo root.
	t.Setenv("FUSED_EXECUTION_COMPILER", "../../../runtime/execution/dist/src/cli.js")
	return runExecutionCompiler(ctx, source, pins, bridgeGroups...)
}

// compileV2TestProject runs the real 3-pass v2 compiler (discover -> analyze -> bundle) on a
// single-file app(...) project so Manifest v2 carries exact per-entry operation edges.
func compileV2TestProject(t *testing.T, ctx context.Context, source string, services []resolvedServiceContract) (*executionPlanArtifact, error) {
	t.Helper()
	// Package tests execute from internal/engine/api rather than the repo root.
	t.Setenv("FUSED_EXECUTION_COMPILER", "../../../runtime/execution/dist/src/cli.js")
	files := map[string]string{"app.ts": source}
	// Run discovery first so module imports and declared services are validated before analysis.
	if _, err := runDiscoverPass(ctx, files, "app.ts", nil); err != nil {
		return nil, err
	}
	analysis, _, err := runAnalyzePass(ctx, files, "app.ts", nil, services, nil)
	// Abort bundling when static analysis fails to bind pins or validate the Manifest v2 graph.
	if err != nil {
		return nil, err
	}
	bundle, err := runBundlePass(ctx, files, "app.ts", analysis, nil)
	// Surface bundle errors directly instead of returning a partial execution artifact.
	if err != nil {
		return nil, err
	}
	return &executionPlanArtifact{
		Digest:   bundle.BundleDigest,
		BundleJS: bundle.Code,
		Manifest: analysis.Manifest,
	}, nil
}

// seedTestBridgeBinding inserts an applied config plan and matching app capability row for a single
// Bridge alias, registering cleanup scoped to the fixture team and installing the idempotency store.
func seedTestBridgeBinding(t *testing.T, f mcpOperationPostgresFixture, alias, kind string) models.BridgeBinding {
	t.Helper()
	binding := models.BridgeBinding{
		Alias: alias, Kind: kind,
		BridgeReference: models.BridgeReference{
			PairingID: "test", ProfileID: "home", ConnectionID: "speaker",
			OperationID: "read", ManifestHash: "manifest",
		},
		ContractHash: "contract",
	}
	payload, err := json.Marshal(map[string]any{"bridges": []models.BridgeBinding{binding}})
	require.NoError(t, err)
	_, err = f.pool.Exec(f.ctx, `INSERT INTO fused_config_plans(config_key,source_hash,config_type,status,owner_team_id,resolved_payload,required_permissions) SELECT config_key,source_hash,'unified_app','applied',$2,$3,'[]' FROM fused_apps WHERE app_id=$1`, f.appID, f.teamID, payload)
	require.NoError(t, err)
	// Cleanup removes only this fixture's authored selection plan so shared test DBs stay clean.
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM fused_config_plans WHERE owner_team_id=$1`, f.teamID)
	})
	_, err = f.pool.Exec(f.ctx, `INSERT INTO fused_app_capabilities(app_id,capability_key) VALUES($1,$2)`, f.appID, "bridge:"+alias)
	require.NoError(t, err)
	sandbox.SetIdempotencyStore(f.repository)
	// Clear the global test idempotency store on exit to prevent cross-test state leakage.
	t.Cleanup(func() { sandbox.SetIdempotencyStore(nil) })
	return binding
}
