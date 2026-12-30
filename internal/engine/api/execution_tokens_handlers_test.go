package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// inMemoryExecutionTokenStore is a thread-safe test double implementing store.Store,
// store.ExecutionTokenStore, and ExecutionTokenRevoker for HTTP handler tests.
type inMemoryExecutionTokenStore struct {
	store.Store
	mu              sync.Mutex
	buckets         map[string]store.Bucket
	policies        map[uuid.UUID]store.TokenPolicy
	tokens          map[uuid.UUID]store.ExecutionToken
	byHash          map[string]uuid.UUID
	bindings        map[uuid.UUID][]store.ExecutionTokenBinding
	services        map[uuid.UUID]string
	connBuckets     map[uuid.UUID]uuid.UUID
	activeResources map[uuid.UUID]map[uuid.UUID]bool
	resolved        map[string]store.ExecutionTokenBinding
	resolveCalls    int
	revoked         []uuid.UUID
}

// newInMemoryExecutionTokenStore constructs a clean handler test fixture with one default bucket.
func newInMemoryExecutionTokenStore(defaultBucket store.Bucket) *inMemoryExecutionTokenStore {
	return &inMemoryExecutionTokenStore{
		buckets:         map[string]store.Bucket{defaultBucket.Name: defaultBucket},
		policies:        map[uuid.UUID]store.TokenPolicy{},
		tokens:          map[uuid.UUID]store.ExecutionToken{},
		byHash:          map[string]uuid.UUID{},
		bindings:        map[uuid.UUID][]store.ExecutionTokenBinding{},
		services:        map[uuid.UUID]string{},
		connBuckets:     map[uuid.UUID]uuid.UUID{},
		activeResources: map[uuid.UUID]map[uuid.UUID]bool{},
		resolved:        map[string]store.ExecutionTokenBinding{},
	}
}

// registerService seeds a workspace service identity so UUID and slug references resolve consistently.
func (m *inMemoryExecutionTokenStore) registerService(id uuid.UUID, slug string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.services[id] = strings.ToLower(strings.TrimSpace(slug))
}

// registerConnection seeds a connection's owning bucket and optional active resource IDs.
func (m *inMemoryExecutionTokenStore) registerConnection(connID, bucketID uuid.UUID, resourceIDs ...uuid.UUID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.connBuckets[connID] = bucketID
	// Track active resources per connection when supplied by the test.
	if len(resourceIDs) > 0 {
		if m.activeResources[connID] == nil {
			m.activeResources[connID] = map[uuid.UUID]bool{}
		}
		for _, resID := range resourceIDs {
			m.activeResources[connID][resID] = true
		}
	}
}

// getResolveCalls returns the total number of ResolveBinding queries observed by the store double.
func (m *inMemoryExecutionTokenStore) getResolveCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.resolveCalls
}

// resetResolveCalls clears the observed ResolveBinding query counter between test assertions.
func (m *inMemoryExecutionTokenStore) resetResolveCalls() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resolveCalls = 0
}

// resolveServiceIdentityLocked resolves a UUID or slug string against seeded test workspace services.
func (m *inMemoryExecutionTokenStore) resolveServiceIdentityLocked(serviceRef string) (uuid.UUID, string, error) {
	trimmed := strings.TrimSpace(serviceRef)
	// Reject empty service references immediately.
	if trimmed == "" {
		return uuid.Nil, "", store.ErrExecutionTokenBindingInvalid
	}
	// Resolve UUID service references against seeded workspace services.
	if parsed, err := uuid.Parse(trimmed); err == nil {
		if parsed == uuid.Nil {
			return uuid.Nil, "", store.ErrExecutionTokenBindingInvalid
		}
		return parsed, m.services[parsed], nil
	}
	lowered := strings.ToLower(trimmed)
	for id, slug := range m.services {
		// Match case-insensitive canonical service slug.
		if slug == lowered {
			return id, slug, nil
		}
	}
	return uuid.Nil, "", store.ErrExecutionTokenBindingInvalid
}

// exactOutboundBucketLocked mirrors Postgres exact single-bucket resolution for a canonical (serviceID, serviceSlug).
func (m *inMemoryExecutionTokenStore) exactOutboundBucketLocked(
	defaultBucketID *uuid.UUID,
	serviceBuckets map[string]uuid.UUID,
	serviceID uuid.UUID,
	serviceSlug string,
) (uuid.UUID, error) {
	idKey := strings.ToLower(serviceID.String())
	slugKey := strings.ToLower(strings.TrimSpace(serviceSlug))
	byID, hasID := serviceBuckets[idKey]
	var bySlug uuid.UUID
	var hasSlug bool
	// Only inspect slug-keyed overrides when a canonical workspace slug is registered.
	if slugKey != "" {
		bySlug, hasSlug = serviceBuckets[slugKey]
	}
	// Reject conflicting UUID and slug overrides for the same service.
	if hasID && hasSlug && byID != bySlug {
		return uuid.Nil, store.ErrExecutionTokenBindingInvalid
	}
	// Exact UUID override wins when present and non-conflicting.
	if hasID {
		if byID == uuid.Nil {
			return uuid.Nil, store.ErrExecutionTokenBindingInvalid
		}
		return byID, nil
	}
	// Exact slug override wins when present.
	if hasSlug {
		if bySlug == uuid.Nil {
			return uuid.Nil, store.ErrExecutionTokenBindingInvalid
		}
		return bySlug, nil
	}
	// Refuse fallback to default_bucket_id if the service slug is unknown while slug-keyed overrides exist.
	if slugKey == "" {
		for k := range serviceBuckets {
			if _, parseErr := uuid.Parse(k); parseErr != nil {
				return uuid.Nil, store.ErrExecutionTokenBindingInvalid
			}
		}
	}
	// Fall back to default_bucket_id only when no service-specific override applies.
	if defaultBucketID != nil && *defaultBucketID != uuid.Nil {
		return *defaultBucketID, nil
	}
	return uuid.Nil, store.ErrExecutionTokenBindingInvalid
}

// verifyBindingsBelongToExactServiceBucketsLocked mirrors insertExecutionTokenBindingsTx per-service bucket checks.
func (m *inMemoryExecutionTokenStore) verifyBindingsBelongToExactServiceBucketsLocked(tok store.ExecutionToken, bindings []store.ExecutionTokenBinding) error {
	for _, b := range bindings {
		serviceID, serviceSlug, err := m.resolveServiceIdentityLocked(b.ServiceID.String())
		// Reject invalid or unknown service identities before persistence.
		if err != nil {
			return err
		}
		exactBucket, err := m.exactOutboundBucketLocked(tok.DefaultBucketID, tok.ServiceBuckets, serviceID, serviceSlug)
		// Reject bindings targeting a service with no unambiguous outbound bucket.
		if err != nil {
			return err
		}
		// Enforce exact single-bucket ownership whenever the test seeded connection bucket metadata.
		if connBucket, tracked := m.connBuckets[b.AuthConnectionID]; tracked && connBucket != exactBucket {
			return store.ErrExecutionTokenBindingInvalid
		}
		// Verify optional resource_id belongs actively to the pinned connection when tracked.
		if b.ResourceID != nil {
			if resources, tracked := m.activeResources[b.AuthConnectionID]; tracked && !resources[*b.ResourceID] {
				return store.ErrExecutionTokenBindingInvalid
			}
		}
	}
	return nil
}

