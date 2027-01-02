package api

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/apptokeninvalidation"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/executionappvm"
	"github.com/Usefused/engine/internal/engine/oidcverify"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/engine/workspaceplan"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// wave1bGrantConfigRepo is an in-memory ConfigRepository for testing /grant-config/{plan,apply}
// including revision tracking, apply lease fencing, and state persistence.
type wave1bGrantConfigRepo struct {
	store.ConfigRepository
	mu           sync.Mutex
	states       map[string]*store.ConfigState
	plans        map[uuid.UUID]*store.ConfigPlan
	activeLeases map[uuid.UUID]uuid.UUID
}

// newWave1bGrantConfigRepo initializes an empty thread-safe in-memory ConfigRepository.
func newWave1bGrantConfigRepo() *wave1bGrantConfigRepo {
	return &wave1bGrantConfigRepo{
		states:       map[string]*store.ConfigState{},
		plans:        map[uuid.UUID]*store.ConfigPlan{},
		activeLeases: map[uuid.UUID]uuid.UUID{},
	}
}

// GetConfigState loads the latest persisted ConfigState for configKey or returns nil when absent.
func (r *wave1bGrantConfigRepo) GetConfigState(_ context.Context, configKey string) (*store.ConfigState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	state, ok := r.states[configKey]
	// Return nil cleanly on first plan when no state exists yet.
	if !ok {
		return nil, nil
	}
	copied := *state
	return &copied, nil
}

// CreateConfigPlan persists a pending Grant ConfigPlan with Revision 1.
func (r *wave1bGrantConfigRepo) CreateConfigPlan(_ context.Context, params store.CreateConfigPlanParams) (*store.ConfigPlan, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now().UTC()
	plan := &store.ConfigPlan{
		ID:                  uuid.New(),
		Revision:            1,
		ConfigKey:           params.ConfigKey,
		ConfigType:          params.ConfigType,
		SourceHash:          params.SourceHash,
		BaseGeneration:      params.BaseGeneration,
		Status:              store.ConfigPlanStatusPending,
		Actions:             append(json.RawMessage(nil), params.Actions...),
		DesiredState:        append(json.RawMessage(nil), params.DesiredState...),
		ResolvedPayload:     append(json.RawMessage(nil), params.ResolvedPayload...),
		RequiredPermissions: append(json.RawMessage(nil), params.RequiredPermissions...),
		CreatedBy:           params.CreatedBy,
		CreatedAt:           now,
	}
	r.plans[plan.ID] = plan
	copied := *plan
	return &copied, nil
}

// GetConfigPlan loads a persisted ConfigPlan by UUID or returns ErrConfigPlanNotFound.
func (r *wave1bGrantConfigRepo) GetConfigPlan(_ context.Context, planID uuid.UUID) (*store.ConfigPlan, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	plan, ok := r.plans[planID]
	// Reject unknown plan UUIDs fail-closed.
	if !ok {
		return nil, store.ErrConfigPlanNotFound
	}
	copied := *plan
	return &copied, nil
}

// ReserveConfigPlanApply fences concurrent applies on the same plan revision with a fresh lease ID.
func (r *wave1bGrantConfigRepo) ReserveConfigPlanApply(_ context.Context, planID uuid.UUID, expectedRevision int) (*store.ConfigPlanApplyLease, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	plan, ok := r.plans[planID]
	// Reject missing plans before checking revisions.
	if !ok {
		return nil, store.ErrConfigPlanNotFound
	}
	// Reject already-applied plans with the standard revision-mismatch sentinel.
	if plan.Status == store.ConfigPlanStatusApplied {
		return nil, store.ErrConfigPlanRevisionMismatch
	}
	// Reject drifted revisions fail-closed.
	if plan.Revision != expectedRevision {
		return nil, store.ErrConfigPlanRevisionMismatch
	}
	// Fence concurrent in-flight apply attempts on the same plan.
	if _, busy := r.activeLeases[planID]; busy {
		return nil, store.ErrConfigPlanApplyInProgress
	}
	leaseID := uuid.New()
	r.activeLeases[planID] = leaseID
	return &store.ConfigPlanApplyLease{ID: leaseID, ExpiresAt: time.Now().UTC().Add(time.Minute)}, nil
}

// ReleaseConfigPlanApply clears the active apply lease when leaseID matches.
func (r *wave1bGrantConfigRepo) ReleaseConfigPlanApply(_ context.Context, planID uuid.UUID, _ int, leaseID uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Clear only the exact lease held by the caller.
	if r.activeLeases[planID] == leaseID {
		delete(r.activeLeases, planID)
	}
	return nil
}

// ApplyConfigPlan commits the plan status and updates stored ConfigState generation.
func (r *wave1bGrantConfigRepo) ApplyConfigPlan(_ context.Context, params store.ApplyConfigPlanParams) (*store.ConfigState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	plan, ok := r.plans[params.PlanID]
	// Reject unknown plan UUIDs fail-closed.
	if !ok {
		return nil, store.ErrConfigPlanNotFound
	}
	// Require the exact active apply lease to prevent stale writers from committing.
	if params.ApplyLeaseID == uuid.Nil || r.activeLeases[params.PlanID] != params.ApplyLeaseID {
		return nil, store.ErrConfigPlanApplyInProgress
	}
	now := time.Now().UTC()
	plan.Status = store.ConfigPlanStatusApplied
	plan.AppliedAt = &now
	delete(r.activeLeases, params.PlanID)

	gen := 1
	if existing, exists := r.states[plan.ConfigKey]; exists {
		gen = existing.Generation + 1
	}
	state := &store.ConfigState{
		ConfigKey:    plan.ConfigKey,
		ConfigType:   plan.ConfigType,
		Generation:   gen,
		SourceHash:   plan.SourceHash,
		DesiredState: append(json.RawMessage(nil), plan.DesiredState...),
	}
	r.states[plan.ConfigKey] = state
	copied := *state
	return &copied, nil
}

// grantJoinedTokenStore wraps executionGrantTestStore so AuthorizeToken mirrors PostgreSQL's
// LEFT JOIN fused_execution_grants check (revocation, approval_status, grant_rev, and Grant quota propagation).
type grantJoinedTokenStore struct {
	*executionGrantTestStore
}

// ExecutionTokens returns the Grant-aware token repository wrapper so AuthorizeToken enforces live Grant state.
func (s *grantJoinedTokenStore) ExecutionTokens() store.ExecutionTokenRepository { return s }

// AuthorizeToken verifies both static token liveness and backing Grant approval/revocation/grant_rev invariants.
func (s *grantJoinedTokenStore) AuthorizeToken(ctx context.Context, tokenHash string) (*store.AuthorizedExecutionToken, error) {
	authz, err := s.executionGrantTestStore.AuthorizeToken(ctx, tokenHash)
	// Propagate base static-token rejection immediately.
	if err != nil {
		return nil, err
	}
	// When linked to an Execution Grant, mirror PostgreSQL's fail-closed Grant join predicates.
	if authz.Token.GrantID != nil {
		grant, gErr := s.executionGrantTestStore.GetExecutionGrantByID(ctx, *authz.Token.GrantID)
		if gErr != nil || grant == nil || grant.ApprovalStatus != store.ExecutionGrantApproved || grant.RevokedAt != nil || grant.ActorMode == store.ExecutionGrantActorRequired {
			return nil, store.ErrExecutionTokenNotFound
		}
		if authz.Token.GrantRev != nil && *authz.Token.GrantRev < grant.GrantRev {
			return nil, store.ErrExecutionTokenNotFound
		}
		authz.GrantRateLimitRPM = grant.RateLimitRPM
		authz.GrantConcurrencyLimit = grant.ConcurrencyLimit
	}
	return authz, nil
}

// doJSONRequestWithRevision executes an HTTP request attaching both actor and optional authorized plan revision to context.
func doJSONRequestWithRevision(t *testing.T, r http.Handler, method, path string, actor *accesscontrol.Actor, authorizedRev *int, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	// Encode request body only when provided so empty-body POSTs stay empty.
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	ctx := req.Context()
	if actor != nil {
		ctx = accesscontrol.ContextWithActor(ctx, *actor)
	}
	if authorizedRev != nil {
		ctx = ContextWithAuthorizedPlanRevision(ctx, *authorizedRev)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req.WithContext(ctx))
	return rec
}

// TestCapabilityAppOwnerTeamManifestParity verifies fail-closed ownerTeam parity
// during compiled capability identity validation against declared config ownership.
func TestCapabilityAppOwnerTeamManifestParity(t *testing.T) {
	manifest := executionappvm.CapabilityAppManifest{
		SchemaVersion: 1,
		Kind:          "capability_app",
		App: executionappvm.CapabilityAppIdentity{
			Name:      "billing-ops",
			Version:   "1.0.0",
			OwnerTeam: "team-billing",
		},
	}

	// 1. Exact or case-insensitive matching ownerTeam passes compiled identity validation.
	if err := validateCompiledCapabilityIdentity(manifest, "billing-ops", "1.0.0", "TEAM-BILLING"); err != nil {
		t.Fatalf("matching ownerTeam failed unexpectedly: %v", err)
	}
	// 2. Omitted config owner_team passes validation so capability_app_config_handlers can adopt manifest ownerTeam.
	if err := validateCompiledCapabilityIdentity(manifest, "billing-ops", "1.0.0", ""); err != nil {
		t.Fatalf("omitted config ownerTeam failed unexpectedly: %v", err)
	}
	// 3. Disagreeing config owner_team MUST fail closed with 400 capability_app_owner_team_mismatch.
	err := validateCompiledCapabilityIdentity(manifest, "billing-ops", "1.0.0", "team-other")
	var httpErr workspaceConfigHTTPError
	// Ownership conflicts between compiled source and config must fail closed before persisting a plan.
	if !errors.As(err, &httpErr) || httpErr.status != http.StatusBadRequest || httpErr.code != "capability_app_owner_team_mismatch" {
		t.Fatalf("mismatch error = %#v, want 400 capability_app_owner_team_mismatch", err)
	}
}

