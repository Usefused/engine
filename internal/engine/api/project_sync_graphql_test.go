package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestProjectSyncGraphQLPolicyBijection verifies both new sync root queries are classified
// in engineGraphQLPolicy so server startup authorization validation passes.
func TestProjectSyncGraphQLPolicyBijection(t *testing.T) {
	s := &workspaceTestStore{accountID: uuid.New(), workspaceID: uuid.New()}
	schema, err := newMCPGraphQLSchema(&mockConfigStore{}, s, &mockVerifier{}, &mockRegistryClient{}, []byte("12345678901234567890123456789012"), nil, nil)
	require.NoError(t, err)
	require.NoError(t, validateGraphQLAuthorizationPolicy(&schema, engineGraphQLPolicy))
	require.Contains(t, engineGraphQLPolicy.queryRoots, "projectServiceContracts")
	require.Contains(t, engineGraphQLPolicy.queryRoots, "projectAppContracts")
}

// TestProjectSyncGraphQLAuthorizationDenied proves unauthenticated callers are rejected and
// authenticated callers lacking service.read or app.read receive empty filtered lists without leakage.
func TestProjectSyncGraphQLAuthorizationDenied(t *testing.T) {
	accountID, workspaceID := uuid.New(), uuid.New()
	s := &workspaceTestStore{accountID: accountID, workspaceID: workspaceID}
	handler := newProjectSyncGraphQLHandler(t, s)

	// Unauthenticated request lacking an actor must fail closed with HTTP 401.
	unauthBody, err := json.Marshal(map[string]any{
		"query":     `query($refs: [ProjectServiceContractInput!]!) { projectServiceContracts(refs: $refs) { service_id slug } }`,
		"variables": map[string]any{"refs": []map[string]any{{"ref": "stripe"}}},
	})
	require.NoError(t, err)
	unauthReq := httptest.NewRequest(http.MethodPost, "/graphql", bytes.NewReader(unauthBody))
	unauthReq.Header.Set("Content-Type", "application/json")
	unauthRec := httptest.NewRecorder()
	handler.ServeHTTP(unauthRec, unauthReq)
	require.Equal(t, http.StatusUnauthorized, unauthRec.Code, unauthRec.Body.String())

	// Actor with zero permissions must be denied HTTP 403 by engineGraphQLPolicy before resolvers execute.
	authz, err := accesscontrol.NewAuthorizationSnapshot(1)
	require.NoError(t, err)
	unprivileged := accesscontrol.Actor{
		AccountID: accountID, WorkspaceID: workspaceID, SubjectID: uuid.New(),
		CredentialID: uuid.New(), Kind: accesscontrol.SubjectUser, Authorization: authz,
	}
	for _, tc := range []struct {
		name  string
		query string
		vars  map[string]any
	}{
		{
			name:  "service_contracts_denied_without_service_read",
			query: `query($refs: [ProjectServiceContractInput!]!) { projectServiceContracts(refs: $refs) { service_id slug } }`,
			vars:  map[string]any{"refs": []map[string]any{{"ref": "stripe"}}},
		},
		{
			name:  "app_contracts_denied_without_app_read",
			query: `query($refs: [ProjectAppContractInput!]!) { projectAppContracts(refs: $refs) { app_family_id name } }`,
			vars:  map[string]any{"refs": []map[string]any{{"name": "billing"}}},
		},
	} {
		// Each denied query gets its own HTTP request and fresh actor context.
		t.Run(tc.name, func(t *testing.T) {
			rec := postGraphQLWithActor(t, handler, unprivileged, tc.query, tc.vars)
			require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "permission_denied")
		})
	}
}