// ExecutionTokens exposes the in-memory ExecutionTokenRepository.
func (m *inMemoryExecutionTokenStore) ExecutionTokens() store.ExecutionTokenRepository { return m }

// GetBucketByName resolves test bucket names.
func (m *inMemoryExecutionTokenStore) GetBucketByName(_ context.Context, name string) (*store.Bucket, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.buckets[name]
	// Return ErrBucketNotFound when the bucket name is unknown.
	if !ok {
		return nil, store.ErrBucketNotFound
	}
	return &b, nil
}

// CreatePolicy stores a new policy in memory and enforces unique names.
func (m *inMemoryExecutionTokenStore) CreatePolicy(_ context.Context, p store.TokenPolicy) (*store.TokenPolicy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.policies {
		if existing.Name == p.Name {
			return nil, store.ErrTokenPolicyNameConflict
		}
	}
	if p.ID == uuid.Nil {
		p.ID = uuid.New()
	}
	now := time.Now().UTC()
	p.CreatedAt, p.UpdatedAt = now, now
	m.policies[p.ID] = p
	return &p, nil
}

// GetPolicy retrieves a stored policy by UUID.
func (m *inMemoryExecutionTokenStore) GetPolicy(_ context.Context, id uuid.UUID) (*store.TokenPolicy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.policies[id]
	if !ok {
		return nil, store.ErrTokenPolicyNotFound
	}
	return &p, nil
}

// GetPolicyByName retrieves a stored policy by name.
func (m *inMemoryExecutionTokenStore) GetPolicyByName(_ context.Context, name string) (*store.TokenPolicy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.policies {
		if p.Name == name {
			copy := p
			return &copy, nil
		}
	}
	return nil, store.ErrTokenPolicyNotFound
}

// ListPolicies returns all stored policies.
func (m *inMemoryExecutionTokenStore) ListPolicies(_ context.Context) ([]store.TokenPolicy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]store.TokenPolicy, 0, len(m.policies))
	for _, p := range m.policies {
		out = append(out, p)
	}
	return out, nil
}

// UpdatePolicy updates an existing policy in memory.
func (m *inMemoryExecutionTokenStore) UpdatePolicy(_ context.Context, p store.TokenPolicy) (*store.TokenPolicy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.policies[p.ID]
	if !ok {
		return nil, store.ErrTokenPolicyNotFound
	}
	p.CreatedAt = existing.CreatedAt
	p.UpdatedAt = time.Now().UTC()
	m.policies[p.ID] = p
	return &p, nil
}

// DeletePolicy deletes an existing policy in memory.
func (m *inMemoryExecutionTokenStore) DeletePolicy(_ context.Context, id uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.policies[id]; !ok {
		return store.ErrTokenPolicyNotFound
	}
	delete(m.policies, id)
	return nil
}

// CreateRootToken stores a new root execution token and enforces exact per-service bucket binding invariants.
func (m *inMemoryExecutionTokenStore) CreateRootToken(_ context.Context, issue store.ExecutionTokenIssue) (*store.ExecutionToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Mirror repository TX validation verifying every fixed binding belongs to its service's single exact bucket.
	if err := m.verifyBindingsBelongToExactServiceBucketsLocked(issue.Token, issue.Bindings); err != nil {
		return nil, err
	}
	tok := issue.Token
	// Assign a fresh token ID when omitted by the caller.
	if tok.ID == uuid.Nil {
		tok.ID = uuid.New()
	}
	// Assign a fresh principal ID when omitted by the caller.
	if tok.PrincipalID == uuid.Nil {
		tok.PrincipalID = uuid.New()
	}
	tok.CreatedAt = time.Now().UTC()
	m.tokens[tok.ID] = tok
	m.byHash[issue.TokenHash] = tok.ID
	m.bindings[tok.ID] = append([]store.ExecutionTokenBinding(nil), issue.Bindings...)
	return &tok, nil
}

// CreateSubstituteToken stores a depth-1 substitute token after verifying parent eligibility and exact service buckets.
func (m *inMemoryExecutionTokenStore) CreateSubstituteToken(_ context.Context, issue store.ExecutionTokenIssue) (*store.ExecutionToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Substitute tokens must reference an existing parent token ID.
	if issue.Token.ParentTokenID == nil {
		return nil, store.ErrExecutionTokenInvalid
	}
	parent, ok := m.tokens[*issue.Token.ParentTokenID]
	// Reject missing, already-delegated, non-delegable, or revoked parent tokens.
	if !ok || parent.ParentTokenID != nil || !parent.CanDelegate || parent.RevokedAt != nil {
		return nil, store.ErrExecutionTokenDelegationForbidden
	}
	// Mirror repository TX validation verifying every fixed binding belongs to its service's single exact bucket.
	if err := m.verifyBindingsBelongToExactServiceBucketsLocked(issue.Token, issue.Bindings); err != nil {
		return nil, err
	}
	tok := issue.Token
	// Assign a fresh token ID when omitted by the caller.
	if tok.ID == uuid.Nil {
		tok.ID = uuid.New()
	}
	tok.CreatedAt = time.Now().UTC()
	m.tokens[tok.ID] = tok
	m.byHash[issue.TokenHash] = tok.ID
	m.bindings[tok.ID] = append([]store.ExecutionTokenBinding(nil), issue.Bindings...)
	return &tok, nil
}

// GetToken fetches a stored token by ID.
func (m *inMemoryExecutionTokenStore) GetToken(_ context.Context, id uuid.UUID) (*store.ExecutionToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tok, ok := m.tokens[id]
	if !ok {
		return nil, store.ErrExecutionTokenNotFound
	}
	return &tok, nil
}

// ListTokens lists stored tokens honoring optional policy/parent/revoked filters.
func (m *inMemoryExecutionTokenStore) ListTokens(_ context.Context, filter store.ExecutionTokenListFilter) ([]store.ExecutionToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]store.ExecutionToken, 0)
	for _, tok := range m.tokens {
		if !filter.IncludeRevoked && tok.RevokedAt != nil {
			continue
		}
		if filter.PolicyID != nil && (tok.PolicyID == nil || *tok.PolicyID != *filter.PolicyID) {
			continue
		}
		if filter.GrantID != nil && (tok.GrantID == nil || *tok.GrantID != *filter.GrantID) {
			continue
		}
		if filter.ParentTokenID != nil && (tok.ParentTokenID == nil || *tok.ParentTokenID != *filter.ParentTokenID) {
			continue
		}
		out = append(out, tok)
	}
	return out, nil
}

// RevokeToken marks a token (and its children if root) revoked in memory.
func (m *inMemoryExecutionTokenStore) RevokeToken(_ context.Context, id uuid.UUID) (*store.ExecutionTokenRevocation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tok, ok := m.tokens[id]
	if !ok {
		return nil, store.ErrExecutionTokenNotFound
	}
	now := time.Now().UTC()
	tok.RevokedAt = &now
	m.tokens[id] = tok
	var children int64
	if tok.ParentTokenID == nil {
		for cid, child := range m.tokens {
			if child.ParentTokenID != nil && *child.ParentTokenID == id && child.RevokedAt == nil {
				child.RevokedAt = &now
				m.tokens[cid] = child
				children++
			}
		}
	}
	m.revoked = append(m.revoked, id)
	return &store.ExecutionTokenRevocation{
		TokenID: id, ParentTokenID: tok.ParentTokenID, RevokedAt: now, RevokedChildren: children,
	}, nil
}

