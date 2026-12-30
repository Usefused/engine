package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// publishedServiceAPITestStore implements store.Store, store.ServiceExtensionStore,
// teamSlugResolver, and store.WorkspaceServiceOwnerStore in memory for handler + GraphQL tests.
type publishedServiceAPITestStore struct {
	*workspaceTestStore
	teams         map[string]store.Team
	serviceOwners map[uuid.UUID]store.WorkspaceServiceOwner
	published     map[string]store.PublishedService
}

// newPublishedServiceAPITestStore initializes an isolated in-memory store for service extension tests.
func newPublishedServiceAPITestStore(accountID uuid.UUID) *publishedServiceAPITestStore {
	return &publishedServiceAPITestStore{
		workspaceTestStore: &workspaceTestStore{accountID: accountID, workspaceID: uuid.New()},
		teams:              make(map[string]store.Team),
		serviceOwners:      make(map[uuid.UUID]store.WorkspaceServiceOwner),
		published:          make(map[string]store.PublishedService),
	}
}

// VerifyWorkspaceOwner confirms the caller belongs to the singleton workspace owned by this store.
func (s *publishedServiceAPITestStore) VerifyWorkspaceOwner(_ context.Context, accountID uuid.UUID) error {
	// Reject mismatched workspace account IDs fail-closed.
	if accountID != s.accountID {
		return accesscontrol.ErrPolicyDenied
	}
	return nil
}

// GetTeamBySlug resolves a seeded team by slug or returns ErrTeamNotFound.
func (s *publishedServiceAPITestStore) GetTeamBySlug(_ context.Context, slug string) (store.Team, error) {
	team, ok := s.teams[slug]
	if !ok {
		return store.Team{}, store.ErrTeamNotFound
	}
	return team, nil
}

// ResolveWorkspaceServiceByRef satisfies WorkspaceServiceOwnerStore for unit test completeness.
func (s *publishedServiceAPITestStore) ResolveWorkspaceServiceByRef(_ context.Context, _ string) (*store.WorkspaceService, error) {
	return nil, store.ErrWorkspaceServiceNotFound
}

// GetWorkspaceServiceOwner fetches one seeded service ownership lock by service UUID.
func (s *publishedServiceAPITestStore) GetWorkspaceServiceOwner(_ context.Context, serviceID uuid.UUID) (*store.WorkspaceServiceOwner, error) {
	owner, ok := s.serviceOwners[serviceID]
	if !ok {
		return nil, store.ErrWorkspaceServiceNotFound
	}
	copied := owner
	return &copied, nil
}

// GetWorkspaceServiceOwners returns any seeded team ownership locks for requested service IDs.
func (s *publishedServiceAPITestStore) GetWorkspaceServiceOwners(_ context.Context, serviceIDs []uuid.UUID) (map[uuid.UUID]store.WorkspaceServiceOwner, error) {
	out := make(map[uuid.UUID]store.WorkspaceServiceOwner, len(serviceIDs))
	for _, id := range serviceIDs {
		if owner, ok := s.serviceOwners[id]; ok {
			out[id] = owner
		}
	}
	return out, nil
}

// SetWorkspaceServiceOwner satisfies WorkspaceServiceOwnerStore for unit test completeness.
func (s *publishedServiceAPITestStore) SetWorkspaceServiceOwner(_ context.Context, serviceID uuid.UUID, _ *string) (*store.WorkspaceServiceOwner, error) {
	owner := s.serviceOwners[serviceID]
	return &owner, nil
}

// ListActiveTeamIDsForSubject returns no extra memberships by default in these handler tests.
func (s *publishedServiceAPITestStore) ListActiveTeamIDsForSubject(_ context.Context, _ uuid.UUID) ([]uuid.UUID, error) {
	return []uuid.UUID{}, nil
}

var (
	_ store.WorkspaceServiceOwnerStore = (*publishedServiceAPITestStore)(nil)
	_ store.ServiceExtensionStore      = (*publishedServiceAPITestStore)(nil)
)

