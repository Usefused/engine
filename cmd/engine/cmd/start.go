package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/joho/godotenv"
	"github.com/nats-io/nats.go"
	"github.com/spf13/cobra"

	backend "github.com/Usefused/engine"
	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/api"
	"github.com/Usefused/engine/internal/engine/apptokeninvalidation"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/authevent"
	"github.com/Usefused/engine/internal/engine/bridgehost"
	"github.com/Usefused/engine/internal/engine/browserauth"
	"github.com/Usefused/engine/internal/engine/cliauth"
	"github.com/Usefused/engine/internal/engine/connectauth"
	entitlementpkg "github.com/Usefused/engine/internal/engine/entitlement"
	"github.com/Usefused/engine/internal/engine/executionevent"
	enginev1 "github.com/Usefused/engine/internal/engine/grpc/v1"
	"github.com/Usefused/engine/internal/engine/managedauth"
	"github.com/Usefused/engine/internal/engine/managedauthbroker"
	"github.com/Usefused/engine/internal/engine/managedauthclient"
	"github.com/Usefused/engine/internal/engine/mcpskill"
	enginemiddleware "github.com/Usefused/engine/internal/engine/middleware"
	"github.com/Usefused/engine/internal/engine/oauthprovider"
	"github.com/Usefused/engine/internal/engine/ratelimitcoordinator"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/engine/webhookrelay"
	"github.com/Usefused/engine/internal/engine/webhookstream"
	"github.com/Usefused/engine/internal/engine/worker"
	"github.com/Usefused/engine/internal/shared/config"
	"github.com/Usefused/engine/internal/shared/db"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/observability"
	"github.com/Usefused/engine/internal/shared/ratelimitpolicy"
	bridgev1 "github.com/Usefused/engine/pkg/bridge/v1"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/grpc"
)

var (
	port        string
	grpcHost    string
	grpcPort    string
	webhookPort string
	licenseKey  string
	environment string
)

// healthResponse is the /health endpoint's JSON shape. Environment is a pure
// observability/UX label (Task 8) so the CLI can print a "you're talking to
// production" warning before a destructive workspace apply.
type healthResponse struct {
	Status                string `json:"status"`
	Plane                 string `json:"plane"`
	Environment           string `json:"environment"`
	UnifiedAppWorkerReady bool   `json:"unified_app_worker_ready"`
}

var startCmd = &cobra.Command{
	Use:   "start",
	Short: "Start the Fused Engine",
	Run: func(cmd *cobra.Command, args []string) {
		// Purely an observability/UX label (Task 8) -- mirrors the
		// license-key precedent above, letting the shared observability
		// package (and anything else) just read FUSED_ENGINE_ENVIRONMENT
		// directly instead of threading a parameter through every Init
		// call. Only overrides the env var when --environment is
		// explicitly passed, so leaving it unset preserves whatever
		// FUSED_ENGINE_ENVIRONMENT (or the "production" default) already
		// resolves to.
		if cmd.Flags().Changed("environment") {
			os.Setenv(observability.EngineEnvironmentEnvVar, environment)
		}
		runEngine(cmd)
	},
}

// init registers only runtime controls owned by Engine; UI origin selection is
// absent because the bundled UI is served from this same HTTP listener.
func init() {
	RootCmd.AddCommand(startCmd)
	startCmd.Flags().StringVar(&port, "port", "8081", "HTTP port for API and UI")
	startCmd.Flags().StringVar(&grpcHost, "grpc-host", "127.0.0.1", "gRPC listen host")
	startCmd.Flags().StringVar(&grpcPort, "grpc-port", "50051", "gRPC port for SDK connections")
	startCmd.Flags().StringVar(&webhookPort, "webhook-port", "", "Dedicated HTTP port for Webhook Ingress (optional)")
	startCmd.Flags().StringVar(&licenseKey, "license-key", "", "License Key for Registry handshake")
	startCmd.Flags().StringVar(&environment, "environment", "", "Deployment environment label (e.g. production, staging) -- attached to OTel traces/logs/metrics and echoed on /health (overrides FUSED_ENGINE_ENVIRONMENT env var when set; defaults to \"production\")")
}

