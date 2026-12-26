package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/config"
	"github.com/Usefused/engine/internal/shared/db"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// TestProjectPlanApplyInvokeEndToEndPostgres exercises the full v2 Unified App lifecycle
// against real PostgreSQL, the real vendored 3-pass compiler, and the real QuickJS sandbox:
// plan(1.0.0) -> apply(1.0.0, proxy==nil) -> plan(2.0.0) -> apply(2.0.0, proxy==nil) -> promote -> invoke.
func TestProjectPlanApplyInvokeEndToEndPostgres(t *testing.T) {
	databaseURL := os.Getenv("DATABASE_URL")
	// Fail loudly when DATABASE_URL is absent so DB-backed tests never pass silently via skip.
	if databaseURL == "" {
		t.Fatal("DATABASE_URL is required for TestProjectPlanApplyInvokeEndToEndPostgres")
	}
	requireCompileIsolation(t)
	t.Setenv("FUSED_EXECUTION_COMPILER", "../../../runtime/execution/dist/src/cli.js")

	dsn := newPhase1DisposableDatabase(t, databaseURL)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	pool, err := db.InitEnginePostgres(ctx, dsn)
	if err != nil {
		t.Fatalf("InitEnginePostgres: %v", err)
	}
	t.Cleanup(pool.Close)

	baseStore := store.NewPostgresStore(pool)
	configStore := store.NewPostgresConfigRepository(pool)
	accountID := uuid.New()
	workspaceID := uuid.New()
	actorSubjectID := uuid.New()
	teamID := uuid.New()
	bucketID := uuid.New()
	endpointID := uuid.New()
	masterKey := bytes.Repeat([]byte{9}, 32)

	// Seed actor subject, active owner team, membership, and bucket required by plan/apply.
	if _, err := pool.Exec(ctx, `INSERT INTO fused_subjects (id, kind, display_name, status) VALUES ($1, 'user', 'E2E Actor', 'active')`, actorSubjectID); err != nil {
		t.Fatalf("seed subject: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO fused_teams (id, name, slug) VALUES ($1, 'Platform E2E', 'platform')`, teamID); err != nil {
		t.Fatalf("seed team: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO fused_team_memberships (team_id, member_subject_id) VALUES ($1, $2)`, teamID, actorSubjectID); err != nil {
		t.Fatalf("seed team membership: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO fused_buckets (id, name) VALUES ($1, 'default')`, bucketID); err != nil {
		t.Fatalf("seed bucket: %v", err)
	}
	// Seed the system app-manager role required by PublishAppVersion owner binding.
	appManagerRoleID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO fused_roles (id, slug, display_name, scope_type, system_role) VALUES ($1, $2, 'App Manager', 'app', true)`, appManagerRoleID, accesscontrol.RoleAppManager); err != nil {
		t.Fatalf("seed app manager role: %v", err)
	}
	// Seed a workspace role granting every permission and bind it for both actor and owning team
	// so real PostgreSQL PreflightAppOwnership authorizes plan and apply.
	roleID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO fused_roles (id, slug, display_name, scope_type) VALUES ($1, 'e2e-owner', 'E2E Owner', 'workspace')`, roleID); err != nil {
		t.Fatalf("seed role: %v", err)
	}
	for _, perm := range accesscontrol.AllPermissions() {
		if _, err := pool.Exec(ctx, `INSERT INTO fused_role_permissions (role_id, permission) VALUES ($1, $2)`, roleID, string(perm)); err != nil {
			t.Fatalf("seed role permission %s: %v", perm, err)
		}
	}
	for _, rb := range []struct {
		subjectType string
		subjectID   uuid.UUID
	}{
		{"subject", actorSubjectID},
		{"team", teamID},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO fused_role_bindings (subject_type, subject_id, role_id, resource_type, resource_id)
			VALUES ($1, $2, $3, 'workspace', $4)
		`, rb.subjectType, rb.subjectID, roleID, workspaceID); err != nil {
			t.Fatalf("seed owner role binding (%s): %v", rb.subjectType, err)
		}
	}

	// Stand up a local mock provider HTTP server and activate the service contract snapshot.
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"greeting":"hello from provider"}`))
	}))
	t.Cleanup(provider.Close)

	serviceID, versionID := seedPhase1Service(t, ctx, pool, baseStore, "greeting", "greeting", provider.URL, fusedobject.Endpoint{
		ID:                   endpointID,
		Name:                 "greet",
		Method:               "GET",
		Path:                 "/greet",
		NormalizedPath:       "/greet",
		StableKey:            "rest:GET:/greet",
		SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
	})
	if err := baseStore.EnableWorkspaceServiceVersion(ctx, serviceID, "1.0.0", versionID, actorSubjectID); err != nil {
		t.Fatalf("EnableWorkspaceServiceVersion: %v", err)
	}
	// Grant the actor and owning team access to the service operation required by Pass 2 grant checks.
	grantStore, ok := baseStore.(store.OperationGrantRepository)
	if !ok {
		t.Fatal("postgres store does not implement OperationGrantRepository")
	}
	credentialID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO fused_control_credentials (id, subject_id, key_hash, key_prefix, name) VALUES ($1, $2, $3, 'fsk_e2e', 'E2E Credential')`, credentialID, actorSubjectID, "sha256:"+credentialID.String()); err != nil {
		t.Fatalf("seed control credential: %v", err)
	}
	mutActor := store.MutationActor{SubjectID: actorSubjectID, CredentialID: credentialID, RequestID: "e2e-req", TraceID: "0123456789abcdef0123456789abcdef"}
	for _, input := range []store.OperationGrantInput{
		{AccountID: accountID, SubjectID: &actorSubjectID, ServiceID: serviceID, StableOperationKey: "rest:GET:/greet"},
		{AccountID: accountID, TeamID: &teamID, ServiceID: serviceID, StableOperationKey: "rest:GET:/greet"},
	} {
		if _, _, err := grantStore.GrantOperationAccess(ctx, mutActor, input); err != nil {
			t.Fatalf("GrantOperationAccess: %v", err)
		}
	}

	// Build a router with an actor holding workspace Owner grants and explicit actorSubjectID.
	grants := make([]accesscontrol.Grant, 0, len(accesscontrol.AllPermissions()))
	for _, perm := range accesscontrol.AllPermissions() {
		grants = append(grants, accesscontrol.Grant{
			Permission: perm,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID},
		})
	}
	snapshot, err := appPermissionTestSnapshot(1, grants...)
	if err != nil {
		t.Fatalf("appPermissionTestSnapshot: %v", err)
	}
	actor := accesscontrol.Actor{
		AccountID: accountID, WorkspaceID: workspaceID, SubjectID: actorSubjectID, CredentialID: uuid.New(),
		Kind: accesscontrol.SubjectUser, Authorization: snapshot,
	}
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(ContextWithAuthorizedPlanRevision(accesscontrol.ContextWithActor(r.Context(), actor), 1)))
		})
	})
	// Passing proxy == nil explicitly verifies SkipPackaging: true bypasses runTrackedSDKGeneration.
	router.Post("/unified-app-config/plan", UnifiedAppConfigPlanHandler(configStore, baseStore, nil))
	router.Post("/unified-app-config/apply", UnifiedAppConfigApplyHandler(configStore, baseStore, nil, nil))

	planAndApply := func(version, suffix string) (uuid.UUID, uuid.UUID) {
		t.Helper()
		files := []ProjectSourceFile{{
			Path: "fused/apps/greeter.ts",
			Content: `import * as z from "zod/mini";
