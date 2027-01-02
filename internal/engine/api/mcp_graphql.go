package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/google/uuid"
	"github.com/graphql-go/graphql"
	"github.com/graphql-go/handler"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/applifecycle"
	"github.com/Usefused/engine/internal/engine/managedauthclient"
	"github.com/Usefused/engine/internal/engine/oauthprovider"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
)

// This file is the Engine-native GraphQL surface for MCP server management:
// list, deploy, shared app lifecycle, and analytics. It
// exists as its own schema/endpoint (mounted at POST /engine/graphql, see
// MountMCPGraphQLRoute) rather than folded into the existing POST /graphql,
// which is a pure Registry forward-proxy (graphql_proxy.go) with no
// resolvers of its own -- adding Engine-native fields there would mean
// teaching that proxy to selectively intercept certain operations instead of
// forwarding everything, a much larger and riskier change than a second
// endpoint.
//
// Lifecycle resolvers delegate to applifecycle.Service so SDK and MCP versions
// cannot drift on deprecation or irreversible deactivation semantics.

// mcpGraphQLContextKey prevents the authenticated actor, inbound request, and
// revision sink from colliding with context values owned by other boundaries.
type mcpGraphQLContextKey string

const (
	mcpGraphQLActorContextKey mcpGraphQLContextKey = "mcp_graphql_actor"
	mcpGraphQLRequestKey      mcpGraphQLContextKey = "mcp_graphql_request"
	mcpGraphQLRevisionSinkKey mcpGraphQLContextKey = "mcp_graphql_revision_sink"
)

type authorizationRevisionSink interface {
	SetRevision(int64) bool
}

// mcpGraphQLActor is the authenticated caller, resolved once per request
// (mirroring resolveWorkspaceActor's single call per REST handler) rather
// than once per resolver -- a query touching multiple fields would otherwise
// re-validate the same API key repeatedly.
type mcpGraphQLActor struct {
	accountID uuid.UUID
}

func actorFromContext(ctx context.Context) (mcpGraphQLActor, error) {
	actor, ok := ctx.Value(mcpGraphQLActorContextKey).(mcpGraphQLActor)
	if !ok {
		return mcpGraphQLActor{}, fmt.Errorf("unauthenticated")
	}
	return actor, nil
}

func requestFromContext(ctx context.Context) *http.Request {
	r, _ := ctx.Value(mcpGraphQLRequestKey).(*http.Request)
	return r
}

// MountMCPGraphQLRoute registers the Engine-native MCP GraphQL endpoint.
func MountMCPGraphQLRoute(mux interface {
	Post(pattern string, handlerFn http.HandlerFunc)
}, configStore store.ConfigRepository, s store.Store, verifier ServiceVerifier, registryClient sandbox.RegistryClient, masterKey []byte, redirectURI string, oauthProvider OAuthProviderService, managedConnect *managedauthclient.ConnectClient, revisionSinks ...authorizationRevisionSink) error {
	schema, err := newMCPGraphQLSchema(configStore, s, verifier, registryClient, masterKey, oauthProvider, managedConnect, redirectURI)
	// Do not mount a route whose authorization policy schema could not be constructed.
	if err != nil {
		return fmt.Errorf("build mcp graphql schema: %w", err)
	}
	resources := graphQLAuthorizationResources{store: s, revisionSink: firstAuthorizationRevisionSink(revisionSinks)}
	mux.Post("/engine/graphql", mcpGraphQLHandler(schema, resources))
	return nil
}