// ListTokenBindings returns fixed bindings stored for tokenID.
func (m *inMemoryExecutionTokenStore) ListTokenBindings(_ context.Context, tokenID uuid.UUID) ([]store.ExecutionTokenBinding, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]store.ExecutionTokenBinding(nil), m.bindings[tokenID]...), nil
}

// ResolveServiceIdentity resolves a service UUID or slug against seeded workspace services without touching connections.
func (m *inMemoryExecutionTokenStore) ResolveServiceIdentity(_ context.Context, serviceRef string) (uuid.UUID, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.resolveServiceIdentityLocked(serviceRef)
}

// VerifyConnectionResource verifies that resourceID is seeded as active on authConnectionID.
func (m *inMemoryExecutionTokenStore) VerifyConnectionResource(_ context.Context, authConnectionID, resourceID uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Reject nil UUID inputs immediately.
	if authConnectionID == uuid.Nil || resourceID == uuid.Nil {
		return store.ErrExecutionTokenBindingInvalid
	}
	resources, ok := m.activeResources[authConnectionID]
	// Fail closed unless the resource is explicitly registered as active on authConnectionID.
	if !ok || !resources[resourceID] {
		return store.ErrExecutionTokenBindingInvalid
	}
	return nil
}

// ResolveBinding looks up pre-seeded test bindings strictly within the service's SINGLE exact outbound bucket.
func (m *inMemoryExecutionTokenStore) ResolveBinding(_ context.Context, lookup store.ExecutionTokenBindingLookup) (*store.ExecutionTokenBinding, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resolveCalls++
	// Empty end_user_ref cannot resolve a human-facing connection binding.
	if strings.TrimSpace(lookup.EndUserRef) == "" {
		return nil, store.ErrExecutionTokenBindingInvalid
	}
	serviceID, serviceSlug, err := m.resolveServiceIdentityLocked(lookup.ServiceRef)
	// Reject unknown service references before inspecting connection records.
	if err != nil {
		return nil, err
	}
	exactBucketID, err := m.exactOutboundBucketLocked(lookup.DefaultBucketID, lookup.ServiceBuckets, serviceID, serviceSlug)
	// Reject services without a single unambiguous bound outbound bucket.
	if err != nil {
		return nil, err
	}
	refKey := serviceSlug
	// Fall back to UUID string lookup when the seeded service has no slug.
	if refKey == "" {
		refKey = strings.ToLower(serviceID.String())
	}
	key := exactBucketID.String() + "|" + refKey + "|" + lookup.AuthName + "|" + lookup.EndUserRef
	b, ok := m.resolved[key]
	// Reject missing bindings inside the service's exact outbound bucket.
	if !ok {
		return nil, store.ErrExecutionTokenBindingInvalid
	}
	// Verify optional resource_id belongs actively to the resolved connection.
	if lookup.ResourceID != nil {
		if resources, tracked := m.activeResources[b.AuthConnectionID]; tracked && !resources[*lookup.ResourceID] {
			return nil, store.ErrExecutionTokenBindingInvalid
		}
		resCopy := *lookup.ResourceID
		b.ResourceID = &resCopy
	}
	return &b, nil
}

// AuthorizeToken mirrors Postgres single-JOIN child+parent active authorization checks.
func (m *inMemoryExecutionTokenStore) AuthorizeToken(_ context.Context, tokenHash string) (*store.AuthorizedExecutionToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.byHash[tokenHash]
	if !ok {
		return nil, store.ErrExecutionTokenNotFound
	}
	tok := m.tokens[id]
	now := time.Now().UTC()
	if tok.RevokedAt != nil || (tok.ExpiresAt != nil && !tok.ExpiresAt.After(now)) {
		return nil, store.ErrExecutionTokenNotFound
	}
	res := &store.AuthorizedExecutionToken{
		Token:    tok,
		Bindings: append([]store.ExecutionTokenBinding(nil), m.bindings[id]...),
	}
	if tok.ParentTokenID != nil {
		parent, exists := m.tokens[*tok.ParentTokenID]
		if !exists || parent.RevokedAt != nil || (parent.ExpiresAt != nil && !parent.ExpiresAt.After(now)) {
			return nil, store.ErrExecutionTokenNotFound
		}
		res.ParentExpiresAt = parent.ExpiresAt
		res.ParentRateLimitRPM = parent.RateLimitRPM
		res.ParentConcurrencyLimit = parent.ConcurrencyLimit
	}
	return res, nil
}

// withControlActor attaches a minimal authenticated control-plane actor to a test HTTP request.
func withControlActor(req *http.Request) *http.Request {
	actor := accesscontrol.Actor{
		AccountID:   uuid.New(),
		WorkspaceID: uuid.New(),
		SubjectID:   uuid.New(),
		Kind:        accesscontrol.SubjectUser,
	}
	return req.WithContext(accesscontrol.ContextWithActor(req.Context(), actor))
}

// withGrantTokenControlActor attaches an authenticated control-plane actor holding token/bucket permissions for handler tests.
func withGrantTokenControlActor(req *http.Request, bucketIDs ...uuid.UUID) *http.Request {
	workspaceID := uuid.New()
	grants := []accesscontrol.Grant{
		{Permission: accesscontrol.PermissionTokenRead, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}},
		{Permission: accesscontrol.PermissionTokenManage, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: workspaceID}},
	}
	for _, bID := range bucketIDs {
		grants = append(grants, accesscontrol.Grant{
			Permission: accesscontrol.PermissionBucketUse,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bID},
		})
	}
	snap, _ := accesscontrol.NewAuthorizationSnapshot(1, grants...)
	actor := accesscontrol.Actor{
		AccountID:     uuid.New(),
		WorkspaceID:   workspaceID,
		SubjectID:     uuid.New(),
		Kind:          accesscontrol.SubjectUser,
		Authorization: snap,
	}
	return req.WithContext(accesscontrol.ContextWithActor(req.Context(), actor))
}

