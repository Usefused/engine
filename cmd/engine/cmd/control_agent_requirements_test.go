package cmd

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
)

// TestAgentOnlyControlAuthorization retains authorization for legacy apps that explicitly request a bucket.
func TestAgentOnlyControlAuthorization(t *testing.T) {
	for _, kind := range []string{"sdk", "mcp"} {
		// Both public creation routes must admit identical agent-only scope.
		t.Run(kind, func(t *testing.T) {
			workspaceID, bucketID := uuid.New(), uuid.New()
			desired := `{"kind":"` + kind + `","bucket":"default","agents":{"support":{"agent":"support","environment":"development"}}}`
			raw, err := json.Marshal(map[string]any{"bucket_id": bucketID, "agents": []models.AgentBinding{{AgentID: uuid.New(), Alias: "support", Revision: 1, BindingHash: "reviewed"}}})
			// Fixture serialization must succeed independently of authorization assertions.
			if err != nil {
				t.Fatal(err)
			}
			plan := &store.ConfigPlan{ID: uuid.New(), ConfigKey: kind + ":new-agent-app:1.0.0", ConfigType: store.ConfigType(kind), DesiredState: []byte(desired), ResolvedPayload: raw, Revision: 1}
			for _, phase := range []string{"plan", "apply"} {
				body := `{"config_key":"` + plan.ConfigKey + `","config":` + desired + `}`
				bucketPermission := accesscontrol.PermissionBucketRead
				// Apply authorizes immutable saved scope and bucket use, without requiring an existing app family.
				if phase == "apply" {
					body = `{"plan_id":"` + plan.ID.String() + `"}`
					bucketPermission = accesscontrol.PermissionBucketUse
				}
				grants := []accesscontrol.Grant{
					{Permission: accesscontrol.Permission("app." + kind + ".create"), Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}},
					{Permission: accesscontrol.PermissionAgentRead, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}},
					{Permission: bucketPermission, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucketID}},
				}
				for omit := -1; omit < len(grants); omit++ {
					selected := append([]accesscontrol.Grant(nil), grants...)
					wantStatus, wantCalls := http.StatusNoContent, 1
					// Removing any one dependency or lifecycle permission must stop the request before side effects.
					if omit >= 0 {
						selected = append(selected[:omit], selected[omit+1:]...)
						wantStatus, wantCalls = http.StatusForbidden, 0
					}
					actor := actorWithGrants(t, workspaceID, selected...)
					stores := &controlRequirementStoreStub{buckets: []store.Bucket{{ID: bucketID, Name: "default"}}}
					resolver := newControlRequirementResolver(stores, &controlConfigRepositoryStub{plan: plan})
					calls := 0
					// The downstream counter proves rejected requests cannot plan or publish an app.
					handler := controlAuthorizationMiddleware(accesscontrol.SnapshotAuthorizer{}, resolver)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						calls++
						w.WriteHeader(http.StatusNoContent)
					}))
					request := httptest.NewRequest(http.MethodPost, "/"+kind+"-config/"+phase, strings.NewReader(body))
					request = request.WithContext(accesscontrol.ContextWithActor(request.Context(), actor))
					response := httptest.NewRecorder()
					handler.ServeHTTP(response, request)
					// Agent selection never substitutes for ordinary creation, catalogue, or bucket authority.
					if response.Code != wantStatus || calls != wantCalls {
						t.Fatalf("%s omit=%d status/calls=%d/%d want=%d/%d body=%s", phase, omit, response.Code, calls, wantStatus, wantCalls, response.Body.String())
					}
					// No placeholder service lookup is needed to authorize an agent-only app.
					if stores.slugLoads != 0 || stores.serviceLoads != 0 {
						t.Fatalf("unexpected service lookups=%d/%d", stores.slugLoads, stores.serviceLoads)
					}
				}
			}
		})
	}
}

// TestAgentControlScopeRejectsUnsupportedPlans keeps agent-only publication within the supported adapter and size limits.
func TestAgentControlScopeRejectsUnsupportedPlans(t *testing.T) {
	for _, test := range []struct {
		kind        store.ConfigType
		workspaceID uuid.UUID
		count       int
	}{
		{store.ConfigTypeSDK, uuid.Nil, 1},
		{store.ConfigTypeMCP, uuid.New(), 65},
		{store.ConfigTypeUnifiedApp, uuid.New(), 1},
		{store.ConfigTypeWebhook, uuid.New(), 1},
	} {
		_, err := agentWorkspaceRequirements(test.kind, test.workspaceID, test.count)
		// Invalid adapter or workspace scope must fail closed before the handler runs.
		if !errors.Is(err, accesscontrol.ErrPolicyDenied) {
			t.Fatalf("kind=%s count=%d error=%v", test.kind, test.count, err)
		}
	}
}

// TestBucketFreeAgentApply checks the public authorization middleware before the apply handler receives a plan.
func TestBucketFreeAgentApply(t *testing.T) {
	// Both transports must admit agent-only apps without provider bucket permissions.
	for _, kind := range []string{"sdk", "mcp"} {
		// Use an actor with no bucket grants so a spurious requirement cannot pass unnoticed.
		t.Run(kind, func(t *testing.T) {
			workspaceID, serviceID := uuid.New(), uuid.New()
			workspace := accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}
			actor := actorWithGrants(t, workspaceID,
				accesscontrol.Grant{Permission: accesscontrol.Permission("app." + kind + ".create"), Resource: workspace},
				accesscontrol.Grant{Permission: accesscontrol.PermissionAgentRead, Resource: workspace},
				accesscontrol.Grant{Permission: accesscontrol.PermissionServiceConsume, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceService, ID: serviceID}},
			)
			plan := &store.ConfigPlan{
				ID: uuid.New(), ConfigType: store.ConfigType(kind), Revision: 1, ConfigKey: kind + ":helpdesk:1.0.0",
				DesiredState: []byte(`{"kind":"` + kind + `","agents":{"support":{"agent":"support","environment":"development"}}}`),
			}
			resolver := newControlRequirementResolver(&controlRequirementStoreStub{}, &controlConfigRepositoryStub{plan: plan})
			// A successful authorization is the only path to the downstream response.
			handler := controlAuthorizationMiddleware(accesscontrol.SnapshotAuthorizer{}, resolver)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))
			// Adding a real service must restore the bucket requirement even if service access is granted.
			for _, scenario := range []struct {
				selections []models.SDKSelection
				status     int
			}{
				{[]models.SDKSelection{}, http.StatusNoContent},
				{[]models.SDKSelection{{ServiceID: serviceID}}, http.StatusForbidden},
			} {
				raw, err := json.Marshal(map[string]any{
					"agents":    []models.AgentBinding{{AgentID: uuid.New(), Alias: "support", Revision: 1, BindingHash: "reviewed"}},
					"bucket_id": uuid.Nil, "selections": scenario.selections,
				})
				// Bad fixtures must not count as policy denials.
				if err != nil {
					t.Fatal(err)
				}
				plan.ResolvedPayload = raw
				req := httptest.NewRequest(http.MethodPost, "/"+kind+"-config/apply", strings.NewReader(`{"plan_id":"`+plan.ID.String()+`"}`))
				req = req.WithContext(accesscontrol.ContextWithActor(req.Context(), actor))
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, req)
				// The stored scope alone determines whether a provider bucket is mandatory.
				if response.Code != scenario.status {
					t.Fatalf("services=%d status=%d want=%d body=%s", len(scenario.selections), response.Code, scenario.status, response.Body.String())
				}
			}
		})
	}
}
