package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/config"
	"github.com/Usefused/engine/internal/shared/credentialkeys"
	"github.com/Usefused/engine/internal/shared/db"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/retrypolicy"
	"github.com/Usefused/engine/internal/shared/webhooklifecycle"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// policyObservedRequest records outbound HTTP headers, path, method, and query observed by the fake provider.
type policyObservedRequest struct {
	Method  string
	Path    string
	Headers http.Header
	Query   string
}

// policyTestProvider serves configurable per-path behaviors while recording every inbound HTTP request.
type policyTestProvider struct {
	server        *httptest.Server
	mu            sync.Mutex
	observed      []policyObservedRequest
	flakyFailures atomic.Int32
	slowDelayMs   atomic.Int32
	postFailures  atomic.Int32
}

// newPolicyTestProvider launches an httptest server supporting header echo, transient 503 retries, and slow timeouts.
func newPolicyTestProvider(t *testing.T) *policyTestProvider {
	t.Helper()
	p := &policyTestProvider{}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.observed = append(p.observed, policyObservedRequest{
			Method:  r.Method,
			Path:    r.URL.Path,
			Headers: r.Header.Clone(),
			Query:   r.URL.RawQuery,
		})
		p.mu.Unlock()

		switch r.URL.Path {
		case "/flaky", "/override-retry":
			// Return transient 503 responses while the configured failure counter remains positive.
			if remaining := p.flakyFailures.Add(-1); remaining >= 0 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"transient_unavailable"}`))
				return
			}
		case "/slow":
			delay := time.Duration(p.slowDelayMs.Load()) * time.Millisecond
			// Block until either the simulated provider latency completes or the client deadline cancels the request.
			if delay > 0 {
				select {
				case <-time.After(delay):
				case <-r.Context().Done():
					return
				}
			}
		case "/unsafe-write":
			// Always fail unsafe POST calls when postFailures > 0 to prove non-idempotent verbs are not retried blindly.
			if remaining := p.postFailures.Add(-1); remaining >= 0 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"write_unavailable"}`))
				return
			}
		}

		headersEcho := map[string]string{
			"authorization": r.Header.Get("Authorization"),
			"x-api-key":     r.Header.Get("X-Api-Key"),
			"x-spec-base":   r.Header.Get("X-Spec-Base"),
			"x-static-app":  r.Header.Get("X-Static-App"),
			"x-shared-hdr":  r.Header.Get("X-Shared-Hdr"),
			"x-dyn-env":     r.Header.Get("X-Dyn-Env"),
			"x-dyn-sec":     r.Header.Get("X-Dyn-Sec"),
			"x-dyn-res":     r.Header.Get("X-Dyn-Res"),
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":      true,
			"path":    r.URL.Path,
			"headers": headersEcho,
		})
	}))
	t.Cleanup(p.server.Close)
	return p
}

// reset clears recorded provider observations between sub-assertions.
func (p *policyTestProvider) reset() {
	p.mu.Lock()
	p.observed = nil
	p.mu.Unlock()
}

// requestsForPath returns a copy of all observed requests matching path.
func (p *policyTestProvider) requestsForPath(path string) []policyObservedRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []policyObservedRequest
	for _, item := range p.observed {
		// Filter strictly by exact URL path so neighboring operation counts stay isolated.
		if item.Path == path {
			out = append(out, item)
		}
	}
	return out
}

// seedEncryptedWorkspaceSecret encrypts plaintext with masterKey and upserts one WorkspaceSecret row.
func seedEncryptedWorkspaceSecret(
	t *testing.T,
	ctx context.Context,
	s store.Store,
	masterKey []byte,
	bucketID, serviceID uuid.UUID,
	keyName, credType, plaintext string,
) {
	t.Helper()
	wrappedDEK, dek, err := store.WrapDEK(masterKey)
	// Abort setup if envelope DEK generation fails.
	if err != nil {
		t.Fatalf("WrapDEK(%s): %v", keyName, err)
	}
	encVal, err := store.EncryptWithDEK(dek, plaintext)
	// Abort setup if secret encryption fails.
	if err != nil {
		t.Fatalf("EncryptWithDEK(%s): %v", keyName, err)
	}
	err = s.UpsertSecret(ctx, store.WorkspaceSecret{
		WorkspaceSecretMeta: store.WorkspaceSecretMeta{
			ID:             uuid.New(),
			BucketID:       bucketID,
			ServiceID:      serviceID,
			KeyName:        keyName,
			KeyNames:       []string{keyName},
			CredentialType: credType,
		},
		EncryptedDEK:   wrappedDEK,
		EncryptedValue: encVal,
	})
	// Fail immediately if the secret row cannot be persisted in PostgreSQL.
	if err != nil {
		t.Fatalf("UpsertSecret(%s): %v", keyName, err)
	}
}

// seedOAuthConnectionWithResource persists an OAuth client pair, an active user AuthConnection,
// and one default ConnectionResource carrying JSON metadata for ${resource.*} DynamicHeaders tests.
func seedOAuthConnectionWithResource(
	t *testing.T,
	ctx context.Context,
	s store.Store,
	masterKey []byte,
	bucketID, serviceID, serviceVersionID uuid.UUID,
	authName, endUserRef, accessToken, providerResID, baseURL string,
	metadataJSON []byte,
) {
	t.Helper()
	clientIDKey, clientSecretKey, ok := credentialkeys.OAuthApplication(authName)
	// Require a valid scheme name so OAuth application credential keys match secretResolver expectations.
	if !ok {
		t.Fatalf("credentialkeys.OAuthApplication(%q) invalid", authName)
	}
	seedEncryptedWorkspaceSecret(t, ctx, s, masterKey, bucketID, serviceID, clientIDKey, "oauth", "client-id-"+authName)
	seedEncryptedWorkspaceSecret(t, ctx, s, masterKey, bucketID, serviceID, clientSecretKey, "oauth", "client-secret-"+authName)

	wrappedDEK, dek, err := store.WrapDEK(masterKey)
	if err != nil {
		t.Fatalf("WrapDEK(oauth conn): %v", err)
	}
	encAccess, err := store.EncryptWithDEK(dek, accessToken)
	if err != nil {
		t.Fatalf("EncryptWithDEK(oauth access): %v", err)
	}
	exp := time.Now().UTC().Add(2 * time.Hour)
	conn := store.AuthConnection{
		ID:                        uuid.New(),
		BucketID:                  bucketID,
		ServiceID:                 serviceID,
		ServiceVersionID:          serviceVersionID,
		EndUserRef:                endUserRef,
		AuthType:                  "oauth",
		AuthName:                  authName,
		CredentialSourceServiceID: serviceID,
		CredentialSourceAuthType:  "oauth",
		CredentialSourceAuthName:  authName,
		EncryptedDEK:              wrappedDEK,
		EncryptedAccessToken:      encAccess,
		TokenType:                 "Bearer",
		Scopes:                    []string{"read:items"},
		ScopeSource:               "none",
		ExpiresAt:                 &exp,
		RefreshState:              "ok",
	}
	res := store.ConnectionResource{
		ID:                 uuid.New(),
		BucketID:           bucketID,
		ServiceID:          serviceID,
		ProviderResourceID: providerResID,
		ResourceType:       "cloud_site",
		DisplayName:        "Primary Cloud Site",
		BaseURL:            baseURL,
		MetadataJSON:       metadataJSON,
		IsDefault:          true,
		IsActive:           true,
	}
	if _, _, err := s.UpsertAuthConnectionAndReconcileResources(ctx, conn, []store.ConnectionResource{res}); err != nil {
		t.Fatalf("UpsertAuthConnectionAndReconcileResources: %v", err)
	}
}

// grantTeamBucketUse creates a bucket-scoped role with `bucket.use` and binds it to teamID.
func grantTeamBucketUse(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	teamID, bucketID uuid.UUID,
) uuid.UUID {
	t.Helper()
	roleID := uuid.New()
	bindingID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO fused_roles (id, slug, display_name, scope_type, system_role)
		VALUES ($1, $2, 'Bucket User Test Role', 'bucket', false)
	`, roleID, "bucket-use-"+roleID.String()[:8]); err != nil {
		t.Fatalf("insert bucket role: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO fused_role_permissions (role_id, permission)
		VALUES ($1, 'bucket.use')
	`, roleID); err != nil {
		t.Fatalf("insert bucket.use permission: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO fused_role_bindings (id, subject_type, subject_id, role_id, resource_type, resource_id)
		VALUES ($1, 'team', $2, $3, 'bucket', $4)
	`, bindingID, teamID, roleID, bucketID); err != nil {
		t.Fatalf("insert team bucket role binding: %v", err)
	}
	return bindingID
}

// deploySealedPolicyTestApp applies one Manifest v2 Unified App version with both `native` and `function`
// exports and returns its (familyID, appID, bearerToken).
func deploySealedPolicyTestApp(
	t *testing.T,
	ctx context.Context,
	configRepo store.ConfigRepository,
	baseStore store.Store,
	grantRepo store.OperationGrantRepository,
	grantChecker store.OperationGrantChecker,
	adminActor store.MutationActor,
	accountID, actorSubjectID, teamID uuid.UUID,
	defaultBucket *store.Bucket,
	selections []models.SDKSelection,
	manifestDoc map[string]any,
	bundleBodyJS string,
) (uuid.UUID, uuid.UUID, string) {
	t.Helper()
	manifestRaw, err := json.Marshal(manifestDoc)
	// Abort if the synthetic Manifest v2 document fails JSON marshaling.
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	parsedManifest, reqs, isV2, err := extractManifestV2OperationGrantRequirements(manifestRaw)
	// Require every test manifest to satisfy strict Manifest v2 validation and grant extraction.
	if err != nil || !isV2 || parsedManifest == nil {
		t.Fatalf("extractManifestV2OperationGrantRequirements: isV2=%v err=%v\nmanifest=%s", isV2, err, string(manifestRaw))
	}

	// Ensure both the applying actor and owner team hold explicit operation grants for every operation in this manifest.
	var latestRev int64 = 1
	for _, op := range parsedManifest.Operations {
		sID := uuid.MustParse(op.ServiceID)
		vID := uuid.MustParse(op.ServiceVersionID)
		if _, _, grantErr := grantRepo.GrantOperationAccess(ctx, adminActor, store.OperationGrantInput{
			AccountID:          accountID,
			SubjectID:          &actorSubjectID,
			ServiceID:          sID,
			ServiceVersionID:   &vID,
			StableOperationKey: op.StableKey,
		}); grantErr != nil {
			t.Fatalf("GrantOperationAccess(actor): %v", grantErr)
		}
		teamGrant, _, grantErr := grantRepo.GrantOperationAccess(ctx, adminActor, store.OperationGrantInput{
			AccountID:          accountID,
			TeamID:             &teamID,
			ServiceID:          sID,
			ServiceVersionID:   &vID,
			StableOperationKey: op.StableKey,
		})
		if grantErr != nil {
			t.Fatalf("GrantOperationAccess(team): %v", grantErr)
		}
		latestRev = teamGrant.CreatedRevision
	}
	checkRes, err := grantChecker.CheckOperationGrants(ctx, accountID, actorSubjectID, &teamID, nil, reqs)
	// Confirm preflight grant check passes before sealing and applying the app plan.
	if err != nil || !checkRes.Allowed {
		t.Fatalf("CheckOperationGrants failed: res=%+v err=%v", checkRes, err)
	}

	selectionsRaw, err := json.Marshal(selections)
	if err != nil {
		t.Fatalf("marshal selections: %v", err)
	}
	bundleJS := buildPolicyTestBundleJS(parsedManifest, manifestRaw, bundleBodyJS)
	rawToken, tokenHash := newPhase1BearerToken(t, "ftok_pol")
	appName := parsedManifest.App.Name
	version := parsedManifest.App.Version
	sourceHash := "sha256:" + uuid.NewString()

	params := preparePhase1ApplyParams(
		t, ctx, configRepo, accountID, actorSubjectID, teamID,
		defaultBucket.ID, defaultBucket.Name, selectionsRaw, manifestRaw, parsedManifest,
		reqs, "unified_app:"+appName, appName, version, sourceHash, tokenHash, checkRes.ApprovalRevision,
	)
	// Replace the default Phase 1 script with this app's custom bundleJS and re-seal the approval record to match.
	bundleDigest := store.UnifiedAppBundleDigest([]byte(bundleJS))
	manifestDigest, err := CanonicalManifestV2Digest(manifestRaw)
	if err != nil {
		t.Fatalf("CanonicalManifestV2Digest: %v", err)
	}
	params.Scope.BundleDigest = bundleDigest
	params.ExecutionBundle.BundleJS = bundleJS
	params.OperationGrantCheck.SealApproval = func(cr *store.OperationGrantCheckResult, ownerTeam, ownerSubject *uuid.UUID) (json.RawMessage, string, error) {
		ownerType := "team"
		ownerID := teamID.String()
		if ownerTeam == nil && ownerSubject != nil {
			ownerType = "subject"
			ownerID = ownerSubject.String()
		}
		return SealUnifiedAppApprovalRecord(UnifiedAppApprovalRecord{
			SchemaVersion:    UnifiedAppManifestV2SchemaVersion,
			ManifestDigest:   manifestDigest,
			BundleDigest:     bundleDigest,
			SourceSetDigest:  parsedManifest.App.SourceSetDigest,
			LockDigest:       parsedManifest.Delivery.PublicContractDigest,
			CompilerRevision: parsedManifest.App.CompilerRevision,
			OwnerType:        ownerType,
			OwnerID:          ownerID,
			ApprovalRevision: int(cr.ApprovalRevision),
			Grants:           []UnifiedAppApprovalGrant{},
		})
	}
	_ = latestRev

	applied, err := configRepo.ApplyAppConfigPlan(ctx, params)
	// Fail fast if applying the sealed Unified App version fails.
	if err != nil {
		t.Fatalf("ApplyAppConfigPlan(%s): %v", appName, err)
	}
	return applied.AppFamilyID, applied.AppID, rawToken
}

// buildPolicyTestBundleJS emits a valid QuickJS bundle registering both function and native Manifest v2 entries.
func buildPolicyTestBundleJS(parsed *UnifiedAppManifestV2, manifestRaw json.RawMessage, fnBodyJS string) string {
	exportsRaw, _ := json.Marshal(parsed.Exports)
	var entriesJS []string
	for _, entry := range parsed.Entries {
		// Native entries expose kind + nativeOperationId metadata for QuickJS inspection without JS handlers.
		if entry.Kind == "native" {
			entriesJS = append(entriesJS, fmt.Sprintf(`%q: { kind: "native", nativeOperationId: %q }`, entry.ID, entry.NativeOperationID))
			continue
		}
		entriesJS = append(entriesJS, fmt.Sprintf(`%q: {
			input: { parse(v) { return v; } },
			output: { parse(v) { return v; } },
			async execute(args) { %s }
		}`, entry.ID, fnBodyJS))
	}
	return `globalThis.FusedExecutionManifest = ` + string(manifestRaw) + `;
globalThis.FusedUnifiedApp = {
	name: ` + fmt.Sprintf("%q", parsed.App.Name) + `,
	version: ` + fmt.Sprintf("%q", parsed.App.Version) + `,
	entries: { ` + strings.Join(entriesJS, ", ") + ` },
	exports: ` + string(exportsRaw) + `
};`
}

// seedPolicyServiceSnapshot seeds a workspace service and rich contract snapshot supporting
// multiple auth schemes, base default headers, connect resource config, and multiple endpoints.
func seedPolicyServiceSnapshot(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	baseStore store.Store,
	actorSubjectID uuid.UUID,
	slug, baseURL string,
	defaultHeaders fusedobject.DefaultHeaders,
	authConfigs fusedobject.AuthConfigs,
	connectCfg *fusedobject.ServiceConnectConfig,
	endpoints []fusedobject.Endpoint,
) (uuid.UUID, uuid.UUID) {
	t.Helper()
	serviceID, versionID := uuid.New(), uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO fused_workspace_services (service_id, service_slug, service_name)
		VALUES ($1, $2, $3)
	`, serviceID, slug, "Policy Service "+slug); err != nil {
		t.Fatalf("insert workspace service: %v", err)
	}
	snapshotStore := baseStore.(store.ServiceContractSnapshotStore)
	if _, err := snapshotStore.UpsertServiceContractSnapshot(ctx, store.ServiceContractSnapshot{
		ExecutionContractEnvelope: fusedobject.EngineExecutionContractSupport(),
		ServiceID:                 serviceID,
		ServiceVersionID:          versionID,
		Version:                   "1.0.0",
		Revision:                  1,
		SourceHash:                "sha256:" + strings.Repeat("a", 64),
		ServiceMetadata: fusedobject.ServiceMetadata{
			ExecutionContractEnvelope: fusedobject.EngineExecutionContractSupport(),
			ID:                        serviceID,
			ServiceVersionID:          versionID,
			Name:                      slug,
			BaseURL:                   baseURL,
			DefaultHeaders:            defaultHeaders,
			AuthConfigs:               authConfigs,
			ConnectConfig:             connectCfg,
		},
		Endpoints: endpoints,
	}); err != nil {
		t.Fatalf("UpsertServiceContractSnapshot: %v", err)
	}
	if err := baseStore.EnableWorkspaceServiceVersion(ctx, serviceID, "1.0.0", versionID, actorSubjectID); err != nil {
		t.Fatalf("EnableWorkspaceServiceVersion: %v", err)
	}
	return serviceID, versionID
}

