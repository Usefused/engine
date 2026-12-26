package api

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/applifecycle"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
)

// TestResolveUnifiedAppEntryIsolatesPerEntryOperations verifies Manifest v2 exports
// resolve strictly through manifest.Exports and never leak sibling entry operations.
func TestResolveUnifiedAppEntryIsolatesPerEntryOperations(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "app-v2", "positive_support_multi_entry.json"))
	if err != nil {
		t.Fatalf("read positive_support_multi_entry.json: %v", err)
	}

	// Native export tickets.list must receive ONLY op_list_tickets.
	listEntry, err := resolveUnifiedAppEntry(raw, "tickets.list")
	if err != nil {
		t.Fatalf("resolve tickets.list: %v", err)
	}
	listKey := executionOperationKey("fixture/tickets", "listTickets")
	updateKey := executionOperationKey("fixture/tickets", "updateTicket")
	if listEntry.EntryID != "entry_list" || listEntry.EntryKind != "native" || listEntry.NativeOperationID != "op_list_tickets" {
		t.Fatalf("unexpected tickets.list entry metadata: %+v", listEntry)
	}
	if _, ok := listEntry.AllowedOperationPins[listKey]; !ok || len(listEntry.AllowedOperationPins) != 1 {
		t.Fatalf("tickets.list pins leaked sibling operations: %+v", listEntry.AllowedOperationPins)
	}
	if listEntry.AllowedOperationPins[listKey].StableKey != "fixture/tickets:listTickets" {
		t.Fatalf("missing stableKey on tickets.list pin: %+v", listEntry.AllowedOperationPins[listKey])
	}

	// Function export tickets.triage includes direct + transitive pins.
	triageEntry, err := resolveUnifiedAppEntry(raw, "tickets.triage")
	if err != nil {
		t.Fatalf("resolve tickets.triage: %v", err)
	}
	if _, hasList := triageEntry.AllowedOperationPins[listKey]; !hasList {
		t.Fatalf("tickets.triage missing direct op_list_tickets: %+v", triageEntry.AllowedOperationPins)
	}
	if _, hasUpdate := triageEntry.AllowedOperationPins[updateKey]; !hasUpdate {
		t.Fatalf("tickets.triage missing transitive op_update_ticket: %+v", triageEntry.AllowedOperationPins)
	}

	// Private entry IDs, raw operation names, and blank paths must fail closed.
	for _, hidden := range []string{"", "   ", "entry_helper", "entry_triage", "listTickets", "updateTicket", "execute"} {
		if _, err := resolveUnifiedAppEntry(raw, hidden); !errors.Is(err, ErrUnifiedAppExportNotFound) {
			t.Fatalf("resolve(%q) err = %v, want ErrUnifiedAppExportNotFound", hidden, err)
		}
	}

	// Export surface helper returns sorted public export paths only.
	exports, err := unifiedAppPublicExports(raw)
	if err != nil {
		t.Fatalf("unifiedAppPublicExports: %v", err)
	}
	if !reflect.DeepEqual(exports, []string{"tickets.list", "tickets.triage"}) {
		t.Fatalf("exports = %v, want [tickets.list tickets.triage]", exports)
	}
}

// TestEntryBindingsForIDRejectsUnknownEntry verifies missing entries never inherit sibling pins.
func TestEntryBindingsForIDRejectsUnknownEntry(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "app-v2", "positive_minimal.json"))
	if err != nil {
		t.Fatalf("read positive_minimal.json: %v", err)
	}
	manifest, err := ParseUnifiedAppManifestV2(raw)
	if err != nil {
		t.Fatalf("ParseUnifiedAppManifestV2: %v", err)
	}
	if _, err := entryBindingsForID(manifest, "nonexistent"); !errors.Is(err, ErrUnifiedAppExportNotFound) {
		t.Fatalf("entryBindingsForID err = %v, want ErrUnifiedAppExportNotFound", err)
	}
	if _, err := entryBindingsForID(nil, "entry_get_order"); !errors.Is(err, ErrUnifiedAppExportNotFound) {
		t.Fatalf("entryBindingsForID(nil) err = %v, want ErrUnifiedAppExportNotFound", err)
	}
}

