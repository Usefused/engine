package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// doTestJSON executes an HTTP request with optional X-API-Key or Bearer token and returns status and body.
func doTestJSON(t *testing.T, client *http.Client, method, url, apiKey, bearer string, body any) (int, []byte) {
	t.Helper()
	var reader io.Reader
	// Marshal body only when provided so bodyless GET/DELETE requests omit Content-Type and body.
	if body != nil {
		raw, err := json.Marshal(body)
		// Abort immediately if the test request payload fails JSON serialization.
		if err != nil {
			t.Fatalf("marshal %s %s body: %v", method, url, err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, reader)
	// Abort if the test HTTP request cannot be constructed from the supplied method or URL.
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, url, err)
	}
	// Set Content-Type only when sending a serialized JSON request body.
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// Attach the management API key for control-plane Engine endpoints.
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	// Attach the app execution bearer token for runtime execution and MCP endpoints.
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := client.Do(req)
	// Fail immediately on transport errors against the in-process httptest Engine server.
	if err != nil {
		t.Fatalf("do %s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	// Surface response-stream read failures rather than decoding truncated JSON bodies.
	if err != nil {
		t.Fatalf("read %s %s response: %v", method, url, err)
	}
	return resp.StatusCode, data
}

// promoteE2EApp promotes appID as the active traffic target using optimistic concurrency on
// expectedActiveAppID and returns the raw HTTP response body for callers that inspect warnings.
func promoteE2EApp(t *testing.T, client *http.Client, engineURL, apiKey, appID, expectedActiveAppID string) []byte {
	t.Helper()
	status, body := doTestJSON(t, client, http.MethodPost, engineURL+"/apps/"+appID+"/promote", apiKey, "", map[string]any{
		"expected_active_app_id": expectedActiveAppID,
	})
	// Abort immediately when promotion fails so downstream routing checks never observe stale versions.
	if status != http.StatusOK {
		t.Fatalf("promote %s status=%d body=%s", appID, status, string(body))
	}
	return body
}

// testSlackRecorder mocks Slack POST /chat.postMessage and records every received payload safely.
type testSlackRecorder struct {
	server   *httptest.Server
	mu       sync.Mutex
	messages []map[string]any
}

// newTestSlackRecorder starts a local Slack mock capturing POST /chat.postMessage requests
// and returning a deterministic message timestamp for end-to-end assertions.
func newTestSlackRecorder(t *testing.T) *testSlackRecorder {
	t.Helper()
	rec := &testSlackRecorder{}
	rec.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Capture only the postMessage endpoint so unexpected routes fail loudly with 404.
		if r.Method == http.MethodPost && r.URL.Path == "/chat.postMessage" {
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			rec.mu.Lock()
			rec.messages = append(rec.messages, payload)
			rec.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": "1700000000.0123"})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(rec.server.Close)
	return rec
}

// snapshot returns a copy of all recorded Slack postMessage payloads.
func (s *testSlackRecorder) snapshot() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]map[string]any, len(s.messages))
	copy(out, s.messages)
	return out
}

// count returns the number of Slack postMessage calls received so far.
func (s *testSlackRecorder) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.messages)
}

// e2eWorkspaceBootstrap holds the seeded workspace, owner principal, team, buckets, and auth snapshot
// shared across Phase 2 and Phase 3 full-stack E2E tests.
type e2eWorkspaceBootstrap struct {
	workspaceID   uuid.UUID
	owner         accesscontrol.BootstrapResult
	teamID        uuid.UUID
	mutActor      store.MutationActor
	ownerSnapshot accesscontrol.AuthorizationSnapshot
	ownerActor    accesscontrol.Actor
	buckets       map[string]*store.Bucket
}