// mcpGraphQLHandler consumes the Actor hydrated by the control middleware and
// authorizes the complete operation before graphql-go invokes any resolver.
func mcpGraphQLHandler(schema graphql.Schema, resourceResolvers ...graphQLAuthorizationResources) http.HandlerFunc {
	isDev := os.Getenv("FUSED_ENV") == "development"
	h := handler.New(&handler.Config{Schema: &schema, Pretty: isDev, GraphiQL: isDev})
	resources := firstGraphQLAuthorizationResources(resourceResolvers)

	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()

		authStart := time.Now()
		actor, ok := accesscontrol.ActorFromContext(r.Context())
		authDur := time.Since(authStart)
		// Missing actors use the common envelope before parsing any GraphQL document.
		if !ok {
			setEngineGraphQLServerTiming(w.Header(), engineGraphQLTiming{auth: authDur, total: time.Since(start)})
			accesscontrol.WriteAuthorizationError(w, accesscontrol.ErrAuthenticationRequired, r.Context())
			return
		}

		authorizationStart := time.Now()
		plan, err := authorizeEngineGraphQL(r, &schema, actor, resources, isDev)
		// Publish the exact resolved authorization plan to an outer audit
		// middleware even when authorization denies the operation.
		accesscontrol.CaptureRequiredPermissions(r.Context(), plan.requirements)
		accesscontrol.CaptureMissingPermissions(r.Context(), accesscontrol.MissingRequirements(err))
		authorizationDur := time.Since(authorizationStart)
		// Parse and policy denials must remain HTTP-level structured failures.
		if err != nil {
			setEngineGraphQLServerTiming(w.Header(), engineGraphQLTiming{auth: authDur, authorize: authorizationDur, total: time.Since(start)})
			writeEngineGraphQLAuthorizationError(w, r.Context(), err)
			return
		}
		ctx := context.WithValue(r.Context(), mcpGraphQLActorContextKey, mcpGraphQLActor{accountID: actor.AccountID})
		ctx = context.WithValue(ctx, mcpGraphQLRequestKey, r)
		if resources.revisionSink != nil {
			ctx = context.WithValue(ctx, mcpGraphQLRevisionSinkKey, resources.revisionSink)
		}
		ctx = context.WithValue(ctx, graphQLResolvedConnectionsContextKey{}, plan.resolvedConnections)
		// One auth-config cache per HTTP request so workspaceServices and
		// workspaceServicePage (or any future field needing the same
		// per-service auth options) share a single batched Registry call
		// instead of one each -- see fetchWorkspaceServiceAuthOptions.
		ctx = context.WithValue(ctx, mcpGraphQLAuthConfigCacheKey{}, newAuthConfigCache())

		execStart := time.Now()
		bw := newBufferedResponseWriter()
		h.ServeHTTP(bw, r.WithContext(ctx))
		execDur := time.Since(execStart)
		setEngineGraphQLServerTiming(bw.Header(), engineGraphQLTiming{
			auth:      authDur,
			authorize: authorizationDur,
			execute:   execDur,
			total:     time.Since(start),
		})
		bw.flushTo(w)
	}
}

func firstAuthorizationRevisionSink(values []authorizationRevisionSink) authorizationRevisionSink {
	if len(values) == 0 {
		return nil
	}
	return values[0]
}

type engineGraphQLTiming struct {
	auth      time.Duration
	authorize time.Duration
	execute   time.Duration
	total     time.Duration
}

func setEngineGraphQLServerTiming(header http.Header, timing engineGraphQLTiming) {
	parts := []string{serverTimingMetric("engine_auth", timing.auth)}
	if timing.authorize > 0 {
		parts = append(parts, serverTimingMetric("engine_authz", timing.authorize))
	}
	if timing.execute > 0 {
		parts = append(parts, serverTimingMetric("engine_graphql", timing.execute))
	}
	parts = append(parts, serverTimingMetric("engine_total", timing.total))
	header.Set("Server-Timing", strings.Join(parts, ", "))
}

