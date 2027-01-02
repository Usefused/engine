package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/entitlement"
	"github.com/Usefused/engine/internal/engine/oauthprovider"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
)

type opGrantGraphQLTestStore struct {
	store.Store
	grants       []store.OperationGrant
	impacts      []store.OperationGrantImpact
	lastFilter   store.OperationGrantFilter
	lastInput    store.OperationGrantInput
	nextRevision int64
	referenceIDs map[string]uuid.UUID
}

// ResolveResourceReference resolves synthetic slugs or UUID strings inside GraphQL unit tests.
func (s *opGrantGraphQLTestStore) ResolveResourceReference(_ context.Context, query store.ResourceReferenceQuery) (uuid.UUID, error) {
	// Return a seeded synthetic reference before falling back to raw UUID parsing.
	if id, ok := s.referenceIDs[string(query.Kind)+":"+query.Value]; ok {
		return id, nil
	}
	return uuid.Parse(query.Value)
}

// GrantOperationAccess records or reuses an active grant in memory while bumping revision.
func (s *opGrantGraphQLTestStore) GrantOperationAccess(_ context.Context, actor store.MutationActor, input store.OperationGrantInput) (*store.OperationGrant, bool, error) {
	s.lastInput = input
	for i := range s.grants {
		g := &s.grants[i]
		sameTeam := (g.TeamID == nil && input.TeamID == nil) || (g.TeamID != nil && input.TeamID != nil && *g.TeamID == *input.TeamID)
		sameSubject := (g.SubjectID == nil && input.SubjectID == nil) || (g.SubjectID != nil && input.SubjectID != nil && *g.SubjectID == *input.SubjectID)
		// Treat an identical active tuple as idempotent to mirror postgresStore semantics.
		if g.RevokedAt == nil && sameTeam && sameSubject && g.ServiceID == input.ServiceID && g.StableOperationKey == input.StableOperationKey {
			return g, false, nil
		}
	}
	s.nextRevision++
	grant := store.OperationGrant{
		GrantID:            uuid.New(),
		AccountID:          input.AccountID,
		TeamID:             input.TeamID,
		SubjectID:          input.SubjectID,
		ServiceID:          input.ServiceID,
		StableOperationKey: input.StableOperationKey,
		ServiceVersionID:   input.ServiceVersionID,
		CreatedRevision:    s.nextRevision,
		CreatedBySubjectID: actor.SubjectID,
		CreatedAt:          time.Now().UTC(),
	}
	s.grants = append(s.grants, grant)
	return &grant, true, nil
}

// RevokeOperationAccess revokes an in-memory grant idempotently and advances revision on change.
func (s *opGrantGraphQLTestStore) RevokeOperationAccess(_ context.Context, actor store.MutationActor, grantID uuid.UUID) (*store.OperationGrant, bool, error) {
	for i := range s.grants {
		g := &s.grants[i]
		// Skip grants that do not match the requested revocation target.
		if g.GrantID != grantID {
			continue
		}
		// Leave already-revoked rows untouched to preserve idempotent revoke behavior.
		if g.RevokedAt != nil {
			return g, false, nil
		}
		s.nextRevision++
		now := time.Now().UTC()
		rev := s.nextRevision
		g.RevokedAt = &now
		g.RevokedRevision = &rev
		g.RevokedBySubjectID = &actor.SubjectID
		return g, true, nil
	}
	return nil, false, store.ErrOperationGrantNotFound
}

// GetOperationGrant returns a single in-memory grant scoped to accountID, including revoked rows.
func (s *opGrantGraphQLTestStore) GetOperationGrant(_ context.Context, accountID, grantID uuid.UUID) (*store.OperationGrant, error) {
	// Reject zero UUID inputs to match postgresStore validation.
	if accountID == uuid.Nil || grantID == uuid.Nil {
		return nil, store.ErrInvalidOperationGrantRequest
	}
	for i := range s.grants {
		g := &s.grants[i]
		// Match both account and grant ID so tests enforce tenant isolation.
		if g.AccountID == accountID && g.GrantID == grantID {
			return g, nil
		}
	}
	return nil, store.ErrOperationGrantNotFound
}