// TestWorkspaceConfigServiceOwnerTeamPlanAndApply verifies declarative owner_team planning
// (lock, transfer, clear, omit/untouched, no-op, missing service.manage 403, archived/unknown team 400)
// and apply reconciliation via SetWorkspaceServiceOwner.
func TestWorkspaceConfigServiceOwnerTeamPlanAndApply(t *testing.T) {
	workspaceID := uuid.New()
	st := newApprovalTestStore(store.Bucket{ID: uuid.New(), Name: "default", IsDefault: true})

	teamBilling := store.Team{ID: uuid.New(), Name: "Billing", Slug: "team-billing", Status: store.TeamStatusActive}
	teamSecurity := store.Team{ID: uuid.New(), Name: "Security", Slug: "team-security", Status: store.TeamStatusActive}
	teamArchived := store.Team{ID: uuid.New(), Name: "Retired", Slug: "team-retired", Status: store.TeamStatusArchived}
	st.seedTeam(teamBilling)
	st.seedTeam(teamSecurity)
	st.seedTeam(teamArchived)

	svcOpen := uuid.New()
	svcLocked := uuid.New()
	svcKeep := uuid.New()
	svcUntouched := uuid.New()
	st.seedService(svcOpen, "open-api", nil)
	st.seedService(svcLocked, "stripe", &teamBilling.ID)
	st.seedService(svcKeep, "ledger", &teamBilling.ID)
	st.seedService(svcUntouched, "payments", &teamSecurity.ID)

	manager := testActorWithGrants(t, accesscontrol.SubjectUser, workspaceID, uuid.New(), "Service Manager",
		accesscontrol.Grant{Permission: accesscontrol.PermissionServiceManage, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}},
	)
	reader := testActorWithGrants(t, accesscontrol.SubjectUser, workspaceID, uuid.New(), "Service Reader",
		accesscontrol.Grant{Permission: accesscontrol.PermissionServiceRead, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}},
	)

	strPtr := func(v string) *string { return &v }

	// 1. Actor lacking service.manage MUST fail closed with 403 when owner_team is declared.
	readerCtx := accesscontrol.ContextWithActor(context.Background(), reader)
	var deniedSummary workspacePlanSummary
	err := reconcileWorkspaceServiceOwnerPlanActions(readerCtx, st, workspaceDesiredState{
		Services: map[uuid.UUID]workspaceDesiredService{
			svcOpen: {Key: "open-api", ServiceID: svcOpen, ServiceName: "open-api", OwnerTeam: strPtr("team-billing")},
		},
	}, &deniedSummary)
	var httpErr workspaceConfigHTTPError
	if !errors.As(err, &httpErr) || httpErr.status != http.StatusForbidden {
		t.Fatalf("missing service.manage error = %#v, want 403", err)
	}

	// 2. Archived or unknown owner_team MUST fail closed with 400 at plan time.
	mgrCtx := accesscontrol.ContextWithActor(context.Background(), manager)
	for _, badTeam := range []string{"team-retired", "no-such-team"} {
		var badSummary workspacePlanSummary
		err := reconcileWorkspaceServiceOwnerPlanActions(mgrCtx, st, workspaceDesiredState{
			Services: map[uuid.UUID]workspaceDesiredService{
				svcOpen: {Key: "open-api", ServiceID: svcOpen, ServiceName: "open-api", OwnerTeam: strPtr(badTeam)},
			},
		}, &badSummary)
		if !errors.As(err, &httpErr) || httpErr.status != http.StatusBadRequest {
			t.Fatalf("invalid team %q error = %#v, want 400", badTeam, err)
		}
	}

	// 3. Plan emits set_service_owner (initial lock), clear_service_owner (""), suppresses no-op & omitted nil!
	var summary workspacePlanSummary
	desired := workspaceDesiredState{
		Services: map[uuid.UUID]workspaceDesiredService{
			svcOpen:      {Key: "open-api", ServiceID: svcOpen, ServiceName: "open-api", OwnerTeam: strPtr("team-billing")},
			svcLocked:    {Key: "stripe", ServiceID: svcLocked, ServiceName: "stripe", OwnerTeam: strPtr("")},
			svcKeep:      {Key: "ledger", ServiceID: svcKeep, ServiceName: "ledger", OwnerTeam: strPtr("team-billing")},
			svcUntouched: {Key: "payments", ServiceID: svcUntouched, ServiceName: "payments", OwnerTeam: nil},
		},
	}
	if err := reconcileWorkspaceServiceOwnerPlanActions(mgrCtx, st, desired, &summary); err != nil {
		t.Fatalf("reconcileWorkspaceServiceOwnerPlanActions failed: %v", err)
	}
	if len(summary.Actions) != 2 {
		t.Fatalf("planned owner actions = %+v, want exactly 2 (lock open-api + clear stripe)", summary.Actions)
	}
	actionsBySvc := map[string]workspacePlanAction{}
	for _, a := range summary.Actions {
		actionsBySvc[a.ServiceID] = a
	}
	if actionsBySvc[svcOpen.String()].Type != workspaceplan.ActionSetServiceOwner || actionsBySvc[svcOpen.String()].OwnerTeam != "team-billing" {
		t.Fatalf("expected set_service_owner for open-api, got %+v", actionsBySvc[svcOpen.String()])
	}
	if actionsBySvc[svcLocked.String()].Type != workspaceplan.ActionClearServiceOwner {
		t.Fatalf("expected clear_service_owner for stripe, got %+v", actionsBySvc[svcLocked.String()])
	}

	// 4. Plan emits set_service_owner with transfer reason when changing an already-locked service to another active team.
	var transferSummary workspacePlanSummary
	if err := reconcileWorkspaceServiceOwnerPlanActions(mgrCtx, st, workspaceDesiredState{
		Services: map[uuid.UUID]workspaceDesiredService{
			svcLocked: {Key: "stripe", ServiceID: svcLocked, ServiceName: "stripe", OwnerTeam: strPtr("team-security")},
		},
	}, &transferSummary); err != nil {
		t.Fatalf("transfer plan failed: %v", err)
	}
	if len(transferSummary.Actions) != 1 || !strings.Contains(transferSummary.Actions[0].Reason, "change owner_team") {
		t.Fatalf("transfer actions = %+v, want 1 change owner_team action", transferSummary.Actions)
	}

	// 5. Apply reconciliation via SetWorkspaceServiceOwner locks open-api, clears stripe, and leaves omitted payments untouched!
	for _, svc := range sortedDesiredServices(desired) {
		if svc.OwnerTeam == nil {
			continue
		}
		var teamRef *string
		if trimmed := strings.TrimSpace(*svc.OwnerTeam); trimmed != "" {
			teamRef = &trimmed
		}
		if _, err := st.SetWorkspaceServiceOwner(mgrCtx, svc.ServiceID, teamRef); err != nil {
			t.Fatalf("apply SetWorkspaceServiceOwner(%s): %v", svc.Key, err)
		}
	}
	openOwner, _ := st.GetWorkspaceServiceOwner(mgrCtx, svcOpen)
	stripeOwner, _ := st.GetWorkspaceServiceOwner(mgrCtx, svcLocked)
	untouchedOwner, _ := st.GetWorkspaceServiceOwner(mgrCtx, svcUntouched)
	if openOwner.OwnerTeamID == nil || *openOwner.OwnerTeamID != teamBilling.ID {
		t.Fatalf("open-api owner after apply = %+v, want team-billing", openOwner)
	}
	if stripeOwner.OwnerTeamID != nil {
		t.Fatalf("stripe owner after apply = %+v, want nil (cleared)", stripeOwner)
	}
	if untouchedOwner.OwnerTeamID == nil || *untouchedOwner.OwnerTeamID != teamSecurity.ID {
		t.Fatalf("payments owner after apply = %+v, want team-security (untouched)", untouchedOwner)
	}
}