// authorizeEngineGraphQL resolves trusted app identity before enforcing and auditing concrete permissions.
func authorizeEngineGraphQL(r *http.Request, schema *graphql.Schema, actor accesscontrol.Actor, resources graphQLAuthorizationResources, allowIntrospection bool) (graphQLAuthorizationPlan, error) {
	ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.graphql.authorization")
	defer span.End()
	body, err := readAndRestoreBody(r)
	if err != nil {
		recordGraphQLAuthorizationSpan(span, graphQLAuthorizationPlan{}, "invalid")
		return graphQLAuthorizationPlan{}, fmt.Errorf("%w: read body", errInvalidGraphQLRequest)
	}
	plan, err := buildGraphQLAuthorizationPlanWithOptions(schema, body, actor.WorkspaceID, allowIntrospection)
	if err == nil {
		if limitErr := accesscontrol.ValidateAuditableRequirementCount(plan.requirements); limitErr != nil {
			err = fmt.Errorf("%w: %v", errInvalidGraphQLRequest, limitErr)
		}
	}
	if err == nil {
		// Static gates run before resource lookups so an obviously unauthorized
		// deployment cannot probe bucket names or trigger Registry resolution.
		err = authorizeGraphQLPlan(ctx, actor, plan)
	}
	if err == nil {
		err = resolveDynamicGraphQLResources(ctx, &plan, resources, actor.AccountID)
		// Capture only resolved permissions so audit and denial output identify the app type.
		if err == nil {
			plan.requirements, err = accesscontrol.ResolveAppRequirements(ctx, actor, plan.requirements)
		}
	}
	if err == nil {
		if limitErr := accesscontrol.ValidateAuditableRequirementCount(plan.requirements); limitErr != nil {
			err = fmt.Errorf("%w: %v", errInvalidGraphQLRequest, limitErr)
		}
	}
	if err == nil {
		err = authorizeGraphQLPlan(ctx, actor, plan)
	}
	outcome := "allowed"
	if err != nil {
		outcome = "denied"
	}
	recordGraphQLAuthorizationSpan(span, plan, outcome)
	return plan, err
}

// resolveDynamicGraphQLResources resolves exact connection and app family resource IDs prior to authorization checks.
func resolveDynamicGraphQLResources(ctx context.Context, plan *graphQLAuthorizationPlan, resources graphQLAuthorizationResources, accountID uuid.UUID) error {
	connectionRequirements, connections, err := resources.resolveConnections(ctx, plan.connections)
	// Stop before authorization if referenced connections cannot be resolved.
	if err != nil {
		return err
	}
	appRequirements, err := resources.resolveApps(ctx, accountID, plan.apps)
	// Stop before authorization if referenced app versions cannot be resolved to their family boundary.
	if err != nil {
		return err
	}
	plan.mergeRequirements(connectionRequirements)
	plan.mergeRequirements(appRequirements)
	plan.resolvedConnections = connections
	return nil
}

func firstGraphQLAuthorizationResources(values []graphQLAuthorizationResources) graphQLAuthorizationResources {
	if len(values) == 0 {
		return graphQLAuthorizationResources{}
	}
	return values[0]
}

// authorizeGraphQLPlan separates collection discovery gates from exact resource mutation authority.
func authorizeGraphQLPlan(ctx context.Context, actor accesscontrol.Actor, plan graphQLAuthorizationPlan) error {
	// A delegated OAuth token's scope is drawn from the same permission
	// catalogue as every other grant, so a permission check alone cannot
	// exclude it from fields that must stay unreachable regardless of scope.
	if plan.excludesDelegatedClient && oauthprovider.IsOAuthClientActor(actor) {
		return accesscontrol.ErrPolicyDenied
	}
	authorizer := accesscontrol.SnapshotAuthorizer{}
	if err := authorizer.CheckAll(ctx, actor, plan.requirements...); err != nil {
		return err
	}
	for _, request := range plan.scopes {
		// Discovery authority and matching rows are distinct: a narrow scope may own an empty catalogue.
		if accesscontrol.IsAppAction(request.permission) {
			// Absent discovery grants deny the query even when its result would be empty.
			if !accesscontrol.HasAnyAppPermission(actor, request.permission, request.resource) {
				return accesscontrol.ErrPolicyDenied
			}
			continue
		}
		scope, err := authorizer.Scope(ctx, actor, request.permission, request.resource)
		if err != nil {
			return err
		}
		if !scope.All && len(scope.IDs) == 0 {
			return &accesscontrol.PermissionDeniedError{Missing: []accesscontrol.Requirement{{
				Permission: request.permission,
				Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: actor.WorkspaceID},
			}}}
		}
	}
	return nil
}

func recordGraphQLAuthorizationSpan(span trace.Span, plan graphQLAuthorizationPlan, outcome string) {
	span.SetAttributes(
		attribute.String("engine.authorization.outcome", outcome),
		attribute.Int("engine.authorization.requirements", len(plan.requirements)),
		attribute.Int("engine.graphql.root_fields", plan.rootFields),
	)
}