// bootstrapE2EWorkspace provisions an isolated workspace, owner API key principal, owning team,
// full workspace-owner role bindings (subject and team), app-manager system role, requested buckets,
// and matching AuthorizationSnapshot/Actor for real Postgres E2E tests.
func bootstrapE2EWorkspace(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	baseStore store.Store,
	accountID uuid.UUID,
	workspaceName string,
	roleSlug string,
	roleDisplayName string,
	tracePrefix string,
	ownerAPIKey string,
	bucketNames ...string,
) e2eWorkspaceBootstrap {
	t.Helper()

	workspaceID, err := baseStore.BootstrapWorkspace(ctx, accountID, workspaceName)
	// Abort if the fresh workspace cannot be initialized.
	if err != nil {
		t.Fatalf("BootstrapWorkspace: %v", err)
	}
	bootstrapRepo, ok := baseStore.(accesscontrol.BootstrapRepository)
	// Require bootstrap repository support so the real owner API key seeds cleanly.
	if !ok {
		t.Fatal("postgres store does not implement accesscontrol.BootstrapRepository")
	}
	owner, err := accesscontrol.BootstrapOwner(ctx, bootstrapRepo, accountID, ownerAPIKey)
	// Abort if owner subject and API key credential bootstrap fails.
	if err != nil {
		t.Fatalf("BootstrapOwner: %v", err)
	}
	teamRepo := baseStore.(store.TeamRepository)
	mutActor := store.MutationActor{
		SubjectID:    owner.SubjectID,
		CredentialID: owner.CredentialID,
		TraceID:      tracePrefix + uuid.NewString()[:8],
	}
	createdTeam, err := teamRepo.CreateTeam(ctx, store.TeamMutation{Name: "Incident Ops", Slug: "incident-ops", Actor: mutActor})
	// Abort if the owning team cannot be persisted.
	if err != nil {
		t.Fatalf("CreateTeam: %v", err)
	}
	teamID := createdTeam.Team.ID

	// Seed the system app-manager role and a workspace-owner role binding for both owner subject
	// and owning team so real Postgres PreflightAppOwnership authorizes plan and apply.
	if _, err := pool.Exec(ctx, `
		INSERT INTO fused_roles (id, slug, display_name, scope_type, system_role)
		VALUES ($1, $2, 'App Manager', 'app', true)
		ON CONFLICT (slug) DO NOTHING
	`, uuid.New(), accesscontrol.RoleAppManager); err != nil {
		t.Fatalf("seed app manager role: %v", err)
	}
	e2eRoleID := uuid.New()
	// Create a dedicated workspace-scoped role holding every permission for owner management calls.
	if _, err := pool.Exec(ctx, `
		INSERT INTO fused_roles (id, slug, display_name, scope_type)
		VALUES ($1, $2, $3, 'workspace')
	`, e2eRoleID, roleSlug, roleDisplayName); err != nil {
		t.Fatalf("seed e2e owner role: %v", err)
	}
	for _, perm := range accesscontrol.AllPermissions() {
		// Grant each workspace permission explicitly so RBAC checks execute against real DB rows.
		if _, err := pool.Exec(ctx, `INSERT INTO fused_role_permissions (role_id, permission) VALUES ($1, $2)`, e2eRoleID, string(perm)); err != nil {
			t.Fatalf("seed e2e role permission %s: %v", perm, err)
		}
	}
	for _, rb := range []struct {
		subjectType string
		subjectID   uuid.UUID
	}{
		{"subject", owner.SubjectID},
		{"team", teamID},
	} {
		// Bind the workspace role to both the acting owner and the owning team.
		if _, err := pool.Exec(ctx, `
			INSERT INTO fused_role_bindings (subject_type, subject_id, role_id, resource_type, resource_id)
			VALUES ($1, $2, $3, 'workspace', $4)
		`, rb.subjectType, rb.subjectID, e2eRoleID, workspaceID); err != nil {
			t.Fatalf("seed owner role binding (%s): %v", rb.subjectType, err)
		}
	}
	// Ensure owner subject belongs to incident-ops for team-scoped planning.
	if _, err := pool.Exec(ctx, `
		INSERT INTO fused_team_memberships (team_id, member_subject_id)
		VALUES ($1, $2)
		ON CONFLICT DO NOTHING
	`, teamID, owner.SubjectID); err != nil {
		t.Fatalf("seed team membership: %v", err)
	}

	buckets := make(map[string]*store.Bucket, len(bucketNames))
	for _, name := range bucketNames {
		bucket, err := baseStore.CreateBucket(ctx, name, false)
		// Abort if any requested isolated bucket cannot be created.
		if err != nil {
			t.Fatalf("CreateBucket(%s): %v", name, err)
		}
		buckets[name] = bucket
	}

	// Build full owner authorization snapshot mirroring BootstrapOwner for management HTTP calls.
	ownerGrants := make([]accesscontrol.Grant, 0, len(accesscontrol.AllPermissions()))
	for _, perm := range accesscontrol.AllPermissions() {
		ownerGrants = append(ownerGrants, accesscontrol.Grant{
			Permission: perm,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID},
		})
	}
	ownerSnapshot, err := appPermissionTestSnapshot(1, ownerGrants...)
	// Abort if the owner authorization snapshot cannot be constructed.
	if err != nil {
		t.Fatalf("appPermissionTestSnapshot: %v", err)
	}
	ownerActor := accesscontrol.Actor{
		AccountID:     accountID,
		WorkspaceID:   workspaceID,
		SubjectID:     owner.SubjectID,
		CredentialID:  owner.CredentialID,
		Kind:          accesscontrol.SubjectUser,
		Authorization: ownerSnapshot,
	}

	return e2eWorkspaceBootstrap{
		workspaceID:   workspaceID,
		owner:         owner,
		teamID:        teamID,
		mutActor:      mutActor,
		ownerSnapshot: ownerSnapshot,
		ownerActor:    ownerActor,
		buckets:       buckets,
	}
}