// TestProjectSyncGraphQLPostgresServiceContracts verifies projectServiceContracts returns exact
// shapes expected by fused-cli sync, resolves published defaults, respects SemVer constraints,
// and omits unactivated/disabled or unauthorized services.
func TestProjectSyncGraphQLPostgresServiceContracts(t *testing.T) {
	f, actor := seedProjectSyncTestActor(t)

	// Seed an activated visible service with a contract snapshot containing one operation and one webhook event.
	activeSvcID, activeVerID, endpointID, webhookID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	activeSlug := "sync-billing-" + activeSvcID.String()[:8]
	publishedRef := "@acme/" + activeSlug
	disabledSvcID, disabledVerID := uuid.New(), uuid.New()
	disabledSlug := "sync-disabled-" + disabledSvcID.String()[:8]
	hiddenSvcID, hiddenVerID := uuid.New(), uuid.New()
	hiddenSlug := "sync-hidden-" + hiddenSvcID.String()[:8]

	_, err := f.pool.Exec(f.ctx, `INSERT INTO fused_workspace_services (service_id, service_slug, service_name) VALUES ($1, $2, 'Sync Billing')`, activeSvcID, activeSlug)
	require.NoError(t, err)
	_, err = f.pool.Exec(f.ctx, `INSERT INTO fused_workspace_service_versions (service_id, service_version_id, version) VALUES ($1, $2, '1.2.0')`, activeSvcID, activeVerID)
	require.NoError(t, err)
	// Seed a second service that has no contract snapshot row and is removed right before querying to simulate disabled state.
	_, err = f.pool.Exec(f.ctx, `INSERT INTO fused_workspace_services (service_id, service_slug, service_name) VALUES ($1, $2, 'Sync Disabled')`, disabledSvcID, disabledSlug)
	require.NoError(t, err)
	_, err = f.pool.Exec(f.ctx, `INSERT INTO fused_workspace_service_versions (service_id, service_version_id, version) VALUES ($1, $2, '1.0.0')`, disabledSvcID, disabledVerID)
	require.NoError(t, err)
	_, err = f.pool.Exec(f.ctx, `DELETE FROM fused_workspace_services WHERE service_id = $1`, disabledSvcID)
	require.NoError(t, err)
	// Seed an activated service outside a scoped caller's grant.
	_, err = f.pool.Exec(f.ctx, `INSERT INTO fused_workspace_services (service_id, service_slug, service_name) VALUES ($1, $2, 'Sync Hidden')`, hiddenSvcID, hiddenSlug)
	require.NoError(t, err)
	_, err = f.pool.Exec(f.ctx, `INSERT INTO fused_workspace_service_versions (service_id, service_version_id, version) VALUES ($1, $2, '1.0.0')`, hiddenSvcID, hiddenVerID)
	require.NoError(t, err)

	teamID := uuid.New()
	_, err = f.pool.Exec(f.ctx, `INSERT INTO fused_teams (id, name, slug) VALUES ($1, 'Platform Sync', $2)`, teamID, "sync-plat-"+teamID.String()[:8])
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM fused_published_services WHERE service_ref = $1`, publishedRef)
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM fused_teams WHERE id = $1`, teamID)
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM fused_workspace_services WHERE service_id = ANY($1::uuid[])`, []uuid.UUID{activeSvcID, disabledSvcID, hiddenSvcID})
	})

	reqRaw := json.RawMessage(`{"type":"object","required":["amount"],"properties":{"amount":{"type":"number"},"currency":{"type":"string"}}}`)
	respRaw := json.RawMessage(`{"type":"object","required":["id"],"properties":{"id":{"type":"string"}}}`)
	reqHash, err := canonicaljson.HexSchemaSHA256(reqRaw)
	require.NoError(t, err)
	respHash, err := canonicaljson.HexSchemaSHA256(respRaw)
	require.NoError(t, err)
	snapshot := store.ServiceContractSnapshot{
		ExecutionContractEnvelope: fusedobject.EngineExecutionContractSupport(),
		ServiceID:                 activeSvcID,
		ServiceVersionID:          activeVerID,
		Version:                   "1.2.0",
		ServiceMetadata: fusedobject.ServiceMetadata{
			ID: activeSvcID, ServiceVersionID: activeVerID, Name: "Sync Billing", BaseURL: "https://api.example.com",
		},
		Endpoints: []fusedobject.Endpoint{{
			ID: endpointID, StableKey: "rest:POST:/charges", Name: "createCharge", Description: "Create a charge",
			Method: "POST", Path: "/charges", NormalizedPath: "/charges",
			RequestContent: &fusedobject.RequestContent{
				Required: true,
				Representations: []fusedobject.RequestRepresentation{{
					MediaType: "application/json", Serialization: fusedobject.RequestSerializationJSON,
					Schema: &fusedobject.SchemaContract{Dialect: "draft2020-12", Raw: reqRaw, ContentHash: reqHash},
				}},
			},
			Responses: fusedobject.Responses{
				"200": {Representations: []fusedobject.ResponseRepresentation{{
					MediaType: "application/json",
					Schema:    &fusedobject.SchemaContract{Dialect: "draft2020-12", Raw: respRaw, ContentHash: respHash},
				}}},
			},
			SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
		}},
		Webhooks: []fusedobject.Webhook{{
			ID: webhookID, Name: "charge.succeeded", Method: "POST", Description: "Charge completed",
			RequestBody: &fusedobject.Schema{
				Type: "object", Required: []string{"charge_id"},
				Properties: map[string]fusedobject.Schema{"charge_id": {Type: "string"}},
			},
		}},
	}
	_, err = f.snapshotStore.UpsertServiceContractSnapshot(f.ctx, snapshot)
	require.NoError(t, err)

	extRepo := f.repository.(store.ServiceExtensionStore)
	_, err = extRepo.PublishService(f.ctx, store.PublishedService{
		ServiceRef:             publishedRef,
		Version:                "1.2.0",
		OwnerTeamID:            &teamID,
		ParentServiceID:        activeSvcID,
		ParentServiceVersionID: activeVerID,
		SourceHash:             "sha256:" + strings.Repeat("d", 64),
	})
	require.NoError(t, err)

	handler := newProjectSyncGraphQLHandler(t, f.repository)

	// Scope caller to ONLY activeSvcID so hiddenSvcID must not leak even though it is activated.
	scopedAuthz, err := accesscontrol.NewAuthorizationSnapshot(1, accesscontrol.Grant{
		Permission: accesscontrol.PermissionServiceRead,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceService, ID: activeSvcID},
	})
	require.NoError(t, err)
	scopedActor := actor
	scopedActor.Authorization = scopedAuthz

	const query = `query ProjectServiceContracts($refs: [ProjectServiceContractInput!]!) {
		projectServiceContracts(refs: $refs) {
			service_id slug name version service_version_id published_default
			operations { operation_id stable_operation_key description input_type output_type }
			events { name description payload_type }
		}
	}`
	rec := postGraphQLWithActor(t, handler, scopedActor, query, map[string]any{
		"refs": []map[string]any{
			{"ref": publishedRef, "version": "^1.0.0"},
			{"ref": activeSlug, "version": "1.2.0"},
			{"ref": activeSlug, "version": "^2.0.0"},
			{"ref": disabledSlug},
			{"ref": hiddenSlug},
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var payload struct {
		Data struct {
			Contracts []map[string]any `json:"projectServiceContracts"`
		} `json:"data"`
		Errors []map[string]any `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))
	require.Empty(t, payload.Errors)
	require.Len(t, payload.Data.Contracts, 2)

	// First match must be the published default with exact operations and webhook event payload types.
	pub := payload.Data.Contracts[0]
	require.Equal(t, activeSvcID.String(), pub["service_id"])
	require.Equal(t, publishedRef, pub["slug"])
	require.Equal(t, "Sync Billing", pub["name"])
	require.Equal(t, "1.2.0", pub["version"])
	require.Equal(t, activeVerID.String(), pub["service_version_id"])
	require.Equal(t, true, pub["published_default"])

	ops := pub["operations"].([]any)
	require.Len(t, ops, 1)
	op := ops[0].(map[string]any)
	require.Equal(t, "createCharge", op["operation_id"])
	require.Equal(t, "rest:POST:/charges", op["stable_operation_key"])
	require.Equal(t, "Create a charge", op["description"])
	require.Contains(t, op["input_type"].(string), "amount: number")
	require.Contains(t, op["input_type"].(string), "currency?: string")
	require.Equal(t, "{ id: string }", op["output_type"])

	events := pub["events"].([]any)
	require.Len(t, events, 1)
	ev := events[0].(map[string]any)
	require.Equal(t, "charge.succeeded", ev["name"])
	require.Equal(t, "Charge completed", ev["description"])
	require.Equal(t, "{ charge_id: string }", ev["payload_type"])

	// Second match is the direct workspace service activation (published_default: false).
	direct := payload.Data.Contracts[1]
	require.Equal(t, activeSlug, direct["slug"])
	require.Equal(t, false, direct["published_default"])
}

