package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/engine/workspaceplan"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
)

// visibilityRecoveryRegistry records actual dispatch order separately from the Registry snapshot returned on resume.
type visibilityRecoveryRegistry struct {
	*mockRegistryClient
	writes                 []string
	serviceErr, versionErr error
	readback               string
}

// FetchMutationVisibility preserves the wire distinction between false and a missing or null publication flag.
func (r *visibilityRecoveryRegistry) FetchMutationVisibility(context.Context, uuid.UUID, bool, string) (sandbox.MutationVisibility, error) {
	var snapshot sandbox.MutationVisibility
	err := json.Unmarshal([]byte(r.readback), &snapshot)
	return snapshot, err
}

// UpdateServicePublic models a lost response after a service publication request.
func (r *visibilityRecoveryRegistry) UpdateServicePublic(_ context.Context, _ uuid.UUID, public bool, _ string) error {
	r.writes = append(r.writes, fmt.Sprintf("service=%t", public))
	return r.serviceErr
}

// UpdateServiceVersionPublic lets tests fail the prerequisite before service publication.
func (r *visibilityRecoveryRegistry) UpdateServiceVersionPublic(_ context.Context, _ uuid.UUID, version string, public bool, _ string) error {
	r.writes = append(r.writes, fmt.Sprintf("%s=%t", version, public))
	return r.versionErr
}

// visibilityRecoveryPlan reproduces a local version activation plus two ordered Registry changes.
func visibilityRecoveryPlan(t *testing.T, service, old uuid.UUID) store.CreateConfigPlanParams {
	t.Helper()
	actor, latest := uuid.New(), uuid.New()
	public, private := true, false
	doc := workspaceConfigDocument{Kind: "workspace", Version: 1, Services: map[string]workspaceConfigService{
		"example": {ServiceID: service.String(), Public: &public, Versions: []workspaceConfigServiceVersion{
			{Version: "old", ServiceVersionID: old.String(), Public: &private},
			{Version: "latest", ServiceVersionID: latest.String(), Public: &public},
		}},
	}}
	payload, err := json.Marshal(doc)
	// The stored source must describe exactly the same identities as the receipt.
	if err != nil {
		t.Fatal(err)
	}
	actions, err := json.Marshal([]workspacePlanAction{
		{ID: "enable", Type: workspaceplan.ActionEnableServiceVersion, ServiceID: service.String(), Version: "latest", ServiceVersionID: latest.String()},
		{ID: "publish", Type: workspaceplan.ActionSetServicePublic, ServiceID: service.String(), Public: &public},
		{ID: "stage", Type: workspaceplan.ActionSetServiceVersionPrivate, ServiceID: service.String(), Version: "old", ServiceVersionID: old.String(), Public: &private},
	})
	// A serialization failure would silently turn this into a local-only test.
	if err != nil {
		t.Fatal(err)
	}
	required := json.RawMessage(`[{"permission":"workspace.update","resource_type":"workspace","resource_id":"` + actor.String() + `"}]`)
	return store.CreateConfigPlanParams{ConfigKey: "workspace", ConfigType: store.ConfigTypeWorkspace, SourceHash: "reviewed", ResolvedPayload: payload, DesiredState: payload, Actions: actions, RequiredPermissions: required, CreatedBy: actor}
}