// PublishService persists an immutable published service or enforces idempotency/conflict/owner-lock rules.
func (s *publishedServiceAPITestStore) PublishService(_ context.Context, svc store.PublishedService) (*store.PublishedService, error) {
	if err := store.ValidatePublishedService(&svc); err != nil {
		return nil, err
	}
	// Mirror postgresStore's parent workspace service owner team enforcement.
	if owner, ok := s.serviceOwners[svc.ParentServiceID]; ok && owner.OwnerTeamID != nil {
		if svc.OwnerTeamID == nil || *svc.OwnerTeamID != *owner.OwnerTeamID {
			return nil, store.ErrPublishedServiceOwnerMismatch
		}
	}
	key := svc.ServiceRef + "@" + svc.Version
	if existing, exists := s.published[key]; exists {
		if !existing.MatchesIdempotent(svc) {
			return nil, store.ErrPublishedServiceConflict
		}
		copied := existing
		return &copied, nil
	}
	svc.CreatedAt = time.Now().UTC()
	s.published[key] = svc
	copied := svc
	return &copied, nil
}

// GetPublishedService fetches an exact (service_ref, version) entry from memory.
func (s *publishedServiceAPITestStore) GetPublishedService(_ context.Context, serviceRef, version string) (*store.PublishedService, error) {
	item, ok := s.published[strings.TrimSpace(serviceRef)+"@"+strings.TrimSpace(version)]
	if !ok {
		return nil, store.ErrPublishedServiceNotFound
	}
	copied := item
	return &copied, nil
}

// ListPublishedServices returns sorted published services filtered optionally by serviceRef.
func (s *publishedServiceAPITestStore) ListPublishedServices(_ context.Context, serviceRef string) ([]store.PublishedService, error) {
	ref := strings.TrimSpace(serviceRef)
	out := make([]store.PublishedService, 0, len(s.published))
	for _, item := range s.published {
		// Return all published services when no filter was provided; otherwise exact ref match.
		if ref == "" || item.ServiceRef == ref {
			out = append(out, item)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ServiceRef != out[j].ServiceRef {
			return out[i].ServiceRef < out[j].ServiceRef
		}
		return out[i].Version > out[j].Version
	})
	return out, nil
}

// ResolveLatestCompatiblePublishedService matches exact SemVer or caret/major constraints against memory.
func (s *publishedServiceAPITestStore) ResolveLatestCompatiblePublishedService(ctx context.Context, serviceRef, constraint string) (*store.PublishedService, error) {
	items, err := s.ListPublishedServices(ctx, serviceRef)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, store.ErrPublishedServiceNotFound
	}
	var matched []store.PublishedService
	for _, item := range items {
		ok, matchErr := store.MatchesSemverConstraint(item.Version, constraint)
		if matchErr != nil {
			return nil, matchErr
		}
		if ok {
			matched = append(matched, item)
		}
	}
	if len(matched) == 0 {
		return nil, store.ErrPublishedServiceNotFound
	}
	chosen, _ := store.SelectPublishedServiceForParent(matched, serviceRef)
	return chosen, nil
}

// ResolvePublishedServiceForParent selects the winning published service for a parent version in memory.
func (s *publishedServiceAPITestStore) ResolvePublishedServiceForParent(
	_ context.Context,
	parentServiceID, parentServiceVersionID uuid.UUID,
	serviceSlug string,
) (*store.PublishedService, error) {
	var candidates []store.PublishedService
	for _, item := range s.published {
		if item.ParentServiceID == parentServiceID && item.ParentServiceVersionID == parentServiceVersionID {
			candidates = append(candidates, item)
		}
	}
	chosen, ok := store.SelectPublishedServiceForParent(candidates, serviceSlug)
	if !ok {
		return nil, store.ErrPublishedServiceNotFound
	}
	return chosen, nil
}

// withTestControlActor injects an authenticated workspace actor with specific permissions onto req.
func withTestControlActor(t *testing.T, req *http.Request, accountID, workspaceID uuid.UUID, perms ...accesscontrol.Permission) *http.Request {
	t.Helper()
	actor := actorWithWorkspacePermissions(t, workspaceID, perms...)
	actor.AccountID = accountID
	actor.SubjectID = uuid.New()
	return req.WithContext(accesscontrol.ContextWithActor(req.Context(), actor))
}