// TestGrantStaticTokensValidationAndInstantKillCascade verifies POST/GET /v1/grants/{grant_id}/tokens
// fail-closed guards (unapproved, static disabled, narrowing violation, viewer 403), full-scope inheritance,
// and synchronous instant-kill cascade killing BOTH minted Ed25519 JWTs AND static tokens (root + depth-1 child + SSE).
func TestGrantStaticTokensValidationAndInstantKillCascade(t *testing.T) {
	t.Setenv("FUSED_ALLOW_LOOPBACK_OIDC", "true")
	const engineOrigin = "https://engine.acme.internal"

	accountID := uuid.New()
	workspaceID := uuid.New()
	bucket := store.Bucket{ID: uuid.New(), Name: "prod-bucket", IsDefault: true}
	baseGrantStore := newExecutionGrantTestStore(bucket)
	joinedStore := &grantJoinedTokenStore{executionGrantTestStore: baseGrantStore}

	teamBilling := store.Team{ID: uuid.New(), Name: "Billing", Slug: "team-billing", Status: store.TeamStatusActive}
	baseGrantStore.seedTeam(teamBilling)
	svcBilling := uuid.New()
	baseGrantStore.seedService(svcBilling, "acme-billing", &teamBilling.ID)

	adminSubject := uuid.New()
	approverSubject := uuid.New()
	baseGrantStore.seedMembership(approverSubject, teamBilling.ID)

	bucketGrants := []accesscontrol.Grant{{
		Permission: accesscontrol.PermissionBucketUse,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucket.ID},
	}}
	adminActor := makeControlActorWithBuckets(accountID, workspaceID, adminSubject, bucketGrants,
		accesscontrol.PermissionTokenManage, accesscontrol.PermissionTokenRead, accesscontrol.PermissionAccessManage)
	readerActor := makeControlActor(accountID, workspaceID, uuid.New(), accesscontrol.PermissionTokenRead)
	viewerActor := makeControlActor(accountID, workspaceID, uuid.New(), accesscontrol.PermissionWorkspaceRead)
	approverActor := makeControlActor(accountID, workspaceID, approverSubject)

	genKey, err := oidcverify.GenerateEd25519SigningKey()
	if err != nil {
		t.Fatalf("GenerateEd25519SigningKey: %v", err)
	}
	keyRing := auth.NewStaticSigningKeyRing(genKey.KID, genKey.PrivateKey, map[string]ed25519.PublicKey{genKey.KID: genKey.PublicKey}, []json.RawMessage{genKey.PublicKeyJWK})
	staticValidator := auth.NewExecutionTokenValidator(joinedStore)
	grantCache := auth.NewGrantStateCache(joinedStore)
	mintedValidator := auth.NewMintedJWTValidator(auth.MintedJWTValidatorOptions{
		KeyRing: keyRing, GrantCache: grantCache, RevokedLoader: joinedStore,
		ExpectedIssuer: engineOrigin, ExpectedAudience: engineOrigin,
	})
	compositeValidator := auth.NewCompositeExecutionTokenValidator(staticValidator, mintedValidator)
	sseHub := NewEventStreamHub()
	sseHandler := &EventStreamHandler{hub: sseHub}
	fanout := apptokeninvalidation.NewFanoutInvalidator(compositeValidator, sseHandler)
	broadcaster := apptokeninvalidation.NewExecutionGrantBroadcaster(fanout, nil)

	router := chi.NewRouter()
	MountExecutionGrantControlRoutes(router, ExecutionGrantControlDeps{Store: joinedStore, KeyRing: keyRing, Broadcaster: broadcaster, PublicURL: engineOrigin})
	MountExecutionTokenControlRoutes(router, joinedStore, nil)
	MountExecutionTokenRuntimeRoutesWithSigner(router, joinedStore, compositeValidator, keyRing, engineOrigin)
	// Mount Engine GraphQL so static token listing runs over /engine/graphql.
	if err := MountMCPGraphQLRoute(router, nil, joinedStore, nil, nil, nil, "", nil, nil); err != nil {
		t.Fatalf("MountMCPGraphQLRoute: %v", err)
	}

	// 1. Create a pending locked Grant with allow_static_tokens: false initially -> issuing static token fails 403 grant_not_approved.
	createPending := doJSONRequest(t, router, http.MethodPost, "/v1/grants", &adminActor, map[string]any{
		"name":                 "billing-static",
		"default_bucket":       "prod-bucket",
		"allow":                []string{"acme-billing:getInvoice", "acme-billing:listInvoices"},
		"transports":           []string{"runtime", "mcp"},
		"allow_static_tokens":  false,
		"can_delegate":         true,
		"max_child_ttl_sec":    600,
		"rate_limit_rpm":       50,
		"concurrency_limit":    5,
		"allow_developer_mint": true,
	}, "")
	if createPending.Code != http.StatusCreated {
		t.Fatalf("create pending grant = %d %s", createPending.Code, createPending.Body.String())
	}
	unapprovedRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/billing-static/tokens", &adminActor, map[string]any{
		"name": "too-early",
	}, "")
	if unapprovedRec.Code != http.StatusForbidden || !strings.Contains(unapprovedRec.Body.String(), "grant_not_approved") {
		t.Fatalf("pending Grant static token = %d %s, want 403 grant_not_approved", unapprovedRec.Code, unapprovedRec.Body.String())
	}

	// 2. Approve Grant while allow_static_tokens=false -> issuing static token fails 403 grant_static_tokens_disabled.
	if rec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/billing-static/approvals/acme-billing/approve", &approverActor, nil, ""); rec.Code != http.StatusOK {
		t.Fatalf("approve grant = %d %s", rec.Code, rec.Body.String())
	}
	disabledRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/billing-static/tokens", &adminActor, map[string]any{
		"name": "disabled-static",
	}, "")
	if disabledRec.Code != http.StatusForbidden || !strings.Contains(disabledRec.Body.String(), "grant_static_tokens_disabled") {
		t.Fatalf("disabled static token = %d %s, want 403 grant_static_tokens_disabled", disabledRec.Code, disabledRec.Body.String())
	}

	// 3. Create an approved Grant with allow_static_tokens=true and test narrowing violations + full inheritance + instant-kill!
	svcOpen := uuid.New()
	baseGrantStore.seedService(svcOpen, "open-svc", nil)
	enableStaticRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants", &adminActor, map[string]any{
		"name":                 "open-static-grant",
		"default_bucket":       "prod-bucket",
		"allow":                []string{"open-svc:read", "open-svc:list"},
		"transports":           []string{"runtime", "mcp"},
		"allow_static_tokens":  true,
		"allow_developer_mint": true,
		"can_delegate":         true,
		"max_child_ttl_sec":    600,
		"max_ttl_sec":          3600,
		"rate_limit_rpm":       40,
		"concurrency_limit":    4,
	}, "")
	if enableStaticRec.Code != http.StatusCreated {
		t.Fatalf("create open-static-grant = %d %s", enableStaticRec.Code, enableStaticRec.Body.String())
	}
	var openGrantWrap struct {
		Grant store.ExecutionGrant `json:"grant"`
	}
	_ = json.Unmarshal(enableStaticRec.Body.Bytes(), &openGrantWrap)

	// Narrowing violation (widening ops, transports, rate_limit_rpm, or max_child_ttl_sec) MUST fail 403 token_narrowing_violation!
	for _, badPayload := range []map[string]any{
		{"name": "widen-op", "allow": []string{"open-svc:delete"}},
		{"name": "widen-transport", "transports": []string{"webhooks"}},
		{"name": "widen-rpm", "rate_limit_rpm": 100},
		{"name": "widen-child-ttl", "max_child_ttl_sec": 900},
	} {
		rec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/open-static-grant/tokens", &adminActor, badPayload, "")
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "token_narrowing_violation") {
			t.Fatalf("bad narrowing payload %v = %d %s, want 403 token_narrowing_violation", badPayload, rec.Code, rec.Body.String())
		}
	}

	// Omitting narrowing fields inherits full Grant scope and returns 201 with one-time secret headers!
	mintStaticRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/open-static-grant/tokens", &adminActor, map[string]any{
		"name": "ci-runner-static",
	}, "")
	if mintStaticRec.Code != http.StatusCreated || mintStaticRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("mint Grant static token = %d cc=%q body=%s", mintStaticRec.Code, mintStaticRec.Header().Get("Cache-Control"), mintStaticRec.Body.String())
	}
	var staticRoot ExecutionTokenResponse
	_ = json.Unmarshal(mintStaticRec.Body.Bytes(), &staticRoot)
	if len(staticRoot.Allow) != 2 || staticRoot.GrantID == nil || *staticRoot.GrantID != openGrantWrap.Grant.ID || staticRoot.GrantRev == nil || *staticRoot.GrantRev != 1 {
		t.Fatalf("static root did not inherit full Grant scope/metadata: %+v", staticRoot)
	}

	// Viewer lacks token.read -> GraphQL executionGrantTokens returns forbidden error; token.read actor gets token summary with zero plaintext!
	viewerGQLRec := doJSONRequest(t, router, http.MethodPost, "/engine/graphql", &viewerActor, map[string]any{
		"query": `query { executionGrantTokens(grant: "open-static-grant") { id name } }`,
	}, "")
	if viewerGQLRec.Code != http.StatusOK || !strings.Contains(viewerGQLRec.Body.String(), "forbidden") {
		t.Fatalf("viewer GraphQL executionGrantTokens = %d %s, want forbidden error", viewerGQLRec.Code, viewerGQLRec.Body.String())
	}
	listRec := doJSONRequest(t, router, http.MethodPost, "/engine/graphql", &readerActor, map[string]any{
		"query": `query { executionGrantTokens(grant: "open-static-grant") { id name grant_id grant_rev allowed_operations } }`,
	}, "")
	if listRec.Code != http.StatusOK || strings.Contains(listRec.Body.String(), staticRoot.Token) || !strings.Contains(listRec.Body.String(), staticRoot.ID.String()) {
		t.Fatalf("reader GraphQL executionGrantTokens = %d %s", listRec.Code, listRec.Body.String())
	}

	// Derive depth-1 substitute token from static root AND mint a short-lived Ed25519 JWT from the SAME Grant!
	subRec := doJSONRequest(t, router, http.MethodPost, "/v1/tokens/substitute", nil, map[string]any{
		"name": "ci-sub-step", "allow": []string{"open-svc:read"}, "transports": []string{"runtime"}, "expires_in": 300,
	}, staticRoot.Token)
	if subRec.Code != http.StatusCreated {
		t.Fatalf("static substitute = %d %s", subRec.Code, subRec.Body.String())
	}
	var staticSub ExecutionTokenResponse
	_ = json.Unmarshal(subRec.Body.Bytes(), &staticSub)

	jwtMintRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/open-static-grant/mint", &adminActor, map[string]any{
		"allow": []string{"open-svc:read"}, "expires_in": 300,
	}, "")
	if jwtMintRec.Code != http.StatusOK {
		t.Fatalf("developer mint JWT = %d %s", jwtMintRec.Code, jwtMintRec.Body.String())
	}
	var jwtResp TokenExchangeResponse
	_ = json.Unmarshal(jwtMintRec.Body.Bytes(), &jwtResp)

	// Warm ALL THREE tokens in CompositeExecutionTokenValidator cache and register a live SSE stream for the static token.
	rootIdentity, err := compositeValidator.ValidateExecutionToken(context.Background(), staticRoot.Token)
	if err != nil {
		t.Fatalf("warm static root failed: %v", err)
	}
	if _, err := compositeValidator.ValidateExecutionToken(context.Background(), staticSub.Token); err != nil {
		t.Fatalf("warm static sub failed: %v", err)
	}
	if _, err := compositeValidator.ValidateExecutionToken(context.Background(), jwtResp.AccessToken); err != nil {
		t.Fatalf("warm minted JWT failed: %v", err)
	}
	// Verify static token propagates Grant quota ceilings for 3-tier TokenQuotaLimiter.
	if rootIdentity.GrantID == nil || *rootIdentity.GrantID != openGrantWrap.Grant.ID || rootIdentity.GrantRateLimitRPM == nil || *rootIdentity.GrantRateLimitRPM != 40 {
		t.Fatalf("static token identity missing Grant quota propagation: %+v", rootIdentity)
	}
	_, staticSSECtx, unregisterSSE := sseHub.RegisterWithGrant(context.Background(), rootIdentity.TokenID, rootIdentity.ParentTokenID, rootIdentity.GrantID)
	defer unregisterSSE()

	// Revoke the Grant -> MUST synchronously kill SSE stream, static root, static depth-1 child, AND minted Ed25519 JWT!
	revokeRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/open-static-grant/revoke", &adminActor, nil, "")
	if revokeRec.Code != http.StatusOK {
		t.Fatalf("POST /v1/grants/{id}/revoke = %d %s", revokeRec.Code, revokeRec.Body.String())
	}
	if staticSSECtx.Err() == nil {
		t.Fatal("expected Grant revocation to synchronously cancel live SSE stream backed by static token")
	}
	for label, rawTok := range map[string]string{
		"static-root": staticRoot.Token,
		"static-sub":  staticSub.Token,
		"minted-jwt":  jwtResp.AccessToken,
	} {
		if _, err := compositeValidator.ValidateExecutionToken(context.Background(), rawTok); !errors.Is(err, auth.ErrExecutionTokenUnauthorized) {
			t.Fatalf("%s unexpectedly remained valid after Grant revocation: err=%v", label, err)
		}
	}
}