// runEngine assembles one process-wide dependency graph before accepting HTTP, gRPC, or background work.
func runEngine(cmd *cobra.Command) {
	licenseSources := loadEngineEnv()
	licenseSources.Flag = licenseKey

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Configuration must precede telemetry because YAML remains the fallback OTLP destination.
	cfg := loadEngineConfiguration(ctx, licenseSources)
	// YAML fills process settings once; all existing consumers continue to read os.Getenv.
	if err := cfg.ExportEnvironment(); err != nil {
		slog.ErrorContext(ctx, "Invalid Engine environment configuration", slog.Any("error", err))
		os.Exit(1)
	}
	listeners, listenerErr := resolveListenerFlags(cmd, config.ResolveServerConfig(config.ServerConfig{HTTPPort: "8081", GRPCHost: "127.0.0.1", GRPCPort: "50051"}))
	// Reject invalid listener settings before opening any dependencies.
	if listenerErr != nil {
		slog.ErrorContext(ctx, "Invalid Engine listener configuration", slog.Any("error", listenerErr))
		os.Exit(1)
	}
	port, grpcHost, grpcPort, webhookPort = listeners.HTTPPort, listeners.GRPCHost, listeners.GRPCPort, listeners.WebhookPort

	observability.InitLogs(ctx, cfg.Observability.OTELTarget)
	defer closeEngineLogs()
	observability.Init(ctx, cfg.Observability.OTELTarget)
	defer observability.Close()
	observability.InitMetrics(ctx, cfg.Observability.OTELTarget)
	defer observability.CloseMetrics(ctx)

	cfg, database, natsClient, rateLimitKV := initDependencies(ctx, cfg)
	defer database.Close()
	defer natsClient.Close()

	applyEngineOverrides(cfg)
	recordEngineLicenseResolution(ctx, cfg.Engine.LicenseKeySource)
	envLicense := requireRegistryLicense(ctx)

	// ─── Engine Bootstrap ───
	postgresStore := store.NewPostgresStore(database, store.WithExecutionResultRetentionDays(cfg.Engine.ExecutionResultRetentionDays))
	masterKey := loadMasterKey(ctx)
	connectRedirectURI, err := configuredConnectRedirectURI(cfg.Engine.PublicURL)
	// A configured public identity must be safe because request hosts never participate in OAuth redirects.
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: Engine public URL is invalid", slog.String("error_code", "engine_public_url_invalid"))
		os.Exit(1)
	}
	if err := runLegacyConnectConfigCutover(ctx, postgresStore, masterKey); err != nil {
		// Connect and refresh cannot start while application credentials have competing storage paths.
		slog.ErrorContext(ctx, "FATAL: OAuth application credential cutover failed", slog.String("error_code", "oauth_application_credential_cutover_failed"))
		os.Exit(1)
	}
	webhookStreams := webhookstream.NewRegistry()
	lifecycleInvalidator := &runtimeLifecycleInvalidator{streams: webhookStreams}
	engineStore := store.NewCachedStoreWithAppRuntimeInvalidator(postgresStore, natsClient, lifecycleInvalidator)
	tokenValidator := auth.NewTokenValidator(engineStore)
	lifecycleInvalidator.tokens.Store(tokenValidator)
	runtimeTokenInvalidator := apptokeninvalidation.NewFanoutInvalidator(
		tokenValidator, sandbox.MCPSessionTokenInvalidator{}, webhookStreams,
	)
	tokenRevoker, err := apptokeninvalidation.NewService(
		engineStore, runtimeTokenInvalidator, apptokeninvalidation.NewPublisher(natsClient),
	)
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: Failed to initialize app-token invalidation", slog.String("error_code", "app_token_invalidation_init_failed"))
		os.Exit(1)
	}
	rateLimits := requireProviderRateLimitCoordinator(ctx, rateLimitKV, postgresStore)
	defer func() { _ = rateLimits.Close() }()
	var stopOperationCache func()
	defer func() {
		// Drain operation-cache NATS subscriptions and background SWR refreshes after runtime workers stop
		// and before rate-limit, NATS, and PostgreSQL dependencies close.
		if stopOperationCache != nil {
			stopOperationCache()
		}
	}()
	cloudRegistryEndpoint := cfg.Engine.EffectiveCloudRegistryEndpoint()
	registryClient := sandbox.NewHTTPRegistryClient(cloudRegistryEndpoint, envLicense)
	// Custom chat credentials stay in Engine. Cloud must skip optional AI instead of spending credits behind that configuration.
	registryClient.SkipOptionalAI = strings.TrimSpace(cfg.Engine.AI.Gateway.BaseURL) != ""
	if err := configureRegistryEngineIdentity(ctx, engineStore, registryClient); err != nil {
		slog.ErrorContext(ctx, "FATAL: Failed to configure Engine installation identity", slog.Any("error", err))
		os.Exit(1)
	}

	entitlement, authorizationRevision, managedAuthBrokerURL := bootstrapRegistryIdentity(ctx, engineStore, registryClient, envLicense)
	// Load the persisted entitlement into the in-memory cache so runtime limit checks
	// (sandbox concurrency, bucket creation, service limits) read from memory instead
	// of the database on every request.
	var entitlementStore runtimeEntitlementStore
	if ets, ok := engineStore.(runtimeEntitlementStore); ok {
		entitlementStore = ets
		dbEnt, err := ets.GetRuntimeEntitlement(ctx)
		if err == nil {
			entitlement = dbEnt
			entitlementpkg.LiveEntitlement.Store(dbEnt)
		} else {
			slog.WarnContext(ctx, "Failed to load persisted entitlement into memory cache; using handshake value", slog.Any("error", err))
			entitlementpkg.LiveEntitlement.Store(entitlement)
		}
	} else {
		entitlementpkg.LiveEntitlement.Store(entitlement)
	}
	localRegistryEndpoint := cfg.Engine.EffectiveLocalRegistryEndpoint()
	// Surface a one-time notice when an existing deployment still sets FUSED_REGISTRY_ENDPOINT to Fused Cloud.
	if strings.TrimSpace(cfg.Engine.RegistryEndpoint) != "" && localRegistryEndpoint == "" {
		slog.WarnContext(ctx, "Ignoring legacy registry_endpoint pointing at Fused Cloud Registry; omit FUSED_REGISTRY_ENDPOINT for Cloud-only mode")
	}
	configureHybridLocalRegistryClient(ctx, localRegistryEndpoint, envLicense, entitlement, engineStore, registryClient)
	backgroundStore := newSerializedBackgroundStore(engineStore)
	engineWorkers := startEngineWorkers(ctx, engineStore, natsClient, cfg.Engine, runtimeTokenInvalidator, masterKey)
	engineWorkers.providerRateLimits = startProviderRateLimitProjection(ctx, postgresStore, natsClient)
	engineWorkers.packageLeases = startSDKPackageLeaseRenewal(ctx, backgroundStore, registryClient)
	sdkGenerationStore, err := backgroundStore.sdkGenerationCapability()
	// Accepted asynchronous builds require a durable startup recovery owner.
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: SDK generation finalizer store is unavailable", slog.String("error_code", "sdk_generation_finalizer_store_unavailable"))
		os.Exit(1)
	}
	engineWorkers.sdkGenerations = startSDKGenerationFinalizer(ctx, sdkGenerationStore, registryClient, engineStore)
	engineWorkers.publicInsights = startPublicServiceInsightReporting(ctx, backgroundStore, registryClient)
	controlAuthenticator := newControlAuthenticator(ctx, engineStore, authorizationRevision)
	startAuthorizationRevisionPolling(ctx, backgroundStore, controlAuthenticator)

	startEngineHeartbeat(ctx, registryClient, entitlement, entitlementStore)
	usageFlushWorker := startEngineUsageReporting(ctx, backgroundStore, registryClient, entitlement)
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()
		usageFlushWorker.Stop(stopCtx)
	}()
	defer func() {
		// Drain durable execution receipts and their transactional usage counters
		// before the reporter's deferred Registry flush.
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()
		engineWorkers.Stop(stopCtx)
	}()

	// configStore only needs the database, so create it once for both the
	// changelog poller and the gRPC webhook subscription path.
	configStore := store.NewPostgresConfigRepository(database)
	// Start the service changelog poller: periodically fetches published service
	// changelogs from the Registry, caches them locally, and emits workspace-scoped
	// notifications only when the workspace's own configuration references a changed
	// service or endpoint.
	sandbox.StartServiceChangelogPoller(ctx, engineStore, configStore, registryClient, envLicense)

	localObjectCache := sandbox.NewLocalObjectCache(engineStore)
	lifecycleInvalidator.objects.Store(localObjectCache)
	// Idle SDK sessions must release removed service schemas as well as rejecting subsequent calls.
	localObjectCache.StartLifecycleEviction(ctx)
	subscribeCacheInvalidation(natsClient, localObjectCache, lifecycleInvalidator)
	_, cleanupOperationCache, err := initEngineOperationCache(ctx, engineStore, masterKey, natsClient)
	// Fail closed if cross-replica operation cache invalidation wiring fails on an active NATS connection.
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: Failed to initialize operation cache",
			slog.String("error_code", "operation_cache_init_failed"),
			slog.Any("error", err))
		os.Exit(1)
	}
	stopOperationCache = cleanupOperationCache

	// Billing returns use the configured Engine origin, never the browser Host or Referer.
	cloudRegistryProxy := api.NewRegistryProxy(cloudRegistryEndpoint, envLicense, cfg.Engine.PublicURL)
	// Forward the same opt-out for proxied searches and imports, leaving Local Registry independent.
	cloudRegistryProxy.SkipOptionalAI = registryClient.SkipOptionalAI
	// Billing sync uses the ordinary persisted heartbeat path so paid upgrades can unlock work immediately.
	cloudRegistryProxy.BillingSync = func(ctx context.Context) bool { return sendEngineHeartbeat(ctx, registryClient, entitlementStore) }
	registryProxy := buildEngineRegistryProxy(localRegistryEndpoint, envLicense, cfg.Engine.PublicURL, cloudRegistryProxy, engineStore)
	authRefreshStore, err := backgroundStore.connectedAuthRefreshCapability()
	if err != nil {
		// Managed refresh cannot operate safely without durable claims;
		// failing startup is clearer than allowing user grants to expire silently.
		slog.ErrorContext(ctx, "FATAL: Connected auth refresh store is unavailable",
			slog.String("error_code", "connected_auth_refresh_store_unavailable"))
		os.Exit(1)
	}
	// Constructed before the refresh coordinator so a connection whose
	// application credentials came from a Fused Managed App can refresh
	// through the broker the same way it was originally exchanged.
	managedAuthClientDependencies := newManagedAuthClientDeps(ctx, database, masterKey, managedAuthBrokerURL, registryClient)
	authRefreshCoordinator := sandbox.NewAuthRefreshCoordinator(engineStore, masterKey, sandbox.WithAuthRefreshManagedConnect(managedAuthClientDependencies.connect))
	engineWorkers.connectedAuthRefresh, err = startConnectedAuthRefreshWorker(
		ctx, authRefreshStore, authRefreshCoordinator, cfg.Engine.ConnectedAuthRefreshWorkers,
	)
	if err != nil {
		// Managed refresh is part of connected-auth correctness, so an
		// invalid or incomplete worker must fail startup rather than run degraded.
		slog.ErrorContext(ctx, "FATAL: Failed to start connected auth refresh worker",
			slog.String("error_code", "connected_auth_refresh_worker_start_failed"))
		os.Exit(1)
	}
	browserCookies, browserSessionService := newBrowserSessionService(ctx, engineStore, registryClient, controlAuthenticator, masterKey)
	managedLoginService := newManagedLoginService(ctx, engineStore, registryClient, controlAuthenticator, masterKey)
	cliLoginService := newCLILoginService(ctx, engineStore, controlAuthenticator)
	oauthProviderService := newOAuthProviderService(ctx, engineStore, controlAuthenticator)
	managedAuthBroker := newManagedAuthBrokerDeps(ctx, database, masterKey, cfg)
	managedWebhookBroker := startWebhookRelay(ctx, database, natsClient, masterKey, managedAuthBroker, managedAuthClientDependencies, managedAuthBrokerURL)

	// Reverse sessions share the Engine database and internal broker across replicas.
	bridgeHost := bridgehost.New(database, natsClient.Conn)
	// Failed cross-replica routing must stop startup before Bridge sessions become available.
	if err := bridgeHost.StartRouting(ctx); err != nil {
		slog.ErrorContext(ctx, "Bridge routing initialization failed", slog.Any("error", err))
		return
	}
	// Durable ingress remains an outbox until the shared receiver stream acknowledges handoff.
	if err := bridgeHost.StartEventDelivery(ctx, natsClient); err != nil {
		slog.ErrorContext(ctx, "Bridge event delivery initialization failed", "error", err)
		return
	}
	var webhookHookExecutor sandbox.LifecycleHookExecutor
	r := buildEngineRouter(engineRouterDeps{
		bridgeHost:               bridgeHost,
		workers:                  &engineWorkers,
		onLifecycleHookExecutor:  func(exec sandbox.LifecycleHookExecutor) { webhookHookExecutor = exec },
		ctx:                      ctx,
		cfg:                      cfg,
		natsClient:               natsClient,
		engineStore:              engineStore,
		registryClient:           registryClient,
		registryProxy:            registryProxy,
		localObjectCache:         localObjectCache,
		configStore:              configStore,
		masterKey:                masterKey,
		connectRedirectURI:       connectRedirectURI,
		controlAuth:              controlAuthenticator,
		managedLogin:             managedLoginService,
		cliLogin:                 cliLoginService,
		browserSession:           browserSessionService,
		browserCookies:           browserCookies,
		providerRateLimits:       rateLimits,
		tokenValidator:           tokenValidator,
		appTokenRevoker:          tokenRevoker,
		oauthProvider:            oauthProviderService,
		managedWebhookBroker:     managedWebhookBroker,
		managedAuthBroker:        managedAuthBroker.service,
		managedAuthConnect:       managedAuthBroker.connect,
		managedAuthCatalog:       managedAuthBroker.catalog,
		managedAuthInstalls:      managedAuthBroker.installs,
		managedAuthAdminKey:      cfg.Engine.ManagedAuthBrokerAdminKey,
		managedAuthClient:        managedAuthClientDependencies.service,
		managedAuthConnectClient: managedAuthClientDependencies.connect,
	})

	// Managed webhook lifecycle and hydration workers start after InitSandbox wires NATS
	// and before HTTP listeners accept webhook applies, OAuth callbacks, or provider pings.
	webhookLifecycleWorker, webhookHydrateWorker, err := startWebhookLifecycleWorkers(
		ctx, engineStore, masterKey, rateLimits, authRefreshCoordinator, webhookHookExecutor,
	)
	// Invalid worker configuration must fail startup rather than leaving managed subscriptions silently idle.
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: Failed to start webhook lifecycle workers",
			slog.String("error_code", "webhook_lifecycle_workers_start_failed"),
			slog.Any("error", err))
		os.Exit(1)
	}
	engineWorkers.webhookLifecycle = webhookLifecycleWorker
	engineWorkers.webhookHydrate = webhookHydrateWorker

	webhookSrv := startWebhookServer(ctx, r)
	srv := startEngineHTTPServer(ctx, r)
	grpcServer := startEngineGRPCServer(ctx, engineStore, registryClient, masterKey, configStore, natsClient, tokenValidator, webhookStreams, managedAuthClientDependencies.connect, connectRedirectURI, bridgeHost)

	waitForEngineShutdown(ctx, cancel, srv, webhookSrv, grpcServer)
}

// configureHybridLocalRegistryClient validates Enterprise entitlement and wires Local-first Registry resolution.
func configureHybridLocalRegistryClient(ctx context.Context, localEndpoint, licenseKey string, entitlement models.RuntimeEntitlement, engineStore store.Store, registryClient *sandbox.HTTPRegistryClient) {
	trimmed := strings.TrimSpace(localEndpoint)
	// Leave non-Hybrid deployments untouched when no Local Registry URL is configured.
	if trimmed == "" {
		return
	}
	// Fail closed at startup when a non-Enterprise license attempts to enable Local Registry.
	if !entitlement.LocalRegistryEnabled {
		slog.ErrorContext(ctx, "FATAL: Local Registry requires an Enterprise license", slog.String("plan", entitlement.Plan))
		os.Exit(1)
	}
	localClient := sandbox.NewLocalHTTPRegistryClient(trimmed, licenseKey)
	var resolver sandbox.ServiceRegistrySourceResolver
	if regStore, ok := engineStore.(store.WorkspaceServiceRegistryStore); ok {
		resolver = regStore.GetWorkspaceServiceRegistrySources
	}
	registryClient.ConfigureHybridLocalRegistry(localClient, resolver, api.ActorHasCloudReadPermission)
	// Enable mixed Local+Cloud SDK compilation using admitted Engine snapshots for Cloud-pinned services.
	if inlineStore, ok := engineStore.(store.InlineSDKContractStore); ok {
		registryClient.SetInlineSDKContractBuilder(inlineStore.BuildInlineSDKServiceContracts)
	}
	slog.InfoContext(ctx, "Configured Enterprise Hybrid Local Registry", slog.String("local_registry_endpoint", trimmed))
}

// buildEngineRegistryProxy wraps Cloud and Local Registry proxies when Hybrid mode is active.
func buildEngineRegistryProxy(localEndpoint, licenseKey, publicURL string, cloudProxy *api.RegistryProxy, engineStore store.Store) api.Forwarder {
	trimmed := strings.TrimSpace(localEndpoint)
	// Preserve direct Cloud forwarding when no Local Registry endpoint is configured.
	if trimmed == "" {
		return cloudProxy
	}
	localProxy := api.NewRegistryProxy(trimmed, licenseKey, publicURL)
	return api.NewHybridRegistryProxy(cloudProxy, localProxy, engineStore)
}

// loadEngineConfiguration admits the one configuration used by telemetry and runtime dependencies.
func loadEngineConfiguration(ctx context.Context, licenseSources config.EngineLicenseSources) *config.Config {
	cfg, err := config.Load(ConfigPath, config.WithEngineLicenseSources(licenseSources))
	// Invalid YAML or environment overrides cannot produce a safe dependency graph.
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: Failed to load Engine configuration", slog.String("error_code", "engine_configuration_invalid"))
		os.Exit(1)
	}
	return cfg
}