// TestExecutionTokenControlAndSubstituteHandlersLifecycle exercises Grant creation, Grant-backed static root issuance,
// static token listing, depth-1 substitute narrowing, depth-2 403 rejection, one-time secret headers, and revocation.
func TestExecutionTokenControlAndSubstituteHandlersLifecycle(t *testing.T) {
	defaultBucket := store.Bucket{ID: uuid.New(), Name: "default", IsDefault: true}
	grantStore := newExecutionGrantTestStore(defaultBucket)
	memStore := grantStore.inMemoryExecutionTokenStore
	serviceID, connID := uuid.New(), uuid.New()
	grantStore.seedService(serviceID, "acme-billing", nil)
	memStore.registerConnection(connID, defaultBucket.ID)
	memStore.resolved[defaultBucket.ID.String()+"|acme-billing|acme_oauth|cust_42"] = store.ExecutionTokenBinding{
		ServiceID: serviceID, AuthName: "acme_oauth", AuthConnectionID: connID,
	}

	validator := auth.NewExecutionTokenValidator(memStore)
	router := chi.NewRouter()
	MountExecutionGrantControlRoutes(router, ExecutionGrantControlDeps{Store: grantStore})
	MountExecutionTokenControlRoutes(router, memStore, memStore)
	MountExecutionTokenRuntimeRoutes(router, memStore, validator)
	// Mount Engine GraphQL so control-plane token inspection runs over /engine/graphql.
	if err := MountMCPGraphQLRoute(router, nil, grantStore, nil, nil, nil, "", nil, nil); err != nil {
		t.Fatalf("MountMCPGraphQLRoute: %v", err)
	}

	// 1. Create an approved Execution Grant allowing static tokens and depth-1 delegation via POST /v1/grants.
	createGrantReq := withGrantTokenControlActor(httptest.NewRequest(http.MethodPost, "/v1/grants", strings.NewReader(`{
		"name": "checkout-backend",
		"default_bucket": "default",
		"allow": ["acme-billing:getInvoice", "acme-billing:refundInvoice"],
		"version_pins": {"acme-billing": "1.0.0"},
		"events": ["acme-billing:invoice.paid"],
		"transports": ["runtime", "mcp", "webhooks"],
		"allow_static_tokens": true,
		"can_delegate": true,
		"max_child_ttl_sec": 900,
		"max_ttl_sec": 7200,
		"rate_limit_rpm": 60,
		"concurrency_limit": 4
	}`)), defaultBucket.ID)
	grantRec := httptest.NewRecorder()
	router.ServeHTTP(grantRec, createGrantReq)
	if grantRec.Code != http.StatusCreated {
		t.Fatalf("POST /v1/grants = %d, body=%s", grantRec.Code, grantRec.Body.String())
	}
	var grantResp struct {
		Grant store.ExecutionGrant `json:"grant"`
	}
	if err := json.Unmarshal(grantRec.Body.Bytes(), &grantResp); err != nil {
		t.Fatalf("decode grant response: %v", err)
	}
	if grantResp.Grant.Name != "checkout-backend" || !grantResp.Grant.CanDelegate || !grantResp.Grant.AllowStaticTokens {
		t.Fatalf("unexpected grant response: %#v", grantResp.Grant)
	}

	// 2. Mint root Execution Token backed by that Grant via POST /v1/grants/{grant_id}/tokens.
	createTokReq := withGrantTokenControlActor(httptest.NewRequest(http.MethodPost, "/v1/grants/"+grantResp.Grant.ID.String()+"/tokens", strings.NewReader(`{
		"name": "checkout-prod-root",
		"expires_in": 7200
	}`)), defaultBucket.ID)
	tokRec := httptest.NewRecorder()
	router.ServeHTTP(tokRec, createTokReq)
	if tokRec.Code != http.StatusCreated {
		t.Fatalf("POST /v1/grants/{id}/tokens = %d, body=%s", tokRec.Code, tokRec.Body.String())
	}
	// Verify mandatory one-time secret cache-control headers.
	if tokRec.Header().Get("Cache-Control") != "no-store" || tokRec.Header().Get("Pragma") != "no-cache" {
		t.Fatalf("missing one-time secret headers: Cache-Control=%q Pragma=%q", tokRec.Header().Get("Cache-Control"), tokRec.Header().Get("Pragma"))
	}
	var rootResp ExecutionTokenResponse
	if err := json.Unmarshal(tokRec.Body.Bytes(), &rootResp); err != nil {
		t.Fatalf("decode root token response: %v", err)
	}
	if !strings.HasPrefix(rootResp.Token, auth.RootExecutionTokenPrefix) {
		t.Fatalf("expected fused-tok- prefix on root token")
	}
	// Grant-backed static tokens must inherit grant_id, grant_rev, and the Grant's principal_id.
	if rootResp.GrantID == nil || *rootResp.GrantID != grantResp.Grant.ID || rootResp.GrantRev == nil || *rootResp.GrantRev != grantResp.Grant.GrantRev || rootResp.PrincipalID != grantResp.Grant.PrincipalID {
		t.Fatalf("unexpected Grant linkage on static root token: %#v", rootResp)
	}

	// Retired REST GET token listing/inspection routes must no longer be mounted.
	retiredGrantTokRec := httptest.NewRecorder()
	router.ServeHTTP(retiredGrantTokRec, withGrantTokenControlActor(httptest.NewRequest(http.MethodGet, "/v1/grants/"+grantResp.Grant.ID.String()+"/tokens", nil)))
	if retiredGrantTokRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("retired GET /v1/grants/{id}/tokens = %d, want 405", retiredGrantTokRec.Code)
	}
	retiredGetTokRec := httptest.NewRecorder()
	router.ServeHTTP(retiredGetTokRec, withControlActor(httptest.NewRequest(http.MethodGet, "/v1/tokens/"+rootResp.ID.String(), nil)))
	if retiredGetTokRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("retired GET /v1/tokens/{id} = %d, want 405", retiredGetTokRec.Code)
	}

	// Engine GraphQL executionGrantTokens must list the token without leaking plaintext or token_hash.
	gqlBody := `{"query":"query($g: String!) { executionGrantTokens(grant: $g) { id name grant_id grant_rev allowed_operations allowed_events allowed_transports } }","variables":{"g":"` + grantResp.Grant.ID.String() + `"}}`
	listGrantTokRec := httptest.NewRecorder()
	gqlReq := withGrantTokenControlActor(httptest.NewRequest(http.MethodPost, "/engine/graphql", strings.NewReader(gqlBody)))
	gqlReq.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(listGrantTokRec, gqlReq)
	if listGrantTokRec.Code != http.StatusOK || strings.Contains(listGrantTokRec.Body.String(), rootResp.Token) || strings.Contains(listGrantTokRec.Body.String(), "token_hash") || !strings.Contains(listGrantTokRec.Body.String(), rootResp.ID.String()) {
		t.Fatalf("GraphQL executionGrantTokens = %d / %s", listGrantTokRec.Code, listGrantTokRec.Body.String())
	}

	// 3. Mint depth-1 substitute token via POST /v1/tokens/substitute using ONLY parent Bearer token.
	subBody := `{
		"name": "triage-agent-session-4821",
		"allow": ["acme-billing:getInvoice"],
		"transports": ["mcp"],
		"bindings": [{"service": "acme-billing", "auth_name": "acme_oauth", "end_user_ref": "cust_42"}],
		"expires_in": 600,
		"rate_limit_rpm": 20
	}`
	subReq := httptest.NewRequest(http.MethodPost, "/v1/tokens/substitute", strings.NewReader(subBody))
	subReq.Header.Set("Authorization", "Bearer "+rootResp.Token)
	subRec := httptest.NewRecorder()
	router.ServeHTTP(subRec, subReq)
	if subRec.Code != http.StatusCreated {
		t.Fatalf("POST /v1/tokens/substitute = %d, body=%s", subRec.Code, subRec.Body.String())
	}
	if subRec.Header().Get("Cache-Control") != "no-store" || subRec.Header().Get("Pragma") != "no-cache" {
		t.Fatalf("missing one-time secret headers on substitute response")
	}
	var subResp ExecutionTokenResponse
	if err := json.Unmarshal(subRec.Body.Bytes(), &subResp); err != nil {
		t.Fatalf("decode substitute response: %v", err)
	}
	if !strings.HasPrefix(subResp.Token, auth.SubstituteExecutionTokenPrefix) {
		t.Fatalf("expected fused-sub- prefix on substitute token")
	}
	if subResp.ParentTokenID == nil || *subResp.ParentTokenID != rootResp.ID || subResp.CanDelegate {
		t.Fatalf("invalid substitute lineage/can_delegate: %#v", subResp)
	}
	// Substitute derived from a Grant-backed root must inherit grant_id and grant_rev for instant-kill cascade.
	if subResp.GrantID == nil || *subResp.GrantID != grantResp.Grant.ID || subResp.GrantRev == nil || *subResp.GrantRev != grantResp.Grant.GrantRev {
		t.Fatalf("substitute lost Grant lineage: %#v", subResp)
	}
	// Omitted events defaulted strictly to empty [].
	if len(subResp.Events) != 0 {
		t.Fatalf("substitute inherited parent events: %v", subResp.Events)
	}
	// Inherited parent's exact version pin automatically.
	if subResp.VersionPins["acme-billing"] != "1.0.0" {
		t.Fatalf("substitute lost parent version pin: %v", subResp.VersionPins)
	}

	// 4. Depth-2 delegation attempt using the substitute token MUST return 403 token_delegation_forbidden.
	depth2Req := httptest.NewRequest(http.MethodPost, "/v1/tokens/substitute", strings.NewReader(`{
		"name": "grandchild",
		"allow": ["acme-billing:getInvoice"],
		"transports": ["mcp"],
		"expires_in": 300
	}`))
	depth2Req.Header.Set("Authorization", "Bearer "+subResp.Token)
	depth2Rec := httptest.NewRecorder()
	router.ServeHTTP(depth2Rec, depth2Req)
	if depth2Rec.Code != http.StatusForbidden || !strings.Contains(depth2Rec.Body.String(), "token_delegation_forbidden") {
		t.Fatalf("depth-2 status/body = %d / %s, want 403 token_delegation_forbidden", depth2Rec.Code, depth2Rec.Body.String())
	}

	// 5. Monotonic widening attempt (requesting ungranted op) returns 403 token_narrowing_violation without leaking allowlist.
	widenReq := httptest.NewRequest(http.MethodPost, "/v1/tokens/substitute", strings.NewReader(`{
		"name": "widened",
		"allow": ["acme-billing:createRefund"],
		"transports": ["mcp"],
		"expires_in": 300
	}`))
	widenReq.Header.Set("Authorization", "Bearer "+rootResp.Token)
	widenRec := httptest.NewRecorder()
	router.ServeHTTP(widenRec, widenReq)
	if widenRec.Code != http.StatusForbidden || !strings.Contains(widenRec.Body.String(), "token_narrowing_violation") {
		t.Fatalf("widen status/body = %d / %s, want 403 token_narrowing_violation", widenRec.Code, widenRec.Body.String())
	}
	if strings.Contains(widenRec.Body.String(), "createRefund") || strings.Contains(widenRec.Body.String(), rootResp.Token) {
		t.Fatalf("error response leaked allowlist or plaintext: %s", widenRec.Body.String())
	}

	// 6. Control-plane X-API-Key alone (without Bearer parent token) fails closed with 401 on /v1/tokens/substitute.
	apiKeyOnlyReq := withControlActor(httptest.NewRequest(http.MethodPost, "/v1/tokens/substitute", strings.NewReader(subBody)))
	apiKeyOnlyReq.Header.Set("X-API-Key", "fsk_control_plane_key")
	apiKeyOnlyRec := httptest.NewRecorder()
	router.ServeHTTP(apiKeyOnlyRec, apiKeyOnlyReq)
	if apiKeyOnlyRec.Code != http.StatusUnauthorized {
		t.Fatalf("substitute with X-API-Key only status = %d, want 401", apiKeyOnlyRec.Code)
	}

	// 7. Revoke root token via DELETE /v1/tokens/{token_id} -> 204 No Content and cascades to child.
	delRec := httptest.NewRecorder()
	router.ServeHTTP(delRec, withControlActor(httptest.NewRequest(http.MethodDelete, "/v1/tokens/"+rootResp.ID.String(), nil)))
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /v1/tokens/{id} = %d, want 204", delRec.Code)
	}
}