// TestProjectSyncGraphQLPostgresAppContracts verifies projectAppContracts returns ONLY public
// exports of visible promoted Manifest v2 Unified Apps, enforces version/team filters, and never
// exposes private entries or unpromoted/unauthorized families.
func TestProjectSyncGraphQLPostgresAppContracts(t *testing.T) {
	f, actor := seedProjectSyncTestActor(t)

	teamA, teamB := uuid.New(), uuid.New()
	slugA, slugB := "sync-team-a-"+teamA.String()[:8], "sync-team-b-"+teamB.String()[:8]
	_, err := f.pool.Exec(f.ctx, `INSERT INTO fused_teams (id, name, slug) VALUES ($1, 'Team A', $2), ($3, 'Team B', $4)`, teamA, slugA, teamB, slugB)
	require.NoError(t, err)

	promotedFam, promotedApp := uuid.New(), uuid.New()
	unpromotedFam, unpromotedApp := uuid.New(), uuid.New()
	hiddenFam, hiddenApp := uuid.New(), uuid.New()
	promotedName := "sync-pub-" + promotedFam.String()[:8]
	unpromotedName := "sync-unpub-" + unpromotedFam.String()[:8]
	hiddenName := "sync-priv-app-" + hiddenFam.String()[:8]

	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM fused_unified_app_bundles WHERE app_id = ANY($1::uuid[])`, []uuid.UUID{promotedApp, unpromotedApp, hiddenApp})
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM fused_app_families WHERE app_family_id = ANY($1::uuid[])`, []uuid.UUID{promotedFam, unpromotedFam, hiddenFam})
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM fused_teams WHERE id = ANY($1::uuid[])`, []uuid.UUID{teamA, teamB})
	})

	// Build a Manifest v2 document with one public export and one private internal entry.
	manifestRaw := buildMixedPublicPrivateManifestV2(t, promotedName, "2.1.0")
	seedPromotedAppBundle := func(famID, appID, ownerTeam uuid.UUID, name, version string, promote bool, manifest []byte) {
		_, err := f.pool.Exec(f.ctx, `INSERT INTO fused_app_families (app_family_id, account_id, kind, canonical_name, display_name, target_language, owner_team_id) VALUES ($1,$2,'unified_app',$3,$3,'typescript',$4)`, famID, actor.AccountID, name, ownerTeam)
		require.NoError(t, err)
		bundleJS := makeTestBundleV2(manifest, name, version, "orders.create", "entry_public", "return {};")
		srcHash := "sha256:" + strings.Repeat("e", 64)
		sealed := sealTestManifestV2Bundle(t, nil, srcHash, manifest, bundleJS)
		digest := store.UnifiedAppBundleDigest([]byte(bundleJS))
		_, err = f.pool.Exec(f.ctx, `INSERT INTO fused_apps (app_id, app_family_id, account_id, version, config_key, source_hash, status, scope_schema_version, selections, bundle_digest) VALUES ($1,$2,$3,$4,$5,$6,'active',$7,'[]',$8)`, appID, famID, actor.AccountID, version, "unified_app:"+name+":"+version, srcHash, models.AppScopeSchemaVersion, digest)
		require.NoError(t, err)
		_, err = f.pool.Exec(f.ctx, `INSERT INTO fused_unified_app_bundles (app_id, source_hash, bundle_js, manifest, approval_record, approval_digest) VALUES ($1,$2,$3,$4,$5::jsonb,$6)`, appID, srcHash, bundleJS, manifest, sealed.ApprovalRecord, sealed.ApprovalDigest)
		require.NoError(t, err)
		// Only promoted families point unified_active_app_id at an immutable app version.
		if promote {
			_, err = f.pool.Exec(f.ctx, `UPDATE fused_app_families SET unified_active_app_id = $2 WHERE app_family_id = $1`, famID, appID)
			require.NoError(t, err)
		}
	}
	seedPromotedAppBundle(promotedFam, promotedApp, teamA, promotedName, "2.1.0", true, manifestRaw)
	seedPromotedAppBundle(unpromotedFam, unpromotedApp, teamA, unpromotedName, "1.0.0", false, buildMixedPublicPrivateManifestV2(t, unpromotedName, "1.0.0"))
	seedPromotedAppBundle(hiddenFam, hiddenApp, teamB, hiddenName, "1.0.0", true, buildMixedPublicPrivateManifestV2(t, hiddenName, "1.0.0"))

	handler := newProjectSyncGraphQLHandler(t, f.repository)

	// Grant app.unified_app.read strictly to promotedFam and unpromotedFam (not hiddenFam).
	appReadPerm := accesscontrol.AppPermission(store.AppKindUnifiedApp.String(), accesscontrol.PermissionAppRead)
	scopedAuthz, err := accesscontrol.NewAuthorizationSnapshot(1,
		accesscontrol.Grant{Permission: appReadPerm, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: promotedFam}},
		accesscontrol.Grant{Permission: appReadPerm, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: unpromotedFam}},
	)
	require.NoError(t, err)
	scopedActor := actor
	scopedActor.Authorization = scopedAuthz

	const query = `query ProjectAppContracts($refs: [ProjectAppContractInput!]!) {
		projectAppContracts(refs: $refs) {
			app_family_id app_id name version team
			exports { export_path description input_type output_type }
		}
	}`
	rec := postGraphQLWithActor(t, handler, scopedActor, query, map[string]any{
		"refs": []map[string]any{
			{"name": promotedName, "version": "^2.0.0", "team": slugA},
			{"name": promotedName, "version": "^2.0.0", "team": slugB},
			{"name": promotedName, "version": "^1.0.0"},
			{"name": unpromotedName},
			{"name": hiddenName},
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var payload struct {
		Data struct {
			Contracts []map[string]any `json:"projectAppContracts"`
		} `json:"data"`
		Errors []map[string]any `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))
	require.Empty(t, payload.Errors)
	require.Len(t, payload.Data.Contracts, 1)

	got := payload.Data.Contracts[0]
	require.Equal(t, promotedFam.String(), got["app_family_id"])
	require.Equal(t, promotedApp.String(), got["app_id"])
	require.Equal(t, promotedName, got["name"])
	require.Equal(t, "2.1.0", got["version"])
	require.Equal(t, slugA, got["team"])

	exports := got["exports"].([]any)
	require.Len(t, exports, 1)
	exp := exports[0].(map[string]any)
	require.Equal(t, "orders.create", exp["export_path"])
	require.Equal(t, "Create an order", exp["description"])
	require.Equal(t, "{ total: number }", exp["input_type"])
	require.Equal(t, "{ id: string }", exp["output_type"])
	require.NotContains(t, rec.Body.String(), "entry_private_secret")
	require.NotContains(t, rec.Body.String(), "internal_helper")
}

