package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// approvalTestStore is a thread-safe in-memory double implementing workspace service ownership,
// Capability App family ownership, Capability App catalog snapshots, and team lookups.
type approvalTestStore struct {
	*inMemoryExecutionTokenStore
	mu                sync.Mutex
	workspaceServices map[uuid.UUID]store.WorkspaceService
	serviceOwners     map[uuid.UUID]*uuid.UUID
	appFamilies       map[uuid.UUID]store.AppFamilyOwner
	teams             map[uuid.UUID]store.Team
	memberships       map[uuid.UUID]map[uuid.UUID]bool // subjectID -> teamID -> active
	capabilityApps    []sandbox.CapabilityAppSnapshot
}

var (
	_ store.WorkspaceServiceOwnerStore  = (*approvalTestStore)(nil)
	_ store.AppFamilyOwnerStore         = (*approvalTestStore)(nil)
	_ store.TeamRepository              = (*approvalTestStore)(nil)
	_ sandbox.CapabilityAppCatalogStore = (*approvalTestStore)(nil)
)

// newApprovalTestStore initializes a clean in-memory approval workflow fixture with one default bucket.
func newApprovalTestStore(defaultBucket store.Bucket) *approvalTestStore {
	return &approvalTestStore{
		inMemoryExecutionTokenStore: newInMemoryExecutionTokenStore(defaultBucket),
		workspaceServices:           map[uuid.UUID]store.WorkspaceService{},
		serviceOwners:               map[uuid.UUID]*uuid.UUID{},
		appFamilies:                 map[uuid.UUID]store.AppFamilyOwner{},
		teams:                       map[uuid.UUID]store.Team{},
		memberships:                 map[uuid.UUID]map[uuid.UUID]bool{},
	}
}

// seedService registers an active workspace service with an optional initial owning team.
func (s *approvalTestStore) seedService(id uuid.UUID, slug string, ownerTeamID *uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.workspaceServices[id] = store.WorkspaceService{
		ID:          uuid.New(),
		ServiceID:   id,
		ServiceSlug: slug,
		ServiceName: slug,
	}
	s.serviceOwners[id] = ownerTeamID
	s.inMemoryExecutionTokenStore.registerService(id, slug)
}

// seedAppFamily registers a Capability App family snapshot and its optional owning team for approval tests.
func (s *approvalTestStore) seedAppFamily(snapshot sandbox.CapabilityAppSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	owner := store.AppFamilyOwner{
		AppFamilyID: snapshot.AppFamilyID,
		AppSlug:     snapshot.Slug,
	}
	// Copy optional owning team ID and enrich slug/name when the team is already seeded.
	if snapshot.OwnerTeamID != nil && *snapshot.OwnerTeamID != uuid.Nil {
		copied := *snapshot.OwnerTeamID
		owner.OwnerTeamID = &copied
		if team, ok := s.teams[copied]; ok {
			owner.OwnerTeamSlug = team.Slug
			owner.OwnerTeamName = team.Name
		}
	}
	s.appFamilies[snapshot.AppFamilyID] = owner
	// Replace an existing snapshot for the same family ID so test updates stay idempotent.
	for i := range s.capabilityApps {
		if s.capabilityApps[i].AppFamilyID == snapshot.AppFamilyID {
			s.capabilityApps[i] = snapshot
			return
		}
	}
	s.capabilityApps = append(s.capabilityApps, snapshot)
}

// setAppFamilyOwner updates the owning team of a seeded Capability App family to simulate ownership drift.
func (s *approvalTestStore) setAppFamilyOwner(familyID uuid.UUID, ownerTeamID *uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if owner, ok := s.appFamilies[familyID]; ok {
		owner.OwnerTeamID = nil
		owner.OwnerTeamSlug = ""
		owner.OwnerTeamName = ""
		// Copy the new owning team when non-nil and keep snapshot ownership synchronized.
		if ownerTeamID != nil && *ownerTeamID != uuid.Nil {
			copied := *ownerTeamID
			owner.OwnerTeamID = &copied
			if team, exists := s.teams[copied]; exists {
				owner.OwnerTeamSlug = team.Slug
				owner.OwnerTeamName = team.Name
			}
		}
		s.appFamilies[familyID] = owner
	}
	for i := range s.capabilityApps {
		if s.capabilityApps[i].AppFamilyID == familyID {
			s.capabilityApps[i].OwnerTeamID = ownerTeamID
		}
	}
}