// closeEngineLogs gives the final OTLP batch a live bounded context after request cancellation.
func closeEngineLogs() {
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	observability.CloseLogs(shutdownCtx)
}

// configuredConnectRedirectURI preserves non-OAuth deployments while validating any explicitly configured public identity.
func configuredConnectRedirectURI(publicURL string) (string, error) {
	// An omitted public URL disables consent admission without blocking unrelated Engine capabilities.
	if strings.TrimSpace(publicURL) == "" {
		return "", nil
	}
	return connectauth.CanonicalCallbackURI(publicURL)
}

// runLegacyConnectConfigCutover gates runtime startup on the permanent master-key-aware migration.
func runLegacyConnectConfigCutover(ctx context.Context, repository store.Store, masterKey []byte) error {
	migrator, ok := repository.(store.LegacyConnectConfigCutoverStore)
	// Missing migration capability would allow an old credential table to compete with runtime secrets.
	if !ok {
		return errors.New("legacy connect-config cutover is unavailable")
	}
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.migration.oauth_application_credentials")
	defer span.End()
	result, err := migrator.MigrateLegacyConnectConfigs(ctx, masterKey, 100)
	// Migration telemetry is aggregate-only and never includes identifiers, key names, URLs, or raw errors.
	if err != nil {
		span.SetAttributes(attribute.String("outcome", "failed"))
		return errors.New("OAuth application credential cutover failed")
	}
	span.SetAttributes(
		attribute.String("outcome", "succeeded"),
		attribute.Int("rows_migrated", result.MigratedRows),
		attribute.Int("rows_skipped", result.SkippedRows),
		attribute.Int("batch_count", result.BatchCount),
		attribute.Bool("already_done", result.AlreadyDone),
	)
	return nil
}

func newProviderRateLimitCoordinator(kv nats.KeyValue, repository store.Store) (*ratelimitcoordinator.Coordinator, error) {
	recovery, ok := repository.(ratelimitcoordinator.RecoveryStore)
	if !ok {
		return nil, errors.New("provider rate-limit recovery store is unavailable")
	}
	return ratelimitcoordinator.New(kv, recovery)
}

// requireProviderRateLimitCoordinator keeps the startup graph fail-closed when coordination cannot initialize.
func requireProviderRateLimitCoordinator(ctx context.Context, kv nats.KeyValue, repository store.Store) *ratelimitcoordinator.Coordinator {
	coordinator, err := newProviderRateLimitCoordinator(kv, repository)
	// Uncoordinated provider limits would violate cross-replica execution policy.
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: Failed to initialize provider rate-limit coordination", slog.Any("error", err))
		os.Exit(1)
	}
	return coordinator
}

func configureRegistryEngineIdentity(ctx context.Context, engineStore store.Store, registryClient *sandbox.HTTPRegistryClient) error {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.registry_identity.configure")
	defer span.End()
	span.SetAttributes(attribute.String("actor.type", "engine"))

	identityStore, ok := engineStore.(store.EngineInstallationStore)
	if !ok {
		span.SetAttributes(attribute.String("outcome", "unsupported"))
		return errors.New("Engine store does not support installation identity")
	}
	installationID, err := identityStore.LoadEngineInstallationID(ctx)
	if err != nil {
		span.SetAttributes(attribute.String("outcome", "load_failed"))
		return err
	}
	runtimeInstanceID := uuid.New()
	if err := registryClient.ConfigureEngineIdentity(installationID, runtimeInstanceID); err != nil {
		span.SetAttributes(attribute.String("outcome", "configure_failed"))
		return err
	}
	span.SetAttributes(
		attribute.String("engine.installation_id", installationID.String()),
		attribute.String("engine.runtime_instance_id", runtimeInstanceID.String()),
		attribute.String("outcome", "configured"),
	)
	return nil
}

func loadEngineEnv() config.EngineLicenseSources {
	return loadEngineEnvFiles([]string{".env", "../.env"})
}

func loadEngineEnvFiles(paths []string) config.EngineLicenseSources {
	sources := config.EngineLicenseSources{Environment: os.Getenv("FUSED_LICENSE_KEY")}
	for _, path := range paths {
		values, err := godotenv.Read(path)
		if err != nil {
			continue
		}
		if err := godotenv.Load(path); err != nil {
			slog.Warn("Failed to load Engine environment file", slog.String("path", path), slog.Any("error", err))
			continue
		}
		sources.DotEnv = values["FUSED_LICENSE_KEY"]
		return sources
	}
	slog.Warn("No .env file found, reading from configuration and environment")
	return sources
}

// applyEngineOverrides projects resolved secrets into dependencies that still
// read process configuration, without creating a second UI configuration path.
func applyEngineOverrides(cfg *config.Config) {
	if cfg.Engine.LicenseKey == "" {
		_ = os.Unsetenv("FUSED_LICENSE_KEY")
	} else {
		_ = os.Setenv("FUSED_LICENSE_KEY", cfg.Engine.LicenseKey)
	}
	setEnvFromConfigIfMissing("FUSED_ENCRYPTION_KEY", cfg.EncryptionKey)
}

func recordEngineLicenseResolution(ctx context.Context, source string) {
	_, span := otel.Tracer("engine").Start(ctx, "engine.configuration.license.resolve")
	span.SetAttributes(
		attribute.String("license.source", source),
		attribute.Bool("license.configured", source != "missing"),
	)
	span.End()
}

func setEnvFromConfigIfMissing(name, value string) {
	if os.Getenv(name) == "" && value != "" {
		os.Setenv(name, value)
	}
}

func requireRegistryLicense(ctx context.Context) string {
	envLicense := os.Getenv("FUSED_LICENSE_KEY")
	if envLicense == "" {
		slog.ErrorContext(ctx, "FATAL: No FUSED_LICENSE_KEY provided. Booting in local mode has been removed.")
		os.Exit(1)
	}
	return envLicense
}

type engineWorkers struct {
	unifiedAppWebhooks    *api.UnifiedAppWebhookWorker
	unifiedAppSchedules   *api.UnifiedAppScheduleWorker
	appTokenInvalidations *apptokeninvalidation.Worker
	appTokenExpiry        *worker.AppTokenExpiryWorker
	executionEvents       *worker.ExecutionEventWorker
	retention             *worker.ExecutionRetentionWorker
	unifiedAppCleanup     *worker.UnifiedAppCleanupWorker
	publicInsights        *worker.PublicInsightWorker
	packageLeases         *worker.SDKPackageLeaseWorker
	sdkGenerations        *worker.SDKGenerationFinalizer
	providerRateLimits    *worker.ProviderRateLimitProjectionWorker
	connectedAuthRefresh  *worker.ConnectedAuthRefreshWorker
	webhookLifecycle      *worker.WebhookLifecycleWorker
	webhookHydrate        *worker.WebhookHydrateWorker
	authEventWebhooks     *worker.AuthEventWebhookWorker
}

// Stop cancels every Engine-owned background worker and lets each one honor the
// caller's shared bounded shutdown context.
func (w engineWorkers) Stop(ctx context.Context) {
	w.stopRuntimeWorkers(ctx)
	w.stopReportingWorkers(ctx)
}

// stopRuntimeWorkers drains workers that enforce or project live Engine runtime state.
func (w engineWorkers) stopRuntimeWorkers(ctx context.Context) {
	// Automatic app invocations drain while result publication and NATS are still available.
	if w.unifiedAppWebhooks != nil {
		w.unifiedAppWebhooks.Stop(ctx)
	}
	// Scheduled calls drain before canonical execution reporting shuts down.
	if w.unifiedAppSchedules != nil {
		w.unifiedAppSchedules.Stop(ctx)
	}
	// Token invalidation owns no blocking drain and can stop before the bounded workers.
	if w.appTokenInvalidations != nil {
		w.appTokenInvalidations.Stop()
	}
	// Token expiry finishes its current bounded deletion batch before shutdown returns.
	if w.appTokenExpiry != nil {
		w.appTokenExpiry.Stop(ctx)
	}
	// Provider quota state projection drains before execution reporting consumers stop.
	if w.providerRateLimits != nil {
		w.providerRateLimits.Stop(ctx)
	}
	// Post-ping webhook hydration finishes in-flight delta fetches while NATS and auth refresh remain active.
	if w.webhookHydrate != nil {
		w.webhookHydrate.Stop(ctx)
	}
	// Managed webhook lifecycle workers drain pending registrations, renewals, and teardowns before auth refresh stops.
	if w.webhookLifecycle != nil {
		w.webhookLifecycle.Stop(ctx)
	}
	// Connected-auth refresh stops producing transitions before their webhook projector is drained.
	if w.connectedAuthRefresh != nil {
		w.connectedAuthRefresh.Stop(ctx)
	}
	// Auth-event projection stops after producers so its bounded poll can finish without accepting new transitions.
	if w.authEventWebhooks != nil {
		w.authEventWebhooks.Stop(ctx)
	}
}

// stopReportingWorkers drains durable execution, usage, retention, insight, and package-lease work.
func (w engineWorkers) stopReportingWorkers(ctx context.Context) {
	// Execution persistence commits receipts and usage together before retention stops.
	if w.executionEvents != nil {
		w.executionEvents.Stop(ctx)
	}
	// Retention cleanup stops after new execution persistence has ended.
	if w.retention != nil {
		w.retention.Stop(ctx)
	}
	// Capability data expires only after its own minimum retention window and active execution work drains.
	if w.unifiedAppCleanup != nil {
		w.unifiedAppCleanup.Stop(ctx)
	}
	// Public insight reporting completes its current bounded send attempt.
	if w.publicInsights != nil {
		w.publicInsights.Stop(ctx)
	}
	// Generation finalization stops after ordinary reporting so an in-flight bounded activation can settle during shutdown.
	if w.sdkGenerations != nil {
		w.sdkGenerations.Stop(ctx)
	}
	// Package lease renewal stops last because it is independent from event persistence and generation activation.
	if w.packageLeases != nil {
		w.packageLeases.Stop(ctx)
	}
}

func startProviderRateLimitProjection(ctx context.Context, projectionStore store.Store, natsClient *messaging.NATSClient) *worker.ProviderRateLimitProjectionWorker {
	typed, ok := projectionStore.(interface {
		BatchUpsertProviderRateLimitStates(context.Context, []ratelimitpolicy.StateEnvelope) error
	})
	if !ok {
		slog.ErrorContext(ctx, "FATAL: Provider rate-limit projection store is unavailable")
		os.Exit(1)
	}
	projectionWorker, err := worker.StartProviderRateLimitProjectionWorker(ctx, typed, natsClient)
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: Failed to start provider rate-limit projection", slog.Any("error", err))
		os.Exit(1)
	}
	return projectionWorker
}

type runtimeEntitlementStore interface {
	SaveRuntimeEntitlement(ctx context.Context, entitlement models.RuntimeEntitlement) error
	GetRuntimeEntitlement(ctx context.Context) (models.RuntimeEntitlement, error)
}