// buildMixedPublicPrivateManifestV2 constructs a strictly valid Manifest v2 document containing one
// public export and one private unexported entry to assert public-export-only projection.
func buildMixedPublicPrivateManifestV2(t *testing.T, name, version string) []byte {
	t.Helper()
	manifest := UnifiedAppManifestV2{
		SchemaVersion: UnifiedAppManifestV2SchemaVersion,
		App: ManifestV2AppMetadata{
			Name: name, Version: version,
			SourceSetDigest: "sha256:" + strings.Repeat("a", 64), CompilerRevision: "fused-compiler-v2.0.0",
		},
		Services:   []ManifestV2ServiceBinding{},
		Operations: []ManifestV2OperationPin{},
		Apps:       []ManifestV2AppDependency{},
		Entries: []ManifestV2EntryDefinition{
			{
				ID: "entry_public", Kind: "function", HandlerID: "entry_public", Description: "Create an order",
				InputSchema:            map[string]any{"type": "object", "required": []any{"total"}, "properties": map[string]any{"total": map[string]any{"type": "number"}}},
				OutputSchema:           map[string]any{"type": "object", "required": []any{"id"}, "properties": map[string]any{"id": map[string]any{"type": "string"}}},
				Idempotency:            "on",
				DirectOperationIds:     []string{},
				TransitiveOperationIds: []string{},
				CalledAppExports:       []string{},
				ApprovedEntryCalls:     []string{},
				SourceSpan:             ManifestV2SourceSpan{File: "app.ts", Line: 1, Column: 1},
			},
			{
				ID: "entry_private_secret", Kind: "function", HandlerID: "entry_private_secret", Description: "internal_helper",
				InputSchema:            map[string]any{"type": "object"},
				OutputSchema:           map[string]any{"type": "object"},
				Idempotency:            "on",
				DirectOperationIds:     []string{},
				TransitiveOperationIds: []string{},
				CalledAppExports:       []string{},
				ApprovedEntryCalls:     []string{},
				SourceSpan:             ManifestV2SourceSpan{File: "app.ts", Line: 10, Column: 1},
			},
		},
		Exports:   map[string]string{"orders.create": "entry_public"},
		Triggers:  []ManifestV2TriggerBinding{},
		Lifecycle: []ManifestV2LifecycleBinding{},
		Delivery:  ManifestV2DeliveryConfig{Rest: true, PublicContractDigest: "sha256:" + strings.Repeat("d", 64)},
	}
	raw, err := json.Marshal(manifest)
	require.NoError(t, err)
	_, err = ParseUnifiedAppManifestV2(raw)
	require.NoError(t, err)
	return raw
}