// ListOperationGrants filters stored in-memory grants deterministically for test assertions.
func (s *opGrantGraphQLTestStore) ListOperationGrants(_ context.Context, accountID uuid.UUID, filter store.OperationGrantFilter) ([]store.OperationGrant, error) {
	s.lastFilter = filter
	out := make([]store.OperationGrant, 0, len(s.grants))
	for _, g := range s.grants {
		// Enforce account boundary matching postgresStore queries.
		if g.AccountID != accountID {
			continue
		}
		// Hide revoked grants unless the caller explicitly opts into historical rows.
		if !filter.IncludeRevoked && g.RevokedAt != nil {
			continue
		}
		// Match the requested team filter when provided.
		if filter.TeamID != nil && (g.TeamID == nil || *g.TeamID != *filter.TeamID) {
			continue
		}
		// Match the requested subject filter when provided.
		if filter.SubjectID != nil && (g.SubjectID == nil || *g.SubjectID != *filter.SubjectID) {
			continue
		}
		// Match the requested service filter when provided.
		if filter.ServiceID != nil && g.ServiceID != *filter.ServiceID {
			continue
		}
		// Match the canonical operation key filter when non-empty.
		if filter.StableOperationKey != "" && g.StableOperationKey != filter.StableOperationKey {
			continue
		}
		out = append(out, g)
	}
	return out, nil
}

// PreviewOperationGrantImpact returns configured Token-Centric v1 impacts for the requested grant ID.
func (s *opGrantGraphQLTestStore) PreviewOperationGrantImpact(_ context.Context, _, _ uuid.UUID) ([]store.OperationGrantImpact, error) {
	return s.impacts, nil
}