// startEngineWorkers wires stream publishers before starting consumers that can produce lifecycle transitions.
func startEngineWorkers(ctx context.Context, engineStore store.Store, natsClient *messaging.NATSClient, cfg config.EngineConfig, tokenInvalidator apptokeninvalidation.Invalidator, masterKey []byte) engineWorkers {
	appTokenInvalidations, err := apptokeninvalidation.StartWorker(natsClient.JS, tokenInvalidator)
	// Cross-replica token revocation must be available before accepting Engine work.
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: Failed to start app-token invalidation subscriber", slog.Any("error", err))
		os.Exit(1)
	}
	// Auth transitions publish directly to the shared Engine stream after their database commits.
	authevent.SetPublisher(authevent.NewPublisher(natsClient))
	// Every replica listens because only the process retaining the exact MCP
	// session can turn a completed browser grant into a protocol notification.
	if err := sandbox.StartMCPAuthCompletionSubscriber(ctx, natsClient); err != nil {
		slog.ErrorContext(ctx, "FATAL: Failed to start MCP auth completion subscriber", slog.String("error_code", "mcp_auth_completion_subscriber_failed"))
		os.Exit(1)
	}
	authEventResolver, ok := engineStore.(store.AuthEventAppFamilyResolver)
	// SDK delivery requires set-based current/tombstone family resolution; startup fails closed if the store cannot provide it.
	if !ok {
		slog.ErrorContext(ctx, "FATAL: Auth-event app-family resolver is unavailable")
		os.Exit(1)
	}
	authEventWebhooks, err := worker.StartAuthEventWebhookWorker(ctx, authEventResolver, natsClient)
	// The projector is required once canonical auth transitions are enabled so published internal events reach SDK receivers.
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: Failed to start auth-event webhook projection", slog.Any("error", err))
		os.Exit(1)
	}
	executionevent.SetPublisher(executionevent.NewPublisher(natsClient))
	executionEventWorker, err := worker.StartExecutionEventWorker(ctx, engineStore, natsClient, func() bool {
		// The consumer evaluates the latest Registry entitlement at commit time so reporting changes need no restart.
		return entitlementpkg.LiveEntitlement.Load().UsageReporting == models.RuntimeUsageReportingAggregate
	})
	// Execution history is a required durable consumer rather than a best-effort UI projection.
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: Failed to start execution event persistence", slog.Any("error", err))
		os.Exit(1)
	}
	sandbox.SetIdempotencyStore(engineStore)
	// Webhook ingress resolves slugs against the Engine's own table so
	// delivery keeps working even when Registry is only used as the control
	// plane for catalogue data.
	sandbox.SetWebhookConfigStore(engineStore)
	wireWebhookLifecycleIngress(ctx, engineStore, masterKey)
	worker.StartMCPSessionWorker(ctx, engineStore, natsClient)
	retentionWorker := worker.StartDynamicExecutionRetentionWorker(ctx, engineStore, func() int {
		return engineExecutionRetentionDays(entitlementpkg.LiveEntitlement.Load(), cfg.ExecutionRetentionDays)
	}, cfg.ExecutionCleanupBatch)
	cleanupStore, cleanupAvailable := engineStore.(interface {
		store.ExecutionResultStore
		store.ExecutionReplayEvidenceStore
		store.ExecutionResultRecoveryStore
	})
	// Exact-result cleanup must run only when both result and evidence deletion share the same store.
	var unifiedAppCleanup *worker.UnifiedAppCleanupWorker
	if cleanupAvailable {
		unifiedAppCleanup = worker.StartUnifiedAppCleanupWorker(ctx, cleanupStore)
	}
	// A short bounded cleanup keeps credential hashes out of the active table
	// soon after expiry while the separate history row remains auditable.
	tokenExpiryWorker := worker.StartAppTokenExpiryWorker(ctx, engineStore, 250)
	return engineWorkers{
		appTokenInvalidations: appTokenInvalidations, appTokenExpiry: tokenExpiryWorker,
		executionEvents: executionEventWorker, retention: retentionWorker, unifiedAppCleanup: unifiedAppCleanup, authEventWebhooks: authEventWebhooks,
	}
}

// engineExecutionRetentionDays applies positive Registry retention limits while deferring absent or unlimited (-1) values to engine.yaml.
func engineExecutionRetentionDays(entitlement models.RuntimeEntitlement, fallback int) int {
	// Self-hosted plans use -1 so each operator retains full control over local database retention.
	if entitlement.ExecutionRetentionDays == nil || *entitlement.ExecutionRetentionDays < 0 {
		return fallback
	}
	return *entitlement.ExecutionRetentionDays
}

func startSDKPackageLeaseRenewal(ctx context.Context, engineStore store.Store, registryClient *sandbox.HTTPRegistryClient) *worker.SDKPackageLeaseWorker {
	leaseStore, ok := engineStore.(worker.SDKPackageLeaseStore)
	if !ok {
		slog.WarnContext(ctx, "SDK package lease store unavailable; package retention renewal disabled")
		return nil
	}
	leaseWorker := worker.NewSDKPackageLeaseWorker(leaseStore, registryClient, worker.SDKPackageLeaseOptions{})
	// Start is non-blocking, but its goroutine completes the startup pass before
	// arming the periodic timer. Registry availability never gates Engine runtime.
	leaseWorker.Start(ctx)
	return leaseWorker
}

// startSDKGenerationFinalizer launches startup recovery and binds the exact
// activation winner to the shared runtime-cache invalidation path.
func startSDKGenerationFinalizer(ctx context.Context, buildStore worker.SDKGenerationBuildStore, registryClient sandbox.SDKGenerationClient, runtimeStore store.Store) *worker.SDKGenerationFinalizer {
	finalizer := worker.NewSDKGenerationFinalizer(buildStore, registryClient, worker.SDKGenerationFinalizerOptions{
		OnActivated: func(invalidationCtx context.Context, appID uuid.UUID) {
			notifier, ok := runtimeStore.(interface {
				NotifyAppRuntimeChanged(context.Context, uuid.UUID)
			})
			// The durable activation remains valid even when an alternate test store has no volatile cache.
			if ok {
				notifier.NotifyAppRuntimeChanged(invalidationCtx, appID)
			}
		},
	})
	finalizer.Start(ctx)
	return finalizer
}

// startConnectedAuthRefreshWorker constructs and starts the managed OAuth
// refresh scheduler using the exact operator-selected pool size.
func startConnectedAuthRefreshWorker(ctx context.Context, refreshStore worker.ConnectedAuthRefreshStore, executor worker.ConnectedAuthRefreshExecutor, workerCount int) (*worker.ConnectedAuthRefreshWorker, error) {
	refreshWorker, err := worker.NewConnectedAuthRefreshWorker(refreshStore, executor, worker.ConnectedAuthRefreshOptions{WorkerCount: workerCount})
	if err != nil {
		return nil, err
	}
	refreshWorker.Start(ctx)
	return refreshWorker, nil
}

// wireWebhookLifecycleIngress attaches subscription storage and master-key decryption to
// inbound webhook ingress right alongside SetWebhookConfigStore without panicking on minimal stores.
func wireWebhookLifecycleIngress(ctx context.Context, engineStore store.Store, masterKey []byte) {
	subStore, ok := engineStore.(store.WebhookSubscriptionStore)
	// Skip managed ingress wiring cleanly when an alternate store does not support subscriptions.
	if !ok {
		slog.WarnContext(ctx, "Webhook subscription store unavailable; managed webhook lifecycle ingress disabled")
		return
	}
	sandbox.SetWebhookSubscriptionStore(subStore)
	// Require a valid 32-byte AES-256 master key before enabling per-subscription secret decryption.
	if len(masterKey) != 32 {
		slog.WarnContext(ctx, "Webhook lifecycle master key unavailable; managed webhook ingress secret decryption disabled")
		return
	}
	sandbox.SetWebhookLifecycleMasterKey(masterKey)
}

// startWebhookLifecycleWorkers builds the pinned-dispatch lifecycle coordinator, binds wake callbacks
// before HTTP servers accept traffic, and launches the lifecycle and async hydration worker pools.
func startWebhookLifecycleWorkers(
	ctx context.Context,
	engineStore store.Store,
	masterKey []byte,
	rateLimits store.ProviderRateLimitStore,
	authRefreshCoordinator *sandbox.AuthRefreshCoordinator,
	hookExecutors ...sandbox.LifecycleHookExecutor,
) (*worker.WebhookLifecycleWorker, *worker.WebhookHydrateWorker, error) {
	subStore, ok := engineStore.(store.WebhookSubscriptionStore)
	// Non-Postgres or minimal stores log a clear warning instead of panicking at boot.
	if !ok {
		slog.WarnContext(ctx, "Webhook subscription store unavailable; managed webhook lifecycle workers disabled")
		return nil, nil, nil
	}
	// Managed subscriptions encrypt channel tokens and signing secrets at rest; disable workers without a valid key.
	if len(masterKey) != 32 {
		slog.WarnContext(ctx, "Webhook lifecycle master key unavailable; managed webhook lifecycle workers disabled")
		return nil, nil, nil
	}
	dispatcher := engine.NewDispatcher()
	// Share the JetStream provider rate-limit coordinator so lifecycle hooks honor workspace quotas.
	if rateLimits != nil {
		dispatcher = engine.NewDispatcherWithProviderRateLimits(rateLimits)
	}
	coordinator := sandbox.NewWebhookLifecycleCoordinator(
		engineStore,
		masterKey,
		sandbox.WithWebhookLifecycleAuthRefresh(authRefreshCoordinator),
		sandbox.WithWebhookLifecycleDispatcher(dispatcher),
	)
	// Attach the Manifest v2 useWebhook hook executor when provided by the router builder.
	if len(hookExecutors) > 0 && hookExecutors[0] != nil {
		coordinator.SetLifecycleHookExecutor(hookExecutors[0])
	}
	lifecycleWorker, err := worker.NewWebhookLifecycleWorker(subStore, coordinator, worker.WebhookLifecycleOptions{})
	// Surface invalid lifecycle worker options immediately instead of running partially wired.
	if err != nil {
		return nil, nil, err
	}
	hydrateWorker, err := worker.NewWebhookHydrateWorker(subStore, coordinator, worker.WebhookHydrateOptions{})
	// Surface invalid hydration worker options immediately instead of accepting pings without a consumer.
	if err != nil {
		return nil, nil, err
	}
	// Bind both wake callbacks before HTTP listeners start so applies, OAuth connects, and pings wake workers immediately.
	api.SetWebhookLifecycleWake(lifecycleWorker.Wake)
	sandbox.SetWebhookHydrateWake(hydrateWorker.Wake)
	lifecycleWorker.Start(ctx)
	hydrateWorker.Start(ctx)
	return lifecycleWorker, hydrateWorker, nil
}