// TestWorkspaceVisibilityRecovery verifies that an explicit retry can close an uncertain receipt without any new writes.
func TestWorkspaceVisibilityRecovery(t *testing.T) {
	ctx := context.Background()
	pool := partialApplyTestPool(t)
	repo := store.NewPostgresConfigRepository(pool)
	service, old := uuid.New(), uuid.New()
	params := visibilityRecoveryPlan(t, service, old)
	plan, err := repo.CreateConfigPlan(ctx, params)
	// The handler must use a real revision and lease, including after restarting the repository.
	if err != nil {
		t.Fatal(err)
	}
	registry := &visibilityRecoveryRegistry{mockRegistryClient: &mockRegistryClient{}, serviceErr: fmt.Errorf("private-body: %w", context.DeadlineExceeded)}
	var audit accesscontrol.MutationAuditEvidence
	// Recreate the handler to rule out in-memory success state across client retries.
	apply := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/workspace/config/apply", strings.NewReader(fmt.Sprintf(`{"plan_id":%q,"source_hash":%q}`, plan.ID, plan.SourceHash)))
		req = req.WithContext(accesscontrol.ContextWithMutationAuditEvidence(req.Context()))
		w := httptest.NewRecorder()
		handler := WorkspaceConfigApplyHandler(store.NewPostgresConfigRepository(pool), store.NewPostgresStore(pool), registry, nil)
		chimiddleware.RequestID(handler).ServeHTTP(w, controlTestRequest(req, params.CreatedBy))
		audit, _ = accesscontrol.MutationAuditEvidenceFromContext(req.Context())
		return w
	}
	w := apply()
	var result workspaceConfigErrorResponse
	// Preserve a safe cause and the exact target while withholding private Registry diagnostics.
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != http.StatusConflict ||
		result.Error.RequestID == "" || result.Error.Phase != "set_service_public" || audit.WorkspaceRegistryFailure != "registry_timeout" ||
		result.Error.Details["reason"] != "registry_timeout" || result.Error.Details["service_id"] != service.String() ||
		strings.Contains(w.Body.String(), "private-body") {
		t.Fatalf("unexpected partial response %d %s", w.Code, w.Body)
	}
	// A private version must never be briefly exposed by an earlier service mutation.
	if strings.Join(registry.writes, ",") != "old=false,service=true" {
		t.Fatalf("publication order: %v", registry.writes)
	}
	params.SupersedeExisting = true
	// A timeout alone must not permit a fresh plan to overwrite an unresolved dispatch.
	if _, err := repo.CreateConfigPlan(ctx, params); !errors.Is(err, store.ErrConfigPlanApplyInProgress) {
		t.Fatalf("uncertain plan replaced: %v", err)
	}
	confirmed := fmt.Sprintf(`{"servicesByIds":[{"id":%q,"is_owner":true,"is_public":true}],"serviceVersions":[{"service_id":%q,"id":%q,"name":"old","is_public":false}]}`, service, service, old)
	for _, snapshot := range []string{
		strings.Replace(confirmed, old.String(), uuid.NewString(), 1),
		strings.Replace(confirmed, `"is_public":false`, `"is_public":true`, 1),
		strings.Replace(confirmed, `"is_owner":true`, `"is_owner":false`, 1),
		strings.Replace(confirmed, `"is_public":true`, `"is_public":false`, 1),
		strings.Replace(confirmed, `,"is_public":false`, "", 1),
		strings.Replace(confirmed, `"is_public":false`, `"is_public":null`, 1),
	} {
		registry.readback = snapshot
		// Neither a replacement version, a foreign owner, nor partial agreement proves success.
		if w = apply(); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"phase":"registry_reconciliation"`) {
			t.Fatalf("unexpected reconciliation for %s: %d %s", snapshot, w.Code, w.Body)
		}
	}
	registry.readback = confirmed
	// The exact confirmed readback makes the historical marker recoverable without administrative SQL.
	if w = apply(); w.Code != 200 || len(registry.writes) != 2 {
		t.Fatalf("readback: %d %s writes=%v", w.Code, w.Body, registry.writes)
	}
	saved, err := repo.GetConfigPlan(ctx, plan.ID)
	// Both the applied plan and its successful receipt must survive a new request.
	if err != nil || saved.Status != store.ConfigPlanStatusApplied || len(saved.ApplyResults) != 2 || saved.ApplyResults[0].Status != "succeeded" || saved.ApplyResults[1].Status != "succeeded" {
		t.Fatalf("missing final receipts: %v %v", saved, err)
	}
	state, err := repo.GetConfigState(ctx, params.ConfigKey)
	// A single local commit and finalization advance generation twice despite multiple requests.
	if err != nil || state.Generation != 2 {
		t.Fatalf("local work was replayed: %v %v", state, err)
	}
}

// TestWorkspaceVisibilityRejectedReplans checks that a definite denial can be corrected with a fresh reviewed plan.
func TestWorkspaceVisibilityRejectedReplans(t *testing.T) {
	ctx := context.Background()
	pool := partialApplyTestPool(t)
	repo := store.NewPostgresConfigRepository(pool)
	service, old := uuid.New(), uuid.New()
	params := visibilityRecoveryPlan(t, service, old)
	plan, err := repo.CreateConfigPlan(ctx, params)
	// A durable initial plan is essential to exercise supersession.
	if err != nil {
		t.Fatal(err)
	}
	registry := &visibilityRecoveryRegistry{mockRegistryClient: &mockRegistryClient{}, versionErr: sandbox.ErrLocalRegistryUnauthorized}
	call := workspaceApplyCall{planID: plan.ID, planRevision: plan.Revision, sourceHash: plan.SourceHash, accountID: params.CreatedBy}
	_, err = executeWorkspaceConfigApply(ctx, repo, store.NewPostgresStore(pool), registry, call)
	var partial *workspacePartialApplyError
	// Failing to hide the old version must block the later service publication.
	if !errors.As(err, &partial) || strings.Join(registry.writes, ",") != "old=false" || partial.Failure.phase != "set_service_version_private" || len(partial.Results) != 2 || partial.Results[0].ErrorCode != "visibility_rejected" {
		t.Fatalf("unexpected denial: %v writes=%v", err, registry.writes)
	}
	_, err = executeWorkspaceConfigApply(ctx, repo, store.NewPostgresStore(pool), registry, call)
	// Reusing a rejected receipt cannot repeat a successful prefix or redispatch the rejected change.
	if !errors.As(err, &partial) || len(registry.writes) != 1 || partial.Failure.details["reason"] != "visibility_rejected" {
		t.Fatalf("rejected receipt replayed: %v writes=%v", err, registry.writes)
	}
	params.SupersedeExisting = true
	// The next plan observes committed local changes and can review the remaining visibility diff.
	if _, err := repo.CreateConfigPlan(ctx, params); err != nil {
		t.Fatalf("definite rejection wedged replan: %v", err)
	}
}

// TestWorkspaceRegistryErrorClassification exercises the real GraphQL decoder at the public error boundary.
func TestWorkspaceRegistryErrorClassification(t *testing.T) {
	t.Setenv("FUSED_ENV", "development")
	for _, test := range []struct {
		status       int
		body, reason string
		rejected     bool
	}{
		{403, "private-body", "registry_http_403", true},
		{503, "private-body", "registry_http_503", false},
		{200, `{"errors":[{"message":"service not found or not owned by caller"}]}`, "registry_not_found_or_not_owned", true},
		{200, `{"errors":[{"message":"private-body"}]}`, "registry_graphql_error", false},
	} {
		// Each server returns exactly one class of upstream failure for the same mutation.
		t.Run(test.reason, func(t *testing.T) {
			// The upstream response is deliberately unsafe to reflect into the workspace response.
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()
			ctx := context.Background()
			err := sandbox.NewHTTPRegistryClient(server.URL, "test-license").UpdateServicePublic(ctx, uuid.New(), true, "")
			failure := workspaceRegistryFailure(ctx, uuid.New(), "set_service_public", err)
			// Server faults and arbitrary GraphQL messages must never authorize blind retry.
			if failure.details["reason"] != test.reason || workspaceVisibilityRejected(failure) != test.rejected || strings.Contains(failure.Error(), "private-body") {
				t.Fatalf("unexpected classification %v for %v", failure.details, err)
			}
		})
	}
}