// TestCapabilityAppTeamApprovalsAndErgonomicOptionalTargetRoutes verifies that setting ownerTeam on a
// Capability App gates Grants through that owning team, enforces app-owner drift checks, and supports
// ergonomic optional-target approval routes (explicit service/app/team, implicit auto-team, and ambiguity 400).
func TestCapabilityAppTeamApprovalsAndErgonomicOptionalTargetRoutes(t *testing.T) {
	accountID := uuid.New()
	workspaceID := uuid.New()
	bucket := store.Bucket{ID: uuid.New(), Name: "default", IsDefault: true}
	grantStore := newExecutionGrantTestStore(bucket)

	teamApp := store.Team{ID: uuid.New(), Name: "Payments App Team", Slug: "team-app", Status: store.TeamStatusActive}
	teamSvc := store.Team{ID: uuid.New(), Name: "Core Billing Team", Slug: "team-svc", Status: store.TeamStatusActive}
	teamOther := store.Team{ID: uuid.New(), Name: "Other Team", Slug: "team-other", Status: store.TeamStatusActive}
	grantStore.seedTeam(teamApp)
	grantStore.seedTeam(teamSvc)
	grantStore.seedTeam(teamOther)

	// Underlying service for payments-app is UNLOCKED; payments-app itself is owned by team-app!
	openSvcID := uuid.New()
	lockedSvcID := uuid.New()
	grantStore.seedService(openSvcID, "open-ledger", nil)
	grantStore.seedService(lockedSvcID, "core-billing", &teamSvc.ID)

	paymentsAppFamilyID := uuid.New()
	grantStore.seedAppFamily(sandbox.CapabilityAppSnapshot{
		AppFamilyID: paymentsAppFamilyID,
		Slug:        "payments-app",
		OwnerTeamID: &teamApp.ID,
		Versions: []sandbox.CapabilityAppVersionSnapshot{{
			AppID:     uuid.New(),
			Version:   "1.0.0",
			Status:    store.AppStatusActive,
			CreatedAt: time.Now().UTC(),
			Bundle: &store.UnifiedAppBundle{
				Manifest: mustTestCapabilityManifest(t, "payments-app", "1.0.0", map[string][]string{
					"charge": {"open-ledger:write"},
				}),
			},
		}},
	})

	// Second service ALSO owned by team-app so we test atomic multi-row team batch approval!
	appOwnedSvcID := uuid.New()
	grantStore.seedService(appOwnedSvcID, "app-helper", &teamApp.ID)

	adminSubject := uuid.New()
	appApproverSubject := uuid.New()
	dualApproverSubject := uuid.New()
	grantStore.seedMembership(appApproverSubject, teamApp.ID)
	grantStore.seedMembership(dualApproverSubject, teamApp.ID)
	grantStore.seedMembership(dualApproverSubject, teamSvc.ID)

	bucketGrants := []accesscontrol.Grant{{
		Permission: accesscontrol.PermissionBucketUse,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucket.ID},
	}}
	adminActor := makeControlActorWithBuckets(accountID, workspaceID, adminSubject, bucketGrants, accesscontrol.PermissionTokenManage, accesscontrol.PermissionTokenRead)
	appMemberCreator := makeControlActorWithBuckets(accountID, workspaceID, appApproverSubject, bucketGrants, accesscontrol.PermissionTokenManage, accesscontrol.PermissionTokenRead)
	appApprover := makeControlActor(accountID, workspaceID, appApproverSubject)
	dualApprover := makeControlActor(accountID, workspaceID, dualApproverSubject)

	router := chi.NewRouter()
	MountExecutionGrantControlRoutes(router, ExecutionGrantControlDeps{Store: grantStore})

	// 1. Active member of team-app creating a Grant touching ONLY payments-app:charge gets immediate auto-approval!
	autoRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants", &appMemberCreator, map[string]any{
		"name": "auto-app-grant", "default_bucket": "default", "allow": []string{"payments-app:charge"},
	}, "")
	if autoRec.Code != http.StatusCreated {
		t.Fatalf("auto-approved app Grant = %d %s", autoRec.Code, autoRec.Body.String())
	}
	var autoResp struct {
		Grant store.ExecutionGrant `json:"grant"`
	}
	_ = json.Unmarshal(autoRec.Body.Bytes(), &autoResp)
	if autoResp.Grant.ApprovalStatus != store.ExecutionGrantApproved {
		t.Fatalf("expected auto-approved app Grant, got %q", autoResp.Grant.ApprovalStatus)
	}

	// 2. Non-member creating a Grant touching payments-app (team-app), app-helper (team-app), and core-billing (team-svc) -> pending_approval with 3 rows!
	multiRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants", &adminActor, map[string]any{
		"name":           "multi-target-grant",
		"default_bucket": "default",
		"allow":          []string{"payments-app:charge", "app-helper:ping", "core-billing:getInvoice"},
	}, "")
	if multiRec.Code != http.StatusCreated {
		t.Fatalf("create multi-target-grant = %d %s", multiRec.Code, multiRec.Body.String())
	}
	var multiResp struct {
		Grant store.ExecutionGrant `json:"grant"`
	}
	_ = json.Unmarshal(multiRec.Body.Bytes(), &multiResp)
	if multiResp.Grant.ApprovalStatus != store.ExecutionGrantPendingApproval || len(multiResp.Grant.Approvals) != 3 {
		t.Fatalf("expected pending_approval with 3 rows (app + 2 services), got status=%q rows=%d", multiResp.Grant.ApprovalStatus, len(multiResp.Grant.Approvals))
	}

	// 3. Mutually exclusive target selectors fail closed with 400!
	mutexRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/multi-target-grant/approvals/approve", &dualApprover, map[string]any{
		"service": "core-billing", "app": "payments-app",
	}, "")
	if mutexRec.Code != http.StatusBadRequest {
		t.Fatalf("mutually exclusive approval target = %d, want 400 (%s)", mutexRec.Code, mutexRec.Body.String())
	}

	// 4. Dual approver belonging to BOTH team-app and team-svc omitting target MUST receive 400 approval_target_ambiguous!
	ambigRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/multi-target-grant/approvals/approve", &dualApprover, map[string]any{}, "")
	if ambigRec.Code != http.StatusBadRequest || !strings.Contains(ambigRec.Body.String(), "approval_target_ambiguous") {
		t.Fatalf("ambiguous ergonomic approve = %d %s, want 400 approval_target_ambiguous", ambigRec.Code, ambigRec.Body.String())
	}

	// 5. appApprover belongs ONLY to team-app -> empty-body ergonomic approve atomically approves BOTH payments-app AND app-helper!
	batchAppRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/multi-target-grant/approvals/approve", &appApprover, map[string]any{
		"reason": "approved all team-app resources",
	}, "")
	if batchAppRec.Code != http.StatusOK {
		t.Fatalf("implicit single-team ergonomic approve = %d %s", batchAppRec.Code, batchAppRec.Body.String())
	}
	var afterAppBatch struct {
		Grant store.ExecutionGrant `json:"grant"`
	}
	_ = json.Unmarshal(batchAppRec.Body.Bytes(), &afterAppBatch)
	// Grant remains pending until team-svc approves core-billing, while both team-app rows are approved.
	if afterAppBatch.Grant.ApprovalStatus != store.ExecutionGrantPendingApproval {
		t.Fatalf("expected Grant still pending after team-app batch, got %q", afterAppBatch.Grant.ApprovalStatus)
	}
	approvedCount := 0
	for _, a := range afterAppBatch.Grant.Approvals {
		if a.Status == store.GrantServiceApprovalApproved {
			approvedCount++
		}
	}
	if approvedCount != 2 {
		t.Fatalf("expected 2 team-app rows approved atomically, got %d", approvedCount)
	}

	// 6. Now dualApprover has ONLY ONE remaining pending team (team-svc) -> implicit ergonomic approve finishes Grant approval!
	finalApproveRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/multi-target-grant/approvals/approve", &dualApprover, nil, "")
	if finalApproveRec.Code != http.StatusOK {
		t.Fatalf("implicit remaining-team ergonomic approve = %d %s", finalApproveRec.Code, finalApproveRec.Body.String())
	}
	var approvedGrantResp struct {
		Grant store.ExecutionGrant `json:"grant"`
	}
	_ = json.Unmarshal(finalApproveRec.Body.Bytes(), &approvedGrantResp)
	if approvedGrantResp.Grant.ApprovalStatus != store.ExecutionGrantApproved {
		t.Fatalf("expected Grant approved after final team approval, got %q", approvedGrantResp.Grant.ApprovalStatus)
	}

	// 7. Path-targeted revoke by Capability App slug (/approvals/payments-app/revoke) immediately revokes the Grant!
	appRevokeRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/multi-target-grant/approvals/payments-app/revoke", &appApprover, map[string]any{
		"reason": "payments-app security stop",
	}, "")
	if appRevokeRec.Code != http.StatusOK {
		t.Fatalf("path-targeted app revoke = %d %s", appRevokeRec.Code, appRevokeRec.Body.String())
	}
	var revokedResp struct {
		Grant store.ExecutionGrant `json:"grant"`
	}
	_ = json.Unmarshal(appRevokeRec.Body.Bytes(), &revokedResp)
	if revokedResp.Grant.ApprovalStatus != store.ExecutionGrantRevoked || revokedResp.Grant.GrantRev != 2 {
		t.Fatalf("expected revoked Grant rev=2, got status=%q rev=%d", revokedResp.Grant.ApprovalStatus, revokedResp.Grant.GrantRev)
	}

	// 8. App owner drift between Grant creation and approval MUST abort approval with 409!
	driftRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants", &adminActor, map[string]any{
		"name": "app-drift-grant", "default_bucket": "default", "allow": []string{"payments-app:charge"},
	}, "")
	if driftRec.Code != http.StatusCreated {
		t.Fatalf("create app-drift-grant = %d %s", driftRec.Code, driftRec.Body.String())
	}
	grantStore.setAppFamilyOwner(paymentsAppFamilyID, &teamOther.ID)
	driftApproveRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/app-drift-grant/approvals/approve", &appApprover, map[string]any{
		"app": "payments-app",
	}, "")
	if driftApproveRec.Code != http.StatusConflict {
		t.Fatalf("app owner drift approve = %d, want 409 (%s)", driftApproveRec.Code, driftApproveRec.Body.String())
	}
}

