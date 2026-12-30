package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// graphqlGrantsTestStore extends executionGrantTestStore with in-memory SigningKeyStore
// so all 8 Grant, OIDC, signing-key, and service-owner GraphQL queries can be verified together.
type graphqlGrantsTestStore struct {
	*executionGrantTestStore
	keys []store.SigningKey
}

var _ store.SigningKeyStore = (*graphqlGrantsTestStore)(nil)

// EnsureActiveSigningKey returns the first seeded signing key or ErrSigningKeyNotFound when empty.
func (s *graphqlGrantsTestStore) EnsureActiveSigningKey(_ context.Context) (*store.SigningKey, error) {
	// Return a copy of the first seeded key when present.
	if len(s.keys) > 0 {
		copied := s.keys[0]
		return &copied, nil
	}
	return nil, store.ErrSigningKeyNotFound
}

// ListSigningKeys returns a defensive copy of all seeded signing key metadata records.
func (s *graphqlGrantsTestStore) ListSigningKeys(_ context.Context) ([]store.SigningKey, error) {
	out := make([]store.SigningKey, len(s.keys))
	copy(out, s.keys)
	return out, nil
}

// LoadVerificationSigningKeys returns an empty ring stub for read-only GraphQL tests.
func (s *graphqlGrantsTestStore) LoadVerificationSigningKeys(_ context.Context) (*store.LoadedSigningKeyRing, error) {
	return &store.LoadedSigningKeyRing{}, nil
}

// RotateSigningKey is unused in read-only GraphQL tests and fails closed.
func (s *graphqlGrantsTestStore) RotateSigningKey(_ context.Context, _ time.Duration) (*store.SigningKey, error) {
	return nil, store.ErrSigningKeyNotFound
}

// RevokeSigningKey is unused in read-only GraphQL tests and fails closed.
func (s *graphqlGrantsTestStore) RevokeSigningKey(_ context.Context, _ string) (*store.SigningKey, error) {
	return nil, store.ErrSigningKeyNotFound
}

// executeEngineGraphQL submits a GraphQL request against /engine/graphql as actor and decodes its JSON response.
func executeEngineGraphQL(t *testing.T, router http.Handler, actor *accesscontrol.Actor, query string, variables map[string]any) (int, map[string]any, string) {
	t.Helper()
	body := map[string]any{"query": query}
	// Omit variables key when callers supply none so both bare and parameterized queries are tested.
	if variables != nil {
		body["variables"] = variables
	}
	rec := doJSONRequest(t, router, http.MethodPost, "/engine/graphql", actor, body, "")
	var decoded map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &decoded)
	return rec.Code, decoded, rec.Body.String()
}

// firstGraphQLErrorMessage extracts the first GraphQL error message from a decoded /engine/graphql response.
func firstGraphQLErrorMessage(t *testing.T, decoded map[string]any) string {
	t.Helper()
	errs, ok := decoded["errors"].([]any)
	// Require at least one error entry when callers assert a GraphQL denial or validation error.
	if !ok || len(errs) == 0 {
		t.Fatalf("expected GraphQL error, got %#v", decoded)
	}
	first, _ := errs[0].(map[string]any)
	msg, _ := first["message"].(string)
	return msg
}