func bootstrapRegistryIdentity(ctx context.Context, engineStore store.Store, registryClient *sandbox.HTTPRegistryClient, envLicense string) (models.RuntimeEntitlement, int64, string) {
	slog.InfoContext(ctx, "FUSED_LICENSE_KEY present. Attempting Registry Handshake...")
	handshake, err := registryClient.HandshakeWithEntitlements(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: Failed to handshake with Registry using provided License Key", slog.Any("error", err))
		os.Exit(1)
	}
	accountIDStr, wsName := handshake.AccountID, handshake.WorkspaceName

	accUUID, err := uuid.Parse(accountIDStr)
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: Registry returned invalid account ID format", slog.Any("error", err))
		os.Exit(1)
	}

	// Registry owns account provisioning; Engine only mirrors the one
	// workspace it is licensed to serve, avoiding split-brain local accounts.
	_, err = engineStore.BootstrapWorkspace(ctx, accUUID, wsName)
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: Failed to initialize singleton Engine workspace", slog.Any("error", err))
		os.Exit(1)
	}

	accessRepository, ok := engineStore.(accesscontrol.BootstrapRepository)
	if !ok {
		slog.ErrorContext(ctx, "FATAL: Engine store does not support access-control bootstrap")
		os.Exit(1)
	}
	accessBootstrap, err := accesscontrol.BootstrapOwner(ctx, accessRepository, accUUID, envLicense, handshake.OwnerEmail)
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: Failed to initialize bootstrap Owner access", slog.Any("error", err))
		os.Exit(1)
	}
	ownedServices, err := sandbox.ReconcileOwnedServices(ctx, engineStore, registryClient, accUUID, envLicense)
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: Failed to reconcile Registry services into the Engine workspace", slog.Any("error", err))
		os.Exit(1)
	}
	entitlement := handshake.Entitlements.Normalized()
	if entitlementStore, ok := engineStore.(runtimeEntitlementStore); ok {
		if err := entitlementStore.SaveRuntimeEntitlement(ctx, entitlement); err != nil {
			slog.WarnContext(ctx, "Failed to persist Registry entitlement bundle", slog.Any("error", err))
			// Do not acknowledge a revision that is only present in memory. The
			// next heartbeat will advertise an empty/older revision and Registry
			// will resend the bundle until persistence succeeds.
			entitlement.EntitlementRevision = ""
		}
	}
	slog.InfoContext(ctx, "Successfully initialized Engine workspace and bootstrap Owner",
		slog.String("account", accountIDStr),
		slog.String("workspace", wsName),
		slog.String("plan", entitlement.Plan),
		slog.String("usage_reporting", entitlement.UsageReporting),
		slog.Int64("authorization_revision", accessBootstrap.Revision),
		slog.Int("owned_services_discovered", ownedServices.Discovered),
		slog.Int("owned_services_restored", ownedServices.Activated),
		slog.Int("owned_services_already_active", ownedServices.AlreadyActive),
	)
	return entitlement, accessBootstrap.Revision, handshake.ManagedAuthBrokerURL
}

func newControlAuthenticator(ctx context.Context, engineStore store.Store, revision int64) *accesscontrol.Authenticator {
	loader, ok := engineStore.(accesscontrol.PrincipalLoader)
	if !ok {
		slog.ErrorContext(ctx, "FATAL: Engine store does not support control authentication")
		os.Exit(1)
	}
	authenticator, err := accesscontrol.NewAuthenticator(loader, revision, accesscontrol.AuthenticatorOptions{})
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: Failed to initialize control authenticator", slog.Any("error", err))
		os.Exit(1)
	}
	return authenticator
}

func startAuthorizationRevisionPolling(ctx context.Context, engineStore store.Store, authenticator *accesscontrol.Authenticator) {
	loader, ok := engineStore.(accesscontrol.AuthorizationRevisionLoader)
	if !ok {
		slog.ErrorContext(ctx, "FATAL: Engine store does not support authorization revision loading")
		os.Exit(1)
	}
	go accesscontrol.PollAuthorizationRevisions(ctx, loader, authenticator, 5*time.Second, func(err error) {
		slog.WarnContext(ctx, "Failed to refresh authorization revision", slog.Any("error", err))
	})
}

func startEngineHeartbeat(ctx context.Context, registryClient *sandbox.HTTPRegistryClient, entitlement models.RuntimeEntitlement, entitlementStore runtimeEntitlementStore) {
	if !entitlement.HeartbeatRequired {
		slog.InfoContext(ctx, "Engine heartbeat disabled by Registry entitlement")
		return
	}
	interval := engineHeartbeatInterval(entitlement)
	entitlementpkg.MarkHeartbeatSuccess(time.Now())
	go func() {
		// Send immediately after bootstrap so Registry can verify the runtime
		// during startup; the ticker then proves the Engine stayed alive.
		sendEngineHeartbeat(ctx, registryClient, entitlementStore)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		leaseTicker := time.NewTicker(engineHeartbeatLeaseCheckInterval(entitlement))
		defer leaseTicker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				sendEngineHeartbeat(ctx, registryClient, entitlementStore)
			case <-leaseTicker.C:
				current := entitlementpkg.LiveEntitlement.Load()
				staleAfter := time.Duration(current.HeartbeatStaleAfterSeconds) * time.Second
				if entitlementpkg.EvaluateHeartbeatLease(time.Now(), staleAfter) {
					slog.ErrorContext(ctx, "Engine heartbeat grace period expired. Restricting runtime operations.", slog.Duration("stale_after", staleAfter))
				}
			}
		}
	}()
}

func startEngineUsageReporting(ctx context.Context, engineStore store.Store, registryClient *sandbox.HTTPRegistryClient, entitlement models.RuntimeEntitlement) *worker.UsageReportFlushWorker {
	if entitlement.UsageReporting != models.RuntimeUsageReportingAggregate {
		slog.InfoContext(ctx, "Engine aggregate usage reporting disabled by Registry entitlement", slog.String("mode", entitlement.UsageReporting))
		return nil
	}
	reportStore, ok := engineStore.(worker.RuntimeUsageReportStore)
	if !ok {
		slog.WarnContext(ctx, "Engine usage report store unavailable; aggregate usage flushing disabled")
		return nil
	}
	flushWorker := worker.NewUsageReportFlushWorker(reportStore, registryClient, worker.UsageReportFlushOptions{
		Interval:        engineDurationFromEnv("FUSED_ENGINE_USAGE_FLUSH_INTERVAL", time.Minute),
		BatchLimit:      engineIntFromEnv("FUSED_ENGINE_USAGE_FLUSH_BATCH", 500),
		EngineVersion:   Version,
		EngineBuildHash: BuildHash,
	})
	flushWorker.Start(ctx)
	return flushWorker
}

func startPublicServiceInsightReporting(ctx context.Context, engineStore store.Store, registryClient *sandbox.HTTPRegistryClient) *worker.PublicInsightWorker {
	reportStore, ok := engineStore.(worker.PublicInsightStore)
	if !ok {
		slog.WarnContext(ctx, "Public service insight store unavailable; reporting disabled")
		return nil
	}
	reportWorker := worker.NewPublicInsightWorker(reportStore, registryClient, worker.PublicInsightOptions{
		Interval:      engineDurationFromEnv("FUSED_PUBLIC_INSIGHT_INTERVAL", time.Minute),
		EngineVersion: Version, EngineBuildHash: BuildHash,
	})
	reportWorker.Start(ctx)
	return reportWorker
}

var engineHeartbeatGate = make(chan struct{}, 1)

// sendEngineHeartbeat serializes scheduled and billing-triggered refreshes to prevent stale concurrent responses overwriting a newer grant.
func sendEngineHeartbeat(ctx context.Context, registryClient *sandbox.HTTPRegistryClient, entitlementStore runtimeEntitlementStore) bool {
	// Waiting for another refresh respects request cancellation and never starts a second concurrent entitlement write.
	select {
	case engineHeartbeatGate <- struct{}{}:
		defer func() { <-engineHeartbeatGate }() // Release the single refresh slot on every completion path.
	case <-ctx.Done():
		return false
	}
	applied := entitlementpkg.LiveEntitlement.Load()
	resp, err := registryClient.SendHeartbeat(ctx, Version, BuildHash, applied.Plan, applied.EntitlementRevision, time.Now())
	if err != nil {
		slog.WarnContext(ctx, "Failed to send Engine heartbeat", slog.Any("error", err))
		return false
	}
	entitlementpkg.MarkHeartbeatSuccess(time.Now())

	entitlementpkg.EngineSuspended.Store(resp.IsSuspended)
	if resp.IsSuspended {
		slog.ErrorContext(ctx, "Engine suspended by Registry. Halting runtime operations.")
	}

	if resp.PlanChanged && resp.Entitlements != nil {
		newEntitlement := sandbox.RuntimeEntitlementFromHandshake(resp.Entitlements)
		// Local access is successful only after the new signed bundle is durably stored.
		if err := persistHeartbeatEntitlement(ctx, entitlementStore, newEntitlement); err != nil {
			slog.WarnContext(ctx, "Failed to persist updated entitlement after plan change", slog.Any("error", err))
			return false
		}
	}

	slog.DebugContext(ctx, "Sent Engine heartbeat", slog.String("version", Version), slog.String("build_hash", BuildHash))
	return true
}

func persistHeartbeatEntitlement(ctx context.Context, entitlementStore runtimeEntitlementStore, newEntitlement models.RuntimeEntitlement) error {
	if entitlementStore == nil {
		return errors.New("runtime entitlement store is unavailable")
	}
	oldPlan := entitlementpkg.LiveEntitlement.Load().Plan
	if err := entitlementStore.SaveRuntimeEntitlement(ctx, newEntitlement); err != nil {
		return err
	}
	entitlementpkg.LiveEntitlement.Store(newEntitlement)
	slog.InfoContext(ctx, "Engine entitlement updated after plan change",
		slog.String("old_plan", oldPlan),
		slog.String("new_plan", newEntitlement.Plan))
	return nil
}

// engineHeartbeatInterval returns the Registry-issued heartbeat cadence without allowing local env overrides that could defer license checks indefinitely.
func engineHeartbeatInterval(entitlement models.RuntimeEntitlement) time.Duration {
	return time.Duration(entitlement.Normalized().HeartbeatIntervalSeconds) * time.Second
}

func engineHeartbeatLeaseCheckInterval(entitlement models.RuntimeEntitlement) time.Duration {
	interval := time.Duration(entitlement.Normalized().HeartbeatStaleAfterSeconds) * time.Second / 4
	if interval > 5*time.Second {
		return 5 * time.Second
	}
	if interval < 100*time.Millisecond {
		return 100 * time.Millisecond
	}
	return interval
}

func engineDurationFromEnv(name string, fallback time.Duration) time.Duration {
	raw := os.Getenv(name)
	if raw == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		slog.Warn("Invalid duration env, using default", slog.String("env", name), slog.String("value", raw), slog.Any("error", err))
		return fallback
	}
	return parsed
}

func engineIntFromEnv(name string, fallback int) int {
	raw := os.Getenv(name)
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil || parsed <= 0 {
		slog.Warn("Invalid integer env, using default", slog.String("env", name), slog.String("value", raw), slog.Any("error", err))
		return fallback
	}
	return parsed
}

// runtimeLifecycleInvalidator fans out durable app, family, and workspace-service
// lifecycle transitions to token caches, object caches, webhook streams, and MCP sessions.
type runtimeLifecycleInvalidator struct {
	streams *webhookstream.Registry
	tokens  atomic.Pointer[auth.CachedTokenValidator]
	objects atomic.Pointer[sandbox.LocalObjectCache]
}

// InvalidateAppRuntime evicts all volatile state bound to one deactivated app version.
func (r *runtimeLifecycleInvalidator) InvalidateAppRuntime(appID uuid.UUID) int {
	total := 0
	// Evict cached tokens first so racing requests fail authorization immediately.
	if validator := r.tokens.Load(); validator != nil {
		total += validator.InvalidateApp(appID)
	}
	// Close live webhook receivers bound to the deactivated app version.
	if r.streams != nil {
		total += r.streams.InvalidateAppRuntime(appID)
	}
	// Purge cached scope and service metadata for this app version.
	if cache := r.objects.Load(); cache != nil {
		cache.InvalidateAppRuntime(appID.String())
	}
	// Terminate hosted MCP sessions regardless of whether the app also generated an SDK.
	total += sandbox.TerminateMCPSessionsForApp(appID.String())
	return total
}