// TestExecutionTokenCreateRejectsCrossBucketBindingSmuggling verifies both Path A (binding service A to a
// connection from service B's bucket) and Path B (referencing service by UUID when service_buckets keys by slug)
// through POST /v1/grants/{grant_id}/tokens.
func TestExecutionTokenCreateRejectsCrossBucketBindingSmuggling(t *testing.T) {
	bucketA := store.Bucket{ID: uuid.New(), Name: "bucket-a", IsDefault: true}
	bucketB := store.Bucket{ID: uuid.New(), Name: "bucket-b"}
	grantStore := newExecutionGrantTestStore(bucketA)
	memStore := grantStore.inMemoryExecutionTokenStore
	memStore.buckets[bucketB.Name] = bucketB

	acmeID, slackID := uuid.New(), uuid.New()
	connInBucketA, connInBucketB := uuid.New(), uuid.New()
	grantStore.seedService(acmeID, "acme-billing", nil)
	grantStore.seedService(slackID, "slack", nil)
	memStore.registerConnection(connInBucketA, bucketA.ID)
	memStore.registerConnection(connInBucketB, bucketB.ID)
	memStore.resolved[bucketA.ID.String()+"|acme-billing|acme_oauth|user_a"] = store.ExecutionTokenBinding{
		ServiceID: acmeID, AuthName: "acme_oauth", AuthConnectionID: connInBucketA,
	}
	memStore.resolved[bucketB.ID.String()+"|acme-billing|acme_oauth|user_b"] = store.ExecutionTokenBinding{
		ServiceID: acmeID, AuthName: "acme_oauth", AuthConnectionID: connInBucketB,
	}

	// Seed two approved dynamic Grants representing Path A (slack -> bucket-b) and Path B (acme-billing -> bucket-b).
	grantPathA, err := grantStore.CreateExecutionGrant(context.Background(), store.CreateExecutionGrantParams{
		Grant: store.ExecutionGrant{
			Name:              "grant-path-a",
			ApprovalStatus:    store.ExecutionGrantApproved,
			DefaultBucketID:   &bucketA.ID,
			ServiceBuckets:    map[string]uuid.UUID{"slack": bucketB.ID},
			AllowedOperations: []string{"acme-billing:getInvoice", "slack:postMessage"},
			AllowedTransports: []string{"runtime"},
			BindingMode:       store.ExecutionTokenBindingDynamic,
			ActorMode:         store.ExecutionGrantActorNone,
			DefaultTTLSec:     900,
			MaxTTLSec:         3600,
			AllowStaticTokens: true,
		},
	})
	if err != nil {
		t.Fatalf("seed grantPathA: %v", err)
	}
	grantPathB, err := grantStore.CreateExecutionGrant(context.Background(), store.CreateExecutionGrantParams{
		Grant: store.ExecutionGrant{
			Name:              "grant-path-b",
			ApprovalStatus:    store.ExecutionGrantApproved,
			DefaultBucketID:   &bucketA.ID,
			ServiceBuckets:    map[string]uuid.UUID{"acme-billing": bucketB.ID},
			AllowedOperations: []string{"acme-billing:getInvoice"},
			AllowedTransports: []string{"runtime"},
			BindingMode:       store.ExecutionTokenBindingDynamic,
			ActorMode:         store.ExecutionGrantActorNone,
			DefaultTTLSec:     900,
			MaxTTLSec:         3600,
			AllowStaticTokens: true,
		},
	})
	if err != nil {
		t.Fatalf("seed grantPathB: %v", err)
	}

	router := chi.NewRouter()
	MountExecutionGrantControlRoutes(router, ExecutionGrantControlDeps{Store: grantStore})

	// Path A: default_bucket=bucket-a, service_buckets={"slack": bucket-b}; acme-billing must NOT accept connInBucketB.
	pathAReq := withGrantTokenControlActor(httptest.NewRequest(http.MethodPost, "/v1/grants/"+grantPathA.ID.String()+"/tokens", strings.NewReader(`{
		"name": "path-a-smuggle",
		"bindings": [{"service_id": "`+acmeID.String()+`", "auth_name": "acme_oauth", "auth_connection_id": "`+connInBucketB.String()+`"}]
	}`)), bucketA.ID, bucketB.ID)
	pathARec := httptest.NewRecorder()
	router.ServeHTTP(pathARec, pathAReq)
	// Rejecting cross-bucket connection smuggling must fail with 400 invalid_token_binding.
	if pathARec.Code != http.StatusBadRequest || !strings.Contains(pathARec.Body.String(), "invalid_token_binding") {
		t.Fatalf("Path A smuggle status/body = %d / %s, want 400 invalid_token_binding", pathARec.Code, pathARec.Body.String())
	}

	// Path B (direct UUID): default_bucket=bucket-a, service_buckets={"acme-billing": bucket-b};
	// binding acme-billing via UUID must resolve to bucket-b and reject connInBucketA.
	pathBDirectReq := withGrantTokenControlActor(httptest.NewRequest(http.MethodPost, "/v1/grants/"+grantPathB.ID.String()+"/tokens", strings.NewReader(`{
		"name": "path-b-direct-smuggle",
		"bindings": [{"service_id": "`+acmeID.String()+`", "auth_name": "acme_oauth", "auth_connection_id": "`+connInBucketA.String()+`"}]
	}`)), bucketA.ID, bucketB.ID)
	pathBDirectRec := httptest.NewRecorder()
	router.ServeHTTP(pathBDirectRec, pathBDirectReq)
	// Rejecting default_bucket fallback when a slug-keyed override applies must return 400 invalid_token_binding.
	if pathBDirectRec.Code != http.StatusBadRequest || !strings.Contains(pathBDirectRec.Body.String(), "invalid_token_binding") {
		t.Fatalf("Path B direct smuggle status/body = %d / %s, want 400 invalid_token_binding", pathBDirectRec.Code, pathBDirectRec.Body.String())
	}

	// Path B (end_user_ref via service_id UUID): must look up user_a in bucket-b (NOT bucket-a) and fail.
	pathBLookupReq := withGrantTokenControlActor(httptest.NewRequest(http.MethodPost, "/v1/grants/"+grantPathB.ID.String()+"/tokens", strings.NewReader(`{
		"name": "path-b-lookup-smuggle",
		"bindings": [{"service_id": "`+acmeID.String()+`", "auth_name": "acme_oauth", "end_user_ref": "user_a"}]
	}`)), bucketA.ID, bucketB.ID)
	pathBLookupRec := httptest.NewRecorder()
	router.ServeHTTP(pathBLookupRec, pathBLookupReq)
	// Rejecting end_user_ref resolution against default_bucket when slug override points to bucket-b must return 400.
	if pathBLookupRec.Code != http.StatusBadRequest || !strings.Contains(pathBLookupRec.Body.String(), "invalid_token_binding") {
		t.Fatalf("Path B lookup smuggle status/body = %d / %s, want 400 invalid_token_binding", pathBLookupRec.Code, pathBLookupRec.Body.String())
	}

	// Positive control: binding acme-billing via UUID to connInBucketB (the exact slug-override bucket) succeeds.
	validReq := withGrantTokenControlActor(httptest.NewRequest(http.MethodPost, "/v1/grants/"+grantPathB.ID.String()+"/tokens", strings.NewReader(`{
		"name": "path-b-valid",
		"bindings": [{"service_id": "`+acmeID.String()+`", "auth_name": "acme_oauth", "auth_connection_id": "`+connInBucketB.String()+`"}]
	}`)), bucketA.ID, bucketB.ID)
	validRec := httptest.NewRecorder()
	router.ServeHTTP(validRec, validReq)
	// Exact bucket membership must succeed with 201 Created.
	if validRec.Code != http.StatusCreated {
		t.Fatalf("valid exact-bucket binding status/body = %d / %s, want 201", validRec.Code, validRec.Body.String())
	}
}