// writeEngineGraphQLAuthorizationError separates malformed documents from
// authenticated policy denials while retaining the common Engine envelope.
func writeEngineGraphQLAuthorizationError(w http.ResponseWriter, ctx context.Context, err error) {
	// Malformed GraphQL cannot be classified as an authorization denial.
	if errors.Is(err, errInvalidGraphQLRequest) {
		writeControlAPIError(w, ctx, http.StatusBadRequest, "invalid_graphql_request", "The GraphQL request is invalid.", "Correct the GraphQL document and retry.")
		return
	}
	accesscontrol.WriteAuthorizationError(w, err, ctx)
}

// newMCPGraphQLSchema wires authorized Engine reads and mutations to their shared dependencies.
func newMCPGraphQLSchema(configStore store.ConfigRepository, s store.Store, verifier ServiceVerifier, registryClient sandbox.RegistryClient, masterKey []byte, oauthProvider OAuthProviderService, managedConnect *managedauthclient.ConnectClient, redirectURIs ...string) (graphql.Schema, error) {
	publicInsightReader := newPublicInsightReader(registryClient)
	query := graphql.NewObject(graphql.ObjectConfig{
		// EngineQuery owns Engine-local workspace, bucket, connection, RBAC, audit,
		// analytics, and Capability App catalogue reads.
		Name: "EngineQuery",
		Fields: graphql.Fields{
			"currentActorAccess":          currentActorAccessGraphQLField(),
			"app":                         appGraphQLField(s),
			"apps":                        appsGraphQLField(s),
			"appFamilies":                 appFamiliesGraphQLField(s),
			"appVersions":                 appVersionsGraphQLField(s),
			"appServices":                 appServicesGraphQLField(s),
			"accessExplanation":           accessExplanationGraphQLField(s),
			"auditEvents":                 auditEventsGraphQLField(s),
			"appBuildSelectors":           appBuildSelectorsGraphQLField(s),
			"appOwningTeams":              appOwningTeamsGraphQLField(s),
			"users":                       usersGraphQLField(s),
			"user":                        userGraphQLField(s),
			"userEffectiveAccess":         userEffectiveAccessGraphQLField(s),
			"teamMembers":                 teamMembersGraphQLField(s),
			"teams":                       teamsGraphQLField(s),
			"team":                        teamGraphQLField(s),
			"operationGrants":             operationGrantsGraphQLField(s),
			"operationGrantImpact":        operationGrantImpactGraphQLField(s),
			"workspaceShares":             workspaceSharesGraphQLField(s),
			"bucketReference":             bucketReferenceGraphQLField(s),
			"serviceReference":            serviceReferenceGraphQLField(s),
			"appReference":                appReferenceGraphQLField(s),
			"appFamilyReference":          appFamilyReferenceGraphQLField(s),
			"workspaceConnectionProfile":  workspaceConnectionProfileGraphQLField(s),
			"workspaceConnectionProfiles": workspaceConnectionProfilesGraphQLField(s),
			"bucketSummaries":             bucketSummariesGraphQLField(s),
			"bucketSummary":               bucketSummaryGraphQLField(s),
			"bucketSummaryPage":           bucketSummaryPageGraphQLField(s),
			"bucketConnectSummary":        bucketConnectSummaryGraphQLField(s),
			"workspaceServices":           workspaceServicesGraphQLField(s, verifier),
			"workspaceServiceIds":         workspaceServiceIDsGraphQLField(s),
			"workspaceServicePage":        workspaceServicePageGraphQLField(s, verifier),
			"webhookEvents":               webhookEventsGraphQLField(s),
			"webhookAnalytics":            webhookAnalyticsGraphQLField(s),
			"engineExecutionEvents":       engineExecutionEventsGraphQLField(s),
			"appExecutionEvents":          appExecutionEventsGraphQLField(s),
			"appExecutionAnalytics":       appExecutionAnalyticsGraphQLField(s),
			"engineExecutionAnalytics":    engineExecutionAnalyticsGraphQLField(s),
			"workspaceExecutionAnalytics": workspaceExecutionAnalyticsGraphQLField(s),
			"executionLog":                executionLogGraphQLField(s),
			"executionLogPayload":         executionLogPayloadGraphQLField(s),
			"grantExecutionAnalytics":     grantExecutionAnalyticsGraphQLField(s),
			"grantExecutionLogs":          grantExecutionLogsGraphQLField(s),
			"publicServiceInsights":       publicServiceInsightsGraphQLField(s, publicInsightReader),
			"serviceConsumers":            serviceConsumersGraphQLField(s),
			"workspaceNotifications":      workspaceNotificationsGraphQLField(configStore, s, registryClient),
			"bucketServicePage":           bucketServicePageGraphQLField(s, verifier),
			"bucketValues":                bucketValuesGraphQLField(s),
			"bucketValuePage":             bucketValuePageGraphQLField(s),
			"secretMetas":                 secretMetasGraphQLField(s, verifier),
			"secretMetaPage":              secretMetaPageGraphQLField(s, verifier),
			"authConnections":             authConnectionsGraphQLField(s),
			"authConnectionPage":          authConnectionPageGraphQLField(s),
			"connectionResources":         connectionResourcesGraphQLField(s),
			"oauthClients":                oauthClientsGraphQLField(oauthProvider),
			"oauthScopeCatalog":           oauthScopeCatalogGraphQLField(),
			"executionGrants":             executionGrantsGraphQLField(s),
			"executionGrant":              executionGrantGraphQLField(s),
			"executionGrantTokens":        executionGrantTokensGraphQLField(s),
			"executionGrantApprovals":     executionGrantApprovalsGraphQLField(s),
			"oidcProviders":               oidcProvidersGraphQLField(s),
			"oidcProvider":                oidcProviderGraphQLField(s),
			"signingKeys":                 signingKeysGraphQLField(s),
			"workspaceServiceOwner":       workspaceServiceOwnerGraphQLField(s),
			"publishedServices":           publishedServicesGraphQLField(s),
			"publishedService":            publishedServiceGraphQLField(s),
		},
	})
	mutation := graphql.NewObject(graphql.ObjectConfig{
		Name: "EngineMutation",
		Fields: graphql.Fields{
			"createUser":                        createUserGraphQLField(s),
			"updateUser":                        updateUserGraphQLField(s),
			"suspendUser":                       suspendUserGraphQLField(s),
			"reactivateUser":                    reactivateUserGraphQLField(s),
			"addTeamMember":                     addTeamMemberGraphQLField(s),
			"removeTeamMember":                  removeTeamMemberGraphQLField(s),
			"issueUserCredential":               issueUserCredentialGraphQLField(s),
			"revokeUserCredential":              revokeUserCredentialGraphQLField(s),
			"createTeam":                        createTeamGraphQLField(s),
			"updateTeam":                        updateTeamGraphQLField(s),
			"archiveTeam":                       archiveTeamGraphQLField(s),
			"setTeamWorkspaceRole":              setTeamWorkspaceRoleGraphQLField(s),
			"grantTeamServiceAccess":            grantTeamServiceAccessGraphQLField(s),
			"revokeTeamServiceAccess":           revokeTeamServiceAccessGraphQLField(s),
			"grantTeamBucketAccess":             grantTeamBucketAccessGraphQLField(s),
			"revokeTeamBucketAccess":            revokeTeamBucketAccessGraphQLField(s),
			"grantTeamAppAccess":                grantTeamAppAccessGraphQLField(s),
			"revokeTeamAppAccess":               revokeTeamAppAccessGraphQLField(s),
			"grantOperationAccess":              grantOperationAccessGraphQLField(s),
			"revokeOperationAccess":             revokeOperationAccessGraphQLField(s),
			"grantWorkspaceBucketAccess":        grantWorkspaceBucketAccessGraphQLField(s),
			"revokeWorkspaceBucketAccess":       revokeWorkspaceBucketAccessGraphQLField(s),
			"grantWorkspaceAppAccess":           grantWorkspaceAppAccessGraphQLField(s),
			"revokeWorkspaceAppAccess":          revokeWorkspaceAppAccessGraphQLField(s),
			"setWorkspaceConnectionProfile":     setWorkspaceConnectionProfileGraphQLField(s, verifier, registryClient),
			"resetWorkspaceConnectionProfile":   resetWorkspaceConnectionProfileGraphQLField(s),
			"updateWorkspaceNotificationStatus": updateWorkspaceNotificationStatusGraphQLField(configStore),
			"deprecateApp":                      deprecateAppGraphQLField(s),
			"undeprecateApp":                    undeprecateAppGraphQLField(s),
			"deactivateApp":                     deactivateAppGraphQLField(s),
			"upsertSecrets":                     upsertSecretsGraphQLField(s, masterKey),
			"deleteSecrets":                     deleteSecretsGraphQLField(s),
			"startConnectSession":               startConnectSessionGraphQLField(s, verifier, masterKey, managedConnect, firstRedirectURI(redirectURIs)),
			"deleteAuthConnection":              deleteAuthConnectionGraphQLField(s),
			"setDefaultConnectionResource":      setDefaultConnectionResourceGraphQLField(s),
			"rediscoverConnectionResources":     rediscoverConnectionResourcesGraphQLField(s, verifier, masterKey),
			"refreshMissingServiceContracts":    refreshMissingServiceContractsGraphQLField(s, registryBatchRuntimeContractFetcher(registryClient)),
			"createOAuthClient":                 createOAuthClientGraphQLField(oauthProvider),
			"revokeOAuthClient":                 revokeOAuthClientGraphQLField(oauthProvider),
		},
	})
	schema, err := graphql.NewSchema(graphql.SchemaConfig{Query: query, Mutation: mutation})
	if err != nil {
		return graphql.Schema{}, err
	}
	if err := validateGraphQLAuthorizationPolicy(&schema, engineGraphQLPolicy); err != nil {
		return graphql.Schema{}, err
	}
	return schema, nil
}