// tokenSurfaceTestStore implements unifiedAppTokenSurfaceStore without needing Postgres.
type tokenSurfaceTestStore struct {
	store.Store
	family    store.AppFamily
	familyErr error
	appID     uuid.UUID
	bundle    store.UnifiedAppBundle
}

// GetAppFamily returns the fixture family kind or injected error for token validation tests.
func (s *tokenSurfaceTestStore) GetAppFamily(context.Context, uuid.UUID) (*store.AppFamily, error) {
	if s.familyErr != nil {
		return nil, s.familyErr
	}
	return &s.family, nil
}

// UnifiedAppTrafficTarget returns the fixture's active version ID.
func (s *tokenSurfaceTestStore) UnifiedAppTrafficTarget(context.Context, uuid.UUID) (uuid.UUID, error) {
	return s.appID, nil
}

// GetUnifiedAppBundle returns the fixture manifest bundle.
func (s *tokenSurfaceTestStore) GetUnifiedAppBundle(context.Context, uuid.UUID) (*store.UnifiedAppBundle, error) {
	return &s.bundle, nil
}

// TestValidateUnifiedAppTokenAllowRestrictsToPublicExports verifies Unified App tokens
// accept only public exports while SDK/MCP tokens remain unaffected.
func TestValidateUnifiedAppTokenAllowRestrictsToPublicExports(t *testing.T) {
	v2Raw, err := os.ReadFile(filepath.Join("testdata", "app-v2", "positive_support_multi_entry.json"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	familyID, appID := uuid.New(), uuid.New()
	unifiedStore := &tokenSurfaceTestStore{
		family: store.AppFamily{AppFamilyID: familyID, Kind: store.AppKindUnifiedApp},
		appID:  appID,
		bundle: store.UnifiedAppBundle{AppID: appID, Manifest: v2Raw},
	}
	// Public exports and wildcard are allowed.
	if err := validateUnifiedAppTokenAllow(context.Background(), unifiedStore, familyID, []string{"tickets.list"}); err != nil {
		t.Fatalf("public export rejected: %v", err)
	}
	if err := validateUnifiedAppTokenAllow(context.Background(), unifiedStore, familyID, []string{store.AppTokenAllowAllWildcard}); err != nil {
		t.Fatalf("wildcard rejected: %v", err)
	}
	// Private entry IDs and raw provider operation names must be rejected.
	for _, disallowed := range [][]string{{"entry_helper"}, {"updateTicket"}, {"tickets.list", "entry_helper"}} {
		if err := validateUnifiedAppTokenAllow(context.Background(), unifiedStore, familyID, disallowed); !errors.Is(err, applifecycle.ErrTokenPolicyInvalid) {
			t.Fatalf("allow=%v err=%v, want ErrTokenPolicyInvalid", disallowed, err)
		}
	}
	// SDK families are untouched by Unified App export checks.
	sdkStore := &tokenSurfaceTestStore{
		family: store.AppFamily{AppFamilyID: familyID, Kind: store.AppKindSDK},
		appID:  appID,
		bundle: store.UnifiedAppBundle{AppID: appID, Manifest: v2Raw},
	}
	if err := validateUnifiedAppTokenAllow(context.Background(), sdkStore, familyID, []string{"updateTicket"}); err != nil {
		t.Fatalf("SDK token policy unexpectedly restricted: %v", err)
	}
	// Missing family falls through to applifecycle's not-found error; real DB errors must fail closed.
	missingStore := &tokenSurfaceTestStore{familyErr: store.ErrAppFamilyNotFound}
	if err := validateUnifiedAppTokenAllow(context.Background(), missingStore, familyID, []string{"tickets.list"}); err != nil {
		t.Fatalf("missing family returned unexpected error: %v", err)
	}
	dbErr := errors.New("postgres unavailable")
	failingStore := &tokenSurfaceTestStore{familyErr: dbErr}
	if err := validateUnifiedAppTokenAllow(context.Background(), failingStore, familyID, []string{"tickets.list"}); !errors.Is(err, dbErr) {
		t.Fatalf("DB error = %v, want %v", err, dbErr)
	}
}

// TestUnifiedAppSyntheticTriggersDoNotUseAllowAll verifies schedule and webhook run specs
// never mint AllowAll: true identities.
func TestUnifiedAppSyntheticTriggersDoNotUseAllowAll(t *testing.T) {
	_, fixture, familyID := newCapabilityRouteFixture(&restRuntimeTestDouble{}, nil)
	base := fixture.Store.(*grpcRuntimeStore)
	fixture.familyID = familyID
	server := fixture.server
	server.store = &syntheticTriggerStore{capabilityRouteStore: fixture, runtime: store.AppRuntime{
		AppID: fixture.bundle.AppID, AccountID: base.accountID, AppFamilyID: familyID,
		Kind: store.AppKindUnifiedApp, Status: store.AppStatusActive, Version: "1.0.0",
	}}
	// Schedule spec must scope strictly to "execute" with AllowAll: false.
	schedSpec, err := server.scheduledRunSpec(context.Background(), store.UnifiedAppSchedule{
		ID: uuid.New(), AccountID: base.accountID, FamilyID: familyID, Input: json.RawMessage(`{"value":"s"}`),
	})
	if err != nil {
		t.Fatalf("scheduledRunSpec: %v", err)
	}
	if schedSpec.identity.TokenPolicy.AllowAll || !reflect.DeepEqual(schedSpec.identity.TokenPolicy.AllowedOperations, []string{"execute"}) {
		t.Fatalf("schedule token policy = %+v, want AllowAll=false [execute]", schedSpec.identity.TokenPolicy)
	}
	// Webhook spec must scope strictly to the resolved v2 entry ID with AllowAll: false.
	msg := nats.NewMsg("webhooks.test")
	msg.Header.Set("X-Webhook-Msg-ID", "evt_1")
	msg.Data = []byte(`{"value":"w"}`)
	hookSpec, err := server.unifiedWebhookRunSpec(context.Background(), store.UnifiedAppWebhookTarget{
		AccountID: base.accountID, FamilyID: familyID, AppID: fixture.bundle.AppID, Version: "1.0.0",
	}, msg)
	if err != nil {
		t.Fatalf("unifiedWebhookRunSpec: %v", err)
	}
	if hookSpec.identity.TokenPolicy.AllowAll || !reflect.DeepEqual(hookSpec.identity.TokenPolicy.AllowedOperations, []string{"execute"}) {
		t.Fatalf("webhook token policy = %+v, want AllowAll=false [execute]", hookSpec.identity.TokenPolicy)
	}
	// Non-exported webhook trigger entries must leave PublicOperation empty and scope TokenPolicy to entry.ID.
	privateManifest := makeTestManifestV2(t, testManifestV2Options{
		ExportPath: "public.run",
		EntryID:    "entry_public",
	})
	var parsedPriv UnifiedAppManifestV2
	if err := json.Unmarshal(privateManifest, &parsedPriv); err != nil {
		t.Fatal(err)
	}
	parsedPriv.Services = []ManifestV2ServiceBinding{{
		LocalID: "svc", ServiceKey: "svc",
		ServiceID: uuid.NewString(), ServiceVersionID: uuid.NewString(),
		ContractDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}}
	parsedPriv.Triggers = []ManifestV2TriggerBinding{{ID: "trig_priv", Kind: "event", SourceRef: "svc", EventName: "item.created", HandlerEntryID: "entry_private", OperationIDs: []string{}}}
	parsedPriv.Entries = append(parsedPriv.Entries, ManifestV2EntryDefinition{
		ID: "entry_private", Kind: "trigger", HandlerID: "entry_private", Idempotency: "off",
		InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"},
		DirectOperationIds: []string{}, TransitiveOperationIds: []string{}, CalledAppExports: []string{}, ApprovedEntryCalls: []string{},
		SourceSpan: ManifestV2SourceSpan{File: "app.ts", Line: 1, Column: 1},
	})
	privRaw, _ := json.Marshal(parsedPriv)
	if _, err := ParseUnifiedAppManifestV2(privRaw); err != nil {
		t.Fatalf("private test manifest invalid: %v", err)
	}
	privStore := &syntheticTriggerStore{
		capabilityRouteStore: &capabilityRouteStore{
			activeAppID: fixture.bundle.AppID,
			bundle:      store.UnifiedAppBundle{AppID: fixture.bundle.AppID, SourceHash: "sha256:fixture", Manifest: privRaw},
		},
		runtime: store.AppRuntime{AppID: fixture.bundle.AppID, AccountID: base.accountID, AppFamilyID: familyID, Kind: store.AppKindUnifiedApp, Status: store.AppStatusActive, Version: "1.0.0"},
	}
	privServer := &EngineGRPCServer{store: privStore}
	privMsg := nats.NewMsg("webhooks." + base.accountID.String() + "." + uuid.NewString() + ".reg.item.created")
	privMsg.Header.Set("X-Webhook-Msg-ID", "evt_priv")
	privMsg.Data = []byte(`{}`)
	privSpec, err := privServer.unifiedWebhookRunSpec(context.Background(), store.UnifiedAppWebhookTarget{
		AccountID: base.accountID, FamilyID: familyID, AppID: fixture.bundle.AppID, Version: "1.0.0",
	}, privMsg)
	if err != nil {
		t.Fatalf("private webhook spec err = %v", err)
	}
	if privSpec.PublicOperation != "" || privSpec.resolvedEntry.PublicPath != "" || privSpec.EntryID != "entry_private" {
		t.Fatalf("private webhook attribution leaked entry ID: publicOp=%q publicPath=%q entryID=%q", privSpec.PublicOperation, privSpec.resolvedEntry.PublicPath, privSpec.EntryID)
	}
	if privSpec.identity.TokenPolicy.AllowAll || !reflect.DeepEqual(privSpec.identity.TokenPolicy.AllowedOperations, []string{"entry_private"}) {
		t.Fatalf("private webhook token policy = %+v, want AllowAll=false [entry_private]", privSpec.identity.TokenPolicy)
	}
}

// syntheticTriggerStore supplies family traffic target and runtime rows for synthetic trigger tests.
type syntheticTriggerStore struct {
	store.UnifiedAppPromotionStore
	*capabilityRouteStore
	runtime store.AppRuntime
}

// UnifiedAppTrafficTarget returns the fixture's active version ID.
func (s *syntheticTriggerStore) UnifiedAppTrafficTarget(context.Context, uuid.UUID) (uuid.UUID, error) {
	return s.activeAppID, nil
}

// GetAppRuntime returns the fixture's Unified App runtime descriptor.
func (s *syntheticTriggerStore) GetAppRuntime(context.Context, uuid.UUID) (*store.AppRuntime, error) {
	return &s.runtime, nil
}

// TestUnifiedAppReceiptUsesPublicOperation verifies receipts carry the resolved public export
// name (or durable record PublicOperation) without any legacy "execute" default.
func TestUnifiedAppReceiptUsesPublicOperation(t *testing.T) {
	now := time.Now().UTC()
	record := &store.ExecutionResult{
		ID: uuid.New(), AccountID: uuid.New(), AppFamilyID: uuid.New(), AppID: uuid.New(),
		AppVersion: "1.0.0", PublicOperation: "orders.list", Status: "succeeded", CreatedAt: now, CompletedAt: &now,
	}
	if got := unifiedAppReceipt(context.Background(), record, capabilityRunSpec{PublicOperation: "orders.get"}).EndpointName; got != "orders.get" {
		t.Fatalf("v2 receipt EndpointName = %q, want orders.get", got)
	}
	if got := unifiedAppReceipt(context.Background(), record, capabilityRunSpec{}).EndpointName; got != "orders.list" {
		t.Fatalf("record fallback receipt EndpointName = %q, want orders.list", got)
	}
}

// TestCleanupDeactivatedAppRuntimeAlwaysTerminatesMCPSessions guards against the early-return
// regression where generated SDKs with hosted_mcp enabled skipped MCP session teardown.
func TestCleanupDeactivatedAppRuntimeAlwaysTerminatesMCPSessions(t *testing.T) {
	app := &store.App{AppID: uuid.New(), GeneratorVersion: "gen-1.0.0", HostedMCP: true}
	var cancelled atomic.Bool
	// Register a live MCP session on appID and ensure cleanup cancels it despite non-empty GeneratorVersion.
	cleanup := sandbox.RegisterMCPSessionForTest(app.AppID.String(), "sess-cleanup-"+app.AppID.String(), func() {
		cancelled.Store(true)
	})
	defer cleanup()

	cleanupDeactivatedAppRuntime(context.Background(), nil, app, nil)
	if !cancelled.Load() {
		t.Fatal("expected cleanupDeactivatedAppRuntime to terminate the live MCP session for a generated SDK")
	}
}

// TestBuildSyntheticTriggerRunSpecDeterministicPrincipalID verifies Engine-issued trigger
// identities are non-nil, deterministic for identical inputs, and distinct across transport or entry ID.
func TestBuildSyntheticTriggerRunSpecDeterministicPrincipalID(t *testing.T) {
	raw := makeTestManifestV2(t, testManifestV2Options{
		ExportPath: "public.run",
		EntryID:    "entry_alpha",
	})
	manifest, err := ParseUnifiedAppManifestV2(raw)
	// Fixture manifest must satisfy v2 validation before synthesizing trigger identities.
	if err != nil {
		t.Fatalf("ParseUnifiedAppManifestV2: %v", err)
	}
	entryA := manifest.Entries[0]
	entryB := entryA
	entryB.ID = "entry_beta"

	accountID, familyID, appID := uuid.New(), uuid.New(), uuid.New()
	bundle := &store.UnifiedAppBundle{AppID: appID, Manifest: raw}

	specA1 := buildSyntheticTriggerRunSpec(accountID, familyID, appID, "1.0.0", bundle, manifest, &entryA, nil, json.RawMessage(`{}`), "webhook")
	specA2 := buildSyntheticTriggerRunSpec(accountID, familyID, appID, "1.0.0", bundle, manifest, &entryA, nil, json.RawMessage(`{}`), "webhook")
	specSchedule := buildSyntheticTriggerRunSpec(accountID, familyID, appID, "1.0.0", bundle, manifest, &entryA, nil, json.RawMessage(`{}`), "schedule")
	specEntryB := buildSyntheticTriggerRunSpec(accountID, familyID, appID, "1.0.0", bundle, manifest, &entryB, nil, json.RawMessage(`{}`), "webhook")

	// Default stepRecovery: true requires a non-nil Engine-issued principal on background triggers.
	if specA1.identity.PrincipalID == uuid.Nil {
		t.Fatal("synthetic trigger PrincipalID must be non-nil")
	}
	// Identical trigger tuples must derive the same principal so retries and checkpoints stay aligned.
	if specA1.identity.PrincipalID != specA2.identity.PrincipalID {
		t.Fatalf("synthetic trigger PrincipalID not deterministic: %v != %v", specA1.identity.PrincipalID, specA2.identity.PrincipalID)
	}
	// Distinct transports must isolate trigger principals even when targeting the same entry.
	if specA1.identity.PrincipalID == specSchedule.identity.PrincipalID {
		t.Fatalf("webhook and schedule triggers collided on PrincipalID %v", specA1.identity.PrincipalID)
	}
	// Distinct entries in the same app family and transport must not share a principal.
	if specA1.identity.PrincipalID == specEntryB.identity.PrincipalID {
		t.Fatalf("entry_alpha and entry_beta collided on PrincipalID %v", specA1.identity.PrincipalID)
	}
	// Match the exact Engine namespace derivation contract for fused:trigger identities.
	want := uuid.NewSHA1(uuid.NameSpaceOID, []byte("fused:trigger:"+familyID.String()+":webhook:entry_alpha"))
	if specA1.identity.PrincipalID != want {
		t.Fatalf("PrincipalID = %v, want %v", specA1.identity.PrincipalID, want)
	}
}
