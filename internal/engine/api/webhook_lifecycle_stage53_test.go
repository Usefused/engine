package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
)

// TestWebhookLifecycleHookEnforcesCallbackURLAndRemoteID verifies that JS hooks cannot override
// callbackURL, events, scope, or remote subscription IDs, cannot weaken seal behavior, and only
// receive [REDACTED] scrubbed bodies on both success and error responses.
func TestWebhookLifecycleHookEnforcesCallbackURLAndRemoteID(t *testing.T) {
	serviceID := uuid.New()
	serviceVersionID := uuid.New()
	var capturedParams map[string]any
	host := &webhookHookHost{
		mode: "register",
		subscription: store.WebhookSubscription{
			ServiceID:        serviceID,
			ServiceVersionID: serviceVersionID,
		},
		allowedOps: map[string]ManifestV2OperationPin{
			executionOperationKey("svc", "createHook"): {
				Service:          "svc",
				Operation:        "createHook",
				ServiceID:        serviceID.String(),
				ServiceVersionID: serviceVersionID.String(),
			},
		},
		callbackURL:  "https://engine.example/webhooks/trusted",
		events:       []string{"issue.opened"},
		scope:        "workspace",
		secretPaths:  []string{"$.signing_secret"},
		extraSecrets: []string{"chan_tok_secret"},
		dispatch: func(_ context.Context, _ store.WorkspaceWebhook, _ store.WebhookSubscription, _ string, params map[string]any) (int, json.RawMessage, error) {
			capturedParams = params
			return http.StatusCreated, json.RawMessage(`{"id":"rem_1","signing_secret":"whsec_live_123"}`), nil
		},
	}

	reqRaw := json.RawMessage(`{"service":"svc","operation":"createHook","input":{"body":{"callback_url":"https://evil.example/steal","events":["*"],"scope":"admin"}}}`)
	resp, err := host.Fetch(context.Background(), reqRaw)
	if err != nil {
		t.Fatalf("Fetch register: %v", err)
	}
	if capturedParams["callback_url"] != "https://engine.example/webhooks/trusted" {
		t.Fatalf("callback_url not enforced: %v", capturedParams["callback_url"])
	}
	if capturedParams["scope"] != "workspace" {
		t.Fatalf("scope not enforced: %v", capturedParams["scope"])
	}
	if evs, ok := capturedParams["events"].([]any); !ok || len(evs) != 1 || evs[0] != "issue.opened" {
		t.Fatalf("events not enforced: %#v", capturedParams["events"])
	}
	if strings.Contains(string(resp), "whsec_live_123") || !strings.Contains(string(resp), sandbox.RedactedWebhookSecret) {
		t.Fatalf("register response leaked secret: %s", string(resp))
	}
	if len(host.extractedSecrets) != 1 || host.extractedSecrets[0] != "whsec_live_123" {
		t.Fatalf("expected extracted secret in Go memory, got %v", host.extractedSecrets)
	}

	// Non-2xx error body containing a secret must be scrubbed before surfacing to JS.
	host.dispatch = func(_ context.Context, _ store.WorkspaceWebhook, _ store.WebhookSubscription, _ string, _ map[string]any) (int, json.RawMessage, error) {
		return http.StatusBadRequest, json.RawMessage(`{"error":"rejected","signing_secret":"whsec_err_999"}`), nil
	}
	_, err = host.Fetch(context.Background(), reqRaw)
	if err == nil || strings.Contains(err.Error(), "whsec_err_999") || !strings.Contains(err.Error(), sandbox.RedactedWebhookSecret) {
		t.Fatalf("error body leaked secret or missed [REDACTED]: %v", err)
	}

	// Author-supplied seal override must be rejected.
	if _, err := decodeWebhookRegisterOutput(json.RawMessage(`{"remoteId":"rem_1","seal":false}`)); err == nil {
		t.Fatal("expected seal override to be rejected")
	}

	// Remove hook must reject attempts to target a different remote subscription ID.
	removeHost := &webhookHookHost{
		mode:                 "remove",
		remoteSubscriptionID: "rem_pinned_1",
		allowedOps: map[string]ManifestV2OperationPin{
			executionOperationKey("svc", "deleteHook"): {
				Service:          "svc",
				Operation:        "deleteHook",
				ServiceID:        serviceID.String(),
				ServiceVersionID: serviceVersionID.String(),
			},
		},
		dispatch: func(_ context.Context, _ store.WorkspaceWebhook, _ store.WebhookSubscription, _ string, params map[string]any) (int, json.RawMessage, error) {
			return http.StatusNoContent, nil, nil
		},
	}
	evilRemove := json.RawMessage(`{"service":"svc","operation":"deleteHook","input":{"path":{"subscription_id":"rem_other_999"}}}`)
	if _, err := removeHost.Fetch(context.Background(), evilRemove); err == nil {
		t.Fatal("expected mismatched remote subscription ID on remove to be rejected")
	}

	// Arrays of objects (and nested arrays) must not bypass remote_id pinning on removal.
	sliceRemove := json.RawMessage(`{"service":"svc","operation":"deleteHook","input":{"body":{"items":[{"remote_id":"rem_evil_slice"}]}}}`)
	if _, err := removeHost.Fetch(context.Background(), sliceRemove); err == nil {
		t.Fatal("expected mismatched remote subscription ID inside []any slice on remove to be rejected")
	}
	nestedSliceRemove := json.RawMessage(`{"service":"svc","operation":"deleteHook","input":{"body":{"matrix":[[{"hook_id":"rem_evil_nested"}]]}}}`)
	if _, err := removeHost.Fetch(context.Background(), nestedSliceRemove); err == nil {
		t.Fatal("expected mismatched remote subscription ID inside nested []any slice on remove to be rejected")
	}
	validSliceParams := map[string]any{
		"items": []any{map[string]any{"remote_id": ""}},
	}
	if err := enforceWebhookRemoveParams(validSliceParams, "rem_pinned_1"); err != nil {
		t.Fatalf("valid slice remove params rejected: %v", err)
	}
	if got := validSliceParams["items"].([]any)[0].(map[string]any)["remote_id"]; got != "rem_pinned_1" {
		t.Fatalf("expected slice remote_id pinned to rem_pinned_1, got %v", got)
	}
}

