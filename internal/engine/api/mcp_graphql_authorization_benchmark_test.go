package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/graphql-go/graphql"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
)

const graphQLPreflightDatabaseQueryLimit = 1

type graphQLPreflightStore struct {
	store.Store
	familyID   uuid.UUID
	appID      uuid.UUID
	appQueries int
}

// ResolveAppFamilyAccess models the single batched app-to-family lookup during GraphQL preflight.
func (s *graphQLPreflightStore) ResolveAppFamilyAccess(_ context.Context, _ uuid.UUID, appIDs []uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	s.appQueries++
	resolved := make(map[uuid.UUID]uuid.UUID, len(appIDs))
	for _, id := range appIDs {
		// Return the seeded family ID only for the known fixture app version.
		if id == s.appID {
			resolved[id] = s.familyID
		}
	}
	return resolved, nil
}

// databaseQueries reports total store round-trips executed by GraphQL authorization preflight.
func (s *graphQLPreflightStore) databaseQueries() int {
	return s.appQueries
}

type graphQLPreflightFixture struct {
	schema      graphql.Schema
	requestBody []byte
	actor       accesscontrol.Actor
	resources   graphQLAuthorizationResources
	store       *graphQLPreflightStore
}

type graphQLTotalRequestPrincipalLoader struct {
	principal accesscontrol.ControlPrincipal
	loads     int
}

// LoadControlPrincipal returns the cached benchmark principal and tracks miss count.
func (l *graphQLTotalRequestPrincipalLoader) LoadControlPrincipal(context.Context, string) (accesscontrol.ControlPrincipal, error) {
	l.loads++
	return l.principal, nil
}

// TestGraphQLAuthorizationPreflightQueryCountIsBounded proves batched preflight stays O(1) as aliased roots grow.
func TestGraphQLAuthorizationPreflightQueryCountIsBounded(t *testing.T) {
	for _, fieldCount := range []int{1, 10, 25} {
		t.Run("fields_"+strconv.Itoa(fieldCount), func(t *testing.T) {
			fixture := newGraphQLPreflightFixture(t, fieldCount)
			request := fixture.request(t.Context())
			plan, err := authorizeEngineGraphQL(request, &fixture.schema, fixture.actor, fixture.resources, false)
			// Valid aliased app queries must pass authorization without scaling query count.
			if err != nil {
				t.Fatalf("authorize GraphQL preflight: %v", err)
			}
			if plan.rootFields != fieldCount {
				t.Fatalf("selected root fields = %d, want %d", plan.rootFields, fieldCount)
			}
			if got := fixture.databaseQueries(); got != graphQLPreflightDatabaseQueryLimit {
				t.Fatalf("database queries = %d, want bounded count %d", got, graphQLPreflightDatabaseQueryLimit)
			}
		})
	}
}

// BenchmarkAuthorizationAcceptance tracks GraphQL preflight and warm-credential total request overhead.
func BenchmarkAuthorizationAcceptance(b *testing.B) {
	for _, fieldCount := range []int{1, 10, 25} {
		name := "fields_" + strconv.Itoa(fieldCount)
		b.Run("graphql_preflight/"+name, func(b *testing.B) {
			benchmarkGraphQLPreflight(b, fieldCount)
		})
		b.Run("total_request/"+name, func(b *testing.B) {
			benchmarkGraphQLTotalRequest(b, fieldCount)
		})
	}
}