// TestDeclarativeGrantConfigPlanAndApplyLifecycle exercises POST /grant-config/plan and POST /grant-config/apply
// across create (unlocked & locked), noop, tighten + OIDC binding reconciliation + invalidation, stage_widening + promotion,
// strict JSON/OIDC validation, and plan-revision / source_hash TOCTOU protection.
func TestDeclarativeGrantConfigPlanAndApplyLifecycle(t *testing.T) {
	t.Setenv("FUSED_ALLOW_LOOPBACK_OIDC", "true")
	const engineOrigin = "https://engine.acme.internal"

	accountID := uuid.New()
	workspaceID := uuid.New()
	bucket := store.Bucket{ID: uuid.New(), Name: "prod-bucket", IsDefault: true}
	grantStore := newExecutionGrantTestStore(bucket)
	configRepo := newWave1bGrantConfigRepo()

	teamBilling := store.Team{ID: uuid.New(), Name: "Billing", Slug: "team-billing", Status: store.TeamStatusActive}
	teamDevs := store.Team{ID: uuid.New(), Name: "Devs", Slug: "team-devs", Status: store.TeamStatusActive}
	grantStore.seedTeam(teamBilling)
	grantStore.seedTeam(teamDevs)

	svcOpen := uuid.New()
	svcBilling := uuid.New()
	grantStore.seedService(svcOpen, "open-svc", nil)
	grantStore.seedService(svcBilling, "acme-billing", &teamBilling.ID)

	adminSubject := uuid.New()
	approverSubject := uuid.New()
	grantStore.seedMembership(approverSubject, teamBilling.ID)

	bucketGrants := []accesscontrol.Grant{{
		Permission: accesscontrol.PermissionBucketUse,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucket.ID},
	}}
	adminActor := makeControlActorWithBuckets(accountID, workspaceID, adminSubject, bucketGrants,
		accesscontrol.PermissionTokenManage, accesscontrol.PermissionTokenRead, accesscontrol.PermissionAccessManage)
	approverActor := makeControlActor(accountID, workspaceID, approverSubject)

	workloadIdP := startFakeOIDCIdP(t)
	if _, err := grantStore.CreateOIDCProvider(context.Background(), store.OIDCProvider{
		Name: "k8s-prod", Issuer: workloadIdP.server.URL, JWKSURI: workloadIdP.server.URL + "/jwks",
		Usage: store.OIDCProviderUsageWorkload, AllowedAlgs: []string{"RS256"}, MaxClockSkewSec: 60, Enabled: true,
	}); err != nil {
		t.Fatalf("seed OIDC provider: %v", err)
	}

	genKey, _ := oidcverify.GenerateEd25519SigningKey()
	keyRing := auth.NewStaticSigningKeyRing(genKey.KID, genKey.PrivateKey, map[string]ed25519.PublicKey{genKey.KID: genKey.PublicKey}, []json.RawMessage{genKey.PublicKeyJWK})
	grantCache := auth.NewGrantStateCache(grantStore)
	mintedValidator := auth.NewMintedJWTValidator(auth.MintedJWTValidatorOptions{
		KeyRing: keyRing, GrantCache: grantCache, RevokedLoader: grantStore,
		ExpectedIssuer: engineOrigin, ExpectedAudience: engineOrigin,
	})
	broadcaster := apptokeninvalidation.NewExecutionGrantBroadcaster(apptokeninvalidation.NewFanoutInvalidator(mintedValidator), nil)
	deps := ExecutionGrantControlDeps{Store: grantStore, KeyRing: keyRing, Broadcaster: broadcaster, PublicURL: engineOrigin}

	router := chi.NewRouter()
	MountGrantConfigRoutes(router, configRepo, deps)
	MountExecutionGrantControlRoutes(router, deps)

	// 1. Strict JSON decoder rejects unknown fields, wrong apiVersion/kind, and unsafe OIDC rules with 400!
	for name, badReq := range map[string]any{
		"unknown-field": map[string]any{
			"config": map[string]any{"apiVersion": "fused/v1", "kind": "grant", "name": "bad", "default_bucket": "prod-bucket", "allow": []string{"open-svc:read"}, "unknown_key": true},
		},
		"bad-kind": map[string]any{
			"config": map[string]any{"apiVersion": "fused/v1", "kind": "workspace", "name": "bad", "default_bucket": "prod-bucket", "allow": []string{"open-svc:read"}},
		},
		"unsafe-oidc": map[string]any{
			"config": map[string]any{
				"apiVersion": "fused/v1", "kind": "grant", "name": "bad-oidc", "default_bucket": "prod-bucket", "allow": []string{"open-svc:read"},
				"oidc_bindings": []map[string]any{{"name": "weak", "oidc_provider_id": "k8s-prod", "claim_rules": []map[string]any{{"claim": "sub", "op": "exists"}}}},
			},
		},
	} {
		rec := doJSONRequestWithRevision(t, router, http.MethodPost, "/grant-config/plan", &adminActor, nil, badReq)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad plan %s = %d %s, want 400", name, rec.Code, rec.Body.String())
		}
	}

	// 2. Plan & apply unlocked Grant with OIDC binding -> create -> 200 applied; re-plan -> noop -> 200 without rev bump!
	unlockedDoc := map[string]any{
		"apiVersion":     "fused/v1",
		"kind":           "grant",
		"name":           "open-workload",
		"owner_team":     "team-devs",
		"default_bucket": "prod-bucket",
		"allow":          []string{"open-svc:read", "open-svc:list"},
		"transports":     []string{"runtime"},
		"oidc_bindings": []map[string]any{{
			"name": "worker-a", "oidc_provider_id": "k8s-prod",
			"claim_rules": []map[string]any{{"claim": "sub", "op": "eq", "value": "sa:worker-a"}},
		}},
	}
	planOpenRec := doJSONRequestWithRevision(t, router, http.MethodPost, "/grant-config/plan", &adminActor, nil, map[string]any{"config": unlockedDoc})
	if planOpenRec.Code != http.StatusOK {
		t.Fatalf("plan open-workload = %d %s", planOpenRec.Code, planOpenRec.Body.String())
	}
	var openPlan GrantConfigPlanResponse
	_ = json.Unmarshal(planOpenRec.Body.Bytes(), &openPlan)
	if openPlan.Action != grantPlanActionCreate || len(openPlan.RequiresApprovalTeams) != 0 {
		t.Fatalf("unexpected open create plan: %+v", openPlan)
	}

	// TOCTOU guards on /grant-config/apply: missing context revision -> 403; mismatched revision -> 409; mismatched hash -> 409!
	if rec := doJSONRequestWithRevision(t, router, http.MethodPost, "/grant-config/apply", &adminActor, nil, GrantConfigApplyRequest{
		PlanID: openPlan.PlanID, PlanRevision: openPlan.PlanRevision, SourceHash: openPlan.SourceHash,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("apply without authorized revision = %d, want 403", rec.Code)
	}
	wrongRev := 99
	if rec := doJSONRequestWithRevision(t, router, http.MethodPost, "/grant-config/apply", &adminActor, &wrongRev, GrantConfigApplyRequest{
		PlanID: openPlan.PlanID, PlanRevision: openPlan.PlanRevision, SourceHash: openPlan.SourceHash,
	}); rec.Code != http.StatusConflict {
		t.Fatalf("apply with mismatched revision = %d, want 409", rec.Code)
	}
	if rec := doJSONRequestWithRevision(t, router, http.MethodPost, "/grant-config/apply", &adminActor, &openPlan.PlanRevision, GrantConfigApplyRequest{
		PlanID: openPlan.PlanID, PlanRevision: openPlan.PlanRevision, SourceHash: "tampered-hash",
	}); rec.Code != http.StatusConflict {
		t.Fatalf("apply with tampered source_hash = %d, want 409", rec.Code)
	}

	// Valid apply commits unlocked Grant + OIDC binding atomically (200 OK).
	applyOpenRec := doJSONRequestWithRevision(t, router, http.MethodPost, "/grant-config/apply", &adminActor, &openPlan.PlanRevision, GrantConfigApplyRequest{
		PlanID: openPlan.PlanID, PlanRevision: openPlan.PlanRevision, SourceHash: openPlan.SourceHash,
	})
	if applyOpenRec.Code != http.StatusOK {
		t.Fatalf("apply open-workload = %d %s", applyOpenRec.Code, applyOpenRec.Body.String())
	}
	var applyOpenResp struct {
		Status string               `json:"status"`
		Grant  store.ExecutionGrant `json:"grant"`
	}
	_ = json.Unmarshal(applyOpenRec.Body.Bytes(), &applyOpenResp)
	if applyOpenResp.Status != "applied" || applyOpenResp.Grant.ApprovalStatus != store.ExecutionGrantApproved || len(applyOpenResp.Grant.OIDCBindings) != 1 {
		t.Fatalf("unexpected open apply response: %+v", applyOpenResp)
	}

	// Re-planning identical config produces action="noop" and apply does NOT bump grant_rev!
	noopPlanRec := doJSONRequestWithRevision(t, router, http.MethodPost, "/grant-config/plan", &adminActor, nil, map[string]any{"config": unlockedDoc})
	var noopPlan GrantConfigPlanResponse
	_ = json.Unmarshal(noopPlanRec.Body.Bytes(), &noopPlan)
	if noopPlan.Action != grantPlanActionNoop {
		t.Fatalf("expected noop plan, got %+v", noopPlan)
	}
	applyNoopRec := doJSONRequestWithRevision(t, router, http.MethodPost, "/grant-config/apply", &adminActor, &noopPlan.PlanRevision, GrantConfigApplyRequest{
		PlanID: noopPlan.PlanID, PlanRevision: noopPlan.PlanRevision, SourceHash: noopPlan.SourceHash,
	})
	if applyNoopRec.Code != http.StatusOK {
		t.Fatalf("apply noop = %d %s", applyNoopRec.Code, applyNoopRec.Body.String())
	}
	liveOpen, _ := grantStore.GetExecutionGrant(context.Background(), "open-workload")
	if liveOpen.GrantRev != 1 {
		t.Fatalf("noop apply unexpectedly bumped grant_rev to %d", liveOpen.GrantRev)
	}

	// 3. Locked-service declarative Grant lifecycle: create (202 pending_approval) -> approve -> tighten (200 rev++) -> stage_widening (202 + promote)!
	lockedDoc := map[string]any{
		"apiVersion":     "fused/v1",
		"kind":           "grant",
		"name":           "billing-workload",
		"default_bucket": "prod-bucket",
		"allow":          []string{"acme-billing:getInvoice", "acme-billing:listInvoices"},
		"transports":     []string{"runtime", "mcp"},
		"oidc_bindings": []map[string]any{
			{"name": "sa-a", "oidc_provider_id": "k8s-prod", "claim_rules": []map[string]any{{"claim": "sub", "op": "eq", "value": "sa:a"}}},
			{"name": "sa-b", "oidc_provider_id": "k8s-prod", "claim_rules": []map[string]any{{"claim": "sub", "op": "eq", "value": "sa:b"}}},
		},
	}
	lockedPlanRec := doJSONRequestWithRevision(t, router, http.MethodPost, "/grant-config/plan", &adminActor, nil, map[string]any{"config": lockedDoc})
	if lockedPlanRec.Code != http.StatusOK {
		t.Fatalf("plan locked billing-workload = %d %s", lockedPlanRec.Code, lockedPlanRec.Body.String())
	}
	var lockedPlan GrantConfigPlanResponse
	_ = json.Unmarshal(lockedPlanRec.Body.Bytes(), &lockedPlan)
	if lockedPlan.Action != grantPlanActionCreate || len(lockedPlan.RequiresApprovalTeams) != 1 || lockedPlan.RequiresApprovalTeams[0] != "team-billing" {
		t.Fatalf("unexpected locked create plan: %+v", lockedPlan)
	}
	applyLockedRec := doJSONRequestWithRevision(t, router, http.MethodPost, "/grant-config/apply", &adminActor, &lockedPlan.PlanRevision, GrantConfigApplyRequest{
		PlanID: lockedPlan.PlanID, PlanRevision: lockedPlan.PlanRevision, SourceHash: lockedPlan.SourceHash,
	})
	if applyLockedRec.Code != http.StatusAccepted {
		t.Fatalf("apply locked create = %d %s, want 202", applyLockedRec.Code, applyLockedRec.Body.String())
	}

	// Team billing approves -> Grant becomes approved at rev 1!
	if rec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/billing-workload/approvals/approve", &approverActor, nil, ""); rec.Code != http.StatusOK {
		t.Fatalf("approve billing-workload = %d %s", rec.Code, rec.Body.String())
	}

	// Pure tightening: narrow allow to getInvoice only + drop sa-b OIDC binding -> plans "tighten" -> applies 200 immediately (rev 2)!
	tightenedDoc := map[string]any{
		"apiVersion":     "fused/v1",
		"kind":           "grant",
		"name":           "billing-workload",
		"default_bucket": "prod-bucket",
		"allow":          []string{"acme-billing:getInvoice"},
		"transports":     []string{"runtime"},
		"oidc_bindings": []map[string]any{
			{"name": "sa-a", "oidc_provider_id": "k8s-prod", "claim_rules": []map[string]any{{"claim": "sub", "op": "eq", "value": "sa:a"}}},
		},
	}
	tightenPlanRec := doJSONRequestWithRevision(t, router, http.MethodPost, "/grant-config/plan", &adminActor, nil, map[string]any{"config": tightenedDoc})
	var tightenPlan GrantConfigPlanResponse
	_ = json.Unmarshal(tightenPlanRec.Body.Bytes(), &tightenPlan)
	if tightenPlan.Action != grantPlanActionTighten || len(tightenPlan.RequiresApprovalTeams) != 0 {
		t.Fatalf("expected pure tighten plan without approval teams, got %+v", tightenPlan)
	}
	applyTightenRec := doJSONRequestWithRevision(t, router, http.MethodPost, "/grant-config/apply", &adminActor, &tightenPlan.PlanRevision, GrantConfigApplyRequest{
		PlanID: tightenPlan.PlanID, PlanRevision: tightenPlan.PlanRevision, SourceHash: tightenPlan.SourceHash,
	})
	if applyTightenRec.Code != http.StatusOK {
		t.Fatalf("apply tighten = %d %s", applyTightenRec.Code, applyTightenRec.Body.String())
	}
	tightLive, _ := grantStore.GetExecutionGrant(context.Background(), "billing-workload")
	if tightLive.GrantRev != 2 || len(tightLive.AllowedOperations) != 1 || len(tightLive.OIDCBindings) != 1 {
		t.Fatalf("unexpected tightened Grant state: rev=%d ops=%v bindings=%d", tightLive.GrantRev, tightLive.AllowedOperations, len(tightLive.OIDCBindings))
	}

	// Widening: add acme-billing:refundInvoice AND a new OIDC binding sa-c -> plans "stage_widening" -> apply returns 202 with change_request!
	widenedDoc := map[string]any{
		"apiVersion":     "fused/v1",
		"kind":           "grant",
		"name":           "billing-workload",
		"default_bucket": "prod-bucket",
		"allow":          []string{"acme-billing:getInvoice", "acme-billing:refundInvoice"},
		"transports":     []string{"runtime"},
		"oidc_bindings": []map[string]any{
			{"name": "sa-a", "oidc_provider_id": "k8s-prod", "claim_rules": []map[string]any{{"claim": "sub", "op": "eq", "value": "sa:a"}}},
			{"name": "sa-c", "oidc_provider_id": "k8s-prod", "claim_rules": []map[string]any{{"claim": "sub", "op": "eq", "value": "sa:c"}}},
		},
	}
	widenPlanRec := doJSONRequestWithRevision(t, router, http.MethodPost, "/grant-config/plan", &adminActor, nil, map[string]any{"config": widenedDoc})
	var widenPlan GrantConfigPlanResponse
	_ = json.Unmarshal(widenPlanRec.Body.Bytes(), &widenPlan)
	if widenPlan.Action != grantPlanActionStageWidening || len(widenPlan.RequiresApprovalTeams) != 1 || widenPlan.RequiresApprovalTeams[0] != "team-billing" {
		t.Fatalf("expected stage_widening requiring team-billing, got %+v", widenPlan)
	}
	applyWidenRec := doJSONRequestWithRevision(t, router, http.MethodPost, "/grant-config/apply", &adminActor, &widenPlan.PlanRevision, GrantConfigApplyRequest{
		PlanID: widenPlan.PlanID, PlanRevision: widenPlan.PlanRevision, SourceHash: widenPlan.SourceHash,
	})
	if applyWidenRec.Code != http.StatusAccepted {
		t.Fatalf("apply stage_widening = %d %s, want 202", applyWidenRec.Code, applyWidenRec.Body.String())
	}
	var stagedApplyResp struct {
		Status        string                    `json:"status"`
		Grant         store.ExecutionGrant      `json:"grant"`
		ChangeRequest *store.GrantChangeRequest `json:"change_request"`
	}
	_ = json.Unmarshal(applyWidenRec.Body.Bytes(), &stagedApplyResp)
	if stagedApplyResp.Status != "pending_approval" || stagedApplyResp.ChangeRequest == nil || stagedApplyResp.Grant.GrantRev != 2 {
		t.Fatalf("unexpected staged widening apply response: %+v", stagedApplyResp)
	}

	// Approving the staged widening promotes BOTH the new allow op AND the new OIDC binding sa-c and bumps grant_rev to 3!
	promoteRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/billing-workload/approvals/approve", &approverActor, nil, "")
	if promoteRec.Code != http.StatusOK {
		t.Fatalf("promote declarative widening = %d %s", promoteRec.Code, promoteRec.Body.String())
	}
	promotedLive, _ := grantStore.GetExecutionGrant(context.Background(), "billing-workload")
	if promotedLive.GrantRev != 3 || len(promotedLive.AllowedOperations) != 2 || len(promotedLive.OIDCBindings) != 2 {
		t.Fatalf("promoted declarative Grant mismatch: rev=%d ops=%v bindings=%d", promotedLive.GrantRev, promotedLive.AllowedOperations, len(promotedLive.OIDCBindings))
	}
}