// invokePolicyAppREST posts one REST execution request (with optional extra HTTP headers) against replica's router.
func invokePolicyAppREST(
	t *testing.T,
	replica *phase1EngineReplica,
	resolver sandbox.SecretResolver,
	familyID uuid.UUID,
	bearerToken string,
	body map[string]any,
	extraHeaders ...map[string]string,
) (*httptest.ResponseRecorder, capabilityExecutionEnvelope) {
	t.Helper()
	payload, err := json.Marshal(body)
	// Abort test immediately if request serialization fails.
	if err != nil {
		t.Fatalf("marshal request body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/apps/"+familyID.String()+"/executions", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearerToken)
	for _, hdrMap := range extraHeaders {
		for k, v := range hdrMap {
			// Attach caller-specified headers such as Idempotency-Key onto the HTTP request.
			req.Header.Set(k, v)
		}
	}
	rec := httptest.NewRecorder()

	replica.sandboxMu.Lock()
	sandbox.InitSandbox(chi.NewRouter(), replica.natsClient, replica.appCfg, replica.cache, replica.validator, nil, nil, nil, resolver, nil, "", nil)
	replica.router.ServeHTTP(rec, req)
	replica.sandboxMu.Unlock()

	var env capabilityExecutionEnvelope
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	return rec, env
}

// TestExecutionAppServicePolicyRuntimeEnforcement verifies all 5 compiled Manifest v2 runtime policy
// dimensions (`DefaultHeaders` + workspace operator override precedence, `DynamicHeaders`
// `${bucket.values.*}`/`${bucket.secrets.*}`/`${resource.*}` + missing/CRLF fail-closed errors,
// `AuthPolicy`, per-service `BucketRef` + live owner `bucket.use` enforcement, and `retry` + `timeout`
// per-service & per-operation `.use(...)` overrides + HTTP method safety + operator ceilings) across
// both `kind: "function"` and zero-JS `kind: "native"` execution without mutating `LocalObjectCache`.
func TestExecutionAppServicePolicyRuntimeEnforcement(t *testing.T) {
	baseDSN := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	// Fail loudly when DATABASE_URL is missing in DB-backed runs; only skip when unset in pure unit runs.
	if baseDSN == "" {
		t.Skip("DATABASE_URL is required for DB-backed runtime service policy enforcement test")
	}
	ctx := context.Background()
	// DB-backed runtime tests must run the real confined QuickJS worker without silent skipping.
	if !sandbox.IsCapabilityWorkerAvailable(ctx) {
		t.Fatal("confined capability worker is unavailable for runtime service policy enforcement test")
	}

	dsn := newPhase1DisposableDatabase(t, baseDSN)
	initPool, err := db.InitEnginePostgres(ctx, dsn)
	if err != nil {
		t.Fatalf("db.InitEnginePostgres: %v", err)
	}
	initPool.Close()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)

	natsURL := newPhase1EmbeddedJetStream(t)
	masterKey := bytes.Repeat([]byte{0x42}, 32)
	var sandboxMu sync.Mutex

	baseStore := store.NewPostgresStore(pool)
	configRepo := store.NewPostgresConfigRepository(pool)
	grantRepo := baseStore.(store.OperationGrantRepository)
	grantChecker := baseStore.(store.OperationGrantChecker)
	teamRepo := baseStore.(store.TeamRepository)
	replica := newPhase1Replica(t, "policy-replica", pool, configRepo, natsURL, masterKey, &sandboxMu)
	policyStore := replica.store.(store.WorkspaceExecutionPolicyStore)
	if err := replica.server.ConfigureUnifiedAppAdmission(config.UnifiedAppAdmissionConfig{
		MaxWorkerConcurrency: 4, MaxConcurrency: 4, QueueCapacity: 16, QueueTimeoutSeconds: 5,
	}); err != nil {
		t.Fatalf("ConfigureUnifiedAppAdmission: %v", err)
	}
	t.Cleanup(replica.server.capabilityWorkerManager().Close)
	resolver := sandbox.NewSecretResolver(replica.store, masterKey)

	accountID := uuid.New()
	if _, err := baseStore.BootstrapWorkspace(ctx, accountID, "Runtime Service Policy Workspace"); err != nil {
		t.Fatalf("BootstrapWorkspace: %v", err)
	}
	owner, err := accesscontrol.BootstrapOwner(ctx, baseStore.(accesscontrol.BootstrapRepository), accountID, "fsk_pol_owner_"+uuid.NewString()[:8])
	if err != nil {
		t.Fatalf("BootstrapOwner: %v", err)
	}
	adminActor := store.MutationActor{SubjectID: owner.SubjectID, CredentialID: owner.CredentialID, TraceID: "trace-pol"}
	teamRes, err := teamRepo.CreateTeam(ctx, store.TeamMutation{Name: "Policy Team", Slug: "policy-team-" + uuid.NewString()[:8], Actor: adminActor})
	if err != nil {
		t.Fatalf("CreateTeam: %v", err)
	}
	teamID := teamRes.Team.ID

	// Create 3 buckets: appDefaultBucket, dedicatedServiceBucket (granted bucket.use), and unauthorizedBucket (no bucket.use).
	appDefaultBucket, err := baseStore.CreateBucket(ctx, "app-default-"+uuid.NewString()[:6], false)
	if err != nil {
		t.Fatalf("CreateBucket(default): %v", err)
	}
	dedicatedBucket, err := baseStore.CreateBucket(ctx, "svc-dedicated-"+uuid.NewString()[:6], false)
	if err != nil {
		t.Fatalf("CreateBucket(dedicated): %v", err)
	}
	unauthBucket, err := baseStore.CreateBucket(ctx, "svc-unauth-"+uuid.NewString()[:6], false)
	if err != nil {
		t.Fatalf("CreateBucket(unauth): %v", err)
	}
	grantTeamBucketUse(t, ctx, pool, teamID, appDefaultBucket.ID)
	dedicatedBindingID := grantTeamBucketUse(t, ctx, pool, teamID, dedicatedBucket.ID)

	provider := newPolicyTestProvider(t)

	epInspectID := uuid.New()
	epFlakyID := uuid.New()
	epOverrideRetryID := uuid.New()
	epSlowID := uuid.New()
	epUnsafeWriteID := uuid.New()

	multiAuthReqs := authrouting.Requirements{
		{Schemes: []authrouting.Requirement{{Scheme: "primary"}}},
		{Schemes: []authrouting.Requirement{{Scheme: "secondary"}}},
		{Schemes: []authrouting.Requirement{{Scheme: "key_scheme"}}},
	}
	authConfigs := fusedobject.AuthConfigs{
		{
			Name: "primary",
			Type: "oauth2",
			OAuth2Flows: fusedobject.OAuth2Flows{
				"authorizationCode": fusedobject.OAuth2FlowContract{
					AuthorizationURL: "https://auth.example.test/authorize",
					TokenURL:         "https://auth.example.test/token",
					Scopes:           map[string]string{"read:items": "Read items"},
				},
			},
		},
		{Name: "secondary", Type: "http", Scheme: "bearer"},
		{Name: "key_scheme", Type: "apiKey", Location: "header", KeyName: "X-Api-Key"},
	}
	jsonResponses := fusedobject.Responses{
		"200": {
			Description:     "OK",
			Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}},
		},
	}
	endpoints := []fusedobject.Endpoint{
		{
			ID: epInspectID, Name: "inspectHeaders", Method: http.MethodGet, Path: "/inspect", NormalizedPath: "/inspect",
			StableKey: "rest:GET:/inspect", SecurityRequirements: multiAuthReqs, Responses: jsonResponses,
		},
		{
			ID: epFlakyID, Name: "flakyRead", Method: http.MethodGet, Path: "/flaky", NormalizedPath: "/flaky",
			StableKey: "rest:GET:/flaky", SecurityRequirements: multiAuthReqs, Responses: jsonResponses,
		},
		{
			ID: epOverrideRetryID, Name: "overrideRetryRead", Method: http.MethodGet, Path: "/override-retry", NormalizedPath: "/override-retry",
			StableKey: "rest:GET:/override-retry", SecurityRequirements: multiAuthReqs, Responses: jsonResponses,
		},
		{
			ID: epSlowID, Name: "slowRead", Method: http.MethodGet, Path: "/slow", NormalizedPath: "/slow",
			StableKey: "rest:GET:/slow", SecurityRequirements: multiAuthReqs, Responses: jsonResponses,
		},
		{
			ID: epUnsafeWriteID, Name: "unsafeCreate", Method: http.MethodPost, Path: "/unsafe-write", NormalizedPath: "/unsafe-write",
			StableKey: "rest:POST:/unsafe-write", SecurityRequirements: multiAuthReqs, Responses: jsonResponses,
		},
	}
	svcSlug := "crm-" + uuid.NewString()[:8]
	svcID, verID := seedPolicyServiceSnapshot(
		t, ctx, pool, baseStore, owner.SubjectID, svcSlug, provider.server.URL,
		fusedobject.DefaultHeaders{
			"X-Spec-Base":  "from-registry-spec",
			"X-Static-App": "spec-will-be-overridden-by-app",
			"X-Shared-Hdr": "spec-default",
		},
		authConfigs,
		nil,
		endpoints,
	)

	// Populate distinct credentials and dynamic values in appDefaultBucket vs dedicatedBucket so BucketRef routing is unmistakable.
	seedEncryptedWorkspaceSecret(t, ctx, baseStore, masterKey, appDefaultBucket.ID, svcID, "secondary", "bearer", "default-bucket-bearer-tok")
	seedEncryptedWorkspaceSecret(t, ctx, baseStore, masterKey, appDefaultBucket.ID, svcID, "key_scheme", "api_key", "default-bucket-api-key")
	if err := baseStore.UpsertBucketValue(ctx, store.BucketValue{
		ID: uuid.New(), BucketID: appDefaultBucket.ID, ServiceID: svcID,
		KeyName: "env_label", Location: "env", Value: "default-env",
	}); err != nil {
		t.Fatalf("UpsertBucketValue(default): %v", err)
	}
	seedEncryptedWorkspaceSecret(t, ctx, baseStore, masterKey, appDefaultBucket.ID, svcID, "partner_sig", "custom", "default-partner-sig")

	// Dedicated bucket holds BOTH OAuth ("primary") + Bearer ("secondary") + distinct values/secrets.
	seedEncryptedWorkspaceSecret(t, ctx, baseStore, masterKey, dedicatedBucket.ID, svcID, "secondary", "bearer", "dedicated-bucket-bearer-tok")
	if err := baseStore.UpsertBucketValue(ctx, store.BucketValue{
		ID: uuid.New(), BucketID: dedicatedBucket.ID, ServiceID: svcID,
		KeyName: "env_label", Location: "env", Value: "dedicated-prod",
	}); err != nil {
		t.Fatalf("UpsertBucketValue(dedicated): %v", err)
	}
	seedEncryptedWorkspaceSecret(t, ctx, baseStore, masterKey, dedicatedBucket.ID, svcID, "partner_sig", "custom", "dedicated-sig-v2")
	seedOAuthConnectionWithResource(
		t, ctx, baseStore, masterKey, dedicatedBucket.ID, svcID, verID,
		"primary", "user-42", "oauth-dedicated-access-token", "res-site-99", provider.server.URL,
		[]byte(`{"tenant_slug":"acme-eu","region":"eu-central-1"}`),
	)

	// Seed credentials in unauthBucket too so only RBAC `bucket.use` stands between execution and secrets!
	seedEncryptedWorkspaceSecret(t, ctx, baseStore, masterKey, unauthBucket.ID, svcID, "secondary", "bearer", "unauth-bucket-secret")

	allSelections := []models.SDKSelection{{
		SchemaVersion:    models.AppSelectionSchemaVersion,
		ServiceID:        svcID,
		ServiceVersionID: verID,
		EndpointIDs:      []uuid.UUID{epInspectID, epFlakyID, epOverrideRetryID, epSlowID, epUnsafeWriteID},
		OperationNames:   []string{"inspectHeaders", "flakyRead", "overrideRetryRead", "slowRead", "unsafeCreate"},
	}}
	// digest expands a one-character tag into a valid 64-hex-digit sha256 test digest.
	digest := func(ch string) string { return "sha256:" + strings.Repeat(ch, 64)[:64] }

	// -------------------------------------------------------------------------
	// App A: Exercises all 5 dimensions (DefaultHeaders, DynamicHeaders with
	// bucket.values + bucket.secrets + resource.*, AuthPolicy oauth2/primary,
	// BucketRef by name -> dedicatedBucket, service retry=2 + timeout=3000ms,
	// and per-operation overrides on overrideRetryRead, slowRead, unsafeCreate).
	// Exposes BOTH zero-JS `native` exports AND QuickJS `function` exports!
	// -------------------------------------------------------------------------
	appAManifest := map[string]any{
		"schemaVersion": 2,
		"app": map[string]any{
			"name":             "policy-app-a",
			"version":          "1.0.0",
			"sourceSetDigest":  digest("a"),
			"compilerRevision": "fused-compiler-v2.0.0",
		},
		"services": []any{
			map[string]any{
				"localId":          "crm",
				"serviceKey":       svcSlug,
				"serviceId":        svcID.String(),
				"serviceVersionId": verID.String(),
				"contractDigest":   digest("b"),
				"authPolicy":       map[string]any{"type": "oauth2", "name": "primary"},
				"defaultHeaders": map[string]string{
					"X-Static-App": "authored-by-app-a",
					"X-Shared-Hdr": "authored-app-a",
				},
				"dynamicHeaders": map[string]string{
					"X-Dyn-Env": "env:${bucket.values.env_label}",
					"X-Dyn-Sec": "sig:${bucket.secrets.partner_sig}",
					"X-Dyn-Res": "${resource.provider_resource_id}/${resource.metadata.tenant_slug}/${resource.region}",
				},
				"bucketRef": dedicatedBucket.Name,
				"compiledPolicy": map[string]any{
					"timeoutMs": 3000,
					"retry":     map[string]any{"attempts": 2},
				},
			},
		},
		"operations": []any{
			map[string]any{
				"id": "op_inspect", "serviceLocalId": "crm", "service": svcSlug, "operation": "inspectHeaders",
				"stableKey": "rest:GET:/inspect", "serviceId": svcID.String(), "serviceVersionId": verID.String(),
				"endpointId": epInspectID.String(), "protocol": "rest", "contractDigest": digest("1"),
			},
			map[string]any{
				"id": "op_flaky", "serviceLocalId": "crm", "service": svcSlug, "operation": "flakyRead",
				"stableKey": "rest:GET:/flaky", "serviceId": svcID.String(), "serviceVersionId": verID.String(),
				"endpointId": epFlakyID.String(), "protocol": "rest", "contractDigest": digest("2"),
			},
			map[string]any{
				"id": "op_override_retry", "serviceLocalId": "crm", "service": svcSlug, "operation": "overrideRetryRead",
				"stableKey": "rest:GET:/override-retry", "serviceId": svcID.String(), "serviceVersionId": verID.String(),
				"endpointId": epOverrideRetryID.String(), "protocol": "rest", "contractDigest": digest("3"),
				"policy": map[string]any{
					"retry": map[string]any{"attempts": 1},
				},
			},
			map[string]any{
				"id": "op_slow", "serviceLocalId": "crm", "service": svcSlug, "operation": "slowRead",
				"stableKey": "rest:GET:/slow", "serviceId": svcID.String(), "serviceVersionId": verID.String(),
				"endpointId": epSlowID.String(), "protocol": "rest", "contractDigest": digest("4"),
				"policy": map[string]any{
					"retry":   map[string]any{"attempts": 0},
					"timeout": map[string]any{"durationMs": 75},
				},
			},
			map[string]any{
				"id": "op_unsafe", "serviceLocalId": "crm", "service": svcSlug, "operation": "unsafeCreate",
				"stableKey": "rest:POST:/unsafe-write", "serviceId": svcID.String(), "serviceVersionId": verID.String(),
				"endpointId": epUnsafeWriteID.String(), "protocol": "rest", "contractDigest": digest("5"),
			},
		},
		"apps": []any{},
		"entries": []any{
			map[string]any{
				"id": "nat_inspect", "kind": "native", "nativeOperationId": "op_inspect",
				"inputSchema": map[string]any{"type": "object"}, "outputSchema": map[string]any{"type": "object"},
				"idempotency": "off", "directOperationIds": []string{"op_inspect"}, "transitiveOperationIds": []string{"op_inspect"},
				"calledAppExports": []string{}, "approvedEntryCalls": []string{},
				"sourceSpan": map[string]any{"file": "fused/apps/a.ts", "line": 1, "column": 1},
			},
			map[string]any{
				"id": "nat_flaky", "kind": "native", "nativeOperationId": "op_flaky",
				"inputSchema": map[string]any{"type": "object"}, "outputSchema": map[string]any{"type": "object"},
				"idempotency": "off", "directOperationIds": []string{"op_flaky"}, "transitiveOperationIds": []string{"op_flaky"},
				"calledAppExports": []string{}, "approvedEntryCalls": []string{},
				"sourceSpan": map[string]any{"file": "fused/apps/a.ts", "line": 2, "column": 1},
			},
			map[string]any{
				"id": "nat_override_retry", "kind": "native", "nativeOperationId": "op_override_retry",
				"inputSchema": map[string]any{"type": "object"}, "outputSchema": map[string]any{"type": "object"},
				"idempotency": "off", "directOperationIds": []string{"op_override_retry"}, "transitiveOperationIds": []string{"op_override_retry"},
				"calledAppExports": []string{}, "approvedEntryCalls": []string{},
				"sourceSpan": map[string]any{"file": "fused/apps/a.ts", "line": 3, "column": 1},
			},
			map[string]any{
				"id": "nat_slow", "kind": "native", "nativeOperationId": "op_slow",
				"inputSchema": map[string]any{"type": "object"}, "outputSchema": map[string]any{"type": "object"},
				"idempotency": "off", "directOperationIds": []string{"op_slow"}, "transitiveOperationIds": []string{"op_slow"},
				"calledAppExports": []string{}, "approvedEntryCalls": []string{},
				"sourceSpan": map[string]any{"file": "fused/apps/a.ts", "line": 4, "column": 1},
			},
			map[string]any{
				"id": "nat_unsafe", "kind": "native", "nativeOperationId": "op_unsafe",
				"inputSchema": map[string]any{"type": "object"}, "outputSchema": map[string]any{"type": "object"},
				"idempotency": "off", "directOperationIds": []string{"op_unsafe"}, "transitiveOperationIds": []string{"op_unsafe"},
				"calledAppExports": []string{}, "approvedEntryCalls": []string{},
				"sourceSpan": map[string]any{"file": "fused/apps/a.ts", "line": 5, "column": 1},
			},
			map[string]any{
				"id": "fn_run", "kind": "function", "handlerId": "fn_run",
				"inputSchema": map[string]any{"type": "object"}, "outputSchema": map[string]any{"type": "object"},
				"idempotency":            "off",
				"directOperationIds":     []string{"op_inspect", "op_flaky", "op_override_retry", "op_slow", "op_unsafe"},
				"transitiveOperationIds": []string{"op_inspect", "op_flaky", "op_override_retry", "op_slow", "op_unsafe"},
				"calledAppExports":       []string{}, "approvedEntryCalls": []string{},
				"sourceSpan": map[string]any{"file": "fused/apps/a.ts", "line": 6, "column": 1},
			},
		},
		"exports": map[string]string{
			"native.inspect":       "nat_inspect",
			"native.flaky":         "nat_flaky",
			"native.overrideRetry": "nat_override_retry",
			"native.slow":          "nat_slow",
			"native.unsafeCreate":  "nat_unsafe",
			"fn.run":               "fn_run",
		},
		"triggers":  []any{},
		"lifecycle": []any{},
		"delivery":  map[string]any{"rest": true, "publicContractDigest": digest("9")},
	}

	fnDispatchJS := `
		const op = String(args.input.targetOp || "inspectHeaders");
		const endUserRef = String(args.input.endUserRef || "");
		const raw = await __fusedHost.fetch(JSON.stringify({
			service: ` + fmt.Sprintf("%q", svcSlug) + `,
			operation: op,
			input: {},
			selector: { environment: "", endUserRef: endUserRef, authType: "", authName: "", resourceId: "" }
		}));
		return JSON.parse(raw);
	`
	famA, appAID, tokA := deploySealedPolicyTestApp(
		t, ctx, configRepo, baseStore, grantRepo, grantChecker, adminActor,
		accountID, owner.SubjectID, teamID, appDefaultBucket, allSelections, appAManifest, fnDispatchJS,
	)

	// Deploy a sibling App B sharing the EXACT SAME (svcID, verID) in LocalObjectCache, but pinning
	// AuthPolicy `{ type: "apiKey", name: "key_scheme" }`, default bucket (no BucketRef), and different headers!
	appBManifest := map[string]any{
		"schemaVersion": 2,
		"app": map[string]any{
			"name":             "policy-app-b",
			"version":          "1.0.0",
			"sourceSetDigest":  digest("d"),
			"compilerRevision": "fused-compiler-v2.0.0",
		},
		"services": []any{
			map[string]any{
				"localId":          "crm",
				"serviceKey":       svcSlug,
				"serviceId":        svcID.String(),
				"serviceVersionId": verID.String(),
				"contractDigest":   digest("b"),
				"authPolicy":       map[string]any{"type": "apiKey", "name": "key_scheme"},
				"defaultHeaders":   map[string]string{"X-Static-App": "authored-by-app-b"},
			},
		},
		"operations": []any{
			map[string]any{
				"id": "op_inspect", "serviceLocalId": "crm", "service": svcSlug, "operation": "inspectHeaders",
				"stableKey": "rest:GET:/inspect", "serviceId": svcID.String(), "serviceVersionId": verID.String(),
				"endpointId": epInspectID.String(), "protocol": "rest", "contractDigest": digest("1"),
			},
		},
		"apps": []any{},
		"entries": []any{
			map[string]any{
				"id": "nat_inspect", "kind": "native", "nativeOperationId": "op_inspect",
				"inputSchema": map[string]any{"type": "object"}, "outputSchema": map[string]any{"type": "object"},
				"idempotency": "off", "directOperationIds": []string{"op_inspect"}, "transitiveOperationIds": []string{"op_inspect"},
				"calledAppExports": []string{}, "approvedEntryCalls": []string{},
				"sourceSpan": map[string]any{"file": "fused/apps/b.ts", "line": 1, "column": 1},
			},
			map[string]any{
				"id": "fn_run", "kind": "function", "handlerId": "fn_run",
				"inputSchema": map[string]any{"type": "object"}, "outputSchema": map[string]any{"type": "object"},
				"idempotency": "off", "directOperationIds": []string{"op_inspect"}, "transitiveOperationIds": []string{"op_inspect"},
				"calledAppExports": []string{}, "approvedEntryCalls": []string{},
				"sourceSpan": map[string]any{"file": "fused/apps/b.ts", "line": 2, "column": 1},
			},
		},
		"exports": map[string]string{
			"native.inspect": "nat_inspect",
			"fn.run":         "fn_run",
		},
		"triggers":  []any{},
		"lifecycle": []any{},
		"delivery":  map[string]any{"rest": true, "publicContractDigest": digest("e")},
	}
	famB, appBID, tokB := deploySealedPolicyTestApp(
		t, ctx, configRepo, baseStore, grantRepo, grantChecker, adminActor,
		accountID, owner.SubjectID, teamID, appDefaultBucket, allSelections[:1], appBManifest, fnDispatchJS,
	)

	// Pre-connect both App A and App B in LocalObjectCache so their ServiceMetadata & Endpoint stay resident across Sections 1-6!
	if err := replica.cache.ConnectSDK(ctx, appAID.String()); err != nil {
		t.Fatalf("ConnectSDK(appA): %v", err)
	}
	if err := replica.cache.ConnectSDK(ctx, appBID.String()); err != nil {
		t.Fatalf("ConnectSDK(appB): %v", err)
	}

	cachedMetaBefore, err := replica.cache.GetOrFetchServiceMetadata(ctx, appAID.String(), svcID.String())
	if err != nil {
		t.Fatalf("GetOrFetchServiceMetadata(before): %v", err)
	}
	cachedHeadersSnapshot := models.MergeDefaultHeaders(nil, cachedMetaBefore.DefaultHeaders)
	cachedTimeoutBefore := cachedMetaBefore.TimeoutMs
	cachedRetryBefore := cachedMetaBefore.RetryConfig
	cachedEpBefore, err := replica.cache.GetEndpoint(ctx, appAID.String(), svcID.String(), "inspectHeaders")
	if err != nil {
		t.Fatalf("GetEndpoint(before): %v", err)
	}
	cachedEpCopy := *cachedEpBefore

	// -------------------------------------------------------------------------
	// 1 & 2 & 3 & 4: Verify DefaultHeaders, DynamicHeaders (values + secrets + resource),
	// AuthPolicy (oauth2/primary vs apiKey/key_scheme), and per-service BucketRef across
	// BOTH zero-JS `kind: "native"` AND QuickJS `kind: "function"`!
	// -------------------------------------------------------------------------
	for _, mode := range []string{"native", "function"} {
		provider.reset()
		var body map[string]any
		// Select either the zero-JS native export or the QuickJS function export with end_user_ref="user-42".
		if mode == "native" {
			body = map[string]any{
				"operation": "native.inspect",
				"input":     map[string]any{},
				"selector":  map[string]any{"end_user_ref": "user-42"},
			}
		} else {
			body = map[string]any{
				"operation": "fn.run",
				"input":     map[string]any{"targetOp": "inspectHeaders", "endUserRef": "user-42"},
			}
		}
		rec, env := invokePolicyAppREST(t, replica, resolver, famA, tokA, body)
		if rec.Code != http.StatusOK || env.Status != "succeeded" {
			t.Fatalf("App A (%s) inspect failed: code=%d body=%s", mode, rec.Code, rec.Body.String())
		}
		reqs := provider.requestsForPath("/inspect")
		if len(reqs) != 1 {
			t.Fatalf("App A (%s): expected 1 /inspect request, got %d", mode, len(reqs))
		}
		gotHdr := reqs[0].Headers
		// AuthPolicy `{ type: "oauth2", name: "primary" }` + BucketRef `dedicatedBucket` must send dedicated OAuth token!
		if got := gotHdr.Get("Authorization"); got != "Bearer oauth-dedicated-access-token" {
			t.Fatalf("App A (%s) Authorization = %q, want dedicated OAuth bearer token", mode, got)
		}
		// Static DefaultHeaders: Registry base preserved, authored X-Static-App & X-Shared-Hdr override Registry defaults.
		if gotHdr.Get("X-Spec-Base") != "from-registry-spec" || gotHdr.Get("X-Static-App") != "authored-by-app-a" || gotHdr.Get("X-Shared-Hdr") != "authored-app-a" {
			t.Fatalf("App A (%s) static headers mismatch: %#v", mode, gotHdr)
		}
		// DynamicHeaders: `${bucket.values.env_label}`, `${bucket.secrets.partner_sig}`, and `${resource.*}` resolved from dedicatedBucket!
		if gotHdr.Get("X-Dyn-Env") != "env:dedicated-prod" || gotHdr.Get("X-Dyn-Sec") != "sig:dedicated-sig-v2" || gotHdr.Get("X-Dyn-Res") != "res-site-99/acme-eu/eu-central-1" {
			t.Fatalf("App A (%s) dynamic headers mismatch: env=%q sec=%q res=%q", mode, gotHdr.Get("X-Dyn-Env"), gotHdr.Get("X-Dyn-Sec"), gotHdr.Get("X-Dyn-Res"))
		}
	}

	// Now invoke App B (sharing the exact same cached ServiceMetadata!) in both `native` and `function` modes:
	// App B uses default bucket + AuthPolicy `apiKey/key_scheme` + `X-Static-App: authored-by-app-b` and NO DynamicHeaders!
	for _, mode := range []string{"native", "function"} {
		provider.reset()
		opName := "native.inspect"
		inputObj := map[string]any{}
		// Only the QuickJS function wrapper consumes targetOp; the zero-JS native GET takes no parameters.
		if mode == "function" {
			opName = "fn.run"
			inputObj = map[string]any{"targetOp": "inspectHeaders"}
		}
		rec, env := invokePolicyAppREST(t, replica, resolver, famB, tokB, map[string]any{
			"operation": opName,
			"input":     inputObj,
		})
		if rec.Code != http.StatusOK || env.Status != "succeeded" {
			t.Fatalf("App B (%s) inspect failed: code=%d body=%s", mode, rec.Code, rec.Body.String())
		}
		reqs := provider.requestsForPath("/inspect")
		if len(reqs) != 1 {
			t.Fatalf("App B (%s): expected 1 /inspect request, got %d", mode, len(reqs))
		}
		gotHdr := reqs[0].Headers
		if gotHdr.Get("X-Api-Key") != "default-bucket-api-key" || gotHdr.Get("Authorization") != "" {
			t.Fatalf("App B (%s) auth mismatch: X-Api-Key=%q Authorization=%q", mode, gotHdr.Get("X-Api-Key"), gotHdr.Get("Authorization"))
		}
		if gotHdr.Get("X-Static-App") != "authored-by-app-b" || gotHdr.Get("X-Shared-Hdr") != "spec-default" || gotHdr.Get("X-Dyn-Env") != "" {
			t.Fatalf("App B (%s) headers leaked from App A: %#v", mode, gotHdr)
		}
	}

	// -------------------------------------------------------------------------
	// 5: Verify service-level `retry(2)` vs per-operation `.use(retry(1))` vs
	// `.use(retry(0), timeout("75ms"))` vs non-idempotent POST method safety!
	// -------------------------------------------------------------------------
	for _, mode := range []string{"native", "function"} {
		// 5a. Service-level `retry(2)` (MaxAttempts = 3): 2 transient 503s followed by 200 OK succeeds on attempt 3!
		provider.reset()
		provider.flakyFailures.Store(2)
		var flakyReq map[string]any
		if mode == "native" {
			flakyReq = map[string]any{"operation": "native.flaky", "input": map[string]any{}, "selector": map[string]any{"end_user_ref": "user-42"}}
		} else {
			flakyReq = map[string]any{"operation": "fn.run", "input": map[string]any{"targetOp": "flakyRead", "endUserRef": "user-42"}}
		}
		rec, env := invokePolicyAppREST(t, replica, resolver, famA, tokA, flakyReq)
		if rec.Code != http.StatusOK || env.Status != "succeeded" {
			t.Fatalf("App A (%s) flakyRead with retry(2) failed: code=%d body=%s", mode, rec.Code, rec.Body.String())
		}
		if hits := len(provider.requestsForPath("/flaky")); hits != 3 {
			t.Fatalf("App A (%s) flakyRead hits = %d, want 3 (1 initial + 2 retries)", mode, hits)
		}

		// 5b. Per-operation `.use(retry(1))` override (MaxAttempts = 2): 2 transient 503s exhausts after 2 attempts!
		provider.reset()
		provider.flakyFailures.Store(2)
		var overrideReq map[string]any
		if mode == "native" {
			overrideReq = map[string]any{"operation": "native.overrideRetry", "input": map[string]any{}, "selector": map[string]any{"end_user_ref": "user-42"}}
		} else {
			overrideReq = map[string]any{"operation": "fn.run", "input": map[string]any{"targetOp": "overrideRetryRead", "endUserRef": "user-42"}}
		}
		rec, env = invokePolicyAppREST(t, replica, resolver, famA, tokA, overrideReq)
		if rec.Code == http.StatusOK && env.Status == "succeeded" {
			t.Fatalf("App A (%s) overrideRetryRead unexpectedly succeeded when 2 failures exceeded retry(1)", mode)
		}
		if hits := len(provider.requestsForPath("/override-retry")); hits != 2 {
			t.Fatalf("App A (%s) overrideRetryRead hits = %d, want 2 (1 initial + 1 retry override)", mode, hits)
		}

		// 5c. Per-operation `.use(retry(0), timeout("75ms"))`: 350ms provider response aborts in <250ms after 1 attempt!
		provider.reset()
		provider.slowDelayMs.Store(350)
		var slowReq map[string]any
		if mode == "native" {
			slowReq = map[string]any{"operation": "native.slow", "input": map[string]any{}, "selector": map[string]any{"end_user_ref": "user-42"}}
		} else {
			slowReq = map[string]any{"operation": "fn.run", "input": map[string]any{"targetOp": "slowRead", "endUserRef": "user-42"}}
		}
		started := time.Now()
		rec, env = invokePolicyAppREST(t, replica, resolver, famA, tokA, slowReq)
		elapsed := time.Since(started)
		if rec.Code == http.StatusOK && env.Status == "succeeded" {
			t.Fatalf("App A (%s) slowRead unexpectedly succeeded instead of timing out at 75ms", mode)
		}
		if hits := len(provider.requestsForPath("/slow")); hits != 1 {
			t.Fatalf("App A (%s) slowRead hits = %d, want 1 (retry(0) override)", mode, hits)
		}
		if elapsed >= 320*time.Millisecond {
			t.Fatalf("App A (%s) slowRead elapsed = %v, expected per-op 75ms timeout well below 350ms delay", mode, elapsed)
		}

		// 5d. HTTP method safety: non-idempotent POST `unsafeCreate` WITHOUT Idempotency-Key makes 1 attempt (0 retries)!
		provider.reset()
		provider.postFailures.Store(3)
		var unsafeReq map[string]any
		if mode == "native" {
			unsafeReq = map[string]any{"operation": "native.unsafeCreate", "input": map[string]any{}, "selector": map[string]any{"end_user_ref": "user-42"}}
		} else {
			unsafeReq = map[string]any{"operation": "fn.run", "input": map[string]any{"targetOp": "unsafeCreate", "endUserRef": "user-42"}}
		}
		_, _ = invokePolicyAppREST(t, replica, resolver, famA, tokA, unsafeReq)
		if hits := len(provider.requestsForPath("/unsafe-write")); hits != 1 {
			t.Fatalf("App A (%s) unsafe POST without Idempotency-Key retried %d times, want strictly 1 attempt", mode, hits)
		}
	}

	// -------------------------------------------------------------------------
	// 6: Verify LocalObjectCache cached ServiceMetadata & Endpoint structs were NEVER mutated!
	// -------------------------------------------------------------------------
	cachedMetaAfter, err := replica.cache.GetOrFetchServiceMetadata(ctx, appAID.String(), svcID.String())
	if err != nil {
		t.Fatalf("GetOrFetchServiceMetadata(after): %v", err)
	}
	if cachedMetaAfter != cachedMetaBefore {
		t.Fatal("LocalObjectCache replaced ServiceMetadata pointer unexpectedly during execution")
	}
	if !reflect.DeepEqual(models.MergeDefaultHeaders(nil, cachedMetaAfter.DefaultHeaders), cachedHeadersSnapshot) {
		t.Fatalf("LocalObjectCache DefaultHeaders mutated: got=%#v want=%#v", cachedMetaAfter.DefaultHeaders, cachedHeadersSnapshot)
	}
	if cachedMetaAfter.TimeoutMs != cachedTimeoutBefore || cachedMetaAfter.RetryConfig != cachedRetryBefore {
		t.Fatalf("LocalObjectCache TimeoutMs/RetryConfig mutated: timeout=%v retry=%v", cachedMetaAfter.TimeoutMs, cachedMetaAfter.RetryConfig)
	}
	cachedEpAfter, err := replica.cache.GetEndpoint(ctx, appAID.String(), svcID.String(), "inspectHeaders")
	if err != nil || !reflect.DeepEqual(*cachedEpAfter, cachedEpCopy) {
		t.Fatalf("LocalObjectCache Endpoint mutated: err=%v", err)
	}
	// Release the Section 6 inspection refcounts before simulating a control-plane operator policy update + cache invalidation.
	replica.cache.DisconnectSDK(appAID.String())
	replica.cache.DisconnectSDK(appBID.String())

	// -------------------------------------------------------------------------
	// 7: Workspace operator policy override precedence:
	// Operator DefaultHeaders ("X-Shared-Hdr": "operator-wins", "X-Dyn-Env": "operator-dyn-win")
	// and operator RetryConfig ceiling (MaxAttempts = 2) win over App A's authored defaults!
	// -------------------------------------------------------------------------
	opCeilingRetry := &fusedobject.RetryConfig{
		Version: retrypolicy.Version,
		Rules: []retrypolicy.Rule{{
			Predicates: retrypolicy.Predicates{
				Methods:           []string{http.MethodGet},
				Statuses:          []retrypolicy.StatusRange{{Min: 500, Max: 599}},
				BodyReplayability: retrypolicy.BodyReplayable,
				IdempotencyKey:    retrypolicy.IdempotencyKeyPredicate{Requirement: retrypolicy.IdempotencyKeyAny},
			},
			Action: retrypolicy.Action{
				MaxAttempts:  2,
				MaxElapsedMs: 2000,
				Backoff:      retrypolicy.Backoff{Strategy: retrypolicy.BackoffFixed, BaseDelayMs: 20, MaxDelayMs: 50, JitterMs: 0},
			},
		}},
	}
	if _, err := policyStore.UpsertWorkspaceExecutionPolicyOverride(ctx, store.WorkspaceExecutionPolicyOverride{
		ServiceID:        svcID,
		ServiceVersionID: &verID,
		RetryConfig:      opCeilingRetry,
		DefaultHeaders: models.DefaultHeaders{
			"X-Shared-Hdr": "operator-wins",
			"X-Dyn-Env":    "operator-dyn-win",
		},
	}); err != nil {
		t.Fatalf("UpsertWorkspaceExecutionPolicyOverride: %v", err)
	}
	replica.cache.Invalidate(svcID.String())

	provider.reset()
	recOp, envOp := invokePolicyAppREST(t, replica, resolver, famA, tokA, map[string]any{
		"operation": "native.inspect",
		"input":     map[string]any{},
		"selector":  map[string]any{"end_user_ref": "user-42"},
	})
	if recOp.Code != http.StatusOK || envOp.Status != "succeeded" {
		t.Fatalf("App A inspect under operator override failed: code=%d body=%s", recOp.Code, recOp.Body.String())
	}
	opHdr := provider.requestsForPath("/inspect")[0].Headers
	// Operator DefaultHeaders override both authored DefaultHeaders (X-Shared-Hdr) and authored DynamicHeaders (X-Dyn-Env), while non-overridden authored headers remain active!
	if opHdr.Get("X-Shared-Hdr") != "operator-wins" || opHdr.Get("X-Dyn-Env") != "operator-dyn-win" || opHdr.Get("X-Static-App") != "authored-by-app-a" {
		t.Fatalf("operator override header precedence failed: %#v", opHdr)
	}

	// Operator MaxAttempts=2 ceiling bounds App A's authored service `retry(2)` (which wanted 3 attempts) down to 2 attempts!
	provider.reset()
	provider.flakyFailures.Store(2)
	recCeil, envCeil := invokePolicyAppREST(t, replica, resolver, famA, tokA, map[string]any{
		"operation": "native.flaky",
		"input":     map[string]any{},
		"selector":  map[string]any{"end_user_ref": "user-42"},
	})
	if recCeil.Code == http.StatusOK && envCeil.Status == "succeeded" {
		t.Fatal("expected operator MaxAttempts=2 ceiling to stop flakyRead before attempt 3")
	}
	if hits := len(provider.requestsForPath("/flaky")); hits != 2 {
		t.Fatalf("operator retry ceiling hits = %d, want 2", hits)
	}

	// -------------------------------------------------------------------------
	// 8: Fail-closed checks:
	// (a) Revoking owner team's `bucket.use` on dedicatedBucket denies App A immediately (0 provider hits)!
	// (b) BucketRef by UUID works when authorized and fails closed on unauthBucket UUID!
	// (c) Missing DynamicHeaders secret/value and CRLF DynamicHeaders secret fail closed!
	// (d) Incompatible AuthPolicy fails closed!
	// -------------------------------------------------------------------------
	provider.reset()
	if _, err := pool.Exec(ctx, `DELETE FROM fused_role_bindings WHERE id = $1`, dedicatedBindingID); err != nil {
		t.Fatalf("revoke dedicated bucket binding: %v", err)
	}
	recRevoked, envRevoked := invokePolicyAppREST(t, replica, resolver, famA, tokA, map[string]any{
		"operation": "native.inspect",
		"input":     map[string]any{},
		"selector":  map[string]any{"end_user_ref": "user-42"},
	})
	if recRevoked.Code == http.StatusOK && envRevoked.Status == "succeeded" {
		t.Fatal("expected revoked bucket.use on per-service BucketRef to fail closed")
	}
	if hits := len(provider.requestsForPath("/inspect")); hits != 0 {
		t.Fatalf("revoked BucketRef reached provider %d times, want 0", hits)
	}
	// Restore dedicatedBucket grant so we can test CRLF & missing secret/AuthPolicy rejections cleanly.
	grantTeamBucketUse(t, ctx, pool, teamID, dedicatedBucket.ID)

	// (b) Deploy App C referencing `unauthBucket.ID.String()` (BucketRef by UUID without bucket.use) -> fails closed!
	appCManifest := cloneJSONMap(appBManifest)
	appCManifest["app"].(map[string]any)["name"] = "policy-app-unauth-uuid"
	appCManifest["services"].([]any)[0].(map[string]any)["bucketRef"] = unauthBucket.ID.String()
	appCManifest["services"].([]any)[0].(map[string]any)["authPolicy"] = map[string]any{"type": "bearer", "name": "secondary"}
	famC, _, tokC := deploySealedPolicyTestApp(
		t, ctx, configRepo, baseStore, grantRepo, grantChecker, adminActor,
		accountID, owner.SubjectID, teamID, appDefaultBucket, allSelections[:1], appCManifest, fnDispatchJS,
	)
	provider.reset()
	recUnauthUUID, envUnauthUUID := invokePolicyAppREST(t, replica, resolver, famC, tokC, map[string]any{
		"operation": "native.inspect",
		"input":     map[string]any{},
	})
	if recUnauthUUID.Code == http.StatusOK && envUnauthUUID.Status == "succeeded" {
		t.Fatal("expected unauthorized UUID BucketRef to fail closed")
	}
	if len(provider.requestsForPath("/inspect")) != 0 {
		t.Fatal("unauthorized UUID BucketRef unexpectedly reached provider")
	}

	// Grant bucket.use on unauthBucket -> same UUID BucketRef now succeeds with unauthBucket's bearer credential!
	grantTeamBucketUse(t, ctx, pool, teamID, unauthBucket.ID)
	recAuthUUID, envAuthUUID := invokePolicyAppREST(t, replica, resolver, famC, tokC, map[string]any{
		"operation": "native.inspect",
		"input":     map[string]any{},
	})
	if recAuthUUID.Code != http.StatusOK || envAuthUUID.Status != "succeeded" {
		t.Fatalf("authorized UUID BucketRef failed: code=%d body=%s", recAuthUUID.Code, recAuthUUID.Body.String())
	}
	if got := provider.requestsForPath("/inspect")[0].Headers.Get("Authorization"); got != "Bearer unauth-bucket-secret" {
		t.Fatalf("UUID BucketRef Authorization = %q, want Bearer unauth-bucket-secret", got)
	}

	// (c1) Missing DynamicHeaders bucket secret fails closed with zero provider hits.
	appMissingDyn := cloneJSONMap(appBManifest)
	appMissingDyn["app"].(map[string]any)["name"] = "policy-app-missing-dyn"
	appMissingDyn["services"].([]any)[0].(map[string]any)["dynamicHeaders"] = map[string]string{
		"X-Missing-Secret": "${bucket.secrets.does_not_exist}",
	}
	famMissing, _, tokMissing := deploySealedPolicyTestApp(
		t, ctx, configRepo, baseStore, grantRepo, grantChecker, adminActor,
		accountID, owner.SubjectID, teamID, appDefaultBucket, allSelections[:1], appMissingDyn, fnDispatchJS,
	)
	provider.reset()
	recMiss, envMiss := invokePolicyAppREST(t, replica, resolver, famMissing, tokMissing, map[string]any{
		"operation": "native.inspect",
		"input":     map[string]any{},
	})
	if recMiss.Code == http.StatusOK && envMiss.Status == "succeeded" {
		t.Fatal("expected missing DynamicHeaders secret to fail closed")
	}
	if len(provider.requestsForPath("/inspect")) != 0 {
		t.Fatal("missing DynamicHeaders secret unexpectedly reached provider")
	}

	// (c2) CRLF inside a resolved DynamicHeaders bucket secret fails closed with zero provider hits.
	seedEncryptedWorkspaceSecret(t, ctx, baseStore, masterKey, appDefaultBucket.ID, svcID, "crlf_sec", "custom", "good\r\nX-Smuggled: evil")
	appCRLFDyn := cloneJSONMap(appBManifest)
	appCRLFDyn["app"].(map[string]any)["name"] = "policy-app-crlf-dyn"
	appCRLFDyn["services"].([]any)[0].(map[string]any)["dynamicHeaders"] = map[string]string{
		"X-Clean-Name": "${bucket.secrets.crlf_sec}",
	}
	famCRLF, _, tokCRLF := deploySealedPolicyTestApp(
		t, ctx, configRepo, baseStore, grantRepo, grantChecker, adminActor,
		accountID, owner.SubjectID, teamID, appDefaultBucket, allSelections[:1], appCRLFDyn, fnDispatchJS,
	)
	provider.reset()
	recCRLF, envCRLF := invokePolicyAppREST(t, replica, resolver, famCRLF, tokCRLF, map[string]any{
		"operation": "native.inspect",
		"input":     map[string]any{},
	})
	if recCRLF.Code == http.StatusOK && envCRLF.Status == "succeeded" {
		t.Fatal("expected CRLF DynamicHeaders secret value to fail closed")
	}
	if len(provider.requestsForPath("/inspect")) != 0 {
		t.Fatal("CRLF DynamicHeaders secret unexpectedly reached provider")
	}

	// (c3) Protected Authorization header in DynamicHeaders fails closed before dispatch.
	appProtDyn := cloneJSONMap(appBManifest)
	appProtDyn["app"].(map[string]any)["name"] = "policy-app-prot-dyn"
	appProtDyn["services"].([]any)[0].(map[string]any)["dynamicHeaders"] = map[string]string{
		"Authorization": "Bearer ${bucket.secrets.partner_sig}",
	}
	famProt, _, tokProt := deploySealedPolicyTestApp(
		t, ctx, configRepo, baseStore, grantRepo, grantChecker, adminActor,
		accountID, owner.SubjectID, teamID, appDefaultBucket, allSelections[:1], appProtDyn, fnDispatchJS,
	)
	provider.reset()
	recProt, envProt := invokePolicyAppREST(t, replica, resolver, famProt, tokProt, map[string]any{
		"operation": "native.inspect",
		"input":     map[string]any{},
	})
	if recProt.Code == http.StatusOK && envProt.Status == "succeeded" {
		t.Fatal("expected protected Authorization header in DynamicHeaders to fail closed")
	}
	if len(provider.requestsForPath("/inspect")) != 0 {
		t.Fatal("protected DynamicHeaders unexpectedly reached provider")
	}

	// (d) Incompatible AuthPolicy (`mtls` on a service without mtls) fails closed before dispatch.
	appBadAuth := cloneJSONMap(appBManifest)
	appBadAuth["app"].(map[string]any)["name"] = "policy-app-bad-auth"
	appBadAuth["services"].([]any)[0].(map[string]any)["authPolicy"] = map[string]any{"type": "mtls", "name": "nonexistent"}
	famBadAuth, _, tokBadAuth := deploySealedPolicyTestApp(
		t, ctx, configRepo, baseStore, grantRepo, grantChecker, adminActor,
		accountID, owner.SubjectID, teamID, appDefaultBucket, allSelections[:1], appBadAuth, fnDispatchJS,
	)
	provider.reset()
	recBadAuth, envBadAuth := invokePolicyAppREST(t, replica, resolver, famBadAuth, tokBadAuth, map[string]any{
		"operation": "native.inspect",
		"input":     map[string]any{},
	})
	// Fail if an incompatible AuthPolicy was allowed to dispatch.
	if recBadAuth.Code == http.StatusOK && envBadAuth.Status == "succeeded" {
		t.Fatal("expected incompatible AuthPolicy to fail closed")
	}
	// Guarantee zero outbound HTTP traffic reached the provider.
	if len(provider.requestsForPath("/inspect")) != 0 {
		t.Fatal("incompatible AuthPolicy unexpectedly reached provider")
	}

	// (e) Caller `selector.auth_type` / `selector.auth_name` bypass must be blocked when conflicting with App A's pinned `oauth2/primary` AuthPolicy!
	provider.reset()
	recBypass, envBypass := invokePolicyAppREST(t, replica, resolver, famA, tokA, map[string]any{
		"operation": "native.inspect",
		"input":     map[string]any{},
		"selector":  map[string]any{"auth_type": "api_key", "auth_name": "key_scheme"},
	})
	// Reject attempts to select `key_scheme` on a service binding pinned to `oauth2/primary`.
	if recBypass.Code == http.StatusOK && envBypass.Status == "succeeded" {
		t.Fatalf("caller selector bypassed service AuthPolicy: code=%d body=%s", recBypass.Code, recBypass.Body.String())
	}
	// Confirm zero requests escaped to the provider on an AuthPolicy selector conflict.
	if len(provider.requestsForPath("/inspect")) != 0 {
		t.Fatal("caller selector bypass unexpectedly reached provider")
	}

	// (f) Compiler-synthesized default scheme names (`bearer_0`) and multi-scheme OR allowlists work seamlessly,
	// while unschemed `{ type: "http" }` fails closed rather than degrading to a no-op!
	appSynthAuth := cloneJSONMap(appBManifest)
	appSynthAuth["app"].(map[string]any)["name"] = "policy-app-synth-bearer"
	appSynthAuth["services"].([]any)[0].(map[string]any)["authPolicy"] = map[string]any{
		"authConfigs": []any{
			map[string]any{"name": "bearer_0", "type": "http", "scheme": "bearer"},
		},
	}
	famSynth, _, tokSynth := deploySealedPolicyTestApp(
		t, ctx, configRepo, baseStore, grantRepo, grantChecker, adminActor,
		accountID, owner.SubjectID, teamID, appDefaultBucket, allSelections[:1], appSynthAuth, fnDispatchJS,
	)
	provider.reset()
	recSynth, envSynth := invokePolicyAppREST(t, replica, resolver, famSynth, tokSynth, map[string]any{
		"operation": "native.inspect",
		"input":     map[string]any{},
	})
	// Compiler-synthesized `bearer_0` must resolve unambiguously to the contract's `secondary` bearer scheme.
	if recSynth.Code != http.StatusOK || envSynth.Status != "succeeded" {
		t.Fatalf("synthetic scheme name bearer_0 failed: code=%d body=%s", recSynth.Code, recSynth.Body.String())
	}
	if got := provider.requestsForPath("/inspect")[0].Headers.Get("Authorization"); got != "Bearer default-bucket-bearer-tok" {
		t.Fatalf("synthetic bearer_0 Authorization = %q, want default-bucket-bearer-tok", got)
	}

	// Multi-scheme OR allowlist (`primary` OR `secondary`) permits `secondary` and blocks `key_scheme`!
	appMultiOR := cloneJSONMap(appBManifest)
	appMultiOR["app"].(map[string]any)["name"] = "policy-app-multi-or"
	appMultiOR["services"].([]any)[0].(map[string]any)["authPolicy"] = map[string]any{
		"authConfigs": []any{
			map[string]any{"name": "primary", "type": "oauth2"},
			map[string]any{"name": "secondary", "type": "http", "scheme": "bearer"},
		},
	}
	famMultiOR, _, tokMultiOR := deploySealedPolicyTestApp(
		t, ctx, configRepo, baseStore, grantRepo, grantChecker, adminActor,
		accountID, owner.SubjectID, teamID, appDefaultBucket, allSelections[:1], appMultiOR, fnDispatchJS,
	)
	provider.reset()
	recMultiOK, envMultiOK := invokePolicyAppREST(t, replica, resolver, famMultiOR, tokMultiOR, map[string]any{
		"operation": "native.inspect",
		"input":     map[string]any{},
		"selector":  map[string]any{"auth_type": "bearer"},
	})
	// Allowed scheme `secondary` (`bearer`) in the OR allowlist must succeed.
	if recMultiOK.Code != http.StatusOK || envMultiOK.Status != "succeeded" {
		t.Fatalf("multi-scheme OR allowlist rejected allowed bearer scheme: code=%d body=%s", recMultiOK.Code, recMultiOK.Body.String())
	}
	provider.reset()
	recMultiBlocked, envMultiBlocked := invokePolicyAppREST(t, replica, resolver, famMultiOR, tokMultiOR, map[string]any{
		"operation": "native.inspect",
		"input":     map[string]any{},
		"selector":  map[string]any{"auth_type": "api_key", "auth_name": "key_scheme"},
	})
	// Disallowed third scheme `key_scheme` outside the OR allowlist must fail closed.
	if recMultiBlocked.Code == http.StatusOK && envMultiBlocked.Status == "succeeded" {
		t.Fatal("multi-scheme OR allowlist failed to block excluded api_key scheme")
	}
	if len(provider.requestsForPath("/inspect")) != 0 {
		t.Fatal("excluded scheme in multi-scheme OR allowlist reached provider")
	}

	// Unschemed `{ type: "http" }` AuthPolicy must fail closed rather than silently degrading to a no-op!
	appUnschemedHTTP := cloneJSONMap(appBManifest)
	appUnschemedHTTP["app"].(map[string]any)["name"] = "policy-app-unschemed-http"
	appUnschemedHTTP["services"].([]any)[0].(map[string]any)["authPolicy"] = map[string]any{"type": "http"}
	famUnschemed, _, tokUnschemed := deploySealedPolicyTestApp(
		t, ctx, configRepo, baseStore, grantRepo, grantChecker, adminActor,
		accountID, owner.SubjectID, teamID, appDefaultBucket, allSelections[:1], appUnschemedHTTP, fnDispatchJS,
	)
	provider.reset()
	recUnschemed, envUnschemed := invokePolicyAppREST(t, replica, resolver, famUnschemed, tokUnschemed, map[string]any{
		"operation": "native.inspect",
		"input":     map[string]any{},
	})
	// Confirm unschemed `"http"` fails closed before any outbound dispatch.
	if recUnschemed.Code == http.StatusOK && envUnschemed.Status == "succeeded" {
		t.Fatal("expected unschemed { type: 'http' } AuthPolicy to fail closed")
	}
	if len(provider.requestsForPath("/inspect")) != 0 {
		t.Fatal("unschemed { type: 'http' } AuthPolicy unexpectedly reached provider")
	}

	// -------------------------------------------------------------------------
	// 9: `fused_app_requests` idempotency replay enforces live owner `bucket.use` on per-service
	// `BucketRef` (`dedicatedBucket`) even while the app's default bucket (`appDefaultBucket`) stays authorized!
	// -------------------------------------------------------------------------
	dedicatedIdemBucket, err := baseStore.CreateBucket(ctx, "svc-idem-ded-"+uuid.NewString()[:6], false)
	if err != nil {
		t.Fatalf("CreateBucket(dedicatedIdem): %v", err)
	}
	seedEncryptedWorkspaceSecret(t, ctx, baseStore, masterKey, dedicatedIdemBucket.ID, svcID, "secondary", "bearer", "idem-dedicated-bearer")
	idemBindingID := grantTeamBucketUse(t, ctx, pool, teamID, dedicatedIdemBucket.ID)

	appIdemManifest := cloneJSONMap(appBManifest)
	appIdemManifest["app"].(map[string]any)["name"] = "policy-app-idem-bucketref"
	appIdemManifest["services"].([]any)[0].(map[string]any)["bucketRef"] = dedicatedIdemBucket.Name
	appIdemManifest["services"].([]any)[0].(map[string]any)["authPolicy"] = map[string]any{"type": "bearer", "name": "secondary"}
	appIdemManifest["entries"].([]any)[0].(map[string]any)["idempotency"] = "on"
	famIdem, appIdemID, tokIdem := deploySealedPolicyTestApp(
		t, ctx, configRepo, baseStore, grantRepo, grantChecker, adminActor,
		accountID, owner.SubjectID, teamID, appDefaultBucket, allSelections[:1], appIdemManifest, fnDispatchJS,
	)

	idemHeaders := map[string]string{"Idempotency-Key": "pol-idem-bucketref-key-1"}
	provider.reset()
	recIdem1, envIdem1 := invokePolicyAppREST(t, replica, resolver, famIdem, tokIdem, map[string]any{
		"operation": "native.inspect",
		"input":     map[string]any{},
	}, idemHeaders)
	// First keyed execution must succeed and record the fence bound to dedicatedIdemBucket.
	if recIdem1.Code != http.StatusOK || envIdem1.Status != "succeeded" {
		t.Fatalf("initial keyed BucketRef execution failed: code=%d body=%s", recIdem1.Code, recIdem1.Body.String())
	}
	if hits := len(provider.requestsForPath("/inspect")); hits != 1 {
		t.Fatalf("initial keyed BucketRef hits = %d, want 1", hits)
	}

	// Second call with the same Idempotency-Key while authorized replays from fused_app_requests without hitting the provider.
	recIdem2, envIdem2 := invokePolicyAppREST(t, replica, resolver, famIdem, tokIdem, map[string]any{
		"operation": "native.inspect",
		"input":     map[string]any{},
	}, idemHeaders)
	if recIdem2.Code != http.StatusOK || envIdem2.Status != "succeeded" {
		t.Fatalf("authorized keyed BucketRef replay failed: code=%d body=%s", recIdem2.Code, recIdem2.Body.String())
	}
	if hits := len(provider.requestsForPath("/inspect")); hits != 1 {
		t.Fatalf("authorized replay hit provider again: hits = %d, want 1", hits)
	}

	// Revoke `bucket.use` ONLY on `dedicatedIdemBucket` (leaving `appDefaultBucket` fully authorized!) -> replay MUST return 403!
	if _, err := pool.Exec(ctx, `DELETE FROM fused_role_bindings WHERE id = $1`, idemBindingID); err != nil {
		t.Fatalf("revoke dedicatedIdemBucket binding: %v", err)
	}
	recIdem3, _ := invokePolicyAppREST(t, replica, resolver, famIdem, tokIdem, map[string]any{
		"operation": "native.inspect",
		"input":     map[string]any{},
	}, idemHeaders)
	// Cached fused_app_requests replay must fail closed with 403 Forbidden immediately upon per-service BucketRef revocation.
	if recIdem3.Code != http.StatusForbidden {
		t.Fatalf("revoked per-service BucketRef replay status = %d, want 403 Forbidden (body=%s)", recIdem3.Code, recIdem3.Body.String())
	}

	// Also verify `resolveAppWebhookBucketID` gives `svc.BucketRef` precedence over `appDefaultBucket` and fails closed when `bucket.use` is revoked!
	if gotRevokedWebhookBucket := resolveAppWebhookBucketID(ctx, replica.store, accountID, famIdem, appIdemID, svcID, dedicatedIdemBucket.Name); gotRevokedWebhookBucket != uuid.Nil {
		t.Fatalf("resolveAppWebhookBucketID with revoked BucketRef = %s, want uuid.Nil (never fall back to appDefaultBucket)", gotRevokedWebhookBucket)
	}
	grantTeamBucketUse(t, ctx, pool, teamID, dedicatedIdemBucket.ID)
	if gotAuthWebhookBucket := resolveAppWebhookBucketID(ctx, replica.store, accountID, famIdem, appIdemID, svcID, dedicatedIdemBucket.Name); gotAuthWebhookBucket != dedicatedIdemBucket.ID {
		t.Fatalf("resolveAppWebhookBucketID with authorized BucketRef = %s, want %s (precedence over appDefaultBucket %s)", gotAuthWebhookBucket, dedicatedIdemBucket.ID, appDefaultBucket.ID)
	}
}