import { app, useFunction } from "@fused/unified-app";
import { useService } from "@fused/services";
import { fused } from "@fused/operations";

export default app("greeter-e2e", { version: "` + version + `", team: "platform" }, () => {
  useService("greeting");
  const say = useFunction({
    input: z.object({ name: z.string() }),
    output: z.object({ message: z.string() }),
    async execute({ input }) {
      const res = await fused.fetch({ service: "greeting", operation: "greet", input: {} });
      return { message: "` + suffix + `:" + input.name + ":" + String((res as { greeting?: string }).greeting ?? "") };
    },
  });
  return { greeting: { say } };
});`,
		}}
		hash := ComputeCanonicalProjectSourceHash(files)
		planBody, _ := json.Marshal(map[string]any{
			"source_hash": hash,
			"owner_team":  "platform",
			"bucket":      "default",
			"project": ProjectSourceEnvelope{
				Version: ProjectEnvelopeVersion, EntryPath: "fused/apps/greeter.ts",
				Files: files, SourceHash: hash,
			},
		})
		reqPlan := httptest.NewRequest(http.MethodPost, "/unified-app-config/plan", bytes.NewReader(planBody))
		reqPlan.Header.Set("X-API-Key", "fsk_test")
		recPlan := httptest.NewRecorder()
		router.ServeHTTP(recPlan, reqPlan)
		if recPlan.Code != http.StatusOK {
			t.Fatalf("plan %s status=%d body=%s", version, recPlan.Code, recPlan.Body.String())
		}
		var planResp struct {
			PlanID     string `json:"plan_id"`
			ConfigKey  string `json:"config_key"`
			SourceHash string `json:"source_hash"`
		}
		if err := json.Unmarshal(recPlan.Body.Bytes(), &planResp); err != nil {
			t.Fatalf("decode plan %s: %v", version, err)
		}
		wantConfigKey := "unified_app:greeter-e2e:" + version
		if planResp.ConfigKey != wantConfigKey {
			t.Fatalf("plan %s config_key = %q, want %q", version, planResp.ConfigKey, wantConfigKey)
		}

		applyBody, _ := json.Marshal(map[string]any{
			"plan_id":     planResp.PlanID,
			"source_hash": planResp.SourceHash,
		})
		reqApply := httptest.NewRequest(http.MethodPost, "/unified-app-config/apply", bytes.NewReader(applyBody))
		reqApply.Header.Set("X-API-Key", "fsk_test")
		recApply := httptest.NewRecorder()
		router.ServeHTTP(recApply, reqApply)
		if recApply.Code != http.StatusOK {
			t.Fatalf("apply %s status=%d body=%s", version, recApply.Code, recApply.Body.String())
		}
		var applyResp struct {
			AppFamilyID string `json:"app_family_id"`
			AppID       string `json:"app_id"`
		}
		if err := json.Unmarshal(recApply.Body.Bytes(), &applyResp); err != nil {
			t.Fatalf("decode apply %s: %v", version, err)
		}
		return uuid.MustParse(applyResp.AppFamilyID), uuid.MustParse(applyResp.AppID)
	}

	family1, app1 := planAndApply("1.0.0", "v1")
	family2, app2 := planAndApply("2.0.0", "v2")
	// Both immutable versions must share one family ID without colliding on config_key.
	if family1 != family2 || app1 == app2 {
		t.Fatalf("expected shared family and distinct app IDs: f1=%s f2=%s a1=%s a2=%s", family1, family2, app1, app2)
	}

	// Promote version 2.0.0 and invoke it via the real QuickJS sandbox runtime.
	promoStore := baseStore.(store.UnifiedAppPromotionStore)
	if err := promoStore.PromoteUnifiedAppVersion(ctx, family2, app2, uuid.Nil); err != nil {
		t.Fatalf("PromoteUnifiedAppVersion: %v", err)
	}
	validator := auth.NewTokenValidator(baseStore)
	cache := sandbox.NewLocalObjectCache(baseStore)
	sandbox.InitSandbox(chi.NewRouter(), nil, &config.Config{}, cache, validator, nil, nil, nil, sandbox.NewSecretResolver(baseStore, masterKey), nil, "", nil)
	// Wire durable idempotency storage so default step recovery can checkpoint outbound calls.
	sandbox.SetIdempotencyStore(baseStore)
	t.Cleanup(func() { sandbox.SetIdempotencyStore(nil) })
	server := NewEngineGRPCServer(baseStore, nil, masterKey, nil, nil, validator, nil)
	t.Cleanup(server.capabilityWorkerManager().Close)

	bundle, err := baseStore.(store.UnifiedAppBundleStore).GetUnifiedAppBundle(ctx, app2)
	if err != nil {
		t.Fatalf("GetUnifiedAppBundle: %v", err)
	}
	resolvedEntry, err := resolveUnifiedAppEntry(bundle.Manifest, "greeting.say")
	if err != nil {
		t.Fatalf("resolveUnifiedAppEntry: %v", err)
	}
	// Mint a real app token so default recovery origin verification can authorize the execution.
	tokenID := uuid.New()
	tokenHashSum := sha256.Sum256([]byte("project-plan-e2e-token-" + tokenID.String()))
	issuedToken, err := baseStore.CreateAppToken(ctx, store.AppTokenIssue{
		ID:          tokenID,
		AppFamilyID: family2,
		TokenHash:   hex.EncodeToString(tokenHashSum[:]),
		Name:        "e2e-invoke",
		Policy:      store.AppTokenPolicy{AllowAll: false, AllowedOperations: []string{"greeting.say"}},
		BindingMode: store.AppTokenBindingDynamic,
	})
	if err != nil {
		t.Fatalf("CreateAppToken: %v", err)
	}
	identity := auth.RuntimeIdentity{
		AccountID:   accountID,
		AppFamilyID: family2,
		AppID:       app2,
		TokenID:     issuedToken.ID,
		PrincipalID: issuedToken.PrincipalID,
		AppVersion:  "2.0.0",
		Kind:        store.AppKindUnifiedApp,
		Status:      store.AppStatusActive,
		TokenPolicy: store.AppTokenPolicy{AllowAll: false, AllowedOperations: []string{"greeting.say"}},
	}
	runCtx := withInternalEntryInvocation(ctx, newInternalEntryInvocation(resolvedEntry.EntryID, resolvedEntry.PublicPath, identity.TokenID.String(), resolvedEntry.AllowedOperationPins))
	env, runErr := server.executeCapabilityRun(runCtx, capabilityRunSpec{
		transport:       "rest",
		identity:        identity,
		version:         "2.0.0",
		bundle:          bundle,
		manifest:        synthesizeV2RunManifest(resolvedEntry),
		resolvedEntry:   resolvedEntry,
		EntryID:         resolvedEntry.EntryID,
		PublicOperation: resolvedEntry.PublicPath,
		input:           json.RawMessage(`{"name":"world"}`),
		mode:            "live",
	})
	if runErr != nil || env.Status != "succeeded" {
		t.Fatalf("invoke v2.0.0 failed: env=%+v err=%v envErr=%+v", env, runErr, env.Error)
	}
	var out struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(env.Output, &out); err != nil {
		t.Fatalf("decode invoke output: %v raw=%s", err, env.Output)
	}
	if out.Message != "v2:world:hello from provider" {
		t.Fatalf("unexpected invoke output: %q", out.Message)
	}
}