// seedProjectSyncTestActor opens a Postgres fixture and seeds an actor against the singleton
// workspace account when earlier tests in this package already bootstrapped the database.
func seedProjectSyncTestActor(t *testing.T) (mcpOperationPostgresFixture, accesscontrol.Actor) {
	t.Helper()
	f := openMCPAppOperationPostgresFixture(t)
	ownerAccount := f.accountID
	var existing uuid.UUID
	// Reuse singleton workspace account when earlier tests already bootstrapped the DB.
	if err := f.pool.QueryRow(f.ctx, `SELECT account_id FROM fused_workspaces WHERE singleton_key=1`).Scan(&existing); err == nil {
		ownerAccount = existing
	}
	return f, seedBridgePostgresActor(t, f.ctx, f.repository, ownerAccount)
}

// newProjectSyncGraphQLHandler mounts the real GraphQL authorization handler without injecting a test owner.
func newProjectSyncGraphQLHandler(t *testing.T, s store.Store) http.Handler {
	t.Helper()
	schema, err := newMCPGraphQLSchema(&mockConfigStore{}, s, &mockVerifier{}, &mockRegistryClient{}, []byte("12345678901234567890123456789012"), nil, nil)
	require.NoError(t, err)
	return mcpGraphQLHandler(schema, graphQLAuthorizationResources{store: s, configStore: &mockConfigStore{}})
}

// postGraphQLWithActor executes one JSON GraphQL request carrying an explicit authorization actor.
func postGraphQLWithActor(t *testing.T, handler http.Handler, actor accesscontrol.Actor, query string, variables map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/graphql", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(accesscontrol.ContextWithActor(req.Context(), actor))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}