// InvalidateAppFamilyRuntime evicts cached token identities bound to an archived family.
func (r *runtimeLifecycleInvalidator) InvalidateAppFamilyRuntime(familyID uuid.UUID) int {
	validator := r.tokens.Load()
	// Validator may not be wired during partial startup or tests.
	if validator == nil {
		return 0
	}
	return validator.InvalidateAppFamily(familyID)
}

// InvalidateWorkspaceService marks a removed workspace service disabled in memory and evicts its cache.
func (r *runtimeLifecycleInvalidator) InvalidateWorkspaceService(serviceID uuid.UUID) {
	// Guard nil cache during startup or partial test harnesses.
	if cache := r.objects.Load(); cache != nil {
		cache.MarkServiceDisabled(serviceID)
	}
}

// ClearWorkspaceServiceDisabled clears the in-memory disabled marker when a service is re-added or re-enabled.
func (r *runtimeLifecycleInvalidator) ClearWorkspaceServiceDisabled(serviceID uuid.UUID) {
	// Guard nil cache during startup or partial test harnesses.
	if cache := r.objects.Load(); cache != nil {
		cache.ClearServiceDisabled(serviceID)
	}
}

// subscribeCacheInvalidation evicts execution objects, token caches, MCP sessions,
// and live webhook authorization from peer invalidation signals.
func subscribeCacheInvalidation(natsClient *messaging.NATSClient, localObjectCache *sandbox.LocalObjectCache, streamInvalidator store.AppRuntimeInvalidator) {
	// Missing core NATS leaves cache TTL plus webhook periodic revalidation as the bounded recovery path.
	if natsClient == nil || natsClient.Conn == nil {
		return
	}
	_, _ = natsClient.Conn.Subscribe("engine.cache.invalidate.sdk_scope.>", func(message *nats.Msg) {
		handleSDKScopeInvalidation(message, streamInvalidator)
	})
	_, _ = natsClient.Conn.Subscribe("engine.cache.invalidate.app_family.>", func(message *nats.Msg) {
		handleAppFamilyInvalidation(message, streamInvalidator)
	})
	_, _ = natsClient.Conn.Subscribe("engine.cache.invalidate.workspace_service.>", func(message *nats.Msg) {
		handleWorkspaceServiceInvalidation(message, localObjectCache, true)
	})
	_, _ = natsClient.Conn.Subscribe("engine.cache.invalidate.workspace_service_enabled.>", func(message *nats.Msg) {
		handleWorkspaceServiceInvalidation(message, localObjectCache, false)
	})
}

const operationCacheInvalidationSubject = "engine.operation_cache.invalidated"

// initEngineOperationCache constructs the bounded per-process OperationCache coordinator,
// wires cross-replica NATS invalidation pub/sub when NATS is configured, registers it as the
// process-default coordinator, and returns an idempotent shutdown drain callback.
func initEngineOperationCache(
	ctx context.Context,
	engineStore store.Store,
	masterKey []byte,
	natsClient *messaging.NATSClient,
) (*sandbox.OperationCache, func(), error) {
	var cacheStore store.OperationCacheStore
	// Bind durable PostgreSQL cache persistence when supported by the configured Engine store.
	if typedStore, ok := engineStore.(store.OperationCacheStore); ok {
		cacheStore = typedStore
	} else {
		slog.WarnContext(ctx, "Operation cache store unavailable; running with in-memory operation cache only")
	}

	var publish func(sandbox.OperationCacheInvalidationEvent)
	// Attach NATS invalidation fan-out when a live broker connection is configured.
	if natsClient != nil && natsClient.Conn != nil {
		conn := natsClient.Conn
		publish = func(evt sandbox.OperationCacheInvalidationEvent) {
			payload, err := json.Marshal(evt)
			// Log and skip malformed invalidation events rather than panicking during write completion.
			if err != nil {
				slog.WarnContext(ctx, "Failed to encode operation cache invalidation event", slog.Any("error", err))
				return
			}
			// Fail open on transient broker errors because authoritative DB generation checks still guard consistency.
			if err := conn.Publish(operationCacheInvalidationSubject, payload); err != nil {
				slog.WarnContext(ctx, "Failed to publish operation cache invalidation event", slog.Any("error", err))
			}
		}
	}

	oc := sandbox.NewOperationCache(sandbox.OperationCacheConfig{
		Store:               cacheStore,
		MasterKey:           masterKey,
		PublishInvalidation: publish,
	})

	var sub *nats.Subscription
	// Subscribe every replica to peer generation-bump notifications when NATS is configured.
	if natsClient != nil && natsClient.Conn != nil {
		var subErr error
		sub, subErr = natsClient.Conn.Subscribe(operationCacheInvalidationSubject, func(message *nats.Msg) {
			// Ignore empty payloads so stray pings never trigger parse noise.
			if message == nil || len(message.Data) == 0 {
				return
			}
			var evt sandbox.OperationCacheInvalidationEvent
			// Drop malformed JSON frames without corrupting local generation floors.
			if err := json.Unmarshal(message.Data, &evt); err != nil {
				slog.WarnContext(ctx, "Ignoring malformed operation cache invalidation event", slog.Any("error", err))
				return
			}
			// Require non-empty scope and operation keys before advancing generation floors or evicting LRU entries.
			if strings.TrimSpace(evt.ConnectionScopeKey) == "" || strings.TrimSpace(evt.OperationKey) == "" {
				return
			}
			oc.ApplyInvalidationEvent(evt.ConnectionScopeKey, evt.OperationKey, evt.NewGeneration)
		})
		// Propagate subscription registration failures on an explicitly configured NATS connection.
		if subErr != nil {
			return nil, nil, subErr
		}
	}

	sandbox.SetOperationCache(oc)

	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			// Unsubscribe from NATS first so no new invalidation callbacks fire during teardown.
			if sub != nil {
				_ = sub.Unsubscribe()
			}
			// Clear the global default coordinator only if this instance still owns it.
			if sandbox.OperationCacheFromContext(context.Background()) == oc {
				sandbox.ResetOperationCache()
			}
			// Drain in-flight background stale-while-revalidate refreshes before DB and NATS close.
			oc.WaitPendingRefreshes()
		})
	}
	return oc, cleanup, nil
}

// handleSDKScopeInvalidation validates one exact app subject before delegating
// to the runtime invalidator, which fans out to caches, receivers, and MCP sessions.
func handleSDKScopeInvalidation(message *nats.Msg, streamInvalidator store.AppRuntimeInvalidator) {
	appID, ok := parseInvalidationSubjectUUID(message.Subject, 5)
	// Invalid app identities cannot be forwarded into exact-app caches or receiver indexes.
	if !ok {
		return
	}
	// runtimeLifecycleInvalidator already invalidates token caches, webhook receivers, localObjectCache, and MCP sessions.
	if streamInvalidator != nil {
		streamInvalidator.InvalidateAppRuntime(appID)
	}
}

// handleAppFamilyInvalidation evicts cached token identities on peer replicas after family archival.
func handleAppFamilyInvalidation(message *nats.Msg, invalidator store.AppRuntimeInvalidator) {
	familyID, ok := parseInvalidationSubjectUUID(message.Subject, 5)
	// Reject malformed subjects so peers never touch unintended family caches.
	if !ok {
		return
	}
	// Only fan out when the configured invalidator implements family-level eviction.
	if familyInvalidator, supported := invalidator.(store.AppFamilyRuntimeInvalidator); supported {
		familyInvalidator.InvalidateAppFamilyRuntime(familyID)
	}
}

// handleWorkspaceServiceInvalidation updates the peer replica's in-memory disabled service set.
func handleWorkspaceServiceInvalidation(message *nats.Msg, localObjectCache *sandbox.LocalObjectCache, disabled bool) {
	serviceID, ok := parseInvalidationSubjectUUID(message.Subject, 5)
	// Ignore malformed subjects or harnesses without a local object cache.
	if !ok || localObjectCache == nil {
		return
	}
	// Removal subjects mark the service disabled immediately; re-enable subjects clear the marker.
	if disabled {
		localObjectCache.MarkServiceDisabled(serviceID)
		return
	}
	localObjectCache.ClearServiceDisabled(serviceID)
}

// parseInvalidationSubjectUUID parses the trailing UUID from a fixed-depth cache invalidation subject.
func parseInvalidationSubjectUUID(subject string, segments int) (uuid.UUID, bool) {
	parts := strings.Split(subject, ".")
	// Exact segment count prevents malformed subjects from causing broad invalidation.
	if len(parts) != segments {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(parts[segments-1])
	// Reject nil or malformed UUIDs before mutating any cache or session index.
	if err != nil || id == uuid.Nil {
		return uuid.Nil, false
	}
	return id, true
}

func loadMasterKey(ctx context.Context) []byte {
	masterKey, err := store.MasterKeyFromEnv()
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: Failed to load FUSED_ENCRYPTION_KEY", slog.Any("error", err))
		os.Exit(1)
	}
	return masterKey
}

type engineRouterDeps struct {
	bridgeHost               *bridgehost.Server
	workers                  *engineWorkers
	ctx                      context.Context
	cfg                      *config.Config
	natsClient               *messaging.NATSClient
	engineStore              store.Store
	registryClient           *sandbox.HTTPRegistryClient
	registryProxy            api.Forwarder
	localObjectCache         sandbox.ObjectCache
	configStore              store.ConfigRepository
	masterKey                []byte
	connectRedirectURI       string
	controlAuth              *accesscontrol.Authenticator
	managedLogin             api.ManagedLoginService
	cliLogin                 api.CLILoginService
	browserSession           api.BrowserSessionService
	browserCookies           *browserauth.CookieManager
	providerRateLimits       store.ProviderRateLimitStore
	tokenValidator           auth.TokenValidator
	appTokenRevoker          api.AppTokenRevoker
	oauthProvider            api.OAuthProviderService
	managedAuthBroker        *managedauthbroker.Service
	managedAuthConnect       *managedauthbroker.ConnectService
	managedAuthCatalog       *managedauthbroker.CatalogStore
	managedAuthAdminKey      string
	managedAuthInstalls      *managedauthbroker.Store
	managedAuthClient        *managedauthclient.Service
	managedAuthConnectClient *managedauthclient.ConnectClient
	managedWebhookBroker     *webhookrelay.Broker
	connectHookRunner        api.ConnectHookRunner
	onLifecycleHookExecutor  func(sandbox.LifecycleHookExecutor)
}

// probeExecutionWorkerReadiness reports actual isolation availability even on optional-worker installations.
func probeExecutionWorkerReadiness(check func(context.Context) bool) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return check(ctx)
}

// executionWorkerBlocksReadiness preserves raw-operation availability while enforcing hosted isolation requirements.
func executionWorkerBlocksReadiness(ready bool) bool {
	return !ready && os.Getenv("FUSED_UNIFIED_APP_WORKER_REQUIRED") == "true"
}