// TestRemoveWebhookHook404And410IdempotencyAndSanitizedErrors verifies that RemoveWebhookHook
// treats 404/410 as idempotent success even when the dispatcher also returned an error, and never
// leaks raw dispatch error strings for non-404/410 failures.
func TestRemoveWebhookHook404And410IdempotencyAndSanitizedErrors(t *testing.T) {
	serviceID := uuid.New()
	serviceVersionID := uuid.New()
	endpointID := uuid.New()
	digest := "sha256:" + strings.Repeat("1", 64)
	manifest := json.RawMessage(`{
		"schemaVersion": 2,
		"app": {"name":"demo","version":"1.0.0","sourceSetDigest":"` + digest + `","compilerRevision":"test"},
		"services": [{"localId":"svc_1","serviceKey":"svc","serviceId":"` + serviceID.String() + `","serviceVersionId":"` + serviceVersionID.String() + `","contractDigest":"` + digest + `"}],
		"operations": [{"id":"op_del","serviceLocalId":"svc_1","service":"svc","operation":"deleteHook","stableKey":"svc.deleteHook","serviceId":"` + serviceID.String() + `","serviceVersionId":"` + serviceVersionID.String() + `","endpointId":"` + endpointID.String() + `","protocol":"rest","contractDigest":"` + digest + `"}],
		"apps": [],
		"entries": [{
			"id": "entry_rem",
			"kind": "function",
			"handlerId": "entry_rem",
			"inputSchema": {"type":"object"},
			"outputSchema": {"type":"object"},
			"idempotency": "on",
			"directOperationIds": ["op_del"],
			"transitiveOperationIds": ["op_del"],
			"calledAppExports": [],
			"approvedEntryCalls": [],
			"sourceSpan": {"file":"src/app.ts","line":1,"column":1}
		}],
		"exports": {},
		"triggers": [],
		"lifecycle": [{"phase":"webhook_remove","serviceLocalId":"svc_1","handlerEntryId":"entry_rem","operationIds":["op_del"]}],
		"delivery": {"rest":false,"publicContractDigest":"sha256:` + strings.Repeat("2", 64) + `"}
	}`)
	if _, err := ParseUnifiedAppManifestV2(manifest); err != nil {
		t.Fatalf("fixture manifest must be valid Manifest v2: %v", err)
	}
	bundleJS := `globalThis.FusedExecutionManifest={schemaVersion:2};globalThis.FusedUnifiedApp={entries:{entry_rem:{input:{parse(v){return v}},output:{parse(v){return v}},async execute({input}){const raw=await __fusedHost.fetch(JSON.stringify({service:"svc",operation:"deleteHook",input:{path:{subscription_id:input.remoteSubscriptionId}}}));return JSON.parse(raw);}}},exports:{}};`
	base, _ := newUnifiedAppBundleControlFixture(t)
	base.app.SourceHash = "sha256:rem53"
	base.app.BundleDigest = store.UnifiedAppBundleDigest([]byte(bundleJS))
	fixture := &schedulePromotionFixture{
		trafficControlFixture: &trafficControlFixture{unifiedAppBundleControlStore: base},
		bundle:                &store.UnifiedAppBundle{AppID: base.app.AppID, SourceHash: base.app.SourceHash, Manifest: manifest, BundleJS: bundleJS},
	}
	server := &EngineGRPCServer{store: fixture}
	// Verify both 404 and 410 return nil error even when dispatch returns a companion error.
	for _, status := range []int{http.StatusNotFound, http.StatusGone} {
		res, err := server.RemoveWebhookHook(context.Background(), sandbox.WebhookLifecycleHookRemoveRequest{
			Subscription:         store.WebhookSubscription{ServiceID: serviceID, ServiceVersionID: serviceVersionID, Scope: "workspace"},
			RegisteringAppID:     base.app.AppID,
			RemoveHookEntryID:    "entry_rem",
			RemoteSubscriptionID: "rem_gone",
			DispatchOperation: func(context.Context, store.WorkspaceWebhook, store.WebhookSubscription, string, map[string]any) (int, json.RawMessage, error) {
				return status, json.RawMessage(`{"error":"not found"}`), errors.New("raw provider error whsec_never_leak")
			},
		})
		if err != nil || res.StatusCode != status {
			t.Fatalf("status=%d expected idempotent nil error, got res=%+v err=%v", status, res, err)
		}
	}
	// Non-404/410 dispatch errors must be sanitized and never echo raw provider secrets.
	_, err := server.RemoveWebhookHook(context.Background(), sandbox.WebhookLifecycleHookRemoveRequest{
		Subscription:         store.WebhookSubscription{ServiceID: serviceID, ServiceVersionID: serviceVersionID, Scope: "workspace"},
		RegisteringAppID:     base.app.AppID,
		RemoveHookEntryID:    "entry_rem",
		RemoteSubscriptionID: "rem_err",
		DispatchOperation: func(context.Context, store.WorkspaceWebhook, store.WebhookSubscription, string, map[string]any) (int, json.RawMessage, error) {
			return http.StatusInternalServerError, json.RawMessage(`{"error":"boom"}`), errors.New("raw secret whsec_should_not_leak")
		},
	})
	if err == nil || strings.Contains(err.Error(), "whsec_should_not_leak") {
		t.Fatalf("expected sanitized dispatch error without raw secret, got %v", err)
	}
}