// seedTeam registers an active or archived workspace team.
func (s *approvalTestStore) seedTeam(team store.Team) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.teams[team.ID] = team
}

// seedMembership marks subjectID as an active member of teamID.
func (s *approvalTestStore) seedMembership(subjectID, teamID uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Lazily initialize subject membership map on first assignment.
	if s.memberships[subjectID] == nil {
		s.memberships[subjectID] = map[uuid.UUID]bool{}
	}
	s.memberships[subjectID][teamID] = true
}

// ListWorkspaceServices returns all seeded workspace services for dependency resolution.
func (s *approvalTestStore) ListWorkspaceServices(_ context.Context, _ []string) ([]store.WorkspaceService, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]store.WorkspaceService, 0, len(s.workspaceServices))
	for _, svc := range s.workspaceServices {
		out = append(out, svc)
	}
	return out, nil
}

// ListWorkspaceServiceVersionsForServices returns an empty version map for dependency tests.
func (s *approvalTestStore) ListWorkspaceServiceVersionsForServices(_ context.Context, _ []uuid.UUID) (map[uuid.UUID][]store.WorkspaceServiceVersion, error) {
	return map[uuid.UUID][]store.WorkspaceServiceVersion{}, nil
}

// ListCapabilityApps returns all seeded Capability App snapshots.
func (s *approvalTestStore) ListCapabilityApps(_ context.Context) ([]sandbox.CapabilityAppSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sandbox.CapabilityAppSnapshot(nil), s.capabilityApps...), nil
}

// ResolveAppFamilyByRef resolves a seeded Capability App family by UUID or case-insensitive canonical slug.
func (s *approvalTestStore) ResolveAppFamilyByRef(_ context.Context, ref string) (*store.AppFamilyOwner, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	trimmed := strings.TrimSpace(ref)
	// Reject blank Capability App references fail-closed.
	if trimmed == "" {
		return nil, store.ErrAppFamilyNotFound
	}
	if parsed, err := uuid.Parse(trimmed); err == nil {
		if owner, ok := s.appFamilies[parsed]; ok {
			copied := s.enrichAppOwnerLocked(owner)
			return &copied, nil
		}
		return nil, store.ErrAppFamilyNotFound
	}
	for _, owner := range s.appFamilies {
		// Match canonical app slug case-insensitively.
		if strings.EqualFold(owner.AppSlug, trimmed) {
			copied := s.enrichAppOwnerLocked(owner)
			return &copied, nil
		}
	}
	return nil, store.ErrAppFamilyNotFound
}

// GetAppFamilyOwners returns ownership metadata for a batch of Capability App family UUIDs.
func (s *approvalTestStore) GetAppFamilyOwners(_ context.Context, familyIDs []uuid.UUID) (map[uuid.UUID]store.AppFamilyOwner, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[uuid.UUID]store.AppFamilyOwner, len(familyIDs))
	for _, id := range familyIDs {
		if owner, ok := s.appFamilies[id]; ok {
			out[id] = s.enrichAppOwnerLocked(owner)
		}
	}
	return out, nil
}

// enrichAppOwnerLocked attaches current team slug and name to an AppFamilyOwner copy while s.mu is held.
func (s *approvalTestStore) enrichAppOwnerLocked(owner store.AppFamilyOwner) store.AppFamilyOwner {
	copied := owner
	// Populate team metadata from seeded teams when an owning team is set.
	if owner.OwnerTeamID != nil && *owner.OwnerTeamID != uuid.Nil {
		id := *owner.OwnerTeamID
		copied.OwnerTeamID = &id
		if team, ok := s.teams[id]; ok {
			copied.OwnerTeamSlug = team.Slug
			copied.OwnerTeamName = team.Name
		}
	}
	return copied
}

// ResolveWorkspaceServiceByRef resolves UUID, exact lowercase slug, or unambiguous "@provider/<slug>" suffix.
func (s *approvalTestStore) ResolveWorkspaceServiceByRef(_ context.Context, ref string) (*store.WorkspaceService, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	trimmed := strings.TrimSpace(ref)
	// Reject blank service references fail-closed.
	if trimmed == "" {
		return nil, store.ErrWorkspaceServiceNotFound
	}
	if parsed, err := uuid.Parse(trimmed); err == nil {
		svc, ok := s.workspaceServices[parsed]
		if !ok {
			return nil, store.ErrWorkspaceServiceNotFound
		}
		return &svc, nil
	}
	lowered := strings.ToLower(trimmed)
	var exact, suffix []store.WorkspaceService
	for _, svc := range s.workspaceServices {
		slug := strings.ToLower(svc.ServiceSlug)
		if slug == lowered {
			exact = append(exact, svc)
			continue
		}
		if strings.HasPrefix(slug, "@") {
			if _, bare, ok := strings.Cut(slug, "/"); ok && bare == lowered {
				suffix = append(suffix, svc)
			}
		}
	}
	if len(exact) == 1 {
		return &exact[0], nil
	}
	if len(exact) > 1 || len(suffix) > 1 {
		return nil, store.ErrWorkspaceServiceRefAmbiguous
	}
	if len(suffix) == 1 {
		return &suffix[0], nil
	}
	return nil, store.ErrWorkspaceServiceNotFound
}