// buildEngineRouter binds the resolved deployment policy and mounts Engine runtime and control adapters on one process-owned origin.
func buildEngineRouter(deps engineRouterDeps) chi.Router {
	// Router
	r := chi.NewRouter()
	r.Use(discardInboundRequestID)
	r.Use(middleware.RequestID)
	r.Use(middleware.Recoverer)
	// Embedded SPA assets are many small JS/CSS chunks; compressing here keeps
	// local Engine hosting close to what a CDN would normally do for the UI.
	// JSON stays uncompressed so proxied GraphQL does not add buffering while
	// we are diagnosing browser-side TTFB.
	r.Use(middleware.Compress(5, "text/html", "text/css", "text/javascript", "application/javascript", "image/svg+xml"))

	// This middleware must run before proxy routes: paths such as /integrations
	// are both SPA routes and Registry API routes, so the request shape decides.
	// API discovery and browser settings share the same loaded public URL, including YAML-only deployments.
	r.Use(api.EnginePublicURLMiddleware(deps.cfg.Engine.PublicURL))
	uiFS := backend.GetUIFS()
	r.Use(api.EmbeddedUIMiddleware(uiFS, api.EmbeddedUIRuntimeConfig{
		EnginePublicURL:     deps.cfg.Engine.PublicURL,
		EnginePublicGRPCURL: deps.cfg.Engine.PublicGRPCURL,
	}))
	// Serve the static sign-in/settings shell during suspension; API and execution traffic still pass through the license gate.
	r.Use(enginemiddleware.LicenseEnforcement)
	// MCP clients discover the runtime issuer before supplying an execution credential.
	r.Use(api.MCPAuthDiscovery(deps.cfg.Engine.PublicURL, deps.engineStore))
	auditRecorder, _ := deps.engineStore.(accesscontrol.AuditRecorder)
	r.Use(controlActorMiddlewareWithAudit(deps.controlAuth, auditRecorder, deps.browserCookies))
	r.Use(controlGraphQLAuditMiddleware(auditRecorder))
	r.Use(controlAuthorizationMiddlewareWithAudit(accesscontrol.SnapshotAuthorizer{}, newControlRequirementResolver(deps.engineStore, deps.configStore), auditRecorder))
	// Workspace-wide agent transport shares the authenticated control origin.
	mountFusedAgent(r, deps)
	// Fixtures may omit Bridge; production injects one host for HTTP and gRPC.
	if deps.bridgeHost != nil {
		deps.bridgeHost.MountHTTP(r, deps.cfg.Engine.PublicURL, deps.cfg.Engine.PublicGRPCURL)
	}
	api.MountBrowserSessionRoutes(r, deps.browserSession)
	api.MountManagedIdentityRoutes(r, deps.managedLogin, deps.browserCookies)
	api.MountCLILoginRoutes(r, deps.cliLogin, deps.browserSession)
	api.MountOAuthProviderRoutes(r, deps.oauthProvider, deps.engineStore, deps.browserSession, deps.browserCookies, "/login", deps.cfg.Engine.PublicURL)
	api.MountMCPOAuthRoutes(r, deps.oauthProvider, deps.engineStore, deps.browserSession, deps.browserCookies, deps.cfg.Engine.PublicURL)
	api.MountRuntimeOAuthRoutes(r, deps.oauthProvider, deps.engineStore, deps.configStore, deps.registryClient, deps.browserSession, deps.browserCookies, deps.cfg.Engine.PublicURL)
	if deps.managedAuthBroker != nil {
		managedauthbroker.MountRoutes(r, deps.managedAuthBroker)
		managedauthbroker.MountConnectRoutes(r, deps.managedAuthConnect, deps.managedAuthInstalls)
		mountWebhookRelayRoutes(r, deps)
		managedauthbroker.MountAdminRoutes(r, deps.managedAuthCatalog, deps.masterKey, deps.managedAuthAdminKey)
	}
	if deps.managedAuthClient != nil {
		managedauthclient.MountRoutes(r, deps.managedAuthClient)
	}

	// One server instance owns REST, MCP, and connect-hook Unified App execution so all
	// paths share the same worker pool, physical runtime, and bundle verification.
	executionServer := api.NewEngineGRPCServer(
		deps.engineStore, deps.registryClient, deps.masterKey, deps.configStore, deps.natsClient, deps.tokenValidator, deps.managedAuthConnectClient, deps.connectRedirectURI,
	)
	executionServer.ConfigureBridgeHost(deps.bridgeHost)
	// Config.Load has already validated this policy; pass the same resolved YAML to every HTTP/MCP app adapter.
	if err := executionServer.ConfigureUnifiedAppAdmission(deps.cfg.Engine.UnifiedApps); err != nil {
		// Invalid embedded startup wiring must never leave an executor silently using different limits.
		slog.Error("FATAL: Failed to configure Unified App admission", "error", err)
		panic(err)
	}
	// Expose connect lifecycle hook execution to /workspace/connect/callback without global mutable state.
	deps.connectHookRunner = executionServer
	// Expose Manifest v2 useWebhook hook execution to the lifecycle coordinator without cyclic imports.
	if deps.onLifecycleHookExecutor != nil {
		deps.onLifecycleHookExecutor(executionServer)
	}

	// Exact Engine-owned control routes must be registered before Registry
	// prefix mounts so /sdks/{app_id}/download resolves locally while generation
	// and job-stream routes under /sdks continue through the Registry proxy.
	registerNativeRESTControlRoutes(r, deps)
	registerProxyRoutesWithRuntimeContracts(r, deps.registryProxy, deps.engineStore, deps.registryClient)

	engineEnvironment := observability.EngineEnvironment()
	workerReady := probeExecutionWorkerReadiness(sandbox.IsCapabilityWorkerAvailable)
	r.Get("/health", func(w http.ResponseWriter, req *http.Request) {
		// Hosted readiness must expose a missing or namespace-denied worker before accepting app traffic.
		if executionWorkerBlocksReadiness(workerReady) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(healthResponse{Status: "execution worker unavailable", Plane: "engine", Environment: engineEnvironment})
			return
		}
		client := &http.Client{Timeout: 2 * time.Second}
		healthTarget := deps.cfg.Engine.EffectiveCloudRegistryEndpoint()
		// Check Local Registry reachability when an Enterprise Local Registry is configured.
		if trimmed := deps.cfg.Engine.EffectiveLocalRegistryEndpoint(); trimmed != "" {
			healthTarget = trimmed
		}
		resp, err := client.Get(healthTarget)
		status := "ok"
		if err != nil || resp.StatusCode >= 500 {
			status = "degraded, serving from local copy"
		} else if resp != nil {
			resp.Body.Close()
		}
		// environment is a pure observability/UX label (Task 8) so the CLI
		// can warn "you're talking to production" before a destructive
		// workspace apply -- it has no bearing on health status itself.
		body, _ := json.Marshal(healthResponse{Status: status, Plane: "engine", Environment: engineEnvironment, UnifiedAppWorkerReady: workerReady})
		w.Write(body)
	})

	secretResolver := sandbox.NewSecretResolver(deps.engineStore, deps.masterKey)
	// Ingress retains bounded encrypted evidence separately from ordinary execution receipts.
	sandbox.SetWebhookDiagnosticsStore(deps.engineStore, deps.masterKey)

	// Production startup keeps promoted Unified Apps resident only while their plan permits it.
	if deps.ctx != nil {
		executionServer.StartUnifiedAppWarmReconciler(deps.ctx)
	}
	// Hosted MCP tools invoke the same durable command on this exact Engine server instance.
	sandbox.SetMCPCapabilityAdapter(executionServer)
	// Discovery reuses the licensed Registry client without introducing provider credentials in Engine.
	sandbox.SetMCPOperationClassifier(deps.registryClient)
	// MCP skill prose uses the Registry LLM only when the operator opts in; otherwise every skill uses the template.
	if deps.cfg.Engine.MCPSkillPolish {
		mcpskill.SetPolisher(deps.registryClient)
		slog.Info("MCP skill prose polishing enabled", "source", "engine.mcp_skill_polish")
	}
	sandbox.InitSandbox(
		r, deps.natsClient, deps.cfg, deps.localObjectCache, deps.tokenValidator, deps.engineStore, deps.engineStore, deps.configStore, secretResolver,
		deps.providerRateLimits, port, executionServer.StartConnectSession,
	)
	// Automatic webhook triggers start only after the shared physical dispatcher and cache are available.
	if deps.ctx != nil && deps.workers != nil {
		deps.workers.unifiedAppWebhooks = startUnifiedAppWebhookExecution(deps.ctx, executionServer)
		deps.workers.unifiedAppSchedules = startUnifiedAppScheduleExecution(deps.ctx, executionServer)
	}
	// Runtime REST execution reuses the same process-wide sandbox cache and
	// dispatcher initialized above; it never loops back through network gRPC.
	api.MountAppExecutionRoute(r, executionServer)
	// Direct A2A and app discovery share the same live registry and authorization evaluator.
	api.MountAgentRuntimeRoutes(r, executionServer, deps.cfg.Engine.PublicURL)
	// Hosted capabilities share this server's family-token authority and physical dispatcher.
	api.MountUnifiedAppRoutes(r, executionServer)
	// Execution reads use the handle issued by the hosted capability route above.
	api.MountExecutionResultRoutes(r, executionServer)
	// SDK and MCP webhook delivery uses EngineGRPCServer.SubscribeWebhooks.
	// Engine-native MCP GraphQL surface (list/deploy/kill/reactivate/delete +
	// analytics) -- a distinct endpoint from POST /graphql, which is a pure
	// Registry forward-proxy with no resolvers of its own (graphql_proxy.go).
	if err := api.MountMCPGraphQLRoute(r, deps.configStore, deps.engineStore, deps.registryClient, deps.registryClient, deps.masterKey, deps.connectRedirectURI, deps.oauthProvider, deps.managedAuthConnectClient, deps.controlAuth); err != nil {
		slog.Error("failed to mount mcp graphql route", slog.Any("error", err))
		os.Exit(1)
	}

	// NotFound fallback for any path the router doesn't know about.
	// At this point browser navigations are already handled by the middleware
	// above, so this only serves unmatched API paths as 404.
	r.NotFound(func(w http.ResponseWriter, req *http.Request) {
		http.NotFound(w, req)
	})
	return r
}

func newManagedLoginService(
	ctx context.Context,
	engineStore store.Store,
	registryClient *sandbox.HTTPRegistryClient,
	authenticator *accesscontrol.Authenticator,
	masterKey []byte,
) *managedauth.Service {
	identityStore, ok := engineStore.(store.ManagedIdentityStore)
	if !ok {
		slog.ErrorContext(ctx, "Managed login store is unavailable")
		return nil
	}
	service, err := managedauth.NewService(identityStore, registryClient, authenticator, masterKey)
	if err != nil {
		slog.ErrorContext(ctx, "Managed login service is unavailable")
		return nil
	}
	service.StartCleanupWorker(ctx, time.Minute)
	return service
}

func newBrowserSessionService(
	ctx context.Context,
	engineStore store.Store,
	registryClient *sandbox.HTTPRegistryClient,
	authenticator *accesscontrol.Authenticator,
	masterKey []byte,
) (*browserauth.CookieManager, *browserauth.Service) {
	cookies, err := browserauth.NewCookieManager(masterKey)
	if err != nil {
		slog.ErrorContext(ctx, "Browser session cookies are unavailable")
		return nil, nil
	}
	sessionStore, ok := engineStore.(store.BrowserSessionStore)
	if !ok {
		slog.ErrorContext(ctx, "Browser session store is unavailable")
		return cookies, nil
	}
	service, err := browserauth.NewService(sessionStore, authenticator, cookies, registryClient, masterKey)
	if err != nil {
		slog.ErrorContext(ctx, "Browser session service is unavailable")
		return cookies, nil
	}
	return cookies, service
}