// TestSubstituteExecutionTokenNoEndUserRefOracleOnFixedParent verifies that a fixed-mode parent NEVER calls
// ResolveBinding on caller-supplied end_user_refs, returns identical 403 responses for nonexistent vs existing
// victim users, blocks extra bindings, and permits narrowing nil resource_id to an active resource on the same connection.
func TestSubstituteExecutionTokenNoEndUserRefOracleOnFixedParent(t *testing.T) {
	defaultBucket := store.Bucket{ID: uuid.New(), Name: "default", IsDefault: true}
	grantStore := newExecutionGrantTestStore(defaultBucket)
	memStore := grantStore.inMemoryExecutionTokenStore

	acmeID, slackID := uuid.New(), uuid.New()
	connPinned, connVictim := uuid.New(), uuid.New()
	resActive, resForeign := uuid.New(), uuid.New()
	grantStore.seedService(acmeID, "acme-billing", nil)
	grantStore.seedService(slackID, "slack", nil)
	memStore.registerConnection(connPinned, defaultBucket.ID, resActive)
	memStore.registerConnection(connVictim, defaultBucket.ID, resForeign)
	memStore.resolved[defaultBucket.ID.String()+"|acme-billing|acme_oauth|pinned_user"] = store.ExecutionTokenBinding{
		ServiceID: acmeID, AuthName: "acme_oauth", AuthConnectionID: connPinned,
	}
	memStore.resolved[defaultBucket.ID.String()+"|acme-billing|acme_oauth|existing_victim"] = store.ExecutionTokenBinding{
		ServiceID: acmeID, AuthName: "acme_oauth", AuthConnectionID: connVictim,
	}

	fixedGrant, err := grantStore.CreateExecutionGrant(context.Background(), store.CreateExecutionGrantParams{
		Grant: store.ExecutionGrant{
			Name:              "fixed-grant",
			ApprovalStatus:    store.ExecutionGrantApproved,
			DefaultBucketID:   &defaultBucket.ID,
			AllowedOperations: []string{"acme-billing:getInvoice", "slack:postMessage"},
			AllowedTransports: []string{"runtime", "mcp"},
			BindingMode:       store.ExecutionTokenBindingFixed,
			ActorMode:         store.ExecutionGrantActorNone,
			DefaultTTLSec:     900,
			MaxTTLSec:         3600,
			AllowStaticTokens: true,
			CanDelegate:       true,
		},
		FixedBindings: []store.GrantFixedBinding{{
			ServiceID: acmeID, AuthName: "acme_oauth", AuthConnectionID: connPinned,
		}},
	})
	if err != nil {
		t.Fatalf("seed fixedGrant: %v", err)
	}

	validator := auth.NewExecutionTokenValidator(memStore)
	router := chi.NewRouter()
	MountExecutionGrantControlRoutes(router, ExecutionGrantControlDeps{Store: grantStore})
	MountExecutionTokenControlRoutes(router, memStore, memStore)
	MountExecutionTokenRuntimeRoutes(router, memStore, validator)
	// Mount Engine GraphQL so control-plane token inspection runs over /engine/graphql.
	if err := MountMCPGraphQLRoute(router, nil, grantStore, nil, nil, nil, "", nil, nil); err != nil {
		t.Fatalf("MountMCPGraphQLRoute: %v", err)
	}

	// Mint a delegable fixed-mode root token pinned to connPinned with unpinned resource_id via Grant static token route.
	createRec := httptest.NewRecorder()
	router.ServeHTTP(createRec, withGrantTokenControlActor(httptest.NewRequest(http.MethodPost, "/v1/grants/"+fixedGrant.ID.String()+"/tokens", strings.NewReader(`{
		"name": "fixed-root",
		"expires_in": 3600
	}`)), defaultBucket.ID))
	// Root token setup must succeed before running oracle probes.
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create fixed root = %d, body=%s", createRec.Code, createRec.Body.String())
	}
	var rootResp ExecutionTokenResponse
	if err := json.Unmarshal(createRec.Body.Bytes(), &rootResp); err != nil {
		t.Fatalf("decode fixed root: %v", err)
	}
	memStore.resetResolveCalls()

	// Probe 1: nonexistent end_user_ref on fixed parent.
	probeNonexistent := httptest.NewRequest(http.MethodPost, "/v1/tokens/substitute", strings.NewReader(`{
		"name": "oracle-nonexistent",
		"allow": ["acme-billing:getInvoice"],
		"transports": ["mcp"],
		"bindings": [{"service": "acme-billing", "auth_name": "acme_oauth", "end_user_ref": "nobody_exists"}],
		"expires_in": 300
	}`))
	probeNonexistent.Header.Set("Authorization", "Bearer "+rootResp.Token)
	recNonexistent := httptest.NewRecorder()
	router.ServeHTTP(recNonexistent, probeNonexistent)

	// Probe 2: existing victim end_user_ref on fixed parent.
	probeVictim := httptest.NewRequest(http.MethodPost, "/v1/tokens/substitute", strings.NewReader(`{
		"name": "oracle-victim",
		"allow": ["acme-billing:getInvoice"],
		"transports": ["mcp"],
		"bindings": [{"service": "acme-billing", "auth_name": "acme_oauth", "end_user_ref": "existing_victim"}],
		"expires_in": 300
	}`))
	probeVictim.Header.Set("Authorization", "Bearer "+rootResp.Token)
	recVictim := httptest.NewRecorder()
	router.ServeHTTP(recVictim, probeVictim)

	// Both probes MUST return byte-for-byte identical 403 token_narrowing_violation responses with zero ResolveBinding queries.
	if recNonexistent.Code != http.StatusForbidden || recVictim.Code != http.StatusForbidden {
		t.Fatalf("oracle statuses = %d / %d, want 403 / 403", recNonexistent.Code, recVictim.Code)
	}
	if !strings.Contains(recNonexistent.Body.String(), "token_narrowing_violation") {
		t.Fatalf("expected token_narrowing_violation, got %s", recNonexistent.Body.String())
	}
	if recNonexistent.Body.String() != recVictim.Body.String() {
		t.Fatalf("end_user_ref oracle detected! nonexistent=%q victim=%q", recNonexistent.Body.String(), recVictim.Body.String())
	}
	if calls := memStore.getResolveCalls(); calls != 0 {
		t.Fatalf("ResolveBinding called %d times on fixed parent, want 0", calls)
	}

	// Probe 3: adding an extra unbound service slot on a fixed parent must return 403 without ResolveBinding.
	extraReq := httptest.NewRequest(http.MethodPost, "/v1/tokens/substitute", strings.NewReader(`{
		"name": "fixed-extra-slot",
		"allow": ["acme-billing:getInvoice", "slack:postMessage"],
		"transports": ["mcp"],
		"bindings": [{"service_id": "`+slackID.String()+`", "auth_name": "slack_oauth", "auth_connection_id": "`+connVictim.String()+`"}],
		"expires_in": 300
	}`))
	extraReq.Header.Set("Authorization", "Bearer "+rootResp.Token)
	extraRec := httptest.NewRecorder()
	router.ServeHTTP(extraRec, extraReq)
	// Fixed parent must refuse brand-new service bindings with 403 token_narrowing_violation.
	if extraRec.Code != http.StatusForbidden || !strings.Contains(extraRec.Body.String(), "token_narrowing_violation") {
		t.Fatalf("extra binding on fixed parent = %d / %s, want 403 token_narrowing_violation", extraRec.Code, extraRec.Body.String())
	}

	// Probe 4: narrowing nil resource_id -> foreign resource not owned by connPinned must fail uniformly with 403.
	foreignResReq := httptest.NewRequest(http.MethodPost, "/v1/tokens/substitute", strings.NewReader(`{
		"name": "fixed-foreign-res",
		"allow": ["acme-billing:getInvoice"],
		"transports": ["mcp"],
		"bindings": [{"service_id": "`+acmeID.String()+`", "auth_name": "acme_oauth", "auth_connection_id": "`+connPinned.String()+`", "resource_id": "`+resForeign.String()+`"}],
		"expires_in": 300
	}`))
	foreignResReq.Header.Set("Authorization", "Bearer "+rootResp.Token)
	foreignResRec := httptest.NewRecorder()
	router.ServeHTTP(foreignResRec, foreignResReq)
	// Foreign resource narrowing must return uniform 403 token_narrowing_violation.
	if foreignResRec.Code != http.StatusForbidden || !strings.Contains(foreignResRec.Body.String(), "token_narrowing_violation") {
		t.Fatalf("foreign resource narrowing = %d / %s, want 403 token_narrowing_violation", foreignResRec.Code, foreignResRec.Body.String())
	}

	// Positive control: narrowing nil resource_id -> active resActive on connPinned succeeds with zero ResolveBinding calls.
	narrowResReq := httptest.NewRequest(http.MethodPost, "/v1/tokens/substitute", strings.NewReader(`{
		"name": "fixed-narrow-res",
		"allow": ["acme-billing:getInvoice"],
		"transports": ["mcp"],
		"bindings": [{"service_id": "`+acmeID.String()+`", "auth_name": "acme_oauth", "auth_connection_id": "`+connPinned.String()+`", "resource_id": "`+resActive.String()+`"}],
		"expires_in": 300
	}`))
	narrowResReq.Header.Set("Authorization", "Bearer "+rootResp.Token)
	narrowResRec := httptest.NewRecorder()
	router.ServeHTTP(narrowResRec, narrowResReq)
	// Valid resource narrowing on the exact pinned connection must succeed with 201 Created.
	if narrowResRec.Code != http.StatusCreated {
		t.Fatalf("valid resource narrowing = %d / %s, want 201", narrowResRec.Code, narrowResRec.Body.String())
	}
	if calls := memStore.getResolveCalls(); calls != 0 {
		t.Fatalf("ResolveBinding called %d times across entire fixed-parent flow, want 0", calls)
	}
}