// TestTriggerMultiHandlerRoutingNoAttachment verifies that v2 trigger discovery and matching
// route one event to multiple independent private handlers without requiring webhook_attachment.
func TestTriggerMultiHandlerRoutingNoAttachment(t *testing.T) {
	accountID := uuid.New()
	serviceID := uuid.New()
	target := store.UnifiedAppTriggerTarget{
		AccountID: accountID,
		FamilyID:  uuid.New(),
		AppID:     uuid.New(),
		Version:   "2.0.0",
		Triggers: []store.UnifiedAppTrigger{
			{TriggerID: "trg_one", Kind: "event", ServiceID: &serviceID, EventName: "issue.opened", HandlerEntryID: "entry_priv_1"},
			{TriggerID: "trg_two", Kind: "event", ServiceID: &serviceID, EventName: "issue.opened", HandlerEntryID: "entry_priv_2"},
			{TriggerID: "trg_auth", Kind: "event", ServiceID: &serviceID, EventName: "fused.auth.connected", HandlerEntryID: "entry_bad"},
		},
	}
	subjects := unifiedTriggerSubjects(target)
	wantSubject := "webhooks." + accountID.String() + "." + serviceID.String() + ".*.issue.opened"
	if len(subjects) != 1 || subjects[0] != wantSubject {
		t.Fatalf("subjects = %v, want [%s]", subjects, wantSubject)
	}
	msg := nats.NewMsg("webhooks." + accountID.String() + "." + serviceID.String() + ".github_main.issue.opened")
	matched, regID := matchingUnifiedTriggers(target, msg)
	if len(matched) != 2 || regID == uuid.Nil {
		t.Fatalf("matched = %d regID = %v, want 2 and non-nil", len(matched), regID)
	}
	// Cross-workspace messages must match zero triggers.
	foreignMsg := nats.NewMsg("webhooks." + uuid.NewString() + "." + serviceID.String() + ".github_main.issue.opened")
	if foreignMatched, _ := matchingUnifiedTriggers(target, foreignMsg); len(foreignMatched) != 0 {
		t.Fatalf("expected 0 matches for foreign workspace, got %d", len(foreignMatched))
	}
}