// TestGraphQLTotalRequestBenchmarkMiddlewareUsesCredentialCache proves repeated requests reuse the warm credential cache.
func TestGraphQLTotalRequestBenchmarkMiddlewareUsesCredentialCache(t *testing.T) {
	actor := benchmarkActor(t, uuid.New())
	loader, authenticator := benchmarkTotalRequestAuthenticator(t, actor, nil)
	handler := benchmarkControlActorMiddleware(authenticator, http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if _, ok := accesscontrol.ActorFromContext(request.Context()); !ok {
			t.Fatal("authenticated actor was not added to the request")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	for range 2 {
		request := httptest.NewRequest(http.MethodGet, "/engine/graphql", nil)
		request.Header.Set("X-API-Key", "fsk_benchmark_total")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusNoContent {
			t.Fatalf("response status = %d, want 204", response.Code)
		}
	}
	if loader.loads != 1 {
		t.Fatalf("principal loads = %d, want one warm load", loader.loads)
	}
}

// benchmarkGraphQLPreflight measures per-operation preflight cost for aliased roots.
func benchmarkGraphQLPreflight(b *testing.B, fieldCount int) {
	fixture := newGraphQLPreflightFixture(b, fieldCount)
	request := fixture.request(context.Background())
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := authorizeEngineGraphQL(request, &fixture.schema, fixture.actor, fixture.resources, false); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(fixture.databaseQueries())/float64(b.N), "db_queries/op")
}

// benchmarkGraphQLTotalRequest measures end-to-end GraphQL execution with warm credential caching.
func benchmarkGraphQLTotalRequest(b *testing.B, fieldCount int) {
	workspaceID, bucketID := uuid.New(), uuid.New()
	testStore := &workspaceTestStore{
		accountID:       uuid.New(),
		bucketSummaries: []store.BucketSummary{{Bucket: store.Bucket{ID: bucketID, Name: "production"}}},
	}
	schema, err := newMCPGraphQLSchema(&mockConfigStore{}, testStore, &mockVerifier{}, &mockRegistryClient{}, testMasterKey, nil, nil)
	if err != nil {
		b.Fatal(err)
	}
	var handler http.Handler = mcpGraphQLHandler(schema)
	grants := []accesscontrol.Grant{{
		Permission: accesscontrol.PermissionBucketRead,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucketID},
	}}
	actor := benchmarkActor(b, workspaceID, grants...)
	loader, authenticator := benchmarkTotalRequestAuthenticator(b, actor, grants)
	handler = benchmarkControlActorMiddleware(authenticator, handler)
	body := graphQLBucketQueryBody(b, bucketID, fieldCount)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		request := httptest.NewRequest(http.MethodPost, "/engine/graphql", strings.NewReader(string(body)))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-API-Key", "fsk_benchmark_total")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			b.Fatalf("GraphQL response status = %d: %s", response.Code, response.Body.String())
		}
	}
	b.StopTimer()
	if loader.loads != 1 {
		b.Fatalf("principal loads = %d, want one warm load", loader.loads)
	}
}

// benchmarkTotalRequestAuthenticator warms an in-memory authenticator for benchmark runs.
func benchmarkTotalRequestAuthenticator(tb testing.TB, actor accesscontrol.Actor, grants []accesscontrol.Grant) (*graphQLTotalRequestPrincipalLoader, *accesscontrol.Authenticator) {
	tb.Helper()
	loader := &graphQLTotalRequestPrincipalLoader{principal: accesscontrol.ControlPrincipal{
		AccountID: actor.AccountID, WorkspaceID: actor.WorkspaceID, SubjectID: actor.SubjectID,
		CredentialID: actor.CredentialID, Kind: accesscontrol.SubjectUser, Revision: 1,
		EffectiveGrants: grants,
	}}
	authenticator, err := accesscontrol.NewAuthenticator(loader, 1, accesscontrol.AuthenticatorOptions{})
	if err != nil {
		tb.Fatalf("create total-request authenticator: %v", err)
	}
	if _, err := authenticator.AuthenticateControlCredential(context.Background(), "fsk_benchmark_total"); err != nil {
		tb.Fatalf("warm total-request credential cache: %v", err)
	}
	return loader, authenticator
}

// benchmarkControlActorMiddleware injects the authenticated control actor before delegating.
func benchmarkControlActorMiddleware(authenticator *accesscontrol.Authenticator, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		actor, err := authenticator.AuthenticateControlCredential(request.Context(), strings.TrimSpace(request.Header.Get("X-API-Key")))
		if err != nil {
			accesscontrol.WriteAuthorizationError(w, err)
			return
		}
		next.ServeHTTP(w, request.WithContext(accesscontrol.ContextWithActor(request.Context(), actor)))
	})
}