func newCLILoginService(
	ctx context.Context,
	engineStore store.Store,
	authenticator *accesscontrol.Authenticator,
) *cliauth.Service {
	loginStore, ok := engineStore.(store.CLILoginStore)
	if !ok {
		slog.ErrorContext(ctx, "CLI login store is unavailable")
		return nil
	}
	service, err := cliauth.NewService(loginStore, authenticator)
	if err != nil {
		slog.ErrorContext(ctx, "CLI login service is unavailable")
		return nil
	}
	return service
}

func newOAuthProviderService(
	ctx context.Context,
	engineStore store.Store,
	authenticator *accesscontrol.Authenticator,
) *oauthprovider.Service {
	oauthStore, ok := engineStore.(store.OAuthClientStore)
	if !ok {
		slog.ErrorContext(ctx, "OAuth provider store is unavailable")
		return nil
	}
	service, err := oauthprovider.NewService(oauthStore, authenticator)
	if err != nil {
		slog.ErrorContext(ctx, "OAuth provider service is unavailable")
		return nil
	}
	service.StartCleanupWorker(ctx, time.Minute)
	return service
}

// managedAuthBrokerDeps bundles the pieces buildEngineRouter needs to mount
// the broker's enrollment and connect-proxy routes. Every field is nil
// unless this Engine is explicitly configured as Fused's managed-auth
// broker (EngineConfig.ManagedAuthBrokerEnabled); buildEngineRouter treats a
// nil managedAuthBroker service as "do not mount any of these routes."
type managedAuthBrokerDeps struct {
	service  *managedauthbroker.Service
	connect  *managedauthbroker.ConnectService
	catalog  *managedauthbroker.CatalogStore
	installs *managedauthbroker.Store
}

func newManagedAuthBrokerDeps(ctx context.Context, database *pgxpool.Pool, masterKey []byte, cfg *config.Config) managedAuthBrokerDeps {
	if !cfg.Engine.ManagedAuthBrokerEnabled {
		return managedAuthBrokerDeps{}
	}
	installs := managedauthbroker.NewStore(database)
	verifier := managedauthbroker.NewRegistryTicketVerifier(cfg.Engine.EffectiveCloudRegistryEndpoint(), nil)
	service, err := managedauthbroker.NewService(installs, verifier)
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: managed-auth broker service is unavailable despite being enabled", slog.Any("error", err))
		os.Exit(1)
	}
	catalog := managedauthbroker.NewCatalogStore(database)
	connect, err := managedauthbroker.NewConnectService(catalog, masterKey, nil)
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: managed-auth connect service is unavailable despite being enabled", slog.Any("error", err))
		os.Exit(1)
	}
	return managedAuthBrokerDeps{service: service, connect: connect, catalog: catalog, installs: installs}
}

// managedAuthClientDeps bundles this installation's managed-auth *client*
// pieces: nil (service and connect both) unless Registry announced a broker
// for this deployment in the handshake -- an Engine carries no managed-auth
// config of its own. It does not enroll synchronously here: a broker outage
// at boot must not block Engine startup, so the background worker reuses the existing credential
// and retries enrollment or refresh failures on its own interval.
type managedAuthClientDeps struct {
	service *managedauthclient.Service
	connect *managedauthclient.ConnectClient
}

// newManagedAuthClientDeps wires the advertised broker and starts idempotent enrollment reconciliation.
func newManagedAuthClientDeps(ctx context.Context, database *pgxpool.Pool, masterKey []byte, brokerURL string, registryClient *sandbox.HTTPRegistryClient) managedAuthClientDeps {
	// Only Registry-advertised capability enables automatic enrollment.
	if brokerURL == "" {
		return managedAuthClientDeps{}
	}
	store := managedauthclient.NewStore(database)
	broker := managedauthclient.NewHTTPBrokerClient(brokerURL, nil)
	service, err := managedauthclient.NewService(store, registryClient, broker, masterKey)
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: managed-auth client service is unavailable despite Registry announcing a broker", slog.Any("error", err))
		os.Exit(1)
	}
	service.StartRefreshWorker(ctx, 30*time.Second)
	connect := managedauthclient.NewConnectClient(brokerURL, service, nil)
	return managedAuthClientDeps{service: service, connect: connect}
}

// Request IDs are audit identifiers, so they must be generated inside Engine
// rather than copied from a caller-controlled header that may contain secrets.
func discardInboundRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del(middleware.RequestIDHeader)
		next.ServeHTTP(w, r)
	})
}

func startWebhookServer(ctx context.Context, r chi.Router) *http.Server {
	if webhookPort == "" || webhookPort == port {
		sandbox.InitWebhookRoutes(r)
		return nil
	}

	wr := chi.NewRouter()
	wr.Use(middleware.RequestID)
	wr.Use(middleware.Recoverer)
	sandbox.InitWebhookRoutes(wr)

	webhookSrv := newWebhookHTTPServer(wr)
	go serveHTTPServer(ctx, webhookSrv, "Starting Dedicated Webhook Server", slog.String("port", webhookPort), "Webhook Server failed")
	return webhookSrv
}

func newWebhookHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              ":" + webhookPort,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}

func startEngineHTTPServer(ctx context.Context, r chi.Router) *http.Server {
	srv := &http.Server{
		Addr:         ":" + port,
		Handler:      r,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 60 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	go serveHTTPServer(ctx, srv, "Engine Server starting", slog.String("addr", ":"+port), "Server failed")
	return srv
}

func serveHTTPServer(ctx context.Context, srv *http.Server, startMessage string, attr slog.Attr, errorMessage string) {
	slog.InfoContext(ctx, startMessage, attr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.ErrorContext(ctx, errorMessage, slog.Any("error", err))
		os.Exit(1)
	}
}

// startEngineGRPCServer injects the same canonical callback identity used by HTTP and GraphQL consent flows.
func startEngineGRPCServer(ctx context.Context, engineStore store.Store, registryClient *sandbox.HTTPRegistryClient, masterKey []byte, configStore store.ConfigRepository, natsClient *messaging.NATSClient, tokenValidator auth.TokenValidator, webhookStreams *webhookstream.Registry, managedConnect *managedauthclient.ConnectClient, redirectURI string, bridgeHost *bridgehost.Server) *grpc.Server {
	listenAddress := engineGRPCListenAddress(grpcHost, grpcPort)
	lis, err := net.Listen("tcp", listenAddress)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to listen for gRPC", slog.Any("error", err))
		os.Exit(1)
	}

	grpcServer := grpc.NewServer(
		grpc.StatsHandler(otelgrpc.NewServerHandler()),
		grpc.UnaryInterceptor(enginemiddleware.UnaryLicenseEnforcement),
		grpc.StreamInterceptor(enginemiddleware.StreamLicenseEnforcement),
	)
	// Bridge owns its installation authentication independently of app execution tokens.
	bridgev1.RegisterBridgeServiceServer(grpcServer, bridgeHost)
	// SubscribeWebhooks needs both dependencies to resolve the configured
	// attachment and bridge its durable JetStream consumer to the gRPC stream.
	executionServer := api.NewEngineGRPCServerWithWebhookStreams(engineStore, registryClient, masterKey, configStore, natsClient, tokenValidator, webhookStreams, managedConnect, redirectURI)
	executionServer.ConfigureBridgeHost(bridgeHost)
	enginev1.RegisterEngineServiceServer(grpcServer, executionServer)

	go serveGRPCServer(ctx, grpcServer, lis, listenAddress)
	return grpcServer
}

func engineGRPCListenAddress(host, port string) string {
	if strings.TrimSpace(host) == "" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

func serveGRPCServer(ctx context.Context, grpcServer *grpc.Server, lis net.Listener, listenAddress string) {
	slog.InfoContext(ctx, "Starting Engine gRPC Server", slog.String("address", listenAddress))
	if err := grpcServer.Serve(lis); err != nil {
		slog.ErrorContext(ctx, "gRPC Server failed", slog.Any("error", err))
		os.Exit(1)
	}
}

// waitForEngineShutdown shares one bounded drain budget across both HTTP and streaming transports.
func waitForEngineShutdown(ctx context.Context, cancel context.CancelFunc, srv *http.Server, webhookSrv *http.Server, grpcServer *grpc.Server) {
	// Graceful shutdown
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(quit)
	<-quit
	slog.InfoContext(ctx, "Shutting down Engine...")

	cancel()

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer shutdownCancel()

	// Report an exhausted HTTP drain budget before stopping the remaining transports.
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.ErrorContext(shutdownCtx, "Server forced to shutdown", slog.Any("error", err))
	}

	shutdownWebhookServer(shutdownCtx, webhookSrv)

	shutdownGRPCServer(shutdownCtx, grpcServer)
	slog.InfoContext(shutdownCtx, "Engine exited")
}

func shutdownWebhookServer(ctx context.Context, webhookSrv *http.Server) {
	if webhookSrv != nil {
		if err := webhookSrv.Shutdown(ctx); err != nil {
			slog.ErrorContext(ctx, "Webhook Server forced to shutdown", slog.Any("error", err))
		}
	}
}

// initDependencies connects Engine-owned stores from the configuration already used by telemetry startup.
func initDependencies(ctx context.Context, cfg *config.Config) (*config.Config, *pgxpool.Pool, *messaging.NATSClient, nats.KeyValue) {
	database, err := db.InitEnginePostgres(ctx, engineDatabaseURL(cfg))
	if err != nil {
		slog.ErrorContext(ctx, "Failed to connect to PostgreSQL", slog.Any("error", err))
		os.Exit(1)
	}

	natsClient, err := messaging.ConnectNATS()
	if err != nil {
		slog.ErrorContext(ctx, "Failed to connect to NATS", slog.Any("error", err))
		os.Exit(1)
	}
	if err := natsClient.InitStream("WEBHOOKS", []string{"webhooks.>"}); err != nil {
		slog.ErrorContext(ctx, "Failed to init WEBHOOKS stream", slog.Any("error", err))
		os.Exit(1)
	}
	if err := natsClient.InitStream(messaging.FusedEngineStream, messaging.FusedEngineStreamSubjects()); err != nil {
		slog.ErrorContext(ctx, "Failed to init FUSED_ENGINE_EVENTS stream", slog.Any("error", err))
		os.Exit(1)
	}
	rateLimitKV, err := natsClient.InitProviderRateLimitBucket()
	if err != nil {
		slog.ErrorContext(ctx, "Failed to init provider rate-limit KV", slog.Any("error", err))
		os.Exit(1)
	}
	return cfg, database, natsClient, rateLimitKV
}

// shutdownGRPCServer lets in-flight calls drain but prevents persistent Bridge streams from blocking exit.
func shutdownGRPCServer(ctx context.Context, server *grpc.Server) {
	drained := make(chan struct{})
	// Run the blocking drain independently so the shared shutdown deadline remains enforceable.
	go func() {
		server.GracefulStop()
		close(drained)
	}()
	// Persistent streams must be closed once the process-wide drain budget expires.
	select {
	case <-drained:
		return
	case <-ctx.Done():
		server.Stop()
		<-drained
	}
}