// TestUnifiedAppServicePolicyManifestParsing verifies Manifest v2 service and per-operation
// policy extraction across direct and lowered TypeScript compiler policy representations.
func TestUnifiedAppServicePolicyManifestParsing(t *testing.T) {
	svcID := uuid.NewString()
	verID := uuid.NewString()
	epA := uuid.NewString()
	epB := uuid.NewString()

	manifest := &UnifiedAppManifestV2{
		SchemaVersion: UnifiedAppManifestV2SchemaVersion,
		Services: []ManifestV2ServiceBinding{{
			LocalID:          "jira",
			ServiceKey:       "@acme/jira",
			ServiceID:        svcID,
			ServiceVersionID: verID,
			ContractDigest:   "sha256:svc",
			AuthPolicy: map[string]any{
				"authConfigs": []any{
					map[string]any{"name": "primaryOAuth", "type": "oauth2"},
				},
			},
			DefaultHeaders: map[string]string{"X-Client": "fused-v2"},
			DynamicHeaders: map[string]string{"X-Tenant": "${bucket.values.tenant_id}"},
			BucketRef:      "jira-prod-bucket",
			CompiledPolicy: map[string]any{
				"timeoutMs": float64(5000),
				"retry":     map[string]any{"attempts": float64(3)},
			},
		}},
		Operations: []ManifestV2OperationPin{
			{
				ID: "op_a", ServiceLocalID: "jira", Service: "@acme/jira", Operation: "getIssue",
				ServiceID: svcID, ServiceVersionID: verID, EndpointID: epA, Protocol: "rest",
			},
			{
				ID: "op_b", ServiceLocalID: "jira", Service: "@acme/jira", Operation: "fastSearch",
				ServiceID: svcID, ServiceVersionID: verID, EndpointID: epB, Protocol: "rest",
				Policy: map[string]any{
					"timeout": map[string]any{"durationMs": float64(1200)},
					"retry":   map[string]any{"attempts": float64(1)},
				},
			},
		},
	}

	meta := buildManifestOperationCacheMeta(manifest)
	metaA, okA := meta[operationCacheBindingKey(svcID, epA)]
	if !okA || metaA.ExecPolicy == nil {
		t.Fatalf("expected ExecPolicy on op_a, got %+v", metaA)
	}
	if metaA.ExecPolicy.AuthType != "oauth2" || metaA.ExecPolicy.AuthName != "primaryOAuth" {
		t.Fatalf("unexpected lowered AuthPolicy extraction: %+v", metaA.ExecPolicy)
	}
	if metaA.ExecPolicy.BucketRef != "jira-prod-bucket" || metaA.ExecPolicy.DefaultHeaders["X-Client"] != "fused-v2" || metaA.ExecPolicy.DynamicHeaders["X-Tenant"] != "${bucket.values.tenant_id}" {
		t.Fatalf("unexpected service headers/bucketRef on op_a: %+v", metaA.ExecPolicy)
	}
	if metaA.ExecPolicy.TimeoutMs == nil || *metaA.ExecPolicy.TimeoutMs != 5000 || metaA.ExecPolicy.RetryAttempts == nil || *metaA.ExecPolicy.RetryAttempts != 3 {
		t.Fatalf("unexpected service retry/timeout on op_a: %+v", metaA.ExecPolicy)
	}

	metaB, okB := meta[operationCacheBindingKey(svcID, epB)]
	// Require per-operation policy entry to exist in the indexed metadata map.
	if !okB || metaB.ExecPolicy == nil {
		t.Fatalf("expected ExecPolicy on op_b, got %+v", metaB)
	}
	// Confirm per-operation `.use(...)` overrides service-level timeout and retry defaults.
	if metaB.ExecPolicy.TimeoutMs == nil || *metaB.ExecPolicy.TimeoutMs != 1200 || metaB.ExecPolicy.RetryAttempts == nil || *metaB.ExecPolicy.RetryAttempts != 1 {
		t.Fatalf("expected per-operation timeout=1200 and retry=1 override on op_b, got %+v", metaB.ExecPolicy)
	}

	// Verify policy-free manifests produce a non-nil empty map and `ensureManifestOperationMeta` skips re-parsing!
	policyFree := &UnifiedAppManifestV2{
		SchemaVersion: UnifiedAppManifestV2SchemaVersion,
		Operations: []ManifestV2OperationPin{{
			ID: "op_plain", ServiceLocalID: "jira", Service: "@acme/jira", Operation: "getIssue",
			ServiceID: svcID, ServiceVersionID: verID, EndpointID: epA, Protocol: "rest",
		}},
	}
	emptyMeta := buildManifestOperationCacheMeta(policyFree)
	// Non-nil empty map distinguishes indexed policy-free manifests from unindexed nil struct literals.
	if emptyMeta == nil || len(emptyMeta) != 0 {
		t.Fatalf("expected non-nil empty map for policy-free manifest, got nil=%v len=%d", emptyMeta == nil, len(emptyMeta))
	}
	// Pass deliberately invalid manifest bytes to prove ensureManifestOperationMeta returns emptyMeta immediately without parsing!
	reused := ensureManifestOperationMeta(emptyMeta, &store.UnifiedAppBundle{Manifest: []byte("{not-json")})
	if reused == nil || len(reused) != 0 {
		t.Fatalf("ensureManifestOperationMeta failed to preserve non-nil empty map: %+v", reused)
	}

	// Verify `resolveAppWebhookManagedAuth` and `resolveAppWebhookScope` support lowered TypeScript `{ authConfigs: [...] }` with synthetic names!
	loweredSvc := ManifestV2ServiceBinding{
		LocalID: "jira",
		AuthPolicy: map[string]any{
			"authConfigs": []any{
				map[string]any{"name": "oauth2_0", "type": "oauth2"},
			},
		},
	}
	contractAuths := fusedobject.AuthConfigs{
		{Name: "jiraOAuth", Type: "oauth2"},
		{Name: "jiraToken", Type: "http", Scheme: "bearer"},
	}
	mType, mName := resolveAppWebhookManagedAuth(loweredSvc, "", "", contractAuths, webhooklifecycle.ScopeConnection)
	// Synthetic `oauth2_0` must resolve to the real contract scheme `(oauth2, jiraOAuth)`.
	if mType != "oauth2" || mName != "jiraOAuth" {
		t.Fatalf("resolveAppWebhookManagedAuth lowered synthetic = (%q, %q), want (\"oauth2\", \"jiraOAuth\")", mType, mName)
	}
	wScope, explicit := resolveAppWebhookScope(context.Background(), nil, policyFree, loweredSvc, uuid.New(), uuid.New(), fusedobject.IncomingWebhookConfig{}, contractAuths, "", false, nil)
	// Lowered OAuth2 AuthPolicy must classify useWebhook as explicit per-connection scope.
	if wScope != webhooklifecycle.ScopeConnection || !explicit {
		t.Fatalf("resolveAppWebhookScope lowered synthetic = (%q, %v), want (connection, true)", wScope, explicit)
	}
}