// TestServiceExtensionsRESTMutationsAndGraphQLReads verifies POST /services/plan, POST /services/publish,
// parent workspace owner_team_id alignment, receipt verification, RBAC, absence of REST GET /services/published,
// and Engine GraphQL publishedServices / publishedService queries.
func TestServiceExtensionsRESTMutationsAndGraphQLReads(t *testing.T) {
	accountID := uuid.New()
	s := newPublishedServiceAPITestStore(accountID)
	teamBilling := store.Team{ID: uuid.New(), Name: "Billing", Slug: "team-billing", Status: store.TeamStatusActive}
	teamOther := store.Team{ID: uuid.New(), Name: "Other", Slug: "team-other", Status: store.TeamStatusActive}
	teamArchived := store.Team{ID: uuid.New(), Name: "Archived", Slug: "team-old", Status: store.TeamStatusArchived}
	s.teams[teamBilling.Slug] = teamBilling
	s.teams[teamOther.Slug] = teamOther
	s.teams[teamArchived.Slug] = teamArchived

	parentSvcID := uuid.New()
	parentVerID := uuid.New()
	// Lock parent workspace service to team-billing to test owner_team_id composition.
	s.serviceOwners[parentSvcID] = store.WorkspaceServiceOwner{
		ServiceID:     parentSvcID,
		OwnerTeamID:   &teamBilling.ID,
		OwnerTeamSlug: teamBilling.Slug,
	}

	router := chi.NewRouter()
	MountConfigRoutes(router, nil, s, nil, nil, nil)

	// 0. REST GET /services/published must NOT exist; all published service reads live on /engine/graphql.
	getReq := withTestControlActor(t, httptest.NewRequest(http.MethodGet, "/services/published", nil), accountID, s.workspaceID, accesscontrol.PermissionCatalogueRead)
	getRec := httptest.NewRecorder()
	router.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusNotFound && getRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /services/published status = %d, want 404 or 405 (reads belong on /engine/graphql)", getRec.Code)
	}

	basePayload := map[string]any{
		"service_ref":               "acme-billing-managed",
		"version":                   "1.0.0",
		"parent_service_id":         parentSvcID.String(),
		"parent_service_version_id": parentVerID.String(),
		"default_headers":           map[string]string{"X-Billing-Profile": "managed"},
		"timeout_ms":                15_000,
		"retry_attempts":            2,
		"cache_policy":              map[string]any{"ttlMs": 60_000, "scope": "tenant", "clearedBy": []string{"createRefund"}},
		"operation_policies": map[string]any{
			"getInvoice": map[string]any{
				"cache": map[string]any{"ttlMs": 300_000, "staleMs": 600_000, "scope": "global", "clearedBy": []string{"createRefund"}},
			},
		},
		"source_hash": "sha256:v100",
	}

	postJSON := func(path string, body any, perms ...accesscontrol.Permission) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req = withTestControlActor(t, req, accountID, s.workspaceID, perms...)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. Missing catalogue.manage permission is denied fail-closed on POST /services/plan.
	if rec := postJSON("/services/plan", basePayload, accesscontrol.PermissionCatalogueRead); rec.Code != http.StatusForbidden {
		t.Fatalf("plan without catalogue.manage = %d %s, want 403", rec.Code, rec.Body.String())
	}

	// 2. Conflicting owner_team against a team-locked parent workspace service fails with 409 Conflict.
	wrongTeamPayload := map[string]any{}
	for k, v := range basePayload {
		wrongTeamPayload[k] = v
	}
	wrongTeamPayload["owner_team"] = "team-other"
	if rec := postJSON("/services/plan", wrongTeamPayload, accesscontrol.PermissionCatalogueManage); rec.Code != http.StatusConflict {
		t.Fatalf("plan with mismatched owner_team = %d %s, want 409", rec.Code, rec.Body.String())
	}

	// 3. Omitting owner_team on a team-locked parent workspace service inherits team-billing cleanly.
	planRec := postJSON("/services/plan", basePayload, accesscontrol.PermissionCatalogueManage)
	if planRec.Code != http.StatusOK {
		t.Fatalf("POST /services/plan = %d %s, want 200", planRec.Code, planRec.Body.String())
	}
	var planResp map[string]any
	if err := json.Unmarshal(planRec.Body.Bytes(), &planResp); err != nil {
		t.Fatalf("decode plan response: %v", err)
	}
	if planResp["owner_type"] != "team" || planResp["owner_team"] != "team-billing" || planResp["noop"] != false {
		t.Fatalf("unexpected plan owner/noop: %#v", planResp)
	}
	planDigest, _ := planResp["plan_digest"].(string)
	if !strings.HasPrefix(planDigest, "sha256:") {
		t.Fatalf("expected sha256 plan_digest, got %q", planDigest)
	}

	// 4. POST /services/publish with drifted plan_digest fails with 409 Conflict.
	drifted := map[string]any{}
	for k, v := range basePayload {
		drifted[k] = v
	}
	drifted["plan_digest"] = "sha256:stale"
	if rec := postJSON("/services/publish", drifted, accesscontrol.PermissionCatalogueManage); rec.Code != http.StatusConflict {
		t.Fatalf("publish with drifted plan_digest = %d %s, want 409", rec.Code, rec.Body.String())
	}

	// 5. POST /services/publish with matching plan_digest persists 1.0.0 cleanly.
	publishPayload := map[string]any{}
	for k, v := range basePayload {
		publishPayload[k] = v
	}
	publishPayload["plan_digest"] = planDigest
	pubRec := postJSON("/services/publish", publishPayload, accesscontrol.PermissionCatalogueManage)
	if pubRec.Code != http.StatusOK {
		t.Fatalf("POST /services/publish = %d %s, want 200", pubRec.Code, pubRec.Body.String())
	}

	// 6. Publishing 1.2.0 and 2.0.0 enables SemVer range resolution over Engine GraphQL.
	for _, nextVer := range []struct{ ver, hash string }{{"1.2.0", "sha256:v120"}, {"2.0.0", "sha256:v200"}} {
		p := map[string]any{}
		for k, v := range basePayload {
			p[k] = v
		}
		p["version"] = nextVer.ver
		p["source_hash"] = nextVer.hash
		if rec := postJSON("/services/publish", p, accesscontrol.PermissionCatalogueManage); rec.Code != http.StatusOK {
			t.Fatalf("publish %s = %d %s", nextVer.ver, rec.Code, rec.Body.String())
		}
	}

	// 7. Engine GraphQL reads (/engine/graphql): verify RBAC, publishedServices list, and SemVer publishedService query.
	schema := authorizationTestSchema(t, s)
	gqlHandler := mcpGraphQLHandler(schema)
	runGQL := func(query string, perms ...accesscontrol.Permission) (int, map[string]any) {
		raw, _ := json.Marshal(map[string]any{"query": query})
		req := httptest.NewRequest(http.MethodPost, "/engine/graphql", bytes.NewReader(raw))
		req = withTestControlActor(t, req, accountID, s.workspaceID, perms...)
		rec := httptest.NewRecorder()
		gqlHandler(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	// Actor lacking catalogue.read must receive 403 Forbidden before hitting resolvers.
	if code, _ := runGQL(`query { publishedServices { service_ref version } }`, accesscontrol.PermissionWorkspaceRead); code != http.StatusForbidden {
		t.Fatalf("publishedServices without catalogue.read status = %d, want 403", code)
	}

	// Actor with catalogue.read lists all 3 versions via publishedServices.
	code, listOut := runGQL(`query { publishedServices(service_ref: "acme-billing-managed") { service_ref version owner_team_id timeout_ms cache_policy operation_policies } }`, accesscontrol.PermissionCatalogueRead)
	if code != http.StatusOK || listOut["errors"] != nil {
		t.Fatalf("publishedServices failed: code=%d out=%#v", code, listOut)
	}
	listData := listOut["data"].(map[string]any)["publishedServices"].([]any)
	if len(listData) != 3 {
		t.Fatalf("publishedServices count = %d, want 3", len(listData))
	}

	// publishedService resolves caret constraint "^1.0.0" to 1.2.0 (never crossing into 2.0.0).
	code, caretOut := runGQL(`query { publishedService(service_ref: "acme-billing-managed", version: "^1.0.0") { service_ref version owner_team_id } }`, accesscontrol.PermissionCatalogueRead)
	if code != http.StatusOK || caretOut["errors"] != nil {
		t.Fatalf("publishedService(^1.0.0) failed: code=%d out=%#v", code, caretOut)
	}
	caretItem := caretOut["data"].(map[string]any)["publishedService"].(map[string]any)
	if caretItem["version"] != "1.2.0" || caretItem["owner_team_id"] != teamBilling.ID.String() {
		t.Fatalf("publishedService(^1.0.0) = %#v, want 1.2.0 owned by team-billing", caretItem)
	}

	// Missing publishedService resolves cleanly to GraphQL null with zero errors.
	code, missingOut := runGQL(`query { publishedService(service_ref: "missing-svc") { version } }`, accesscontrol.PermissionCatalogueRead)
	if code != http.StatusOK || missingOut["errors"] != nil || missingOut["data"].(map[string]any)["publishedService"] != nil {
		t.Fatalf("publishedService(missing) = code=%d out=%#v, want null", code, missingOut)
	}
}

// cloneServicePayload makes a shallow top-level copy of a service plan/publish request map for table tests.
func cloneServicePayload(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// TestServiceExtensionsHeaderHardeningHTTP verifies direct HTTP POST /services/plan and
// POST /services/publish enforce full authoring-parity header validation fail-closed
// without echoing secret literals in HTTP error responses.
func TestServiceExtensionsHeaderHardeningHTTP(t *testing.T) {
	accountID := uuid.New()
	s := newPublishedServiceAPITestStore(accountID)
	teamBilling := store.Team{ID: uuid.New(), Name: "Billing", Slug: "team-billing", Status: store.TeamStatusActive}
	s.teams[teamBilling.Slug] = teamBilling

	parentSvcID := uuid.New()
	parentVerID := uuid.New()
	s.serviceOwners[parentSvcID] = store.WorkspaceServiceOwner{
		ServiceID:     parentSvcID,
		OwnerTeamID:   &teamBilling.ID,
		OwnerTeamSlug: teamBilling.Slug,
	}

	router := chi.NewRouter()
	MountConfigRoutes(router, nil, s, nil, nil, nil)

	postJSON := func(path string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req = withTestControlActor(t, req, accountID, s.workspaceID, accesscontrol.PermissionCatalogueManage)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	basePayload := map[string]any{
		"service_ref":               "acme-billing-hardened",
		"version":                   "1.0.0",
		"parent_service_id":         parentSvcID.String(),
		"parent_service_version_id": parentVerID.String(),
		"default_headers":           map[string]string{"X-Billing-Profile": "managed"},
		"dynamic_headers": map[string]string{
			"X-Region":   "${bucket.values.REGION}",
			"X-Custom":   "Bearer ${bucket.secrets.API_TOKEN}",
			"X-Cloud-Id": "${resource.cloudId}",
		},
		"source_hash": "sha256:hardened-v100",
	}

	// Valid static + allowlisted dynamic headers succeed on both plan and publish.
	if rec := postJSON("/services/plan", basePayload); rec.Code != http.StatusOK {
		t.Fatalf("valid POST /services/plan = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if rec := postJSON("/services/publish", basePayload); rec.Code != http.StatusOK {
		t.Fatalf("valid POST /services/publish = %d %s, want 200", rec.Code, rec.Body.String())
	}

	type headerRejectCase struct {
		name      string
		mutate    func(p map[string]any)
		secretVal string
	}
	cases := []headerRejectCase{
		{
			name:   "smuggling X-API-Key in default_headers",
			mutate: func(p map[string]any) { p["default_headers"] = map[string]string{"X-API-Key": "tag"} },
		},
		{
			name: "smuggling x-auth-token in dynamic_headers",
			mutate: func(p map[string]any) {
				p["dynamic_headers"] = map[string]string{"x-auth-token": "${bucket.secrets.TOK}"}
			},
		},
		{
			name: "smuggling X-Access-Token in op defaultHeaders",
			mutate: func(p map[string]any) {
				p["operation_policies"] = map[string]any{
					"getInvoice": map[string]any{"defaultHeaders": map[string]any{"X-Access-Token": "tag"}},
				}
			},
		},
		{
			name: "placeholder in static default_headers",
			mutate: func(p map[string]any) {
				p["default_headers"] = map[string]string{"X-Region": "${bucket.values.REGION}"}
			},
		},
		{
			name: "placeholder in static op defaultHeaders",
			mutate: func(p map[string]any) {
				p["operation_policies"] = map[string]any{
					"getInvoice": map[string]any{"defaultHeaders": map[string]any{"X-Region": "${resource.cloudId}"}},
				}
			},
		},
		{
			name:   "disallowed env template in dynamic_headers",
			mutate: func(p map[string]any) { p["dynamic_headers"] = map[string]string{"X-Env": "${env.SECRET}"} },
		},
		{
			name:   "disallowed bucket.env template in dynamic_headers",
			mutate: func(p map[string]any) { p["dynamic_headers"] = map[string]string{"X-Env": "${bucket.env.SECRET}"} },
		},
		{
			name:   "unclosed template in dynamic_headers",
			mutate: func(p map[string]any) { p["dynamic_headers"] = map[string]string{"X-Region": "${bucket.values.REGION"} },
		},
		{
			name: "mixed secret plus template in dynamic_headers",
			mutate: func(p map[string]any) {
				p["dynamic_headers"] = map[string]string{"X-Tok": "sk_live_51H234567890abcdef-${bucket.values.REGION}"}
			},
			secretVal: "sk_live_51H234567890abcdef",
		},
		{
			name: "case-insensitive duplicate keys in op defaultHeaders",
			mutate: func(p map[string]any) {
				p["operation_policies"] = map[string]any{
					"getInvoice": map[string]any{"defaultHeaders": map[string]any{"X-Tier": "gold", "x-tier": "silver"}},
				}
			},
		},
		{
			name: "case-insensitive duplicate keys in default_headers",
			mutate: func(p map[string]any) {
				p["default_headers"] = map[string]string{"X-Profile": "a", "x-profile": "b"}
			},
		},
		{
			name: "case-insensitive duplicate keys in dynamic_headers",
			mutate: func(p map[string]any) {
				p["dynamic_headers"] = map[string]string{"X-Region": "${bucket.values.A}", "x-region": "${bucket.values.B}"}
			},
		},
	}

	// Cover every inline secret pattern across default_headers, op defaultHeaders, and non-template dynamic_headers.
	secretPatterns := []struct {
		label string
		value string
	}{
		{"Bearer", "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9"},
		{"Basic", "Basic dXNlcjpwYXNzMTIz"},
		{"sk_live", "sk_live_51H234567890abcdef"},
		{"sk_test", "sk_test_51H234567890abcdef"},
		{"ghp", "ghp_1234567890abcdefghij1234"},
		{"gho", "gho_1234567890abcdefghij1234"},
		{"github_pat", "github_pat_11AAAAAA0_1234567890abcdef"},
		{"AKIA", "AKIAIOSFODNN7EXAMPLE"},
		{"ASIA", "ASIAIOSFODNN7EXAMPLE"},
		{"xoxb", "xoxb-1234567890-abcdef1234"},
		{"xoxp", "xoxp-1234567890-abcdef1234"},
		{"AIza", "AIzaSyDaGmWKa4JsXZ-HjGw7ISLn_3namBGewQe"},
		{"fused-tok", "fused-tok-abc123def4567890"},
		{"fused-sub", "fused-sub-abc123def4567890"},
	}
	for _, sp := range secretPatterns {
		val := sp.value
		cases = append(cases,
			headerRejectCase{
				name:      "secret " + sp.label + " in default_headers",
				mutate:    func(p map[string]any) { p["default_headers"] = map[string]string{"X-Custom": val} },
				secretVal: val,
			},
			headerRejectCase{
				name: "secret " + sp.label + " in op defaultHeaders",
				mutate: func(p map[string]any) {
					p["operation_policies"] = map[string]any{
						"getInvoice": map[string]any{"defaultHeaders": map[string]any{"X-Custom": val}},
					}
				},
				secretVal: val,
			},
			headerRejectCase{
				name:      "non-template secret " + sp.label + " in dynamic_headers",
				mutate:    func(p map[string]any) { p["dynamic_headers"] = map[string]string{"X-Custom": val} },
				secretVal: val,
			},
		)
	}

	for _, tc := range cases {
		for _, endpoint := range []string{"/services/plan", "/services/publish"} {
			payload := cloneServicePayload(basePayload)
			payload["version"] = "1.0.1"
			payload["source_hash"] = "sha256:reject-" + tc.name
			tc.mutate(payload)
			rec := postJSON(endpoint, payload)
			// Every forbidden header configuration must fail closed with 400 Bad Request.
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s (%s): status=%d body=%s, want 400", endpoint, tc.name, rec.Code, rec.Body.String())
			}
			// Error bodies must never reflect raw secret literals back to callers or logs.
			if tc.secretVal != "" && strings.Contains(rec.Body.String(), tc.secretVal) {
				t.Fatalf("%s (%s): error response leaked secret literal: %s", endpoint, tc.name, rec.Body.String())
			}
		}
	}
}