// GetWorkspaceServiceOwner returns current team ownership metadata for serviceID.
func (s *approvalTestStore) GetWorkspaceServiceOwner(_ context.Context, serviceID uuid.UUID) (*store.WorkspaceServiceOwner, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ownerForLocked(serviceID)
}

// ownerForLocked computes WorkspaceServiceOwner while s.mu is held.
func (s *approvalTestStore) ownerForLocked(serviceID uuid.UUID) (*store.WorkspaceServiceOwner, error) {
	svc, ok := s.workspaceServices[serviceID]
	if !ok {
		return nil, store.ErrWorkspaceServiceNotFound
	}
	out := &store.WorkspaceServiceOwner{
		ServiceID:   svc.ServiceID,
		ServiceSlug: svc.ServiceSlug,
	}
	if ownerID := s.serviceOwners[serviceID]; ownerID != nil {
		copied := *ownerID
		out.OwnerTeamID = &copied
		if team, exists := s.teams[copied]; exists {
			out.OwnerTeamSlug = team.Slug
			out.OwnerTeamName = team.Name
		}
	}
	return out, nil
}

// SetWorkspaceServiceOwner updates or clears owner_team_id after verifying team activity.
func (s *approvalTestStore) SetWorkspaceServiceOwner(_ context.Context, serviceID uuid.UUID, teamRef *string) (*store.WorkspaceServiceOwner, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.workspaceServices[serviceID]; !ok {
		return nil, store.ErrWorkspaceServiceNotFound
	}
	if teamRef == nil {
		s.serviceOwners[serviceID] = nil
		return s.ownerForLocked(serviceID)
	}
	team, err := s.findTeamLocked(*teamRef)
	if err != nil {
		return nil, err
	}
	if team.Status != store.TeamStatusActive {
		return nil, store.ErrTeamArchived
	}
	copied := team.ID
	s.serviceOwners[serviceID] = &copied
	return s.ownerForLocked(serviceID)
}

// findTeamLocked locates a seeded team by UUID or case-insensitive slug.
func (s *approvalTestStore) findTeamLocked(ref string) (store.Team, error) {
	trimmed := strings.TrimSpace(ref)
	if parsed, err := uuid.Parse(trimmed); err == nil {
		team, ok := s.teams[parsed]
		if !ok {
			return store.Team{}, store.ErrTeamNotFound
		}
		return team, nil
	}
	for _, team := range s.teams {
		if strings.EqualFold(team.Slug, trimmed) {
			return team, nil
		}
	}
	return store.Team{}, store.ErrTeamNotFound
}

// GetWorkspaceServiceOwners returns ownership metadata for a batch of service IDs.
func (s *approvalTestStore) GetWorkspaceServiceOwners(_ context.Context, serviceIDs []uuid.UUID) (map[uuid.UUID]store.WorkspaceServiceOwner, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[uuid.UUID]store.WorkspaceServiceOwner, len(serviceIDs))
	for _, id := range serviceIDs {
		if owner, err := s.ownerForLocked(id); err == nil {
			out[id] = *owner
		}
	}
	return out, nil
}