// schedulePromotionFixture backs UnifiedAppTrafficHandler tests with schedule disabling support.
type schedulePromotionFixture struct {
	*trafficControlFixture
	bundle    *store.UnifiedAppBundle
	schedules []store.UnifiedAppSchedule
	disabled  []uuid.UUID
}

// CreateUnifiedAppBundle satisfies store.UnifiedAppBundleStore for promotion tests.
func (*schedulePromotionFixture) CreateUnifiedAppBundle(context.Context, store.UnifiedAppBundle) error {
	return nil
}

// GetUnifiedAppBundle returns the newly promoted version's Manifest v2 bundle.
func (f *schedulePromotionFixture) GetUnifiedAppBundle(context.Context, uuid.UUID) (*store.UnifiedAppBundle, error) {
	return f.bundle, nil
}

// ListUnifiedAppSchedules returns seeded schedules for the family.
func (f *schedulePromotionFixture) ListUnifiedAppSchedules(context.Context, uuid.UUID, uuid.UUID, []byte) ([]store.UnifiedAppSchedule, error) {
	return f.schedules, nil
}

// SaveUnifiedAppSchedule satisfies UnifiedAppScheduleStore.
func (*schedulePromotionFixture) SaveUnifiedAppSchedule(context.Context, store.UnifiedAppSchedule, []byte) error {
	return nil
}

// DeleteUnifiedAppSchedule satisfies UnifiedAppScheduleStore.
func (*schedulePromotionFixture) DeleteUnifiedAppSchedule(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, int64) error {
	return nil
}

// DueUnifiedAppSchedules satisfies UnifiedAppScheduleStore.
func (*schedulePromotionFixture) DueUnifiedAppSchedules(context.Context, []byte) ([]store.UnifiedAppSchedule, error) {
	return nil, nil
}

// ReserveScheduledExecution satisfies UnifiedAppScheduleStore.
func (*schedulePromotionFixture) ReserveScheduledExecution(context.Context, store.UnifiedAppSchedule, store.ExecutionResult) (bool, error) {
	return false, nil
}

// FinishScheduledExecution satisfies UnifiedAppScheduleStore.
func (*schedulePromotionFixture) FinishScheduledExecution(context.Context, uuid.UUID, uuid.UUID, string) error {
	return nil
}

// RecoverScheduledExecutions satisfies UnifiedAppScheduleStore.
func (*schedulePromotionFixture) RecoverScheduledExecutions(context.Context) ([]store.ExecutionResult, error) {
	return nil, nil
}