// newGraphQLPreflightFixture constructs an authorized multi-alias app-analytics preflight fixture.
func newGraphQLPreflightFixture(tb testing.TB, fieldCount int) graphQLPreflightFixture {
	tb.Helper()
	workspaceID, appID, familyID := uuid.New(), uuid.New(), uuid.New()
	testStore := &workspaceTestStore{accountID: uuid.New()}
	schema, err := newMCPGraphQLSchema(&mockConfigStore{}, testStore, &mockVerifier{}, &mockRegistryClient{}, testMasterKey, nil, nil)
	if err != nil {
		tb.Fatalf("create benchmark schema: %v", err)
	}
	preflightStore := &graphQLPreflightStore{appID: appID, familyID: familyID}
	actor := benchmarkActor(tb, workspaceID,
		accesscontrol.Grant{Permission: accesscontrol.PermissionAppUnifiedAppRead, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: familyID}},
		accesscontrol.Grant{Permission: accesscontrol.PermissionAuditRead, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: familyID}},
	)
	return graphQLPreflightFixture{
		schema: schema, requestBody: graphQLAppAnalyticsQueryBody(tb, appID, fieldCount), actor: actor,
		resources: graphQLAuthorizationResources{store: preflightStore},
		store:     preflightStore,
	}
}

// request builds a fresh POST /engine/graphql HTTP request carrying the benchmark payload.
func (f graphQLPreflightFixture) request(ctx context.Context) *http.Request {
	request := httptest.NewRequest(http.MethodPost, "/engine/graphql", strings.NewReader(string(f.requestBody)))
	request.Header.Set("Content-Type", "application/json")
	return request.WithContext(ctx)
}

// databaseQueries delegates to the underlying preflight store counter.
func (f graphQLPreflightFixture) databaseQueries() int {
	return f.store.databaseQueries()
}

// graphQLAppAnalyticsQueryBody generates a GraphQL query with fieldCount aliased appExecutionAnalytics roots.
func graphQLAppAnalyticsQueryBody(tb testing.TB, appID uuid.UUID, fieldCount int) []byte {
	tb.Helper()
	var query strings.Builder
	query.WriteString("query {")
	for index := range fieldCount {
		query.WriteString(" field")
		query.WriteString(strconv.Itoa(index))
		query.WriteString(`: appExecutionAnalytics(app_id: "`)
		query.WriteString(appID.String())
		query.WriteString(`") { total_calls }`)
	}
	query.WriteString(" }")
	body, err := json.Marshal(map[string]string{"query": query.String()})
	if err != nil {
		tb.Fatalf("marshal app analytics request: %v", err)
	}
	return body
}

// graphQLBucketQueryBody generates a GraphQL query with fieldCount aliased bucketSummary roots.
func graphQLBucketQueryBody(tb testing.TB, bucketID uuid.UUID, fieldCount int) []byte {
	tb.Helper()
	var query strings.Builder
	query.WriteString("query {")
	for index := range fieldCount {
		query.WriteString(" field")
		query.WriteString(strconv.Itoa(index))
		query.WriteString(`: bucketSummary(bucket_id: "`)
		query.WriteString(bucketID.String())
		query.WriteString(`") { id }`)
	}
	query.WriteString(" }")
	body, err := json.Marshal(map[string]string{"query": query.String()})
	if err != nil {
		tb.Fatalf("marshal bucket request: %v", err)
	}
	return body
}

// benchmarkActor uses concrete grants so benchmark authorization matches production validation.
func benchmarkActor(tb testing.TB, workspaceID uuid.UUID, grants ...accesscontrol.Grant) accesscontrol.Actor {
	tb.Helper()
	snapshot, err := appPermissionTestSnapshot(1, grants...)
	if err != nil {
		tb.Fatalf("create authorization snapshot: %v", err)
	}
	return accesscontrol.Actor{
		AccountID: uuid.New(), WorkspaceID: workspaceID, SubjectID: uuid.New(),
		CredentialID: uuid.New(), Authorization: snapshot,
	}
}