// ListActiveTeamIDsForSubject returns active teams for subjectID.
func (s *approvalTestStore) ListActiveTeamIDsForSubject(_ context.Context, subjectID uuid.UUID) ([]uuid.UUID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]uuid.UUID, 0)
	for teamID, active := range s.memberships[subjectID] {
		if !active {
			continue
		}
		if team, ok := s.teams[teamID]; ok && team.Status == store.TeamStatusActive {
			out = append(out, teamID)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out, nil
}

// GetTeam looks up a team by UUID for decision/filter resolution.
func (s *approvalTestStore) GetTeam(_ context.Context, id uuid.UUID) (store.Team, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	team, ok := s.teams[id]
	if !ok {
		return store.Team{}, store.ErrTeamNotFound
	}
	return team, nil
}

// GetTeamBySlug looks up a team by slug for decision/filter resolution.
func (s *approvalTestStore) GetTeamBySlug(_ context.Context, slug string) (store.Team, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.findTeamLocked(slug)
}

// CreateTeam is a no-op stub satisfying store.TeamRepository in approval handler tests.
func (s *approvalTestStore) CreateTeam(context.Context, store.TeamMutation) (store.TeamMutationResult, error) {
	return store.TeamMutationResult{}, nil
}

// ListTeams is a no-op stub satisfying store.TeamRepository in approval handler tests.
func (s *approvalTestStore) ListTeams(context.Context, store.TeamListOptions) ([]store.Team, int, error) {
	return nil, 0, nil
}

// UpdateTeam is a no-op stub satisfying store.TeamRepository in approval handler tests.
func (s *approvalTestStore) UpdateTeam(context.Context, uuid.UUID, store.TeamPatch) (store.TeamMutationResult, error) {
	return store.TeamMutationResult{}, nil
}

// ArchiveTeam is a no-op stub satisfying store.TeamRepository in approval handler tests.
func (s *approvalTestStore) ArchiveTeam(context.Context, uuid.UUID, store.MutationActor) (store.TeamMutationResult, error) {
	return store.TeamMutationResult{}, nil
}

// AddTeamBinding is a no-op stub satisfying store.TeamRepository in approval handler tests.
func (s *approvalTestStore) AddTeamBinding(context.Context, store.TeamBindingMutation) (store.TeamBindingMutationResult, error) {
	return store.TeamBindingMutationResult{}, nil
}

// RemoveTeamBinding is a no-op stub satisfying store.TeamRepository in approval handler tests.
func (s *approvalTestStore) RemoveTeamBinding(context.Context, store.TeamBindingMutation) (store.TeamBindingMutationResult, error) {
	return store.TeamBindingMutationResult{}, nil
}

// ClearTeamWorkspaceRole is a no-op stub satisfying store.TeamRepository in approval handler tests.
func (s *approvalTestStore) ClearTeamWorkspaceRole(context.Context, uuid.UUID, uuid.UUID, store.MutationActor) (store.TeamBindingMutationResult, error) {
	return store.TeamBindingMutationResult{}, nil
}

// testActorWithGrants builds an authenticated Actor with explicit RBAC grants for approval tests.
func testActorWithGrants(t *testing.T, kind accesscontrol.SubjectKind, workspaceID, subjectID uuid.UUID, displayName string, grants ...accesscontrol.Grant) accesscontrol.Actor {
	t.Helper()
	snapshot, err := accesscontrol.NewAuthorizationSnapshot(1, grants...)
	if err != nil {
		t.Fatalf("NewAuthorizationSnapshot: %v", err)
	}
	return accesscontrol.Actor{
		AccountID:     uuid.New(),
		WorkspaceID:   workspaceID,
		SubjectID:     subjectID,
		DisplayName:   displayName,
		Kind:          kind,
		Authorization: snapshot,
	}
}

// reqWithActor attaches actor to an HTTP request for handler invocation.
func reqWithActor(req *http.Request, actor accesscontrol.Actor) *http.Request {
	return req.WithContext(accesscontrol.ContextWithActor(req.Context(), actor))
}

// mustTestCapabilityManifest creates a valid v1 Capability App manifest JSON payload for API tests.
func mustTestCapabilityManifest(t *testing.T, appName, version string, entries map[string][]string) json.RawMessage {
	t.Helper()
	entryDocs := make(map[string]any, len(entries))
	for name, ops := range entries {
		entryDocs[name] = map[string]any{
			"idempotency":  "on",
			"inputSchema":  map[string]any{"type": "object"},
			"outputSchema": map[string]any{"type": "object"},
			"operations":   ops,
		}
	}
	raw, err := json.Marshal(map[string]any{
		"schemaVersion": 1,
		"kind":          "capability_app",
		"app":           map[string]any{"name": appName, "version": version},
		"entries":       entryDocs,
	})
	if err != nil {
		t.Fatalf("marshal capability manifest: %v", err)
	}
	return raw
}

// TestServiceOwnerReadEndpointAndRBAC verifies Engine GraphQL workspaceServiceOwner across
// UUID/slug resolution and least-privilege RBAC without existence oracles.
func TestServiceOwnerReadEndpointAndRBAC(t *testing.T) {
	workspaceID := uuid.New()
	defaultBucket := store.Bucket{ID: uuid.New(), Name: "default", IsDefault: true}
	st := newApprovalTestStore(defaultBucket)

	stripeID := uuid.New()
	activeTeam := store.Team{ID: uuid.New(), Name: "Billing Team", Slug: "team-billing", Status: store.TeamStatusActive}
	st.seedTeam(activeTeam)
	st.seedService(stripeID, "@acme/stripe", &activeTeam.ID)

	router := chi.NewRouter()
	// Mount Engine GraphQL where control-plane service ownership reads live.
	if err := MountMCPGraphQLRoute(router, nil, st, nil, nil, nil, "", nil, nil); err != nil {
		t.Fatalf("MountMCPGraphQLRoute: %v", err)
	}

	reader := testActorWithGrants(t, accesscontrol.SubjectUser, workspaceID, uuid.New(), "Service Reader",
		accesscontrol.Grant{Permission: accesscontrol.PermissionServiceRead, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceService, ID: stripeID}},
	)
	viewer := testActorWithGrants(t, accesscontrol.SubjectUser, workspaceID, uuid.New(), "Viewer",
		accesscontrol.Grant{Permission: accesscontrol.PermissionWorkspaceRead, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}},
	)

	queryOwner := func(actor accesscontrol.Actor, ref string) (int, map[string]any) {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{
			"query":     `query($ref: String!) { workspaceServiceOwner(service_id: $ref) { service_id service_slug owner_team_id owner_team_slug owner_team_name } }`,
			"variables": map[string]any{"ref": ref},
		})
		rec := httptest.NewRecorder()
		req := reqWithActor(httptest.NewRequest(http.MethodPost, "/engine/graphql", strings.NewReader(string(payload))), actor)
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	// 1. Unauthorized viewer gets forbidden errors on both existing and nonexistent slugs (no existence oracle).
	for _, ref := range []string{"stripe", "no-such-service"} {
		code, out := queryOwner(viewer, ref)
		errs, _ := out["errors"].([]any)
		// Unauthorized callers must receive a GraphQL forbidden error identically for present and absent services.
		if code != http.StatusOK || len(errs) == 0 {
			t.Fatalf("viewer workspaceServiceOwner(%s) = %d %#v, want GraphQL forbidden error", ref, code, out)
		}
	}

	// 2. Service reader can query by bare suffix slug and UUID and inspect the owning team metadata.
	for _, ref := range []string{"stripe", stripeID.String()} {
		code, out := queryOwner(reader, ref)
		if code != http.StatusOK || out["errors"] != nil {
			t.Fatalf("reader workspaceServiceOwner(%s) = %d %#v, want data without errors", ref, code, out)
		}
		data, _ := out["data"].(map[string]any)
		owner, _ := data["workspaceServiceOwner"].(map[string]any)
		// Returned metadata must match the seeded service UUID and active team ownership.
		if owner == nil || owner["service_id"] != stripeID.String() || owner["owner_team_id"] != activeTeam.ID.String() || owner["owner_team_slug"] != "team-billing" || owner["owner_team_name"] != "Billing Team" {
			t.Fatalf("unexpected locked owner response: %#v", owner)
		}
	}

	// 3. Resource-scoped reader must NOT distinguish missing slugs from unauthorized services, while workspace-wide service.read gets null.
	code, scopedMissing := queryOwner(reader, "no-such-service")
	if errs, _ := scopedMissing["errors"].([]any); code != http.StatusOK || len(errs) == 0 {
		t.Fatalf("resource-scoped reader workspaceServiceOwner(missing) = %d %#v, want forbidden error", code, scopedMissing)
	}
	workspaceReader := testActorWithGrants(t, accesscontrol.SubjectUser, workspaceID, uuid.New(), "Workspace Service Reader",
		accesscontrol.Grant{Permission: accesscontrol.PermissionServiceRead, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}},
	)
	code, missingOut := queryOwner(workspaceReader, "no-such-service")
	if code != http.StatusOK || missingOut["errors"] != nil {
		t.Fatalf("workspace reader workspaceServiceOwner(missing) = %d %#v", code, missingOut)
	}
	if data, _ := missingOut["data"].(map[string]any); data["workspaceServiceOwner"] != nil {
		t.Fatalf("workspace reader workspaceServiceOwner(missing) = %#v, want nil", data["workspaceServiceOwner"])
	}
}