// TestActorModeRequiredForbidsStaticTokensAndDeveloperMint verifies defense-in-depth across Grant creation,
// Grant updates, declarative /grant-config/plan, POST /v1/grants/{id}/tokens, POST /v1/grants/{id}/mint,
// and AuthorizeToken so actor_mode='required' can never be bypassed by static or actor-less developer tokens.
func TestActorModeRequiredForbidsStaticTokensAndDeveloperMint(t *testing.T) {
	const engineOrigin = "https://engine.acme.internal"

	accountID := uuid.New()
	workspaceID := uuid.New()
	bucket := store.Bucket{ID: uuid.New(), Name: "prod-bucket", IsDefault: true}
	baseGrantStore := newExecutionGrantTestStore(bucket)
	joinedStore := &grantJoinedTokenStore{executionGrantTestStore: baseGrantStore}
	configRepo := newWave1bGrantConfigRepo()

	svcOpen := uuid.New()
	baseGrantStore.seedService(svcOpen, "open-svc", nil)

	adminSubject := uuid.New()
	bucketGrants := []accesscontrol.Grant{{
		Permission: accesscontrol.PermissionBucketUse,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucket.ID},
	}}
	adminActor := makeControlActorWithBuckets(accountID, workspaceID, adminSubject, bucketGrants,
		accesscontrol.PermissionTokenManage, accesscontrol.PermissionTokenRead, accesscontrol.PermissionAccessManage)

	genKey, err := oidcverify.GenerateEd25519SigningKey()
	if err != nil {
		t.Fatalf("GenerateEd25519SigningKey: %v", err)
	}
	keyRing := auth.NewStaticSigningKeyRing(genKey.KID, genKey.PrivateKey, map[string]ed25519.PublicKey{genKey.KID: genKey.PublicKey}, []json.RawMessage{genKey.PublicKeyJWK})
	deps := ExecutionGrantControlDeps{Store: joinedStore, KeyRing: keyRing, PublicURL: engineOrigin}

	router := chi.NewRouter()
	MountExecutionGrantControlRoutes(router, deps)
	MountGrantConfigRoutes(router, configRepo, deps)

	// 1. POST /v1/grants with actor_mode='required' AND allow_static_tokens=true MUST fail closed with 400.
	badCreateRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants", &adminActor, map[string]any{
		"name":                "bad-actor-static",
		"default_bucket":      "prod-bucket",
		"allow":               []string{"open-svc:read"},
		"actor_mode":          "required",
		"allow_static_tokens": true,
	}, "")
	if badCreateRec.Code != http.StatusBadRequest {
		t.Fatalf("POST /v1/grants actor_mode=required + allow_static_tokens=true = %d %s, want 400", badCreateRec.Code, badCreateRec.Body.String())
	}

	// 2. POST /grant-config/plan with actor_mode='required' AND allow_static_tokens=true MUST fail closed with 400.
	badPlanRec := doJSONRequestWithRevision(t, router, http.MethodPost, "/grant-config/plan", &adminActor, nil, map[string]any{
		"config": map[string]any{
			"apiVersion":          "fused/v1",
			"kind":                "grant",
			"name":                "bad-declarative-actor-static",
			"default_bucket":      "prod-bucket",
			"allow":               []string{"open-svc:read"},
			"actor_mode":          "required",
			"allow_static_tokens": true,
		},
	})
	if badPlanRec.Code != http.StatusBadRequest {
		t.Fatalf("POST /grant-config/plan actor_mode=required + allow_static_tokens=true = %d %s, want 400", badPlanRec.Code, badPlanRec.Body.String())
	}

	// 3. Switching an allow_static_tokens=true Grant to actor_mode='required' without disabling allow_static_tokens MUST fail 400.
	validStaticRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants", &adminActor, map[string]any{
		"name":                "upgradeable-grant",
		"default_bucket":      "prod-bucket",
		"allow":               []string{"open-svc:read"},
		"actor_mode":          "optional",
		"allow_static_tokens": true,
	}, "")
	if validStaticRec.Code != http.StatusCreated {
		t.Fatalf("create upgradeable-grant = %d %s", validStaticRec.Code, validStaticRec.Body.String())
	}
	badUpgradeRec := doJSONRequest(t, router, http.MethodPut, "/v1/grants/upgradeable-grant", &adminActor, map[string]any{
		"actor_mode": "required",
	}, "")
	if badUpgradeRec.Code != http.StatusBadRequest {
		t.Fatalf("PUT /v1/grants upgrading to actor_mode=required while allow_static_tokens=true = %d %s, want 400", badUpgradeRec.Code, badUpgradeRec.Body.String())
	}

	// 4. Create an actor_mode='required' Grant with allow_developer_mint=true: developer mint MUST return 403 grant_actor_required!
	actorReqRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants", &adminActor, map[string]any{
		"name":                 "actor-required-grant",
		"default_bucket":       "prod-bucket",
		"allow":                []string{"open-svc:read"},
		"actor_mode":           "required",
		"allow_developer_mint": true,
	}, "")
	if actorReqRec.Code != http.StatusCreated {
		t.Fatalf("create actor-required-grant = %d %s", actorReqRec.Code, actorReqRec.Body.String())
	}
	devMintRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/actor-required-grant/mint", &adminActor, nil, "")
	if devMintRec.Code != http.StatusForbidden || !strings.Contains(devMintRec.Body.String(), "grant_actor_required") {
		t.Fatalf("developer mint under actor_mode=required = %d %s, want 403 grant_actor_required", devMintRec.Code, devMintRec.Body.String())
	}

	// 5. Defense-in-depth: even if a legacy DB row somehow had allow_static_tokens=true + actor_mode='required',
	// POST /v1/grants/{id}/tokens MUST reject with 403 grant_actor_required AND AuthorizeToken MUST reject pre-existing tokens!
	staticTokRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/upgradeable-grant/tokens", &adminActor, map[string]any{
		"name": "pre-existing-static",
	}, "")
	if staticTokRec.Code != http.StatusCreated {
		t.Fatalf("mint pre-existing static token = %d %s", staticTokRec.Code, staticTokRec.Body.String())
	}
	var preExisting ExecutionTokenResponse
	_ = json.Unmarshal(staticTokRec.Body.Bytes(), &preExisting)

	// Simulate an out-of-band DB row having BOTH actor_mode='required' and allow_static_tokens=true.
	baseGrantStore.gmu.Lock()
	for _, g := range baseGrantStore.grants {
		if g.Name == "upgradeable-grant" {
			g.ActorMode = store.ExecutionGrantActorRequired
		}
	}
	baseGrantStore.gmu.Unlock()

	defenseRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/upgradeable-grant/tokens", &adminActor, map[string]any{
		"name": "bypass-attempt",
	}, "")
	if defenseRec.Code != http.StatusForbidden || !strings.Contains(defenseRec.Body.String(), "grant_actor_required") {
		t.Fatalf("defense-in-depth static token on actor_mode=required = %d %s, want 403 grant_actor_required", defenseRec.Code, defenseRec.Body.String())
	}
	// Pre-existing static token linked to that Grant MUST now fail AuthorizeToken fail-closed.
	if _, err := joinedStore.AuthorizeToken(context.Background(), auth.HashToken(preExisting.Token)); !errors.Is(err, store.ErrExecutionTokenNotFound) {
		t.Fatalf("AuthorizeToken unexpectedly accepted static token under actor_mode=required: err=%v", err)
	}
}