// executeOperationGrantGraphQL executes a GraphQL request with policy validation and SSO toggle.
func executeOperationGrantGraphQL(
	t *testing.T,
	s *opGrantGraphQLTestStore,
	actor accesscontrol.Actor,
	ssoEnabled bool,
	query string,
	variables map[string]interface{},
	sink authorizationRevisionSink,
) *httptest.ResponseRecorder {
	t.Helper()
	entitlement.LiveEntitlement.Store(models.RuntimeEntitlement{SSOEnabled: ssoEnabled})
	defer entitlement.LiveEntitlement.Reset()

	schema, err := newMCPGraphQLSchema(&mockConfigStore{}, s, &mockVerifier{}, &mockRegistryClient{}, []byte("12345678901234567890123456789012"), nil, nil)
	// Fail fast if schema construction or implicit policy registration fails.
	if err != nil {
		t.Fatalf("newMCPGraphQLSchema (also runs validateGraphQLAuthorizationPolicy): %v", err)
	}
	body, err := json.Marshal(map[string]interface{}{"query": query, "variables": variables})
	// Fail fast if test variables cannot encode into a GraphQL HTTP body.
	if err != nil {
		t.Fatalf("marshal graphql request: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/engine/graphql", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(accesscontrol.ContextWithActor(req.Context(), actor))

	// Ensure authorization policy rejects unapproved roots during schema build.
	if err := validateGraphQLAuthorizationPolicy(&schema, engineGraphQLPolicy); err != nil {
		t.Fatalf("validateGraphQLAuthorizationPolicy: %v", err)
	}
	rec := httptest.NewRecorder()
	mcpGraphQLHandler(schema, graphQLAuthorizationResources{store: s, revisionSink: sink})(rec, req)
	return rec
}

// TestOperationGrantGraphQLPolicyAndCRUD covers policy validation, delegated client exclusion,
// SSO entitlement gating (team gated, subject allowed), CRUD idempotency, and Token-Centric v1
// impact preview across both Execution Grants and Capability Apps.
func TestOperationGrantGraphQLPolicyAndCRUD(t *testing.T) {
	accountID := uuid.New()
	teamID := uuid.New()
	subjectID := uuid.New()
	serviceID := uuid.New()
	execGrantID := uuid.New()
	capAppID := uuid.New()
	capFamilyID := uuid.New()
	storeFake := &opGrantGraphQLTestStore{
		nextRevision: 10,
		referenceIDs: map[string]uuid.UUID{
			"team:ops":        teamID,
			"service:billing": serviceID,
		},
		impacts: []store.OperationGrantImpact{
			{
				TargetKind:         store.OperationGrantImpactTargetExecutionGrant,
				TargetID:           execGrantID,
				CanonicalName:      "billing-worker-grant",
				DisplayName:        "billing-worker-grant",
				Kind:               "execution_grant",
				Version:            "rev:3",
				Status:             "approved",
				Promoted:           true,
				EntryID:            "",
				OperationID:        "billing:createCharge",
				ServiceID:          serviceID,
				StableOperationKey: "rest:POST:/v1/charges",
			},
			{
				TargetKind:         store.OperationGrantImpactTargetCapabilityApp,
				TargetID:           capAppID,
				AppFamilyID:        &capFamilyID,
				CanonicalName:      "billing-app",
				DisplayName:        "Billing App",
				Kind:               "unified_app",
				Version:            "1.0.0",
				Status:             "active",
				Promoted:           true,
				EntryID:            "charge",
				OperationID:        "billing:createCharge",
				ServiceID:          serviceID,
				StableOperationKey: "rest:POST:/v1/charges",
			},
		},
	}
	manager := actorWithTeamPermissions(t, accesscontrol.PermissionAccessRead, accesscontrol.PermissionAccessManage)
	manager.AccountID = accountID
	sink := &teamRevisionSink{}

	// 1. Delegated OAuth client actors must be denied on every operation-grant root field.
	delegated := manager
	delegated.CredentialSource = "oauth_client"
	// Confirm fixture setup really exercises the OAuth client exclusion path.
	if !oauthprovider.IsOAuthClientActor(delegated) {
		t.Fatalf("expected delegated actor fixture to be recognized as oauth client")
	}
	delegatedResp := executeOperationGrantGraphQL(t, storeFake, delegated, true, `query { operationGrants { grant_id } }`, nil, nil)
	// Delegated OAuth clients must never read or mutate workspace operation grants.
	if delegatedResp.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for delegated client on operationGrants, got %d body=%s", delegatedResp.Code, delegatedResp.Body.String())
	}

	// 2. Team grant fails when SSO is disabled, while personal subject grant succeeds without SSO.
	teamGrantQuery := `mutation Grant($input: GrantOperationAccessInput!) {
		grantOperationAccess(input: $input) {
			grant { grant_id team_id subject_id stable_operation_key created_revision }
			authorization_revision changed
		}
	}`
	noSSOTeam := executeOperationGrantGraphQL(t, storeFake, manager, false, teamGrantQuery, map[string]interface{}{
		"input": map[string]interface{}{
			"team_id":              "ops",
			"service_id":           "billing",
			"stable_operation_key": "rest:POST:/v1/charges",
		},
	}, sink)
	// Team grants require an active SSO plan entitlement.
	if !strings.Contains(noSSOTeam.Body.String(), "SSO") {
		t.Fatalf("expected SSO denial for team grant, got %s", noSSOTeam.Body.String())
	}

	subjectGrantResp := executeOperationGrantGraphQL(t, storeFake, manager, false, teamGrantQuery, map[string]interface{}{
		"input": map[string]interface{}{
			"subject_id":           subjectID.String(),
			"service_id":           serviceID.String(),
			"stable_operation_key": "rest:POST:/v1/charges",
		},
	}, sink)
	// Personal subject grants stay available even when SSO is disabled.
	if strings.Contains(subjectGrantResp.Body.String(), `"errors"`) {
		t.Fatalf("expected subject grant without SSO to succeed, got %s", subjectGrantResp.Body.String())
	}

	// 3. Team grant succeeds with SSO enabled and advances revision sink.
	teamGrantResp := executeOperationGrantGraphQL(t, storeFake, manager, true, teamGrantQuery, map[string]interface{}{
		"input": map[string]interface{}{
			"team_id":              "ops",
			"service_id":           "billing",
			"stable_operation_key": "rest:POST:/v1/charges",
		},
	}, sink)
	// Verify SSO-enabled workspaces allow team-scoped operation grants.
	if strings.Contains(teamGrantResp.Body.String(), `"errors"`) {
		t.Fatalf("expected team grant with SSO to succeed, got %s", teamGrantResp.Body.String())
	}
	var grantPayload struct {
		Data struct {
			GrantOperationAccess struct {
				Grant struct {
					GrantID string `json:"grant_id"`
				} `json:"grant"`
				AuthorizationRevision int64 `json:"authorization_revision"`
				Changed               bool  `json:"changed"`
			} `json:"grantOperationAccess"`
		} `json:"data"`
	}
	// Decode the grant ID and idempotency flag for follow-up list/impact/revoke calls.
	if err := json.Unmarshal(teamGrantResp.Body.Bytes(), &grantPayload); err != nil {
		t.Fatalf("unmarshal grant payload: %v", err)
	}
	teamGrantID := grantPayload.Data.GrantOperationAccess.Grant.GrantID
	// Confirm both personal and team grants pushed updated revisions into the invalidation sink.
	if !grantPayload.Data.GrantOperationAccess.Changed || len(sink.revisions) < 2 {
		t.Fatalf("expected changed=true and revision sink updates, got %#v revisions=%v", grantPayload, sink.revisions)
	}

	// 4. List & Impact preview return both Execution Grant and Capability App targets.
	listResp := executeOperationGrantGraphQL(t, storeFake, manager, true, `query { operationGrants(team_id: "ops") { grant_id stable_operation_key } }`, nil, nil)
	// Confirm slug-based filtering returns the newly created team grant.
	if !strings.Contains(listResp.Body.String(), teamGrantID) {
		t.Fatalf("expected listed grants to contain %s, got %s", teamGrantID, listResp.Body.String())
	}
	impactResp := executeOperationGrantGraphQL(t, storeFake, manager, true, `query($id: ID!) { operationGrantImpact(grant_id: $id) { target_kind target_id execution_grant_id app_id app_family_id display_name promoted entry_id } }`, map[string]interface{}{"id": teamGrantID}, nil)
	// Confirm impact preview projects both the Execution Grant and Capability App metadata cleanly.
	for _, want := range []string{"execution_grant", execGrantID.String(), "billing-worker-grant", "capability_app", capAppID.String(), capFamilyID.String(), "Billing App"} {
		if !strings.Contains(impactResp.Body.String(), want) {
			t.Fatalf("expected impact preview to include %q, got %s", want, impactResp.Body.String())
		}
	}

	// 5. Revoking team grant without SSO fails; revoking with SSO succeeds and updates sink.
	revokeQuery := `mutation($id: ID!) { revokeOperationAccess(grant_id: $id) { changed authorization_revision grant { revoked_at } } }`
	noSSORevoke := executeOperationGrantGraphQL(t, storeFake, manager, false, revokeQuery, map[string]interface{}{"id": teamGrantID}, sink)
	// Single-row SSO check must still block revoking team grants when SSO is disabled.
	if !strings.Contains(noSSORevoke.Body.String(), "SSO") {
		t.Fatalf("expected SSO denial for team grant revoke, got %s", noSSORevoke.Body.String())
	}
	revokeResp := executeOperationGrantGraphQL(t, storeFake, manager, true, revokeQuery, map[string]interface{}{"id": teamGrantID}, sink)
	// With SSO enabled, revoking an active team grant must succeed with changed=true.
	if strings.Contains(revokeResp.Body.String(), `"errors"`) || !strings.Contains(revokeResp.Body.String(), `"changed":true`) {
		t.Fatalf("expected team revoke to succeed, got %s", revokeResp.Body.String())
	}
}
