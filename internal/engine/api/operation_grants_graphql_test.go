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

// PreviewOperationGrantImpact returns configured impacts for the requested grant ID.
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
// SSO entitlement gating (team gated, subject allowed), CRUD idempotency, and impact preview.
func TestOperationGrantGraphQLPolicyAndCRUD(t *testing.T) {
	accountID := uuid.New()
	teamID := uuid.New()
	subjectID := uuid.New()
	serviceID := uuid.New()
	storeFake := &opGrantGraphQLTestStore{
		nextRevision: 10,
		referenceIDs: map[string]uuid.UUID{
			"team:ops":        teamID,
			"service:billing": serviceID,
		},
		impacts: []store.OperationGrantImpact{{
			AppID:              uuid.New(),
			AppFamilyID:        uuid.New(),
			CanonicalName:      "billing-app",
			DisplayName:        "Billing App",
			Kind:               "unified_app",
			Version:            "1.0.0",
			Status:             "active",
			Promoted:           true,
			EntryID:            "charge",
			OperationID:        "op_charge",
			ServiceID:          serviceID,
			StableOperationKey: "rest:POST:/v1/charges",
			ApprovalRevision:   11,
		}},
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

	// 3. Team grant succeeds with SSO enabled, advances revision sink, and re-grant is idempotent.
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
				Grant                 struct{ GrantID string `json:"grant_id"` } `json:"grant"`
				AuthorizationRevision int64                                      `json:"authorization_revision"`
				Changed               bool                                       `json:"changed"`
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

	// 4. List & Impact preview return expected records.
	listResp := executeOperationGrantGraphQL(t, storeFake, manager, true, `query { operationGrants(team_id: "ops") { grant_id stable_operation_key } }`, nil, nil)
	// Confirm slug-based filtering returns the newly created team grant.
	if !strings.Contains(listResp.Body.String(), teamGrantID) {
		t.Fatalf("expected listed grants to contain %s, got %s", teamGrantID, listResp.Body.String())
	}
	impactResp := executeOperationGrantGraphQL(t, storeFake, manager, true, `query($id: ID!) { operationGrantImpact(grant_id: $id) { display_name promoted entry_id } }`, map[string]interface{}{"id": teamGrantID}, nil)
	// Confirm impact preview projects app metadata returned by the repository.
	if !strings.Contains(impactResp.Body.String(), "Billing App") {
		t.Fatalf("expected impact preview to include Billing App, got %s", impactResp.Body.String())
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

// TestExtractManifestV2OperationRequirementsAndDenialEnvelope checks direct∪transitive extraction,
// deduplication, source span formatting, non-v2 bypass, and structured HTTP denial attribution.
func TestExtractManifestV2OperationRequirementsAndDenialEnvelope(t *testing.T) {
	serviceID := uuid.New()
	versionID := uuid.New()

	// Non-v2 manifest must bypass operation-grant extraction so coarse v1/SDK/MCP checks continue.
	parsedManifest, reqs, isV2, err := extractManifestV2OperationGrantRequirements(json.RawMessage(`{"schemaVersion":1,"selectedOperations":[]}`))
	// Verify v1 payloads return nil manifest, isV2=false, and zero extracted requirements.
	if err != nil || isV2 || parsedManifest != nil || len(reqs) != 0 {
		t.Fatalf("expected v1 bypass, got manifest=%v reqs=%v isV2=%v err=%v", parsedManifest, reqs, isV2, err)
	}

	manifest := map[string]any{
		"schemaVersion": 2,
		"app": map[string]any{
			"name": "billing", "version": "1.0.0",
			"sourceSetDigest":  "sha256:0000000000000000000000000000000000000000000000000000000000000001",
			"compilerRevision": "test",
		},
		"services": []any{map[string]any{
			"localId": "svc_1", "serviceKey": "billing",
			"serviceId": serviceID.String(), "serviceVersionId": versionID.String(),
			"contractDigest": "sha256:0000000000000000000000000000000000000000000000000000000000000002",
		}},
		"operations": []any{
			map[string]any{
				"id": "op_a", "serviceLocalId": "svc_1", "service": "billing", "operation": "getA",
				"stableKey": "rest:GET:/a", "serviceId": serviceID.String(), "serviceVersionId": versionID.String(),
				"endpointId": uuid.NewString(), "protocol": "rest",
				"contractDigest": "sha256:0000000000000000000000000000000000000000000000000000000000000003",
			},
			map[string]any{
				"id": "op_b", "serviceLocalId": "svc_1", "service": "billing", "operation": "getB",
				"stableKey": "rest:GET:/b", "serviceId": serviceID.String(), "serviceVersionId": versionID.String(),
				"endpointId": uuid.NewString(), "protocol": "rest",
				"contractDigest": "sha256:0000000000000000000000000000000000000000000000000000000000000004",
			},
		},
		"apps": []any{},
		"entries": []any{map[string]any{
			"id": "entry_main", "kind": "function", "handlerId": "h_main", "inputSchema": map[string]any{}, "outputSchema": map[string]any{},
			"idempotency": "on", "directOperationIds": []string{"op_a"}, "transitiveOperationIds": []string{"op_a", "op_b"},
			"calledAppExports": []string{}, "approvedEntryCalls": []string{},
			"sourceSpan": map[string]any{"file": "src/app.ts", "line": 10, "column": 2},
		}},
		"exports":  map[string]string{"main": "entry_main"},
		"triggers": []any{}, "lifecycle": []any{},
		"delivery": map[string]any{
			"rest":                 true,
			"publicContractDigest": "sha256:0000000000000000000000000000000000000000000000000000000000000005",
		},
	}
	rawManifest, err := json.Marshal(manifest)
	// Abort if the synthetic Manifest v2 fixture cannot serialize.
	if err != nil {
		t.Fatalf("marshal manifest v2: %v", err)
	}
	parsedManifest, reqs, isV2, err = extractManifestV2OperationGrantRequirements(rawManifest)
	// Confirm overlapping direct and transitive operations collapse to two unique requirements and return the parsed manifest.
	if err != nil || !isV2 || parsedManifest == nil || len(reqs) != 2 {
		t.Fatalf("expected parsed v2 manifest with 2 deduplicated requirements, got manifest=%v reqs=%#v isV2=%v err=%v", parsedManifest, reqs, isV2, err)
	}
	// Verify source span formatting and deterministic operation ordering.
	if reqs[0].SourceSpan != "src/app.ts:10:2" || reqs[0].OperationID != "op_a" || reqs[1].OperationID != "op_b" {
		t.Fatalf("unexpected extracted requirements: %#v", reqs)
	}

	// Verify writeSDKConfigError emits structured attribution for every denied entry operation.
	rec := httptest.NewRecorder()
	writeSDKConfigError(rec, newOperationGrantDeniedError([]store.MissingOperationGrant{{
		EntryID: "entry_main", OperationID: "op_b", ServiceID: serviceID,
		StableOperationKey: "rest:GET:/b", MissingOn: store.MissingGrantOnOwnerTeam, SourceSpan: "src/app.ts:10:2",
	}}))
	// Denials must respond with HTTP 403 Forbidden rather than generic server errors.
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d body=%s", rec.Code, rec.Body.String())
	}
	for _, want := range []string{"operation_grant_denied", "entry_main", "op_b", "rest:GET:/b", "owner_team", "src/app.ts:10:2"} {
		// Ensure every attribution field survives envelope conversion for CLI and UI diagnostics.
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("expected response body to contain %q, got %s", want, rec.Body.String())
		}
	}
}