func registryBatchRuntimeContractFetcher(registryClient sandbox.RegistryClient) BatchRuntimeContractFetcher {
	fetcher, _ := registryClient.(BatchRuntimeContractFetcher)
	return fetcher
}

// graphQLAuthorizedScope resolves the caller's authorized resource scope for collection queries.
func graphQLAuthorizedScope(ctx context.Context, permission accesscontrol.Permission, resource accesscontrol.ResourceType) (accesscontrol.AuthorizedScope, error) {
	actor, ok := accesscontrol.ActorFromContext(ctx)
	// Require an authenticated actor before computing any resource scope.
	if !ok {
		return accesscontrol.AuthorizedScope{}, accesscontrol.ErrAuthenticationRequired
	}
	return (accesscontrol.SnapshotAuthorizer{}).Scope(ctx, actor, permission, resource)
}

const mcpGraphQLTimeFormat = "2006-01-02T15:04:05Z07:00"

func formatOptionalTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format(mcpGraphQLTimeFormat)
}

func optionalGraphQLUUIDValue(value uuid.UUID) interface{} {
	if value == uuid.Nil {
		return nil
	}
	return value.String()
}

// appLifecycleMutationField builds a traced GraphQL boolean mutation that
// resolves the authenticated actor and target app before running a lifecycle transition.
func appLifecycleMutationField(
	s store.Store,
	args graphql.FieldConfigArgument,
	spanName, errPrefix, outcome string,
	prepare func(graphql.ResolveParams) (func(context.Context, accesscontrol.Actor, *store.App) error, error),
) *graphql.Field {
	return &graphql.Field{
		Type: graphql.Boolean,
		Args: args,
		Resolve: func(p graphql.ResolveParams) (interface{}, error) {
			actor, app, err := appLifecycleGraphQLTarget(p, s)
			// Authentication and target app lookup must succeed before opening a mutation span.
			if err != nil {
				return nil, err
			}
			apply, err := prepare(p)
			// Reject malformed mutation arguments before invoking lifecycle state changes.
			if err != nil {
				return nil, err
			}
			ctx, span := otel.Tracer("engine").Start(p.Context, spanName)
			defer span.End()
			span.SetAttributes(attribute.String("actor.type", string(actor.Kind)), attribute.String("app.id", app.AppID.String()))
			// Record span failure metadata and preserve the operation prefix on transition errors.
			if err := apply(ctx, actor, app); err != nil {
				recordAppLifecycleGraphQLError(span, err)
				return nil, fmt.Errorf("%s: %w", errPrefix, err)
			}
			span.SetAttributes(attribute.String("outcome", outcome))
			return true, nil
		},
	}
}