// TestUnifiedAppServicePolicyAuthModeShorthand verifies Manifest v2 service AuthPolicy `mode`
// shorthand handling across explicit no-auth (`none`), canonical auth families (`oauth`, `bearer`,
// `basic`, `apiKey`, `oidc`, `mtls`), contract fixture indexing, and fail-closed rejection of unknown
// or conflicting `mode` declarations.
func TestUnifiedAppServicePolicyAuthModeShorthand(t *testing.T) {
	svcID := uuid.NewString()
	verID := uuid.NewString()
	epID := uuid.NewString()
	opPin := &ManifestV2OperationPin{
		ID: "op_mode", ServiceLocalID: "svc_mode", Service: "acme", Operation: "getItem",
		ServiceID: svcID, ServiceVersionID: verID, EndpointID: epID, Protocol: "rest",
	}
	contractAuths := fusedobject.AuthConfigs{
		{Name: "primary_oauth", Type: "oauth2"},
		{Name: "bearer_tok", Type: "http", Scheme: "bearer"},
		{Name: "basic_auth", Type: "http", Scheme: "basic"},
		{Name: "header_key", Type: "apiKey", Location: "header", KeyName: "X-Api-Key"},
		{Name: "oidc_conn", Type: "openIdConnect"},
		{Name: "client_cert", Type: "mutualTLS"},
	}

	// 1. Explicit `{ "mode": "none" }` (case-insensitive) leaves auth unconstrained with zero validation error.
	for _, rawMode := range []string{"none", "NONE", " None "} {
		cands, invalidReason := extractManifestAuthPolicy(map[string]any{"mode": rawMode})
		// Valid `mode: "none"` must neither emit auth candidates nor mark AuthPolicyInvalid.
		if invalidReason != "" || len(cands) != 0 {
			t.Fatalf("extractManifestAuthPolicy(mode=%q) = (cands=%+v, invalid=%q), want (nil, \"\")", rawMode, cands, invalidReason)
		}
		plainExec := parseManifestOperationExecutionPolicy(&ManifestV2ServiceBinding{
			LocalID: "svc_mode", AuthPolicy: map[string]any{"mode": rawMode},
		}, opPin)
		// Plain services with only `mode: "none"` pay zero runtime policy overlay overhead.
		if plainExec != nil {
			t.Fatalf("parseManifestOperationExecutionPolicy(mode=%q) = %+v, want nil", rawMode, plainExec)
		}
		hdrExec := parseManifestOperationExecutionPolicy(&ManifestV2ServiceBinding{
			LocalID:        "svc_mode",
			AuthPolicy:     map[string]any{"mode": rawMode},
			DefaultHeaders: map[string]string{"X-Test": "1"},
		}, opPin)
		// When paired with static headers, `mode: "none"` must still leave all contract auth configs unconstrained.
		if hdrExec == nil || hdrExec.AuthPolicyInvalid != "" || hdrExec.AuthType != "" || len(hdrExec.AuthPolicyCandidates) != 0 {
			t.Fatalf("parseManifestOperationExecutionPolicy(mode=%q + headers) unexpected auth fields: %+v", rawMode, hdrExec)
		}
		resolved, err := sandbox.ResolveManifestAuthPolicyConfigs(contractAuths, nil, hdrExec)
		// Unconstrained policy must return all contract auth configs untouched.
		if err != nil || len(resolved) != len(contractAuths) {
			t.Fatalf("ResolveManifestAuthPolicyConfigs(mode=%q) = (len=%d, err=%v), want (len=%d, nil)", rawMode, len(resolved), err, len(contractAuths))
		}
		selType, selName, hasPol, selOK := resolveManifestServiceAuthSelector(ManifestV2ServiceBinding{
			LocalID: "svc_mode", AuthPolicy: map[string]any{"mode": rawMode},
		}, contractAuths)
		// Webhook auth selector must treat valid `mode: "none"` as unconstrained rather than malformed.
		if selType != "" || selName != "" || hasPol || !selOK {
			t.Fatalf("resolveManifestServiceAuthSelector(mode=%q) = (%q, %q, hasPol=%v, ok=%v), want (\"\", \"\", false, true)", rawMode, selType, selName, hasPol, selOK)
		}
	}

	// 2. Supported canonical mode shorthands lower cleanly to canonical AuthType selectors and match contract schemes.
	validCases := []struct {
		mode         string
		wantAuthType string
		wantScheme   string
	}{
		{mode: "oauth", wantAuthType: "oauth", wantScheme: "primary_oauth"},
		{mode: "oauth2", wantAuthType: "oauth", wantScheme: "primary_oauth"},
		{mode: "bearer", wantAuthType: "bearer", wantScheme: "bearer_tok"},
		{mode: "basic", wantAuthType: "basic", wantScheme: "basic_auth"},
		{mode: "apiKey", wantAuthType: "api_key", wantScheme: "header_key"},
		{mode: "api_key", wantAuthType: "api_key", wantScheme: "header_key"},
		{mode: "oidc", wantAuthType: "oidc", wantScheme: "oidc_conn"},
		{mode: "openIdConnect", wantAuthType: "oidc", wantScheme: "oidc_conn"},
		{mode: "mtls", wantAuthType: "mtls", wantScheme: "client_cert"},
		{mode: "mutualTLS", wantAuthType: "mtls", wantScheme: "client_cert"},
	}
	for _, tc := range validCases {
		cands, invalidReason := extractManifestAuthPolicy(map[string]any{"mode": tc.mode})
		// Every supported shorthand mode must produce exactly one canonical candidate and no error.
		if invalidReason != "" || len(cands) != 1 || cands[0].AuthType != tc.wantAuthType {
			t.Fatalf("extractManifestAuthPolicy(mode=%q) = (cands=%+v, invalid=%q), want AuthType=%q", tc.mode, cands, invalidReason, tc.wantAuthType)
		}
		execPol := parseManifestOperationExecutionPolicy(&ManifestV2ServiceBinding{
			LocalID: "svc_mode", AuthPolicy: map[string]any{"mode": tc.mode},
		}, opPin)
		// Indexed execution policy must expose the lowered canonical AuthType without setting AuthPolicyInvalid.
		if execPol == nil || execPol.AuthPolicyInvalid != "" || execPol.AuthType != tc.wantAuthType {
			t.Fatalf("parseManifestOperationExecutionPolicy(mode=%q) = %+v, want AuthType=%q", tc.mode, execPol, tc.wantAuthType)
		}
		matched, err := sandbox.ResolveManifestAuthPolicyConfigs(contractAuths, nil, execPol)
		// Lowered candidate must narrow contract AuthConfigs strictly to the matching auth scheme.
		if err != nil || len(matched) != 1 || matched[0].Name != tc.wantScheme {
			t.Fatalf("ResolveManifestAuthPolicyConfigs(mode=%q) = (%+v, err=%v), want scheme %q", tc.mode, matched, err, tc.wantScheme)
		}
	}

	// Verify the checked-in Manifest v2 fixture (`positive_support_multi_entry.json`, `"authPolicy": {"mode": "oauth"}`) indexes cleanly.
	fixtureBytes, err := os.ReadFile("testdata/app-v2/positive_support_multi_entry.json")
	// Abort if the checked-in contract fixture cannot be read.
	if err != nil {
		t.Fatalf("read positive_support_multi_entry.json: %v", err)
	}
	fixtureManifest, err := ParseUnifiedAppManifestV2(fixtureBytes)
	// Confirm fixture parses cleanly as Manifest v2 before indexing execution policies.
	if err != nil {
		t.Fatalf("ParseUnifiedAppManifestV2(positive_support_multi_entry.json): %v", err)
	}
	fixtureMeta := buildManifestOperationCacheMeta(fixtureManifest)
	firstOp := fixtureManifest.Operations[0]
	firstMeta, ok := fixtureMeta[operationCacheBindingKey(firstOp.ServiceID, firstOp.EndpointID)]
	// Fixture's `{ "mode": "oauth" }` service AuthPolicy must index as canonical `oauth` with empty AuthPolicyInvalid.
	if !ok || firstMeta.ExecPolicy == nil || firstMeta.ExecPolicy.AuthPolicyInvalid != "" || firstMeta.ExecPolicy.AuthType != "oauth" {
		t.Fatalf("positive_support_multi_entry.json ExecPolicy = %+v, want valid AuthType=\"oauth\"", firstMeta.ExecPolicy)
	}

	// Valid optional allowlisted selector fields (including agreeing aliases) must pass cleanly alongside `mode`.
	optCands, optInvalid := extractManifestAuthPolicy(map[string]any{
		"mode": "apiKey", "name": "header_key", "authName": "header_key",
		"location": "header", "in": "header", "keyName": "X-Api-Key",
	})
	// Confirm agreeing aliases lower cleanly onto the single canonical candidate without triggering conflict errors.
	if optInvalid != "" || len(optCands) != 1 || optCands[0].AuthType != "api_key" || optCands[0].AuthName != "header_key" || optCands[0].Location != "header" || optCands[0].KeyName != "X-Api-Key" {
		t.Fatalf("extractManifestAuthPolicy(mode=apiKey + agreeing aliases) = (cands=%+v, invalid=%q), want valid api_key candidate", optCands, optInvalid)
	}

	// 3. Unknown, malformed, unschemed, and conflicting `mode` policies must fail closed.
	invalidCases := []struct {
		name   string
		policy map[string]any
	}{
		{name: "unknown_bogus", policy: map[string]any{"mode": "bogus"}},
		{name: "blank_mode", policy: map[string]any{"mode": "   "}},
		{name: "non_string_mode", policy: map[string]any{"mode": 42}},
		{name: "unschemed_http_mode", policy: map[string]any{"mode": "http"}},
		{name: "none_with_type_conflict", policy: map[string]any{"mode": "none", "type": "oauth2"}},
		{name: "none_with_nil_type", policy: map[string]any{"mode": "none", "type": nil}},
		{name: "none_with_snake_auth_type", policy: map[string]any{"mode": "none", "auth_type": "oauth"}},
		{name: "none_with_name_conflict", policy: map[string]any{"mode": "none", "name": "primary_oauth"}},
		{name: "none_with_authConfigs_conflict", policy: map[string]any{"mode": "none", "authConfigs": []any{map[string]any{"type": "oauth2"}}}},
		{name: "oauth_with_type_conflict", policy: map[string]any{"mode": "oauth", "type": "bearer"}},
		{name: "oauth_with_nil_type", policy: map[string]any{"mode": "oauth", "type": nil}},
		{name: "oauth_with_snake_auth_type", policy: map[string]any{"mode": "oauth", "auth_type": "bearer"}},
		{name: "oauth_with_scheme_conflict", policy: map[string]any{"mode": "oauth", "scheme": "bearer"}},
		{name: "oauth_with_non_string_name", policy: map[string]any{"mode": "oauth", "name": 123}},
		{name: "oauth_with_blank_name", policy: map[string]any{"mode": "oauth", "name": "   "}},
		{name: "oauth_with_nil_name", policy: map[string]any{"mode": "oauth", "name": nil}},
		{name: "oauth_with_conflicting_name_aliases", policy: map[string]any{"mode": "oauth", "name": "primary_oauth", "authName": "other_oauth"}},
		{name: "apikey_with_conflicting_location_aliases", policy: map[string]any{"mode": "apiKey", "location": "header", "in": "query"}},
		{name: "apikey_with_conflicting_key_aliases", policy: map[string]any{"mode": "apiKey", "keyName": "X-Api-Key", "paramName": "api_key"}},
	}
	for _, tc := range invalidCases {
		cands, invalidReason := extractManifestAuthPolicy(tc.policy)
		// Every malformed or conflicting mode policy must set a non-empty fail-closed reason.
		if invalidReason == "" || len(cands) != 0 {
			t.Fatalf("case %s: extractManifestAuthPolicy(%v) = (cands=%+v, invalid=%q), want fail-closed error", tc.name, tc.policy, cands, invalidReason)
		}
		execPol := parseManifestOperationExecutionPolicy(&ManifestV2ServiceBinding{
			LocalID: "svc_mode", AuthPolicy: tc.policy,
		}, opPin)
		// Policy parsing must retain AuthPolicyInvalid so runtime enforcement rejects the call before dispatch.
		if execPol == nil || execPol.AuthPolicyInvalid == "" {
			t.Fatalf("case %s: parseManifestOperationExecutionPolicy(%v) = %+v, want non-empty AuthPolicyInvalid", tc.name, tc.policy, execPol)
		}
		// Runtime contract resolution must fail closed when AuthPolicyInvalid is populated.
		if _, resolveErr := sandbox.ResolveManifestAuthPolicyConfigs(contractAuths, nil, execPol); resolveErr == nil {
			t.Fatalf("case %s: ResolveManifestAuthPolicyConfigs(%v) unexpectedly succeeded", tc.name, tc.policy)
		}
	}
}