// TestSubstituteExecutionTokenRejectsCrossServiceEndUserProbeOnDynamicParent proves that scope validation
// executes BEFORE binding lookups and rejects any binding targeting a service outside child's narrowed allowlist.
func TestSubstituteExecutionTokenRejectsCrossServiceEndUserProbeOnDynamicParent(t *testing.T) {
	defaultBucket := store.Bucket{ID: uuid.New(), Name: "default", IsDefault: true}
	grantStore := newExecutionGrantTestStore(defaultBucket)
	memStore := grantStore.inMemoryExecutionTokenStore

	acmeID, slackID, jiraID := uuid.New(), uuid.New(), uuid.New()
	connSlack, connJira := uuid.New(), uuid.New()
	grantStore.seedService(acmeID, "acme-billing", nil)
	grantStore.seedService(slackID, "slack", nil)
	grantStore.seedService(jiraID, "jira", nil)
	memStore.registerConnection(connSlack, defaultBucket.ID)
	memStore.registerConnection(connJira, defaultBucket.ID)
	memStore.resolved[defaultBucket.ID.String()+"|slack|slack_oauth|victim_slack"] = store.ExecutionTokenBinding{
		ServiceID: slackID, AuthName: "slack_oauth", AuthConnectionID: connSlack,
	}
	memStore.resolved[defaultBucket.ID.String()+"|jira|jira_oauth|victim_jira"] = store.ExecutionTokenBinding{
		ServiceID: jiraID, AuthName: "jira_oauth", AuthConnectionID: connJira,
	}

	dynamicGrant, err := grantStore.CreateExecutionGrant(context.Background(), store.CreateExecutionGrantParams{
		Grant: store.ExecutionGrant{
			Name:              "dynamic-grant",
			ApprovalStatus:    store.ExecutionGrantApproved,
			DefaultBucketID:   &defaultBucket.ID,
			AllowedOperations: []string{"acme-billing:getInvoice", "slack:postMessage"},
			AllowedTransports: []string{"runtime", "mcp"},
			BindingMode:       store.ExecutionTokenBindingDynamic,
			ActorMode:         store.ExecutionGrantActorNone,
			DefaultTTLSec:     900,
			MaxTTLSec:         3600,
			AllowStaticTokens: true,
			CanDelegate:       true,
		},
	})
	if err != nil {
		t.Fatalf("seed dynamicGrant: %v", err)
	}

	validator := auth.NewExecutionTokenValidator(memStore)
	router := chi.NewRouter()
	MountExecutionGrantControlRoutes(router, ExecutionGrantControlDeps{Store: grantStore})
	MountExecutionTokenControlRoutes(router, memStore, memStore)
	MountExecutionTokenRuntimeRoutes(router, memStore, validator)
	// Mount Engine GraphQL so control-plane token inspection runs over /engine/graphql.
	if err := MountMCPGraphQLRoute(router, nil, grantStore, nil, nil, nil, "", nil, nil); err != nil {
		t.Fatalf("MountMCPGraphQLRoute: %v", err)
	}

	// Mint a delegable dynamic root token covering acme-billing and slack (NOT jira) via Grant static token route.
	createRec := httptest.NewRecorder()
	router.ServeHTTP(createRec, withGrantTokenControlActor(httptest.NewRequest(http.MethodPost, "/v1/grants/"+dynamicGrant.ID.String()+"/tokens", strings.NewReader(`{
		"name": "dynamic-root",
		"expires_in": 3600
	}`)), defaultBucket.ID))
	// Dynamic root issuance must succeed before running cross-service probes.
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create dynamic root = %d, body=%s", createRec.Code, createRec.Body.String())
	}
	var rootResp ExecutionTokenResponse
	if err := json.Unmarshal(createRec.Body.Bytes(), &rootResp); err != nil {
		t.Fatalf("decode dynamic root: %v", err)
	}
	memStore.resetResolveCalls()

	// Probe A: child narrows allow to acme-billing only, then probes slack end_user_ref (existing vs nonexistent).
	for _, user := range []string{"victim_slack", "no_such_user"} {
		req := httptest.NewRequest(http.MethodPost, "/v1/tokens/substitute", strings.NewReader(`{
			"name": "probe-slack-`+user+`",
			"allow": ["acme-billing:getInvoice"],
			"transports": ["mcp"],
			"bindings": [{"service": "slack", "auth_name": "slack_oauth", "end_user_ref": "`+user+`"}],
			"expires_in": 300
		}`))
		req.Header.Set("Authorization", "Bearer "+rootResp.Token)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		// Rejecting unauthorized-service binding before DB lookup must return 403 token_narrowing_violation.
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "token_narrowing_violation") {
			t.Fatalf("cross-service probe (%s) = %d / %s, want 403 token_narrowing_violation", user, rec.Code, rec.Body.String())
		}
	}

	// Probe B: request widens allow to ungranted jira AND passes jira binding — scope validation rejects BEFORE DB lookup.
	jiraReq := httptest.NewRequest(http.MethodPost, "/v1/tokens/substitute", strings.NewReader(`{
		"name": "probe-jira",
		"allow": ["jira:listIssues"],
		"transports": ["mcp"],
		"bindings": [{"service": "jira", "auth_name": "jira_oauth", "end_user_ref": "victim_jira"}],
		"expires_in": 300
	}`))
	jiraReq.Header.Set("Authorization", "Bearer "+rootResp.Token)
	jiraRec := httptest.NewRecorder()
	router.ServeHTTP(jiraRec, jiraReq)
	// Invalid scope must reject with 403 token_narrowing_violation before touching ResolveBinding.
	if jiraRec.Code != http.StatusForbidden || !strings.Contains(jiraRec.Body.String(), "token_narrowing_violation") {
		t.Fatalf("ungranted jira probe = %d / %s, want 403 token_narrowing_violation", jiraRec.Code, jiraRec.Body.String())
	}

	// Probe C: UUID service_id for slack while child allow only grants acme-billing must also reject before ResolveBinding.
	uuidProbeReq := httptest.NewRequest(http.MethodPost, "/v1/tokens/substitute", strings.NewReader(`{
		"name": "probe-slack-uuid",
		"allow": ["acme-billing:getInvoice"],
		"transports": ["mcp"],
		"bindings": [{"service_id": "`+slackID.String()+`", "auth_name": "slack_oauth", "end_user_ref": "victim_slack"}],
		"expires_in": 300
	}`))
	uuidProbeReq.Header.Set("Authorization", "Bearer "+rootResp.Token)
	uuidProbeRec := httptest.NewRecorder()
	router.ServeHTTP(uuidProbeRec, uuidProbeReq)
	// UUID service_id outside child allow scope must reject with 403 token_narrowing_violation.
	if uuidProbeRec.Code != http.StatusForbidden || !strings.Contains(uuidProbeRec.Body.String(), "token_narrowing_violation") {
		t.Fatalf("UUID cross-service probe = %d / %s, want 403 token_narrowing_violation", uuidProbeRec.Code, uuidProbeRec.Body.String())
	}

	// Assert zero ResolveBinding calls occurred across all unauthorized-service probes.
	if calls := memStore.getResolveCalls(); calls != 0 {
		t.Fatalf("ResolveBinding called %d times on unauthorized-service probes, want 0", calls)
	}
}