// deprecateAppGraphQLField marks an app as deprecated with an operator message and optional deactivation date.
func deprecateAppGraphQLField(s store.Store) *graphql.Field {
	return appLifecycleMutationField(
		s,
		graphql.FieldConfigArgument{
			"app_id":                  &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.String)},
			"message":                 &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.String)},
			"planned_deactivation_at": &graphql.ArgumentConfig{Type: graphql.String},
		},
		"engine.graphql.app.deprecate",
		"deprecate app",
		"deprecated",
		func(p graphql.ResolveParams) (func(context.Context, accesscontrol.Actor, *store.App) error, error) {
			message := strings.TrimSpace(p.Args["message"].(string))
			// A deprecation notice must give downstream consumers actionable guidance.
			if message == "" {
				return nil, errors.New("message is required")
			}
			plannedAt, err := optionalGraphQLTime(p.Args["planned_deactivation_at"])
			// Reject unparseable deactivation timestamps before mutating app state.
			if err != nil {
				return nil, err
			}
			return func(ctx context.Context, _ accesscontrol.Actor, app *store.App) error {
				return applifecycle.New(s).Deprecate(ctx, app.AppID, message, plannedAt)
			}, nil
		},
	)
}

// undeprecateAppGraphQLField restores a deprecated app back to active status.
func undeprecateAppGraphQLField(s store.Store) *graphql.Field {
	return appLifecycleMutationField(
		s,
		graphql.FieldConfigArgument{"app_id": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.String)}},
		"engine.graphql.app.undeprecate",
		"undeprecate app",
		"active",
		func(graphql.ResolveParams) (func(context.Context, accesscontrol.Actor, *store.App) error, error) {
			return func(ctx context.Context, _ accesscontrol.Actor, app *store.App) error {
				return applifecycle.New(s).Undeprecate(ctx, app.AppID)
			}, nil
		},
	)
}