// TestGrantStaticTokensListIncludesFullSavedConfig verifies Engine GraphQL executionGrantTokens
// serializes all non-secret saved configuration fields needed to reconstruct reusable mint commands
// for both active and revoked tokens with zero plaintext.
func TestGrantStaticTokensListIncludesFullSavedConfig(t *testing.T) {
	accountID := uuid.New()
	workspaceID := uuid.New()
	bucket := store.Bucket{ID: uuid.New(), Name: "prod-bucket", IsDefault: true}
	baseGrantStore := newExecutionGrantTestStore(bucket)
	joinedStore := &grantJoinedTokenStore{executionGrantTestStore: baseGrantStore}

	svcID := uuid.New()
	connID := uuid.New()
	resID := uuid.New()
	// Seed a workspace service and active fixed OAuth connection inside the Grant's default bucket.
	baseGrantStore.seedService(svcID, "acme-billing", nil)
	baseGrantStore.registerService(svcID, "acme-billing")
	baseGrantStore.registerConnection(connID, bucket.ID, resID)
	baseGrantStore.inMemoryExecutionTokenStore.resolved[bucket.ID.String()+"|acme-billing|oauth2|user-42"] = store.ExecutionTokenBinding{
		ServiceID:        svcID,
		AuthName:         "oauth2",
		AuthConnectionID: connID,
		ResourceID:       &resID,
	}

	bucketGrants := []accesscontrol.Grant{
		{
			Permission: accesscontrol.PermissionBucketUse,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucket.ID},
		},
		{
			Permission: accesscontrol.PermissionBucketWebhooksSubscribe,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucket.ID},
		},
	}
	adminActor := makeControlActorWithBuckets(accountID, workspaceID, uuid.New(), bucketGrants,
		accesscontrol.PermissionTokenManage, accesscontrol.PermissionTokenRead)
	readerActor := makeControlActor(accountID, workspaceID, uuid.New(), accesscontrol.PermissionTokenRead)
	staticValidator := auth.NewExecutionTokenValidator(joinedStore)

	router := chi.NewRouter()
	MountExecutionGrantControlRoutes(router, ExecutionGrantControlDeps{Store: joinedStore})
	MountExecutionTokenControlRoutes(router, joinedStore, joinedStore)
	MountExecutionTokenRuntimeRoutes(router, joinedStore, staticValidator)
	// Mount Engine GraphQL where control-plane executionGrantTokens queries live.
	if err := MountMCPGraphQLRoute(router, nil, joinedStore, nil, nil, nil, "", nil, nil); err != nil {
		t.Fatalf("MountMCPGraphQLRoute: %v", err)
	}

	// 1. Create an approved Grant with operations, events, transports, version pins, delegation, and quotas.
	createGrantRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants", &adminActor, map[string]any{
		"name":                "billing-reusable",
		"default_bucket":      "prod-bucket",
		"allow":               []string{"acme-billing:getInvoice", "acme-billing:listInvoices"},
		"events":              []string{"acme-billing:invoice.paid", "acme-billing:invoice.voided"},
		"transports":          []string{"runtime", "mcp", "webhooks"},
		"version_pins":        map[string]string{"acme-billing": "1"},
		"allow_static_tokens": true,
		"can_delegate":        true,
		"max_child_ttl_sec":   300,
		"rate_limit_rpm":      60,
		"concurrency_limit":   10,
	}, "")
	// Grant creation must succeed before static token issuance.
	if createGrantRec.Code != http.StatusCreated {
		t.Fatalf("POST /v1/grants = %d %s", createGrantRec.Code, createGrantRec.Body.String())
	}
	var grantWrap struct {
		Grant store.ExecutionGrant `json:"grant"`
	}
	_ = json.Unmarshal(createGrantRec.Body.Bytes(), &grantWrap)

	// 2. Mint a narrowed active fixed-mode static token with explicit pins, events, delegation, limits, and expiry.
	activeMintRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/billing-reusable/tokens", &adminActor, map[string]any{
		"name":              "active-narrowed-fixed",
		"allow":             []string{"acme-billing:getInvoice"},
		"events":            []string{"acme-billing:invoice.paid"},
		"transports":        []string{"runtime", "webhooks"},
		"version_pins":      map[string]string{"acme-billing": "1.2.0"},
		"binding_mode":      "fixed",
		"bindings":          []map[string]any{{"service": "acme-billing", "auth_name": "oauth2", "end_user_ref": "user-42", "resource_id": resID.String()}},
		"can_delegate":      true,
		"max_child_ttl_sec": 120,
		"rate_limit_rpm":    25,
		"concurrency_limit": 4,
		"expires_in":        7200,
	}, "")
	// Narrowed static token issuance must return 201 with one-time plaintext.
	if activeMintRec.Code != http.StatusCreated {
		t.Fatalf("mint active narrowed token = %d %s", activeMintRec.Code, activeMintRec.Body.String())
	}
	var activeTok ExecutionTokenResponse
	_ = json.Unmarshal(activeMintRec.Body.Bytes(), &activeTok)

	// 3. Mint a second static token, touch last_used_at via AuthorizeToken, derive a child, then revoke the root.
	revokedMintRec := doJSONRequest(t, router, http.MethodPost, "/v1/grants/billing-reusable/tokens", &adminActor, map[string]any{
		"name":              "revoked-narrowed-dynamic",
		"allow":             []string{"acme-billing:listInvoices"},
		"events":            []string{},
		"transports":        []string{"mcp"},
		"version_pins":      map[string]string{"acme-billing": "1.0.0"},
		"can_delegate":      true,
		"max_child_ttl_sec": 90,
		"rate_limit_rpm":    15,
		"concurrency_limit": 2,
		"expires_in":        3600,
	}, "")
	// Second static token issuance must succeed before revocation.
	if revokedMintRec.Code != http.StatusCreated {
		t.Fatalf("mint revoked token = %d %s", revokedMintRec.Code, revokedMintRec.Body.String())
	}
	var revokedTok ExecutionTokenResponse
	_ = json.Unmarshal(revokedMintRec.Body.Bytes(), &revokedTok)

	// Derive a depth-1 substitute token from the active root so parent_token_id serialization is also verified.
	subRec := doJSONRequest(t, router, http.MethodPost, "/v1/tokens/substitute", nil, map[string]any{
		"name":       "child-sub",
		"allow":      []string{"acme-billing:getInvoice"},
		"transports": []string{"runtime"},
		"expires_in": 60,
	}, activeTok.Token)
	// Substitute derivation must succeed so list responses include a depth-1 child with parent_token_id.
	if subRec.Code != http.StatusCreated {
		t.Fatalf("POST /v1/tokens/substitute = %d %s", subRec.Code, subRec.Body.String())
	}
	var childTok ExecutionTokenResponse
	_ = json.Unmarshal(subRec.Body.Bytes(), &childTok)

	// Populate last_used_at on the active token and revoke the second token so both timestamps serialize.
	usedAt := time.Now().UTC().Truncate(time.Second)
	baseGrantStore.inMemoryExecutionTokenStore.mu.Lock()
	storedActive := baseGrantStore.inMemoryExecutionTokenStore.tokens[activeTok.ID]
	storedActive.LastUsedAt = &usedAt
	baseGrantStore.inMemoryExecutionTokenStore.tokens[activeTok.ID] = storedActive
	baseGrantStore.inMemoryExecutionTokenStore.mu.Unlock()

	delRec := doJSONRequest(t, router, http.MethodDelete, "/v1/tokens/"+revokedTok.ID.String(), &adminActor, nil, "")
	// Revoking the second static token must succeed with 204 before listing with include_revoked=true.
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /v1/tokens/{id} = %d %s", delRec.Code, delRec.Body.String())
	}

	// 4. Query GraphQL executionGrantTokens(grant: "billing-reusable", include_revoked: true) and assert every required wire key.
	const queryTokens = `query($grant: String!, $revoked: Boolean) {
		executionGrantTokens(grant: $grant, include_revoked: $revoked) {
			id name grant_id grant_rev parent_token_id default_bucket_id
			service_buckets webhook_buckets allowed_operations allowed_events allowed_transports
			version_pins binding_mode
			bindings { service_id auth_name auth_connection_id resource_id }
			can_delegate max_child_ttl_sec rate_limit_rpm concurrency_limit
			expires_at created_at last_used_at revoked_at
		}
	}`
	listRec := doJSONRequest(t, router, http.MethodPost, "/engine/graphql", &readerActor, map[string]any{
		"query":     queryTokens,
		"variables": map[string]any{"grant": "billing-reusable", "revoked": true},
	}, "")
	if listRec.Code != http.StatusOK {
		t.Fatalf("GraphQL executionGrantTokens = %d %s", listRec.Code, listRec.Body.String())
	}
	rawBody := listRec.Body.String()
	// Plaintext credentials must NEVER appear on GraphQL token summary responses.
	for _, secret := range []string{activeTok.Token, revokedTok.Token, childTok.Token, "fused-tok-", "fused-sub-"} {
		if strings.Contains(rawBody, secret) {
			t.Fatalf("GraphQL executionGrantTokens leaked secret material %q", secret)
		}
	}

	var gqlEnvelope struct {
		Data struct {
			Tokens []map[string]any `json:"executionGrantTokens"`
		} `json:"data"`
		Errors []any `json:"errors"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &gqlEnvelope); err != nil || len(gqlEnvelope.Errors) > 0 {
		t.Fatalf("unmarshal GraphQL executionGrantTokens: err=%v errors=%v body=%s", err, gqlEnvelope.Errors, rawBody)
	}
	byID := make(map[string]map[string]any, len(gqlEnvelope.Data.Tokens))
	for _, item := range gqlEnvelope.Data.Tokens {
		if _, leaked := item["token"]; leaked {
			t.Fatalf("GraphQL token summary unexpectedly contained token key: %v", item)
		}
		if idStr, ok := item["id"].(string); ok {
			byID[idStr] = item
		}
	}

	// Verify active fixed-mode root token includes every saved non-secret field and hydrated fixed bindings.
	gotActive, ok := byID[activeTok.ID.String()]
	if !ok {
		t.Fatalf("active token %s missing from GraphQL list response", activeTok.ID)
	}
	assertGrantTokenSummaryFields(t, gotActive, map[string]any{
		"name":              "active-narrowed-fixed",
		"grant_id":          grantWrap.Grant.ID.String(),
		"grant_rev":         float64(1),
		"default_bucket_id": bucket.ID.String(),
		"binding_mode":      "fixed",
		"can_delegate":      true,
		"max_child_ttl_sec": float64(120),
		"rate_limit_rpm":    float64(25),
		"concurrency_limit": float64(4),
	})
	assertStringSliceField(t, gotActive, "allowed_operations", []string{"acme-billing:getInvoice"})
	assertStringSliceField(t, gotActive, "allowed_events", []string{"acme-billing:invoice.paid"})
	assertStringSliceField(t, gotActive, "allowed_transports", []string{"runtime", "webhooks"})
	if pins, ok := gotActive["version_pins"].(map[string]any); !ok || pins["acme-billing"] != "1.2.0" {
		t.Fatalf("active token version_pins = %#v, want acme-billing=1.2.0", gotActive["version_pins"])
	}
	if bindings, ok := gotActive["bindings"].([]any); !ok || len(bindings) != 1 {
		t.Fatalf("active fixed token bindings = %#v, want 1 hydrated binding", gotActive["bindings"])
	} else if b0, _ := bindings[0].(map[string]any); b0["auth_connection_id"] != connID.String() || b0["resource_id"] != resID.String() {
		t.Fatalf("active fixed token binding[0] = %#v, want conn=%s res=%s", b0, connID, resID)
	}
	for _, tsKey := range []string{"expires_at", "created_at", "last_used_at"} {
		if rawTS, ok := gotActive[tsKey].(string); !ok || rawTS == "" {
			t.Fatalf("active token missing timestamp %s: %#v", tsKey, gotActive[tsKey])
		}
	}

	// Verify revoked root token preserves all saved config fields alongside revoked_at for command reconstruction.
	gotRevoked, ok := byID[revokedTok.ID.String()]
	if !ok {
		t.Fatalf("revoked token %s missing from include_revoked=true GraphQL list", revokedTok.ID)
	}
	assertGrantTokenSummaryFields(t, gotRevoked, map[string]any{
		"name":              "revoked-narrowed-dynamic",
		"grant_id":          grantWrap.Grant.ID.String(),
		"grant_rev":         float64(1),
		"binding_mode":      "dynamic",
		"can_delegate":      true,
		"max_child_ttl_sec": float64(90),
		"rate_limit_rpm":    float64(15),
		"concurrency_limit": float64(2),
	})
	assertStringSliceField(t, gotRevoked, "allowed_operations", []string{"acme-billing:listInvoices"})
	assertStringSliceField(t, gotRevoked, "allowed_events", []string{})
	assertStringSliceField(t, gotRevoked, "allowed_transports", []string{"mcp"})
	if pins, ok := gotRevoked["version_pins"].(map[string]any); !ok || pins["acme-billing"] != "1.0.0" {
		t.Fatalf("revoked token version_pins = %#v, want acme-billing=1.0.0", gotRevoked["version_pins"])
	}
	if rawRevokedAt, ok := gotRevoked["revoked_at"].(string); !ok || rawRevokedAt == "" {
		t.Fatalf("revoked token missing revoked_at: %#v", gotRevoked["revoked_at"])
	}

	// Verify depth-1 child carries parent_token_id cleanly on the same Grant GraphQL payload.
	gotChild, ok := byID[childTok.ID.String()]
	if !ok {
		t.Fatalf("child token %s missing from GraphQL grant tokens list", childTok.ID)
	}
	if gotChild["parent_token_id"] != activeTok.ID.String() {
		t.Fatalf("child parent_token_id = %#v, want %s", gotChild["parent_token_id"], activeTok.ID)
	}

	// 5. Verify retired REST GET endpoints are no longer mounted.
	for _, retiredPath := range []string{"/v1/grants/billing-reusable/tokens", "/v1/tokens", "/v1/tokens/" + activeTok.ID.String()} {
		rec := doJSONRequest(t, router, http.MethodGet, retiredPath, &readerActor, nil, "")
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("retired GET %s = %d, want 404 or 405", retiredPath, rec.Code)
		}
	}
}

// assertGrantTokenSummaryFields verifies exact scalar values on a decoded token summary JSON map.
func assertGrantTokenSummaryFields(t *testing.T, got map[string]any, expected map[string]any) {
	t.Helper()
	for key, want := range expected {
		// Fail loudly with field context whenever a required summary key is absent or mismatched.
		if got[key] != want {
			t.Fatalf("token summary field %q = %#v, want %#v", key, got[key], want)
		}
	}
}

// assertStringSliceField verifies a JSON array field serializes as an exact non-null string slice.
func assertStringSliceField(t *testing.T, got map[string]any, key string, want []string) {
	t.Helper()
	rawSlice, ok := got[key].([]any)
	// Require an explicit JSON array (never null or omitted) matching the expected length.
	if !ok || len(rawSlice) != len(want) {
		t.Fatalf("token summary field %q = %#v, want %v", key, got[key], want)
	}
	for i, w := range want {
		// Verify exact canonical ordering and element strings.
		if rawSlice[i] != w {
			t.Fatalf("token summary field %q[%d] = %#v, want %q", key, i, rawSlice[i], w)
		}
	}
}