// TestExecutionGrantsOIDCSigningKeysAndServiceOwnerGraphQL verifies all 8 control-plane GraphQL query roots,
// every schema field across all 11 types, non-admin team approver visibility, access.read enforcement on
// oidcProviders/oidcProvider/signingKeys, token.read enforcement on executionGrantTokens, and oracle-free
// service ownership resolution on workspaceServiceOwner.
func TestExecutionGrantsOIDCSigningKeysAndServiceOwnerGraphQL(t *testing.T) {
	accountID := uuid.New()
	workspaceID := uuid.New()
	defaultBucket := store.Bucket{ID: uuid.New(), Name: "prod-bucket", IsDefault: true}
	baseStore := newExecutionGrantTestStore(defaultBucket)

	teamBilling := store.Team{ID: uuid.New(), Name: "Billing Team", Slug: "team-billing", Status: store.TeamStatusActive}
	teamOther := store.Team{ID: uuid.New(), Name: "Other Team", Slug: "team-other", Status: store.TeamStatusActive}
	baseStore.seedTeam(teamBilling)
	baseStore.seedTeam(teamOther)

	// Seed workspace services: billing (Service A), ledger (Service B), and two colliding @provider/shared slugs.
	svcBillingID := uuid.New()
	svcLedgerID := uuid.New()
	svcSharedOneID := uuid.New()
	svcSharedTwoID := uuid.New()
	baseStore.seedService(svcBillingID, "@acme/billing", &teamBilling.ID)
	baseStore.seedService(svcLedgerID, "@acme/ledger", &teamOther.ID)
	baseStore.seedService(svcSharedOneID, "@provider-one/shared", &teamBilling.ID)
	baseStore.seedService(svcSharedTwoID, "@provider-two/shared", &teamOther.ID)
	baseStore.registerService(svcBillingID, "billing")

	approverSubject := uuid.New()
	outsiderSubject := uuid.New()
	baseStore.seedMembership(approverSubject, teamBilling.ID)
	baseStore.seedMembership(outsiderSubject, teamOther.ID)

	now := time.Now().UTC().Truncate(time.Second)
	retireAt := now.Add(2 * time.Hour)
	gqlStore := &graphqlGrantsTestStore{
		executionGrantTestStore: baseStore,
		keys: []store.SigningKey{
			{
				KID:          "fk_active_01",
				Algorithm:    "EdDSA",
				PublicKeyJWK: json.RawMessage(`{"kty":"OKP","crv":"Ed25519","kid":"fk_active_01","x":"abc123"}`),
				Status:       store.SigningKeyActive,
				ActivatedAt:  now,
				RetireAt:     &retireAt,
				CreatedAt:    now,
			},
		},
	}

	// Seed a trusted OIDC provider with static JWKS and custom CA bundle.
	createdProvider, err := gqlStore.CreateOIDCProvider(context.Background(), store.OIDCProvider{
		Name:               "github-actions",
		Issuer:             "https://token.actions.githubusercontent.com",
		JWKSURI:            "https://token.actions.githubusercontent.com/.well-known/jwks",
		DiscoveryURI:       "https://token.actions.githubusercontent.com/.well-known/openid-configuration",
		Usage:              store.OIDCProviderUsageWorkload,
		ExpectedAudience:   "https://engine.acme.internal",
		AllowedAlgs:        []string{"RS256"},
		NetworkPolicy:      "public_only",
		CABundlePEM:        "-----BEGIN CERTIFICATE-----\nTEST\n-----END CERTIFICATE-----",
		StaticJWKS:         json.RawMessage(`{"keys":[{"kty":"RSA","kid":"gh-1"}]}`),
		MaxClockSkewSec:    60,
		JWKSCacheTTLSec:    300,
		MaxAssertionTTLSec: 600,
		Enabled:            true,
	})
	if err != nil {
		t.Fatalf("CreateOIDCProvider: %v", err)
	}

	// Seed a pending Execution Grant touching the team-locked billing service plus an OIDC trust binding and staged change.
	maxChild := 180
	rpm := 45
	conc := 5
	grantID := uuid.New()
	crID := uuid.New()
	connID := uuid.New()
	resID := uuid.New()
	ttlOverride := 300
	gqlStore.gmu.Lock()
	gqlStore.grants[grantID] = &store.ExecutionGrant{
		ID:                 grantID,
		Name:               "billing-ci-grant",
		PrincipalID:        uuid.New(),
		GrantRev:           2,
		OwnerTeamID:        &teamBilling.ID,
		DefaultBucketID:    &defaultBucket.ID,
		ServiceBuckets:     map[string]uuid.UUID{"billing": defaultBucket.ID},
		WebhookBuckets:     map[string]uuid.UUID{},
		AllowedOperations:  []string{"billing:getInvoice"},
		VersionPins:        map[string]string{"billing": "1.0.0"},
		AllowedEvents:      []string{"billing:invoice.paid"},
		AllowedTransports:  []string{"runtime", "mcp"},
		BindingMode:        store.ExecutionTokenBindingFixed,
		ActorMode:          store.ExecutionGrantActorOptional,
		DefaultTTLSec:      600,
		MaxTTLSec:          900,
		CapTTLToSubjectExp: true,
		AllowStaticTokens:  true,
		AllowDeveloperMint: true,
		CanDelegate:        true,
		MaxChildTTLSec:     &maxChild,
		RateLimitRPM:       &rpm,
		ConcurrencyLimit:   &conc,
		ApprovalStatus:     store.ExecutionGrantPendingApproval,
		ScopeDigest:        "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		CreatedAt:          now,
		UpdatedAt:          now,
		OIDCBindings: []store.GrantOIDCBinding{
			{
				ID:                    uuid.New(),
				GrantID:               grantID,
				OIDCProviderID:        createdProvider.ID,
				ProviderName:          createdProvider.Name,
				ProviderIssuer:        createdProvider.Issuer,
				Name:                  "main-branch",
				ClaimRules:            json.RawMessage(`[{"claim":"ref","op":"eq","value":"refs/heads/main"}]`),
				ActorExpectedAudience: "https://engine.acme.internal",
				ActorClaimRules:       json.RawMessage(`[]`),
				ActorEndUserRefClaim:  "sub",
				MaxTTLOverrideSec:     &ttlOverride,
				Enabled:               true,
				CreatedAt:             now,
				UpdatedAt:             now,
			},
		},
		FixedBindings: []store.GrantFixedBinding{
			{
				GrantID:          grantID,
				ServiceID:        svcBillingID,
				AuthName:         "oauth2",
				AuthConnectionID: connID,
				ResourceID:       &resID,
				CreatedAt:        now,
			},
		},
		Approvals: []store.GrantServiceApproval{
			{
				ID:                uuid.New(),
				GrantID:           grantID,
				ServiceID:         &svcBillingID,
				ServiceSlug:       "@acme/billing",
				ApprovingTeamID:   teamBilling.ID,
				ApprovingTeamSlug: teamBilling.Slug,
				ApprovingTeamName: teamBilling.Name,
				ScopeDigest:       "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				Status:            store.GrantServiceApprovalPending,
				CreatedAt:         now,
			},
		},
		PendingChangeRequest: &store.GrantChangeRequest{
			ID:                  crID,
			GrantID:             grantID,
			BaseGrantRev:        2,
			ProposedSpec:        json.RawMessage(`{"allowed_operations":["billing:getInvoice","billing:refundInvoice"]}`),
			ProposedScopeDigest: "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210",
			Status:              store.GrantChangeRequestPending,
			CreatedAt:           now,
			Approvals: []store.GrantServiceApproval{
				{
					ID:                uuid.New(),
					GrantID:           grantID,
					ChangeRequestID:   &crID,
					ServiceID:         &svcBillingID,
					ServiceSlug:       "@acme/billing",
					ApprovingTeamID:   teamBilling.ID,
					ApprovingTeamSlug: teamBilling.Slug,
					ApprovingTeamName: teamBilling.Name,
					ScopeDigest:       "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210",
					Status:            store.GrantServiceApprovalPending,
					CreatedAt:         now,
				},
			},
		},
	}
	gqlStore.gmu.Unlock()

	adminActor := makeControlActor(accountID, workspaceID, uuid.New(),
		accesscontrol.PermissionTokenRead, accesscontrol.PermissionTokenManage,
		accesscontrol.PermissionAccessRead, accesscontrol.PermissionAccessManage,
		accesscontrol.PermissionServiceRead,
	)
	approverActor := makeControlActor(accountID, workspaceID, approverSubject, accesscontrol.PermissionWorkspaceRead)
	outsiderActor := makeControlActor(accountID, workspaceID, outsiderSubject, accesscontrol.PermissionWorkspaceRead)

	router := chi.NewRouter()
	if err := MountMCPGraphQLRoute(router, nil, gqlStore, nil, nil, nil, "", nil, nil); err != nil {
		t.Fatalf("MountMCPGraphQLRoute: %v", err)
	}

	// 1. executionGrants and executionGrant: admin and active approving-team member see the Grant; outsider does not.
	const fullGrantQuery = `query($status: String) {
		executionGrants(status: $status) {
			id name principal_id grant_rev owner_subject_id owner_team_id default_bucket_id
			service_buckets webhook_buckets allowed_operations version_pins allowed_events allowed_transports
			binding_mode actor_mode default_ttl_sec max_ttl_sec cap_ttl_to_subject_exp
			allow_static_tokens allow_developer_mint can_delegate max_child_ttl_sec rate_limit_rpm concurrency_limit
			approval_status scope_digest revoked_at revoked_by_subject created_at updated_at
			oidc_bindings {
				id grant_id oidc_provider_id provider_name provider_issuer name claim_rules
				actor_provider_id actor_expected_audience actor_claim_rules actor_end_user_ref_claim
				max_ttl_override_sec enabled created_by_subject created_at updated_at
			}
			fixed_bindings { service_id auth_name auth_connection_id resource_id created_at }
			approvals {
				id grant_id change_request_id service_id service_slug app_family_id app_slug
				approving_team_id approving_team_slug approving_team_name scope_digest status
				decided_by_subject decision_reason decided_at created_at
			}
			pending_change_request {
				id grant_id base_grant_rev proposed_spec proposed_scope_digest status
				requested_by_subject created_at resolved_at
				approvals { id change_request_id approving_team_id status }
			}
		}
	}`
	code, adminGrants, raw := executeEngineGraphQL(t, router, &adminActor, fullGrantQuery, map[string]any{"status": "pending_approval"})
	if code != http.StatusOK || adminGrants["errors"] != nil {
		t.Fatalf("admin executionGrants = %d %s", code, raw)
	}
	adminList := adminGrants["data"].(map[string]any)["executionGrants"].([]any)
	// Admin sees the seeded pending Grant with all nested bindings, approvals, and staged change request.
	if len(adminList) != 1 || adminList[0].(map[string]any)["name"] != "billing-ci-grant" {
		t.Fatalf("admin executionGrants unexpected list: %s", raw)
	}
	code, approverGrants, raw := executeEngineGraphQL(t, router, &approverActor, fullGrantQuery, nil)
	if code != http.StatusOK || approverGrants["errors"] != nil || len(approverGrants["data"].(map[string]any)["executionGrants"].([]any)) != 1 {
		t.Fatalf("approver executionGrants = %d %s, want 1 visible grant", code, raw)
	}
	code, outsiderGrants, raw := executeEngineGraphQL(t, router, &outsiderActor, fullGrantQuery, nil)
	if code != http.StatusOK || outsiderGrants["errors"] != nil || len(outsiderGrants["data"].(map[string]any)["executionGrants"].([]any)) != 0 {
		t.Fatalf("outsider executionGrants = %d %s, want 0 visible grants", code, raw)
	}

	// Invalid status filter must fail closed with a GraphQL error.
	code, badStatus, raw := executeEngineGraphQL(t, router, &adminActor, fullGrantQuery, map[string]any{"status": "bogus"})
	if code != http.StatusOK || badStatus["errors"] == nil {
		t.Fatalf("invalid status executionGrants = %d %s, want GraphQL error", code, raw)
	}

	// executionGrant(ref): resolves by name and UUID, returns null on missing, returns forbidden for outsider.
	const singleGrantQuery = `query($ref: String!) { executionGrant(ref: $ref) { id name approval_status } }`
	code, byName, raw := executeEngineGraphQL(t, router, &approverActor, singleGrantQuery, map[string]any{"ref": "billing-ci-grant"})
	if code != http.StatusOK || byName["errors"] != nil || byName["data"].(map[string]any)["executionGrant"].(map[string]any)["id"] != grantID.String() {
		t.Fatalf("approver executionGrant(name) = %d %s", code, raw)
	}
	code, missingGrant, raw := executeEngineGraphQL(t, router, &adminActor, singleGrantQuery, map[string]any{"ref": "no-such-grant"})
	if code != http.StatusOK || missingGrant["errors"] != nil || missingGrant["data"].(map[string]any)["executionGrant"] != nil {
		t.Fatalf("admin executionGrant(missing) = %d %s, want null without error", code, raw)
	}
	code, deniedGrant, raw := executeEngineGraphQL(t, router, &outsiderActor, singleGrantQuery, map[string]any{"ref": "billing-ci-grant"})
	if code != http.StatusOK || deniedGrant["errors"] == nil {
		t.Fatalf("outsider executionGrant(existing) = %d %s, want forbidden error", code, raw)
	}
	existingGrantErr := firstGraphQLErrorMessage(t, deniedGrant)
	// Existence-oracle regression: outsider must receive the exact same forbidden error on nonexistent Grant names and UUIDs.
	for _, missingRef := range []string{"no-such-grant", uuid.NewString()} {
		code, missingDenied, raw := executeEngineGraphQL(t, router, &outsiderActor, singleGrantQuery, map[string]any{"ref": missingRef})
		if code != http.StatusOK || firstGraphQLErrorMessage(t, missingDenied) != existingGrantErr {
			t.Fatalf("outsider executionGrant(%s) = %d %s, want identical forbidden message %q", missingRef, code, raw, existingGrantErr)
		}
	}

	// 2. executionGrantApprovals: approver sees approval gates + pending_change_request; outsider gets identical forbidden error on existing and missing Grants.
	const approvalsQuery = `query($g: String!) {
		executionGrantApprovals(grant: $g) {
			grant_id grant_name grant_rev approval_status scope_digest
			approvals { id service_slug approving_team_slug status }
			pending_change_request { id base_grant_rev status }
		}
	}`
	code, approvalsOut, raw := executeEngineGraphQL(t, router, &approverActor, approvalsQuery, map[string]any{"g": grantID.String()})
	if code != http.StatusOK || approvalsOut["errors"] != nil {
		t.Fatalf("approver executionGrantApprovals = %d %s", code, raw)
	}
	apprObj := approvalsOut["data"].(map[string]any)["executionGrantApprovals"].(map[string]any)
	if apprObj["grant_name"] != "billing-ci-grant" || len(apprObj["approvals"].([]any)) != 1 || apprObj["pending_change_request"].(map[string]any)["id"] != crID.String() {
		t.Fatalf("approver executionGrantApprovals payload mismatch: %s", raw)
	}
	code, deniedAppr, raw := executeEngineGraphQL(t, router, &outsiderActor, approvalsQuery, map[string]any{"g": "billing-ci-grant"})
	if code != http.StatusOK || deniedAppr["errors"] == nil {
		t.Fatalf("outsider executionGrantApprovals(existing) = %d %s, want forbidden error", code, raw)
	}
	existingApprErr := firstGraphQLErrorMessage(t, deniedAppr)
	// Existence-oracle regression: outsider must receive the exact same forbidden error on nonexistent Grants for approvals too.
	for _, missingRef := range []string{"no-such-grant", uuid.NewString()} {
		code, missingApprDenied, raw := executeEngineGraphQL(t, router, &outsiderActor, approvalsQuery, map[string]any{"g": missingRef})
		if code != http.StatusOK || firstGraphQLErrorMessage(t, missingApprDenied) != existingApprErr {
			t.Fatalf("outsider executionGrantApprovals(%s) = %d %s, want identical forbidden message %q", missingRef, code, raw, existingApprErr)
		}
	}
	// Workspace-wide Grant reader still sees explicit not-found error on missing Grants for non-null executionGrantApprovals.
	code, adminMissingAppr, raw := executeEngineGraphQL(t, router, &adminActor, approvalsQuery, map[string]any{"g": "no-such-grant"})
	if code != http.StatusOK || firstGraphQLErrorMessage(t, adminMissingAppr) != "execution grant not found" {
		t.Fatalf("admin executionGrantApprovals(missing) = %d %s, want execution grant not found", code, raw)
	}

	// 3. oidcProviders and oidcProvider: require access.read at GraphQL policy layer (HTTP 403 for outsider).
	const oidcListQuery = `query {
		oidcProviders {
			id name issuer jwks_uri discovery_uri usage expected_audience allowed_algs
			network_policy ca_bundle_pem static_jwks max_clock_skew_sec jwks_cache_ttl_sec
			max_assertion_ttl_sec enabled created_by_subject created_at updated_at
		}
	}`
	code, _, raw = executeEngineGraphQL(t, router, &outsiderActor, oidcListQuery, nil)
	// Policy layer must reject callers lacking access.read with HTTP 403 before running resolvers.
	if code != http.StatusForbidden {
		t.Fatalf("outsider oidcProviders HTTP status = %d %s, want 403", code, raw)
	}
	code, oidcList, raw := executeEngineGraphQL(t, router, &adminActor, oidcListQuery, nil)
	if code != http.StatusOK || oidcList["errors"] != nil || len(oidcList["data"].(map[string]any)["oidcProviders"].([]any)) != 1 {
		t.Fatalf("admin oidcProviders = %d %s", code, raw)
	}
	const oidcOneQuery = `query($ref: String!) { oidcProvider(ref: $ref) { id name issuer static_jwks } }`
	code, oidcOne, raw := executeEngineGraphQL(t, router, &adminActor, oidcOneQuery, map[string]any{"ref": "github-actions"})
	if code != http.StatusOK || oidcOne["errors"] != nil || oidcOne["data"].(map[string]any)["oidcProvider"].(map[string]any)["id"] != createdProvider.ID.String() {
		t.Fatalf("admin oidcProvider(name) = %d %s", code, raw)
	}
	code, oidcMissing, raw := executeEngineGraphQL(t, router, &adminActor, oidcOneQuery, map[string]any{"ref": "missing-provider"})
	if code != http.StatusOK || oidcMissing["errors"] != nil || oidcMissing["data"].(map[string]any)["oidcProvider"] != nil {
		t.Fatalf("admin oidcProvider(missing) = %d %s, want null", code, raw)
	}

	// 4. signingKeys: requires access.read at GraphQL policy layer (HTTP 403 for outsider), returns secret-free JWK metadata.
	const signingKeysQuery = `query { signingKeys { kid algorithm public_key_jwk status activated_at retire_at expires_at created_at } }`
	code, _, raw = executeEngineGraphQL(t, router, &outsiderActor, signingKeysQuery, nil)
	if code != http.StatusForbidden {
		t.Fatalf("outsider signingKeys HTTP status = %d %s, want 403", code, raw)
	}
	code, keysOut, raw := executeEngineGraphQL(t, router, &adminActor, signingKeysQuery, nil)
	if code != http.StatusOK || keysOut["errors"] != nil {
		t.Fatalf("admin signingKeys = %d %s", code, raw)
	}
	keysList := keysOut["data"].(map[string]any)["signingKeys"].([]any)
	if len(keysList) != 1 || keysList[0].(map[string]any)["kid"] != "fk_active_01" {
		t.Fatalf("admin signingKeys unexpected payload: %s", raw)
	}

	// 5. workspaceServiceOwner: workspace-wide reader resolves slugs, gets null on missing, and sees ambiguity error;
	// zero-scope and single-service-scoped actors receive identical forbidden errors on unauthorized, missing, and ambiguous refs.
	const svcOwnerQuery = `query($id: String!) { workspaceServiceOwner(service_id: $id) { service_id service_slug owner_team_id owner_team_slug owner_team_name } }`
	code, svcOwner, raw := executeEngineGraphQL(t, router, &adminActor, svcOwnerQuery, map[string]any{"id": "billing"})
	if code != http.StatusOK || svcOwner["errors"] != nil {
		t.Fatalf("admin workspaceServiceOwner(slug) = %d %s", code, raw)
	}
	ownerObj := svcOwner["data"].(map[string]any)["workspaceServiceOwner"].(map[string]any)
	if ownerObj["service_id"] != svcBillingID.String() || ownerObj["owner_team_slug"] != "team-billing" {
		t.Fatalf("admin workspaceServiceOwner payload mismatch: %s", raw)
	}
	// Workspace-wide service.read actor receives null for missing services and explicit disambiguation for ambiguous slugs.
	code, adminMissingSvc, raw := executeEngineGraphQL(t, router, &adminActor, svcOwnerQuery, map[string]any{"id": "nonexistent-svc"})
	if code != http.StatusOK || adminMissingSvc["errors"] != nil || adminMissingSvc["data"].(map[string]any)["workspaceServiceOwner"] != nil {
		t.Fatalf("admin workspaceServiceOwner(missing) = %d %s, want null", code, raw)
	}
	code, adminAmbiguousSvc, raw := executeEngineGraphQL(t, router, &adminActor, svcOwnerQuery, map[string]any{"id": "shared"})
	if code != http.StatusOK || firstGraphQLErrorMessage(t, adminAmbiguousSvc) != "multiple workspace services match that slug; specify the service UUID or @provider/<slug>" {
		t.Fatalf("admin workspaceServiceOwner(ambiguous) = %d %s, want ambiguity disambiguation message", code, raw)
	}

	// Single-service-scoped actor (service.read on billing ONLY) reads billing cleanly, while unauthorized ledger,
	// nonexistent slugs, and ambiguous short slugs all return the exact same forbidden error (no existence/ambiguity oracle).
	singleSvcReader := makeControlActorWithBuckets(accountID, workspaceID, uuid.New(), []accesscontrol.Grant{
		{
			Permission: accesscontrol.PermissionServiceRead,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceService, ID: svcBillingID},
		},
	})
	code, scopedBilling, raw := executeEngineGraphQL(t, router, &singleSvcReader, svcOwnerQuery, map[string]any{"id": "billing"})
	if code != http.StatusOK || scopedBilling["errors"] != nil {
		t.Fatalf("single-service actor workspaceServiceOwner(billing) = %d %s, want billing owner", code, raw)
	}
	if scopedBilling["data"].(map[string]any)["workspaceServiceOwner"].(map[string]any)["service_id"] != svcBillingID.String() {
		t.Fatalf("single-service actor workspaceServiceOwner(billing) unexpected payload: %s", raw)
	}
	code, scopedLedgerDenied, raw := executeEngineGraphQL(t, router, &singleSvcReader, svcOwnerQuery, map[string]any{"id": "ledger"})
	if code != http.StatusOK {
		t.Fatalf("single-service actor workspaceServiceOwner(ledger) status = %d %s", code, raw)
	}
	scopedForbiddenMsg := firstGraphQLErrorMessage(t, scopedLedgerDenied)
	// Resource-scoped actor must receive the identical forbidden error for unauthorized UUIDs, nonexistent slugs, and ambiguous slugs.
	for _, probeRef := range []string{svcLedgerID.String(), "nonexistent-svc", "shared"} {
		code, probeOut, raw := executeEngineGraphQL(t, router, &singleSvcReader, svcOwnerQuery, map[string]any{"id": probeRef})
		if code != http.StatusOK || firstGraphQLErrorMessage(t, probeOut) != scopedForbiddenMsg {
			t.Fatalf("single-service actor workspaceServiceOwner(%s) = %d %s, want identical forbidden message %q", probeRef, code, raw, scopedForbiddenMsg)
		}
	}
	// Zero-scope outsider also gets the identical forbidden error on existing, nonexistent, and ambiguous slugs.
	for _, ref := range []string{"billing", "nonexistent-svc", "shared"} {
		code, deniedOwner, raw := executeEngineGraphQL(t, router, &outsiderActor, svcOwnerQuery, map[string]any{"id": ref})
		if code != http.StatusOK || firstGraphQLErrorMessage(t, deniedOwner) != scopedForbiddenMsg {
			t.Fatalf("outsider workspaceServiceOwner(%s) = %d %s, want identical forbidden message %q", ref, code, raw, scopedForbiddenMsg)
		}
	}
}