// deactivateAppGraphQLField deactivates an immutable Capability App version.
func deactivateAppGraphQLField(s store.Store) *graphql.Field {
	return appLifecycleMutationField(
		s,
		graphql.FieldConfigArgument{"app_id": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.String)}},
		"engine.graphql.app.deactivate",
		"deactivate app",
		"deactivated",
		func(graphql.ResolveParams) (func(context.Context, accesscontrol.Actor, *store.App) error, error) {
			return func(ctx context.Context, actor accesscontrol.Actor, app *store.App) error {
				return applifecycle.New(s).Deactivate(ctx, app.AppID, actor.SubjectID)
			}, nil
		},
	)
}

func recordAppLifecycleGraphQLError(span trace.Span, err error) {
	span.SetAttributes(attribute.String("outcome", "failed"))
	span.RecordError(err)
	span.SetStatus(codes.Error, "app lifecycle mutation failed")
}

func appLifecycleGraphQLTarget(p graphql.ResolveParams, s store.Store) (accesscontrol.Actor, *store.App, error) {
	actor, ok := accesscontrol.ActorFromContext(p.Context)
	if !ok {
		return accesscontrol.Actor{}, nil, accesscontrol.ErrAuthenticationRequired
	}
	appID, err := uuid.Parse(p.Args["app_id"].(string))
	if err != nil {
		return accesscontrol.Actor{}, nil, errors.New("invalid app_id")
	}
	app, err := appOwnedBy(p.Context, s, actor.AccountID, appID)
	return actor, app, err
}

func optionalGraphQLTime(value interface{}) (*time.Time, error) {
	text, _ := value.(string)
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return nil, errors.New("planned_deactivation_at must be RFC3339")
	}
	return &parsed, nil
}