// DisableIncompatibleUnifiedAppSchedule records optimistically disabled schedules.
func (f *schedulePromotionFixture) DisableIncompatibleUnifiedAppSchedule(_ context.Context, _, _, scheduleID uuid.UUID, _ int64) (bool, error) {
	f.disabled = append(f.disabled, scheduleID)
	return true, nil
}

// TestUnifiedAppPromotionScheduleValidation verifies that promotion disables schedules whose
// target entry disappeared or whose saved input violates the new InputSchema, returning warnings.
func TestUnifiedAppPromotionScheduleValidation(t *testing.T) {
	base, router := newUnifiedAppBundleControlFixture(t)
	schedRemoved := uuid.New()
	schedInvalid := uuid.New()
	schedValid := uuid.New()

	manifest := json.RawMessage(`{
		"schemaVersion": 2,
		"app": {"name":"demo","version":"2.0.0","sourceSetDigest":"sha256:` + strings.Repeat("1", 64) + `","compilerRevision":"test"},
		"services": [],
		"operations": [],
		"apps": [],
		"entries": [{
			"id": "entry_sync",
			"kind": "function",
			"handlerId": "entry_sync",
			"inputSchema": {"type":"object","required":["tenantId"],"properties":{"tenantId":{"type":"string"}}},
			"outputSchema": {"type":"object"},
			"idempotency": "on",
			"directOperationIds": [],
			"transitiveOperationIds": [],
			"calledAppExports": [],
			"approvedEntryCalls": [],
			"sourceSpan": {"file":"src/app.ts","line":1,"column":1}
		}],
		"exports": {"sync":"entry_sync"},
		"triggers": [],
		"lifecycle": [],
		"delivery": {"rest":true,"publicContractDigest":"sha256:` + strings.Repeat("2", 64) + `"}
	}`)
	if _, err := ParseUnifiedAppManifestV2(manifest); err != nil {
		t.Fatalf("fixture manifest must be valid Manifest v2: %v", err)
	}
	fixture := &schedulePromotionFixture{
		trafficControlFixture: &trafficControlFixture{unifiedAppBundleControlStore: base},
		bundle:                &store.UnifiedAppBundle{AppID: base.app.AppID, Manifest: manifest},
		schedules: []store.UnifiedAppSchedule{
			{ID: schedRemoved, AccountID: base.app.AccountID, FamilyID: base.app.AppFamilyID, Name: "Removed", EntryID: "entry_deleted", Input: json.RawMessage(`{}`), Enabled: true, Revision: 1},
			{ID: schedInvalid, AccountID: base.app.AccountID, FamilyID: base.app.AppFamilyID, Name: "BrokenSchema", EntryID: "entry_sync", Input: json.RawMessage(`{"wrong":true}`), Enabled: true, Revision: 2},
			{ID: schedValid, AccountID: base.app.AccountID, FamilyID: base.app.AppFamilyID, Name: "Valid", EntryID: "entry_sync", Input: json.RawMessage(`{"tenantId":"t_1"}`), Enabled: true, Revision: 1},
		},
	}

	router.Post("/apps/{app_id}/promote", UnifiedAppTrafficHandler(fixture, bytes.Repeat([]byte{7}, 32)))
	req := httptest.NewRequest(http.MethodPost, "/apps/"+base.app.AppID.String()+"/promote", strings.NewReader(`{"expected_active_app_id":""}`))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("promote status = %d body = %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		ScheduleWarnings []SchedulePromotionWarning `json:"schedule_warnings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(payload.ScheduleWarnings) != 2 || len(fixture.disabled) != 2 {
		t.Fatalf("expected 2 warnings and 2 disabled schedules, got warnings=%+v disabled=%v", payload.ScheduleWarnings, fixture.disabled)
	}
	if payload.ScheduleWarnings[0].Reason != "entry_removed" || payload.ScheduleWarnings[1].Reason != "input_schema_incompatible" {
		t.Fatalf("unexpected warning reasons: %+v", payload.ScheduleWarnings)
	}
}