// TestExecutionAppServicePolicyLifecycleHooks verifies Manifest v2 service and operation policies
// (`DefaultHeaders`, `retry`, and `AuthPolicy`) execute inside `RunConnectHook` and `RegisterWebhookHook`.
func TestExecutionAppServicePolicyLifecycleHooks(t *testing.T) {
	ctx := context.Background()
	// Require the confined QuickJS worker so real JS lifecycle handlers execute end-to-end.
	if !sandbox.IsCapabilityWorkerAvailable(ctx) {
		t.Fatal("confined capability worker is unavailable for lifecycle hook policy test")
	}

	var attempts atomic.Int32
	var seenHeader atomic.Value
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHeader.Store(r.Header.Get("X-Connect-App-Policy"))
		call := attempts.Add(1)
		// Fail the first attempt with 503 so `retry(1)` proves Go-side connect hook retry enforcement.
		if call == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"sites":[{"id":"site-1","name":"Primary Site","baseUrl":%q}]}`, "http://"+r.Host+"/api/site-1")
	}))
	t.Cleanup(provider.Close)

	hookJS := testHookBundle(`{
		input:{parse:(v)=>v},
		output:{parse:(v)=>v},
		async execute(){
			const raw = await __fusedHost.fetch(JSON.stringify({
				service:"acme",
				operation:"listTenants",
				input:{}
			}));
			const parsed = JSON.parse(raw);
			return parsed.sites.map((s) => ({ id: s.id, name: s.name, type: "site", baseUrl: s.baseUrl }));
		}
	}`)
	fixture := newConnectHookFixture(t, provider.URL, hookJS)

	// Re-seal the fixture bundle with service DefaultHeaders, AuthPolicy (oauth2), and per-operation retry(1).
	var manifest UnifiedAppManifestV2
	if err := json.Unmarshal(fixture.store.bundles[fixture.appID].Manifest, &manifest); err != nil {
		t.Fatalf("unmarshal connect hook manifest: %v", err)
	}
	manifest.Services[0].DefaultHeaders = map[string]string{"X-Connect-App-Policy": "connect-v2-hdr"}
	manifest.Services[0].AuthPolicy = map[string]any{
		"authConfigs": []any{map[string]any{"name": "oauth2_0", "type": "oauth2"}},
	}
	manifest.Operations[0].Policy = map[string]any{"retry": map[string]any{"attempts": 1}}
	updatedRaw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("marshal updated connect hook manifest: %v", err)
	}
	fixture.store.bundles[fixture.appID] = sealTestManifestV2Bundle(t, fixture.store.apps[fixture.appID], "sha256:source-1", updatedRaw, hookJS)

	session := &store.ConnectSession{
		ID:                 uuid.New(),
		BucketID:           fixture.runtime.bucketID,
		ServiceID:          fixture.runtime.serviceID,
		ServiceVersionID:   fixture.runtime.verifier.serviceMetadata.ServiceVersionID,
		EndUserRef:         "user-hook-1",
		AuthType:           "oauth",
		AuthName:           fixture.runtime.store.applicationAuthName,
		AppFamilyID:        &fixture.familyID,
		AppID:              &fixture.appID,
		ConnectHookEntryID: fixture.entryID,
	}
	plan, err := fixture.server.RunConnectHook(ctx, ConnectHookRequest{
		Session:     session,
		ServiceMeta: fixture.runtime.verifier.serviceMetadata,
		Verifier:    fixture.runtime.verifier,
		Token:       oauthTokenResponse{AccessToken: "prov-tok-123", TokenType: "Bearer"},
	})
	// Connect hook must recover from the initial 503 via retry(1) and forward X-Connect-App-Policy.
	if err != nil || len(plan.resources) != 1 {
		t.Fatalf("RunConnectHook with service policy failed: err=%v resources=%d", err, len(plan.resources))
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("RunConnectHook provider attempts = %d, want 2 (1 initial + 1 retry)", got)
	}
	if gotHdr, _ := seenHeader.Load().(string); gotHdr != "connect-v2-hdr" {
		t.Fatalf("RunConnectHook X-Connect-App-Policy = %q, want \"connect-v2-hdr\"", gotHdr)
	}
	// Shared ServiceMetadata DefaultHeaders must remain untouched after connect hook execution.
	if fixture.runtime.verifier.serviceMetadata.DefaultHeaders["X-Connect-App-Policy"] != "" {
		t.Fatal("RunConnectHook mutated shared ServiceMetadata.DefaultHeaders")
	}

	// Pinning an incompatible static AuthPolicy (`apiKey`) on the service must reject RunConnectHook fail-closed!
	manifest.Services[0].AuthPolicy = map[string]any{"type": "apiKey", "name": "wrong_static"}
	badAuthRaw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("marshal bad-auth connect hook manifest: %v", err)
	}
	fixture.store.bundles[fixture.appID] = sealTestManifestV2Bundle(t, fixture.store.apps[fixture.appID], "sha256:source-1", badAuthRaw, hookJS)
	attempts.Store(0)
	if _, badErr := fixture.server.RunConnectHook(ctx, ConnectHookRequest{
		Session:     session,
		ServiceMeta: fixture.runtime.verifier.serviceMetadata,
		Verifier:    fixture.runtime.verifier,
		Token:       oauthTokenResponse{AccessToken: "prov-tok-123", TokenType: "Bearer"},
	}); badErr == nil || attempts.Load() != 0 {
		t.Fatalf("expected incompatible connect hook AuthPolicy to fail closed with 0 provider hits, got err=%v hits=%d", badErr, attempts.Load())
	}

	// Verify `RegisterWebhookHook` attaches app-scoped `ManifestOperationExecutionPolicy` onto the dispatch context!
	whAppID := uuid.New()
	whFamID := uuid.New()
	whEntry := "entry_wh_reg"
	whSvcID := fixture.runtime.serviceID
	whVerID := fixture.runtime.verifier.serviceMetadata.ServiceVersionID
	whEpID := uuid.New()
	whBundleJS := `globalThis.FusedExecutionManifest={schemaVersion:2};globalThis.FusedUnifiedApp={entries:{entry_wh_reg:{input:{parse:(v)=>v},output:{parse:(v)=>v},async execute(args){await __fusedHost.fetch(JSON.stringify({service:"acme",operation:"createWebhook",input:{body:{url:args.url,events:args.events}}}));return {remoteId:"wh_remote_42"};}}},exports:{}};`
	whManifest := UnifiedAppManifestV2{
		SchemaVersion: UnifiedAppManifestV2SchemaVersion,
		App:           ManifestV2AppMetadata{Name: "wh-pol-app", Version: "1.0.0", SourceSetDigest: "sha256:s", CompilerRevision: "test"},
		Services: []ManifestV2ServiceBinding{{
			LocalID: "svc_acme", ServiceKey: "acme", ServiceID: whSvcID.String(), ServiceVersionID: whVerID.String(),
			ContractDigest: "sha256:c",
			DefaultHeaders: map[string]string{"X-Webhook-Hook-Hdr": "wh-v2"},
			DynamicHeaders: map[string]string{"X-Webhook-Secret-Hdr": "${bucket.secrets.hook_sig}"},
			BucketRef:      "wh-dedicated-bucket",
			CompiledPolicy: map[string]any{"timeoutMs": 4500},
		}},
		Operations: []ManifestV2OperationPin{{
			ID: "op_wh_create", ServiceLocalID: "svc_acme", Service: "acme", Operation: "createWebhook",
			StableKey: "POST /webhooks", ServiceID: whSvcID.String(), ServiceVersionID: whVerID.String(),
			EndpointID: whEpID.String(), Protocol: "rest", ContractDigest: "sha256:o",
		}},
		Apps: []ManifestV2AppDependency{},
		Entries: []ManifestV2EntryDefinition{{
			ID: whEntry, Kind: "lifecycle", InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"},
			Idempotency: "off", DirectOperationIds: []string{"op_wh_create"}, TransitiveOperationIds: []string{},
			CalledAppExports: []string{}, ApprovedEntryCalls: []string{},
			SourceSpan: ManifestV2SourceSpan{File: "wh.ts", Line: 1, Column: 1},
		}},
		Exports:  map[string]string{},
		Triggers: []ManifestV2TriggerBinding{},
		Lifecycle: []ManifestV2LifecycleBinding{{
			Phase: "webhook_register", ServiceLocalID: "svc_acme", HandlerEntryID: whEntry, OperationIDs: []string{"op_wh_create"},
		}},
		Delivery: ManifestV2DeliveryConfig{Rest: true, PublicContractDigest: "sha256:p"},
	}
	whRaw, err := json.Marshal(whManifest)
	if err != nil {
		t.Fatalf("marshal webhook hook manifest: %v", err)
	}
	whApp := &store.App{
		AppID: whAppID, AppFamilyID: whFamID, AccountID: fixture.store.accountID,
		Version: "1.0.0", Status: store.AppStatusActive, SourceHash: "sha256:wh-src",
		BundleDigest: store.UnifiedAppBundleDigest([]byte(whBundleJS)),
	}
	fixture.store.apps[whAppID] = whApp
	fixture.store.bundles[whAppID] = sealTestManifestV2Bundle(t, whApp, "sha256:wh-src", whRaw, whBundleJS)

	var capturedWhPolicy *sandbox.ManifestOperationExecutionPolicy
	whRes, whErr := fixture.server.RegisterWebhookHook(ctx, sandbox.WebhookLifecycleHookRegisterRequest{
		Webhook: store.WorkspaceWebhook{ID: uuid.New(), AccountID: fixture.store.accountID, ServiceID: whSvcID, ServiceVersionID: whVerID},
		Subscription: store.WebhookSubscription{
			ID: uuid.New(), ServiceID: whSvcID, ServiceVersionID: whVerID,
			RegisteringAppFamilyID: &whFamID, RegisteringAppID: &whAppID, RegisterHookEntryID: &whEntry,
			Scope: webhooklifecycle.ScopeWorkspace,
		},
		CallbackURL: "https://engine.example.com/webhooks/in/123",
		Events:      []string{"ticket.created"},
		Scope:       "workspace",
		DispatchOperation: func(callCtx context.Context, _ store.WorkspaceWebhook, _ store.WebhookSubscription, _ string, _ map[string]any) (int, json.RawMessage, error) {
			capturedWhPolicy = sandbox.ManifestOperationExecutionPolicyFromContext(callCtx)
			return http.StatusCreated, json.RawMessage(`{"id":"wh_remote_42"}`), nil
		},
	})
	// Confirm RegisterWebhookHook succeeded and attached the app-scoped service/operation execution policy onto callCtx.
	if whErr != nil || whRes.RemoteID != "wh_remote_42" {
		t.Fatalf("RegisterWebhookHook failed: err=%v res=%+v", whErr, whRes)
	}
	if capturedWhPolicy == nil ||
		capturedWhPolicy.AppID != whAppID ||
		capturedWhPolicy.BucketRef != "wh-dedicated-bucket" ||
		capturedWhPolicy.DefaultHeaders["X-Webhook-Hook-Hdr"] != "wh-v2" ||
		capturedWhPolicy.DynamicHeaders["X-Webhook-Secret-Hdr"] != "${bucket.secrets.hook_sig}" ||
		capturedWhPolicy.TimeoutMs == nil || *capturedWhPolicy.TimeoutMs != 4500 {
		t.Fatalf("RegisterWebhookHook attached unexpected ManifestOperationExecutionPolicy: %+v", capturedWhPolicy)
	}
}
