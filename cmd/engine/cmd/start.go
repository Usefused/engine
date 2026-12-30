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
	"github.com/Usefused/engine/internal/engine/managedauth"
	"github.com/Usefused/engine/internal/engine/managedauthbroker"
	"github.com/Usefused/engine/internal/engine/managedauthclient"
	enginemiddleware "github.com/Usefused/engine/internal/engine/middleware"
	"github.com/Usefused/engine/internal/engine/oauthprovider"
	"github.com/Usefused/engine/internal/engine/oidcverify"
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
	postgresStore := store.NewPostgresStore(database)
	masterKey := loadMasterKey(ctx)
	connectRedirectURI, err := configuredConnectRedirectURI(cfg.Engine.PublicURL)
	// A configured public identity must be safe because request hosts never participate in OAuth redirects.
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: Engine public URL is invalid", slog.String("error_code", "engine_public_url_invalid"))
		os.Exit(1)
	}
	webhookStreams := webhookstream.NewRegistry()
	engineStore := store.NewCachedStoreWithAppRuntimeInvalidator(postgresStore, natsClient, webhookStreams)
	rateLimits := requireProviderRateLimitCoordinator(ctx, rateLimitKV, postgresStore)
	defer func() { _ = rateLimits.Close() }()
	cloudRegistryEndpoint := cfg.Engine.EffectiveCloudRegistryEndpoint()
	registryClient := sandbox.NewHTTPRegistryClient(cloudRegistryEndpoint, envLicense)
	// Custom chat credentials stay in Engine. Cloud must skip optional AI instead of spending credits behind that configuration.
	registryClient.SkipOptionalAI = strings.TrimSpace(cfg.Engine.AI.Gateway.BaseURL) != ""
	if err := configureRegistryEngineIdentity(ctx, engineStore, registryClient); err != nil {
		slog.ErrorContext(ctx, "FATAL: Failed to configure Engine installation identity", slog.Any("error", err))
		os.Exit(1)
	}

	accountID, entitlement, authorizationRevision, managedAuthBrokerURL := bootstrapRegistryIdentity(ctx, engineStore, registryClient, envLicense)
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
	engineWorkers := startEngineWorkers(ctx, engineStore, natsClient, cfg.Engine, masterKey)
	engineWorkers.providerRateLimits = startProviderRateLimitProjection(ctx, postgresStore, natsClient)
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
	// Idle SDK sessions must release removed service schemas as well as rejecting subsequent calls.
	localObjectCache.StartLifecycleEviction(ctx)
	subscribeCacheInvalidation(natsClient, localObjectCache, webhookStreams)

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
	effectiveJWTIssuer := effectiveEngineJWTIssuer(cfg)
	oidcJWKSCache := oidcverify.NewJWKSCache(oidcverify.JWKSCacheOptions{})
	var signingKeyRing *auth.SigningKeyRing
	if signingStore, ok := engineStore.(store.SigningKeyStore); ok {
		signingKeyRing = auth.NewSigningKeyRing(signingStore)
		// Bootstrap or load Engine's Ed25519 JWT signing key ring atomically before opening runtime listeners.
		if err := signingKeyRing.BootstrapAndLoad(ctx); err != nil {
			slog.ErrorContext(ctx, "FATAL: Failed to initialize Engine signing key ring", slog.String("error_code", "signing_key_ring_init_failed"), slog.Any("error", err))
			os.Exit(1)
		}
	}

	var executionTokenValidator auth.ExecutionTokenValidator
	var executionTokenRevoker *apptokeninvalidation.ExecutionTokenRevokerService
	var executionTokenInvalidator *apptokeninvalidation.FanoutInvalidator
	var executionTokenPublisher *apptokeninvalidation.ExecutionTokenPublisher
	var grantBroadcaster *apptokeninvalidation.ExecutionGrantBroadcaster
	var signingKeyPublisher *apptokeninvalidation.SigningKeyPublisher
	var signingKeyInvalidator api.SigningKeyCacheInvalidator
	var oidcProviderPublisher *apptokeninvalidation.OIDCProviderPublisher
	var tokenRuntimeExecutor *sandbox.TokenRuntimeExecutor
	var tokenMCPHandler *sandbox.TokenMCPHandler
	var eventStreamHandler *api.EventStreamHandler
	eventStreamShutdownCtx, cancelEventStreams := context.WithCancel(ctx)
	engineWorkers.eventStreamCancel = cancelEventStreams
	// Wire workspace execution token + minted Ed25519 JWT validation, single flat-catalog runtime (/v1/execute, /v1/catalog, /mcp),
	// real QuickJS WASM capability execution, SSE webhook streaming (/v1/events/stream), and unified token/Grant revocation fanout.
	if execTokenStore, ok := engineStore.(store.ExecutionTokenStore); ok && execTokenStore.ExecutionTokens() != nil {
		staticTokenValidator := auth.NewExecutionTokenValidator(execTokenStore.ExecutionTokens())
		var mintedJWTValidator *auth.MintedJWTValidator
		// Wire zero-DB-hot-path minted Ed25519 JWT validation whenever ExecutionGrantStore and SigningKeyRing are active.
		if grantStore, okGrant := engineStore.(store.ExecutionGrantStore); okGrant && signingKeyRing != nil {
			grantStateCache := auth.NewGrantStateCache(grantStore)
			mintedJWTValidator = auth.NewMintedJWTValidator(auth.MintedJWTValidatorOptions{
				KeyRing:          signingKeyRing,
				GrantCache:       grantStateCache,
				RevokedLoader:    grantStore,
				ExpectedIssuer:   effectiveJWTIssuer,
				ExpectedAudience: effectiveJWTIssuer,
			})
			// Hydrate unexpired short-lived JTI tombstones from Postgres on startup.
			if hydrateErr := mintedJWTValidator.HydrateRevokedJTIs(ctx); hydrateErr != nil {
				slog.WarnContext(ctx, "Initial revoked minted JTI hydration failed; validator will retry lazily", slog.Any("error", hydrateErr))
			}
		}
		compositeValidator := auth.NewCompositeExecutionTokenValidator(staticTokenValidator, mintedJWTValidator)
		executionTokenValidator = compositeValidator
		signingKeyInvalidator = compositeValidator

		tokenQuotaLimiter := auth.NewTokenQuotaLimiter()
		tokenDispatcher := engine.NewDispatcherWithProviderRateLimits(rateLimits)
		flatCatalog := sandbox.NewFlatCatalogResolver(engineStore, accountID)
		piiVault := sandbox.NewPIIVault()
		engineWorkers.piiVault = piiVault
		tokenPhysical := sandbox.NewTokenPhysicalExecutor(engineStore, masterKey, tokenDispatcher, authRefreshCoordinator, accountID)
		tokenPhysical.SetPIIRuntime(piiVault, flatCatalog)
		opCache, opCacheSub := startOperationCacheCoordinator(ctx, engineStore, natsClient, masterKey)
		tokenPhysical.SetOperationCache(opCache)
		// Wire fused_published_services cache(ttl, { stale, clearedBy }) policies onto live native and capability calls.
		tokenPhysical.SetCachePolicyResolver(sandbox.NewPublishedServiceCachePolicyResolver(engineStore))
		engineWorkers.operationCache = opCache
		engineWorkers.operationCacheSub = opCacheSub
		var tokenCapability sandbox.CapabilityEntryExecutor
		sharedQJS, qjsErr := sandbox.SharedCapabilityWasmEngine()
		// Wire production QuickJS WASM capability execution when initialized; fail closed on app:fn if unavailable.
		if qjsErr != nil {
			slog.WarnContext(ctx, "QuickJS WASM capability runtime unavailable for token execution", slog.Any("error", qjsErr))
		} else {
			tokenCapability = sandbox.NewTokenCapabilityExecutor(sharedQJS, flatCatalog, tokenPhysical, sandbox.WithCapabilityPIIVault(piiVault))
		}
		tokenRuntimeExecutor = sandbox.NewTokenRuntimeExecutor(flatCatalog, tokenPhysical, tokenCapability, tokenQuotaLimiter)
		tokenRuntimeExecutor.SetPIIVault(piiVault)
		tokenMCPHandler = sandbox.NewTokenMCPHandler(executionTokenValidator, tokenRuntimeExecutor)
		tokenMCPHandler.SetPIIVault(piiVault)
		engineWorkers.tokenMCPHandler = tokenMCPHandler

		eventStreamHandler = api.NewEventStreamHandler(api.EventStreamConfig{
			AccountID:       accountID,
			Validator:       executionTokenValidator,
			ServiceResolver: api.NewStoreEventStreamServiceResolver(engineStore),
			Broker:          api.NewNATSEventStreamBroker(natsClient),
			AckSigningKey:   api.DeriveEventAckSigningKey(masterKey),
		})

		// CRITICAL ORDERING: compositeValidator MUST remain FIRST so Grant/token cache eviction completes
		// before live MCP session, SSE event stream hub, and ephemeral PII vault teardown begins.
		executionTokenInvalidator = apptokeninvalidation.NewFanoutInvalidator(
			compositeValidator,
			tokenMCPHandler,
			eventStreamHandler,
			piiVault,
		)
		executionTokenPublisher = apptokeninvalidation.NewExecutionTokenPublisher(natsClient)
		executionTokenRevoker, err = apptokeninvalidation.NewExecutionTokenRevokerService(
			execTokenStore.ExecutionTokens(),
			executionTokenInvalidator,
			executionTokenPublisher,
		)
		// Fail closed at startup if execution-token revocation propagation cannot be constructed.
		if err != nil {
			slog.ErrorContext(ctx, "FATAL: Failed to initialize execution-token invalidation", slog.String("error_code", "execution_token_invalidation_init_failed"))
			os.Exit(1)
		}
		execInvalidations, execWorkerErr := apptokeninvalidation.StartExecutionTokenWorker(natsClient.JS, executionTokenInvalidator)
		// Fail closed if peer parent-token revocation fanout cannot subscribe to JetStream.
		if execWorkerErr != nil {
			slog.ErrorContext(ctx, "FATAL: Failed to start execution-token invalidation subscriber", slog.Any("error", execWorkerErr))
			os.Exit(1)
		}
		engineWorkers.executionTokenInvalidations = execInvalidations

		// Wire cross-replica Execution Grant invalidation broadcaster and subscriber.
		grantPublisher := apptokeninvalidation.NewExecutionGrantPublisher(natsClient)
		grantBroadcaster = apptokeninvalidation.NewExecutionGrantBroadcaster(executionTokenInvalidator, grantPublisher)
		grantInvalidations, grantWorkerErr := apptokeninvalidation.StartExecutionGrantWorker(natsClient.JS, executionTokenInvalidator)
		if grantWorkerErr != nil {
			slog.ErrorContext(ctx, "FATAL: Failed to start execution-grant invalidation subscriber", slog.Any("error", grantWorkerErr))
			os.Exit(1)
		}
		engineWorkers.executionGrantInvalidations = grantInvalidations

		// Wire cross-replica signing key rotation and emergency compromise revocation propagation.
		signingKeyPublisher = apptokeninvalidation.NewSigningKeyPublisher(natsClient)
		if signingKeyRing != nil {
			keyWorker, keyWorkerErr := apptokeninvalidation.StartSigningKeyWorker(natsClient.JS, func(cbCtx context.Context, event apptokeninvalidation.SigningKeyUpdatedEvent) {
				api.HandleSigningKeyPeerUpdate(cbCtx, signingKeyRing, signingKeyInvalidator, event)
			})
			if keyWorkerErr != nil {
				slog.ErrorContext(ctx, "FATAL: Failed to start signing-key update subscriber", slog.Any("error", keyWorkerErr))
				os.Exit(1)
			}
			engineWorkers.signingKeyUpdates = keyWorker
		}

		// Wire cross-replica OIDC provider JWKS cache invalidation so provider updates/deletes evict peer replicas immediately.
		oidcProviderPublisher = apptokeninvalidation.NewOIDCProviderPublisher(natsClient)
		oidcWorker, oidcWorkerErr := apptokeninvalidation.StartOIDCProviderWorker(natsClient.JS, func(providerID string) {
			if oidcJWKSCache != nil {
				oidcJWKSCache.Invalidate(providerID)
			}
		})
		if oidcWorkerErr != nil {
			slog.ErrorContext(ctx, "FATAL: Failed to start oidc-provider invalidation subscriber", slog.Any("error", oidcWorkerErr))
			os.Exit(1)
		}
		engineWorkers.oidcProviderInvalidations = oidcWorker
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
	r := buildEngineRouter(engineRouterDeps{
		bridgeHost:                bridgeHost,
		workers:                   &engineWorkers,
		ctx:                       ctx,
		cfg:                       cfg,
		natsClient:                natsClient,
		engineStore:               engineStore,
		registryClient:            registryClient,
		registryProxy:             registryProxy,
		localObjectCache:          localObjectCache,
		configStore:               configStore,
		masterKey:                 masterKey,
		connectRedirectURI:        connectRedirectURI,
		controlAuth:               controlAuthenticator,
		managedLogin:              managedLoginService,
		cliLogin:                  cliLoginService,
		browserSession:            browserSessionService,
		browserCookies:            browserCookies,
		providerRateLimits:        rateLimits,
		executionTokenValidator:   executionTokenValidator,
		executionTokenRevoker:     executionTokenRevoker,
		executionTokenInvalidator: executionTokenInvalidator,
		executionTokenPublisher:   executionTokenPublisher,
		signingKeyRing:            signingKeyRing,
		signingKeyInvalidator:     signingKeyInvalidator,
		signingKeyPublisher:       signingKeyPublisher,
		oidcProviderPublisher:     oidcProviderPublisher,
		oidcJWKSCache:             oidcJWKSCache,
		grantBroadcaster:          grantBroadcaster,
		effectiveJWTIssuer:        effectiveJWTIssuer,
		tokenRuntimeExecutor:      tokenRuntimeExecutor,
		tokenMCPHandler:           tokenMCPHandler,
		eventStreamHandler:        eventStreamHandler,
		eventStreamShutdownCtx:    eventStreamShutdownCtx,
		oauthProvider:             oauthProviderService,
		managedWebhookBroker:      managedWebhookBroker,
		managedAuthBroker:         managedAuthBroker.service,
		managedAuthConnect:        managedAuthBroker.connect,
		managedAuthCatalog:        managedAuthBroker.catalog,
		managedAuthInstalls:       managedAuthBroker.installs,
		managedAuthAdminKey:       cfg.Engine.ManagedAuthBrokerAdminKey,
		managedAuthClient:         managedAuthClientDependencies.service,
		managedAuthConnectClient:  managedAuthClientDependencies.connect,
	})

	// Managed webhook lifecycle and hydration workers start after InitSandbox wires NATS
	// and before HTTP listeners accept webhook applies, OAuth callbacks, or provider pings.
	webhookLifecycleWorker, webhookHydrateWorker, err := startWebhookLifecycleWorkers(
		ctx, engineStore, masterKey, rateLimits, authRefreshCoordinator,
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

	// Decoupled webhook and cron trigger dispatch workers start after runtime executors are wired
	// and before HTTP/gRPC servers accept new trigger registrations or provider webhooks.
	triggerDispatchWorker, err := startTriggerDispatchWorker(ctx, accountID, engineStore, natsClient, tokenRuntimeExecutor, masterKey)
	// Invalid trigger dispatch wiring must fail startup rather than silently dropping webhook or cron triggers.
	if err != nil {
		slog.ErrorContext(ctx, "FATAL: Failed to start trigger dispatch worker",
			slog.String("error_code", "trigger_dispatch_worker_start_failed"),
			slog.Any("error", err))
		os.Exit(1)
	}
	engineWorkers.triggerDispatch = triggerDispatchWorker

	webhookSrv := startWebhookServer(ctx, r)
	srv := startEngineHTTPServer(ctx, r)
	grpcServer := startEngineGRPCServer(ctx, bridgeHost)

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
	triggerDispatch             *worker.TriggerDispatchWorker
	tokenRuntimeHandler         *api.TokenRuntimeHandler
	executionTokenInvalidations *apptokeninvalidation.ExecutionTokenWorker
	executionGrantInvalidations *apptokeninvalidation.ExecutionGrantWorker
	signingKeyUpdates           *apptokeninvalidation.SigningKeyWorker
	oidcProviderInvalidations   *apptokeninvalidation.OIDCProviderWorker
	tokenMCPHandler             *sandbox.TokenMCPHandler
	piiVault                    *sandbox.PIIVault
	operationCache              *sandbox.OperationCache
	operationCacheSub           *nats.Subscription
	eventStreamCancel           context.CancelFunc
	executionEvents             *worker.ExecutionEventWorker
	retention                   *worker.ExecutionRetentionWorker
	operationCacheCleanup       *worker.OperationCacheCleanupWorker
	publicInsights              *worker.PublicInsightWorker
	providerRateLimits          *worker.ProviderRateLimitProjectionWorker
	connectedAuthRefresh        *worker.ConnectedAuthRefreshWorker
	webhookLifecycle            *worker.WebhookLifecycleWorker
	webhookHydrate              *worker.WebhookHydrateWorker
}

// Stop cancels every Engine-owned background worker and lets each one honor the
// caller's shared bounded shutdown context.
func (w engineWorkers) Stop(ctx context.Context) {
	w.stopRuntimeWorkers(ctx)
	w.stopReportingWorkers(ctx)
}

// stopRuntimeWorkers drains workers that enforce or project live Engine runtime state.
func (w engineWorkers) stopRuntimeWorkers(ctx context.Context) {
	// Decoupled webhook and cron trigger dispatchers drain in-flight capability runs before NATS and runtime close.
	if w.triggerDispatch != nil {
		w.triggerDispatch.Stop(ctx)
	}
	// Cancel and drain tracked Prefer: respond-async executions so indeterminate receipts commit before database.Close().
	if w.tokenRuntimeHandler != nil {
		_ = w.tokenRuntimeHandler.Stop(ctx)
	}
	// Execution-token invalidation unsubscribes its peer fanout consumer cleanly.
	if w.executionTokenInvalidations != nil {
		w.executionTokenInvalidations.Stop()
	}
	// Execution-grant invalidation unsubscribes its peer fanout consumer cleanly.
	if w.executionGrantInvalidations != nil {
		w.executionGrantInvalidations.Stop()
	}
	// Signing-key peer update worker unsubscribes cleanly during shutdown.
	if w.signingKeyUpdates != nil {
		w.signingKeyUpdates.Stop()
	}
	// OIDC-provider peer JWKS invalidation worker unsubscribes cleanly during shutdown.
	if w.oidcProviderInvalidations != nil {
		w.oidcProviderInvalidations.Stop()
	}
	// Close live Streamable HTTP /mcp sessions and disarm expiry/idle timers centrally during runtime shutdown.
	if w.tokenMCPHandler != nil {
		w.tokenMCPHandler.Close()
	}
	// Stop the ephemeral PII vault sweeper and purge retained session mappings after runtime handlers drain.
	if w.piiVault != nil {
		w.piiVault.Close()
	}
	// Detach peer operation-cache invalidation listener before NATS closes.
	if w.operationCacheSub != nil {
		_ = w.operationCacheSub.Unsubscribe()
	}
	// Drain in-flight stale-while-revalidate refreshes before closing database connections.
	if w.operationCache != nil {
		w.operationCache.WaitPendingRefreshes()
		sandbox.ResetOperationCache()
	}
	// Cancel active token-authenticated SSE event streams so clients and NATS subscriptions detach cleanly.
	if w.eventStreamCancel != nil {
		w.eventStreamCancel()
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
	// Connected-auth refresh stops after lifecycle teardown finishes.
	if w.connectedAuthRefresh != nil {
		w.connectedAuthRefresh.Stop(ctx)
	}
}

// stopReportingWorkers drains durable execution, retention, and insight reporting work.
func (w engineWorkers) stopReportingWorkers(ctx context.Context) {
	// Execution persistence commits receipts and usage together before retention stops.
	if w.executionEvents != nil {
		w.executionEvents.Stop(ctx)
	}
	// Retention cleanup stops after new execution persistence has ended.
	if w.retention != nil {
		w.retention.Stop(ctx)
	}
	// Expired operation-cache pruning stops cleanly before the database pool closes.
	if w.operationCacheCleanup != nil {
		w.operationCacheCleanup.Stop(ctx)
	}
	// Public insight reporting completes its current bounded send attempt.
	if w.publicInsights != nil {
		w.publicInsights.Stop(ctx)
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

// startEngineWorkers wires stream publishers, bucket webhook ingress, execution persistence, and retention workers.
func startEngineWorkers(ctx context.Context, engineStore store.Store, natsClient *messaging.NATSClient, cfg config.EngineConfig, masterKey []byte) engineWorkers {
	// Auth transitions publish directly to the shared Engine stream after their database commits.
	authevent.SetPublisher(authevent.NewPublisher(natsClient))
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
	// Webhook ingress resolves slugs directly against fused_bucket_webhooks so
	// delivery keeps working even when Registry is only used as the control
	// plane for catalogue data.
	if bwStore, ok := engineStore.(store.BucketWebhookStore); ok {
		sandbox.SetWebhookConfigStore(bwStore)
	}
	wireWebhookLifecycleIngress(ctx, engineStore, masterKey)
	retentionWorker := worker.StartDynamicExecutionRetentionWorker(ctx, engineStore, func() int {
		return engineExecutionRetentionDays(entitlementpkg.LiveEntitlement.Load(), cfg.ExecutionRetentionDays)
	}, cfg.ExecutionCleanupBatch)
	var operationCacheCleanupWorker *worker.OperationCacheCleanupWorker
	// Prune expired fused_operation_cache entries periodically whenever durable cache storage is wired.
	if opCacheStore, ok := engineStore.(store.OperationCacheStore); ok {
		operationCacheCleanupWorker = worker.StartOperationCacheCleanupWorker(ctx, opCacheStore, 0, cfg.ExecutionCleanupBatch)
	}
	return engineWorkers{
		executionEvents:       executionEventWorker,
		retention:             retentionWorker,
		operationCacheCleanup: operationCacheCleanupWorker,
	}
}

// startOperationCacheCoordinator initializes the process operation cache coordinator with encrypted
// durable storage and cross-replica NATS core generation invalidation fanout.
func startOperationCacheCoordinator(
	ctx context.Context,
	engineStore store.Store,
	natsClient *messaging.NATSClient,
	masterKey []byte,
) (*sandbox.OperationCache, *nats.Subscription) {
	opCacheStore, _ := engineStore.(store.OperationCacheStore)
	var publish func(sandbox.OperationCacheInvalidationEvent)
	// Broadcast authoritative generation bumps across replicas whenever NATS is connected.
	if natsClient != nil && natsClient.Conn != nil {
		conn := natsClient.Conn
		publish = func(evt sandbox.OperationCacheInvalidationEvent) {
			payload, err := json.Marshal(evt)
			// Skip publishing only on unexpected serialization failure.
			if err != nil {
				slog.Warn("Failed to serialize operation cache invalidation event", slog.Any("error", err))
				return
			}
			if err := conn.Publish(sandbox.OperationCacheInvalidationSubject, payload); err != nil {
				slog.Warn("Failed to publish operation cache invalidation event", slog.Any("error", err))
			}
		}
	}
	opCache := sandbox.NewOperationCache(sandbox.OperationCacheConfig{
		MasterKey:           masterKey,
		Store:               opCacheStore,
		PublishInvalidation: publish,
	})
	sandbox.SetOperationCache(opCache)

	var sub *nats.Subscription
	// Subscribe to peer invalidation events so local LRU entries evict immediately on remote writes.
	if natsClient != nil && natsClient.Conn != nil {
		var err error
		sub, err = natsClient.Conn.Subscribe(sandbox.OperationCacheInvalidationSubject, func(msg *nats.Msg) {
			var evt sandbox.OperationCacheInvalidationEvent
			// Ignore malformed invalidation payloads rather than crashing peer replicas.
			if unmarshalErr := json.Unmarshal(msg.Data, &evt); unmarshalErr != nil {
				return
			}
			// Require both connection scope and operation key before applying peer invalidation.
			if strings.TrimSpace(evt.ConnectionScopeKey) == "" || strings.TrimSpace(evt.OperationKey) == "" {
				return
			}
			opCache.ApplyInvalidationEvent(evt.ConnectionScopeKey, evt.OperationKey, evt.NewGeneration)
		})
		if err != nil {
			slog.WarnContext(ctx, "Failed to subscribe to operation cache invalidation subject; peers will rely on DB generations", slog.Any("error", err))
			sub = nil
		}
	}
	return opCache, sub
}

// engineExecutionRetentionDays applies positive Registry retention limits while deferring absent or unlimited (-1) values to engine.yaml.
func engineExecutionRetentionDays(entitlement models.RuntimeEntitlement, fallback int) int {
	// Self-hosted plans use -1 so each operator retains full control over local database retention.
	if entitlement.ExecutionRetentionDays == nil || *entitlement.ExecutionRetentionDays < 0 {
		return fallback
	}
	return *entitlement.ExecutionRetentionDays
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

// startTriggerDispatchWorker constructs and launches the decoupled webhook + cron trigger worker
// backed by PostgreSQL delivery fences and the shared token-authenticated TokenRuntimeExecutor.
func startTriggerDispatchWorker(
	ctx context.Context,
	accountID uuid.UUID,
	engineStore store.Store,
	natsClient *messaging.NATSClient,
	executor *sandbox.TokenRuntimeExecutor,
	masterKey []byte,
) (*worker.TriggerDispatchWorker, error) {
	// Skip startup cleanly when the single workspace runtime executor is not wired.
	if executor == nil {
		return nil, nil
	}
	bwStore, okBW := engineStore.(store.BucketWebhookStore)
	trStore, okTR := engineStore.(store.TriggerStore)
	tokStore, okTok := engineStore.(store.ExecutionTokenStore)
	reqStore, okReq := engineStore.(store.ExecutionRequestStore)
	// Require every durable trigger repository before enabling automatic cross-replica dispatch.
	if !okBW || !okTR || !okTok || !okReq ||
		bwStore.BucketWebhooks() == nil || trStore.Triggers() == nil ||
		tokStore.ExecutionTokens() == nil || reqStore.ExecutionRequests() == nil {
		slog.WarnContext(ctx, "Trigger dispatch store capabilities unavailable; decoupled trigger worker disabled")
		return nil, nil
	}
	var js nats.JetStreamContext
	// Wire JetStream webhook trigger consumption whenever a JetStream context is connected.
	if natsClient != nil {
		js = natsClient.JS
	}
	reqRepo := reqStore.ExecutionRequests()
	dispatchWorker, err := worker.NewTriggerDispatchWorker(worker.TriggerDispatchOptions{
		AccountID:       accountID,
		BucketWebhooks:  bwStore.BucketWebhooks(),
		Triggers:        trStore.Triggers(),
		ExecutionTokens: tokStore.ExecutionTokens(),
		Deliveries:      reqRepo,
		ScheduleLister:  reqRepo,
		RequestCleaner:  reqRepo,
		Executor:        executor,
		JetStream:       js,
		MasterKey:       masterKey,
	})
	// Surface invalid trigger dispatch options immediately rather than running unstarted.
	if err != nil {
		return nil, err
	}
	// Fail startup closed if the durable JetStream webhook consumer cannot be bound.
	if err := dispatchWorker.Start(ctx); err != nil {
		return nil, err
	}
	return dispatchWorker, nil
}

// bootstrapRegistryIdentity handshakes with Registry, initializes the singleton workspace,
// and returns the workspace account ID alongside entitlement and identity metadata.
func bootstrapRegistryIdentity(ctx context.Context, engineStore store.Store, registryClient *sandbox.HTTPRegistryClient, envLicense string) (uuid.UUID, models.RuntimeEntitlement, int64, string) {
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
	return accUUID, entitlement, accessBootstrap.Revision, handshake.ManagedAuthBrokerURL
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

// subscribeCacheInvalidation evicts execution objects and live webhook authorization from one peer signal.
func subscribeCacheInvalidation(natsClient *messaging.NATSClient, localObjectCache *sandbox.LocalObjectCache, streamInvalidator store.AppRuntimeInvalidator) {
	// Missing core NATS leaves cache TTL plus webhook periodic revalidation as the bounded recovery path.
	if natsClient == nil || natsClient.Conn == nil {
		return
	}
	_, _ = natsClient.Conn.Subscribe("engine.cache.invalidate.sdk_scope.>", func(message *nats.Msg) {
		handleSDKScopeInvalidation(message, localObjectCache, streamInvalidator)
	})
}

// handleSDKScopeInvalidation validates one exact app subject before touching either volatile runtime surface.
func handleSDKScopeInvalidation(message *nats.Msg, localObjectCache *sandbox.LocalObjectCache, streamInvalidator store.AppRuntimeInvalidator) {
	parts := strings.Split(message.Subject, ".")
	// The exact five-segment subject and UUID prevent malformed peer input from broad invalidation.
	if len(parts) != 5 {
		return
	}
	appID, err := uuid.Parse(parts[4])
	// Invalid app identities cannot be forwarded into exact-app caches or receiver indexes.
	if err != nil {
		return
	}
	// Object-cache invalidation retains the existing string contract after UUID admission.
	if localObjectCache != nil {
		localObjectCache.InvalidateAppRuntime(appID.String())
	}
	// Live receivers close on every immutable runtime change and must reauthorize before reconnecting.
	if streamInvalidator != nil {
		streamInvalidator.InvalidateAppRuntime(appID)
	}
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
	bridgeHost                *bridgehost.Server
	workers                   *engineWorkers
	ctx                       context.Context
	cfg                       *config.Config
	natsClient                *messaging.NATSClient
	engineStore               store.Store
	registryClient            *sandbox.HTTPRegistryClient
	registryProxy             api.Forwarder
	localObjectCache          sandbox.ObjectCache
	configStore               store.ConfigRepository
	masterKey                 []byte
	connectRedirectURI        string
	controlAuth               *accesscontrol.Authenticator
	managedLogin              api.ManagedLoginService
	cliLogin                  api.CLILoginService
	browserSession            api.BrowserSessionService
	browserCookies            *browserauth.CookieManager
	providerRateLimits        store.ProviderRateLimitStore
	executionTokenValidator   auth.ExecutionTokenValidator
	executionTokenRevoker     api.ExecutionTokenRevoker
	executionTokenInvalidator apptokeninvalidation.Invalidator
	executionTokenPublisher   *apptokeninvalidation.ExecutionTokenPublisher
	signingKeyRing            *auth.SigningKeyRing
	signingKeyInvalidator     api.SigningKeyCacheInvalidator
	signingKeyPublisher       *apptokeninvalidation.SigningKeyPublisher
	oidcProviderPublisher     *apptokeninvalidation.OIDCProviderPublisher
	oidcJWKSCache             *oidcverify.JWKSCache
	grantBroadcaster          api.ExecutionGrantInvalidationBroadcaster
	effectiveJWTIssuer        string
	tokenRuntimeExecutor      *sandbox.TokenRuntimeExecutor
	tokenMCPHandler           *sandbox.TokenMCPHandler
	eventStreamHandler        *api.EventStreamHandler
	eventStreamShutdownCtx    context.Context
	oauthProvider             api.OAuthProviderService
	managedAuthBroker         *managedauthbroker.Service
	managedAuthConnect        *managedauthbroker.ConnectService
	managedAuthCatalog        *managedauthbroker.CatalogStore
	managedAuthAdminKey       string
	managedAuthInstalls       *managedauthbroker.Store
	managedAuthClient         *managedauthclient.Service
	managedAuthConnectClient  *managedauthclient.ConnectClient
	managedWebhookBroker      *webhookrelay.Broker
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

// buildEngineRouter mounts Engine runtime and control adapters on one process-owned origin.
// buildEngineRouter binds the resolved deployment policy before starting shared hosted app transports.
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
	// Public RFC 7517 Ed25519 JWKS endpoint serves Engine's active and retiring verification keys without authentication.
	api.MountPublicDiscoveryJWKSRoutes(r, deps.signingKeyRing)
	if deps.managedAuthBroker != nil {
		managedauthbroker.MountRoutes(r, deps.managedAuthBroker)
		managedauthbroker.MountConnectRoutes(r, deps.managedAuthConnect, deps.managedAuthInstalls)
		mountWebhookRelayRoutes(r, deps)
		managedauthbroker.MountAdminRoutes(r, deps.managedAuthCatalog, deps.masterKey, deps.managedAuthAdminKey)
	}
	if deps.managedAuthClient != nil {
		managedauthclient.MountRoutes(r, deps.managedAuthClient)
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
	// Initialize shared NATS, local contract cache, credential resolver, rate limits, and inbound webhook routes.
	sandbox.InitSandboxRuntime(deps.natsClient, deps.cfg, deps.localObjectCache, secretResolver, deps.providerRateLimits)
	sandbox.InitWebhookRoutes(r)
	// Depth-1 substitute token derivation, RFC 8693 OIDC token exchange, and minted JWT self-revocation
	// authenticate via their own runtime/OIDC boundaries outside control-plane auth.
	api.MountExecutionTokenRuntimeRoutesWithSigner(r, deps.engineStore, deps.executionTokenValidator, deps.signingKeyRing, deps.effectiveJWTIssuer)
	api.MountTokenExchangeRoutes(r, api.TokenExchangeDeps{
		Store:          deps.engineStore,
		KeyRing:        deps.signingKeyRing,
		Validator:      deps.executionTokenValidator,
		Invalidator:    deps.executionTokenInvalidator,
		TokenPublisher: deps.executionTokenPublisher,
		JWKSCache:      deps.oidcJWKSCache,
		PublicURL:      deps.effectiveJWTIssuer,
	})
	// Single workspace execution runtime (/v1/execute, /v1/catalog, /v1/executions/*) and /mcp share one flat-catalog executor and quota limiter.
	var runtimeReceipts api.RuntimeReceiptStore
	// Prefer durable PostgreSQL execution requests when available so idempotency and async receipts survive across replicas.
	if reqStore, ok := deps.engineStore.(store.ExecutionRequestStore); ok && reqStore.ExecutionRequests() != nil {
		runtimeReceipts = api.NewPostgresRuntimeReceiptStore(reqStore.ExecutionRequests(), 0, nil)
	}
	tokenRuntimeHandler := api.NewTokenRuntimeHandler(api.TokenRuntimeHandlerDeps{
		Validator: deps.executionTokenValidator,
		Executor:  deps.tokenRuntimeExecutor,
		Receipts:  runtimeReceipts,
	})
	tokenRuntimeHandler.MountRoutes(r)
	// Attach the runtime handler to engineWorkers so shutdown drains tracked async executions before DB close.
	if deps.workers != nil {
		deps.workers.tokenRuntimeHandler = tokenRuntimeHandler
	}
	sandbox.MountTokenMCPRoutes(r, deps.tokenMCPHandler)
	// Token-authenticated SSE webhook stream inherits Engine's runtime shutdown cancellation cleanly.
	mountEventStreamRoutesWithShutdown(r, deps.eventStreamHandler, deps.eventStreamShutdownCtx)
	// Engine-native GraphQL surface (workspace, buckets, connections, RBAC, audit, analytics, Capability Apps).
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

// mountEventStreamRoutesWithShutdown mounts GET /v1/events/stream and links Engine's runtime shutdown
// context onto each SSE request so stopRuntimeWorkers terminates active streams without interrupting unrelated drains.
func mountEventStreamRoutesWithShutdown(r chi.Router, handler *api.EventStreamHandler, shutdownCtx context.Context) {
	// Mount directly when test fixtures omit an explicit runtime shutdown context.
	if shutdownCtx == nil {
		api.MountEventStreamRoutes(r, handler)
		return
	}
	r.Group(func(sr chi.Router) {
		sr.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				reqCtx, cancel := context.WithCancel(req.Context())
				defer cancel()
				// Propagate Engine shutdown into the SSE request context with zero extra goroutines.
				stop := context.AfterFunc(shutdownCtx, cancel)
				defer stop()
				next.ServeHTTP(w, req.WithContext(reqCtx))
			})
		})
		api.MountEventStreamRoutes(sr, handler)
	})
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

// newEngineHTTPProtocols enables HTTP/1.1 alongside TLS HTTP/2 (h2) and cleartext HTTP/2 (h2c)
// so both edge proxies and direct in-cluster callers can multiplex concurrent requests and SSE streams.
func newEngineHTTPProtocols() *http.Protocols {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	protocols.SetUnencryptedHTTP2(true)
	return protocols
}

// newWebhookHTTPServer builds the dedicated inbound webhook HTTP server with bounded timeouts and h2/h2c support.
func newWebhookHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              ":" + webhookPort,
		Handler:           handler,
		Protocols:         newEngineHTTPProtocols(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}

// startEngineHTTPServer starts the primary Engine HTTP server with keep-alive, HTTP/2 (h2), and cleartext HTTP/2 (h2c).
func startEngineHTTPServer(ctx context.Context, r chi.Router) *http.Server {
	srv := &http.Server{
		Addr:         ":" + port,
		Handler:      r,
		Protocols:    newEngineHTTPProtocols(),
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

// startEngineGRPCServer starts the Engine gRPC listener serving Bridge reverse connections.
func startEngineGRPCServer(ctx context.Context, bridgeHost *bridgehost.Server) *grpc.Server {
	listenAddress := engineGRPCListenAddress(grpcHost, grpcPort)
	lis, err := net.Listen("tcp", listenAddress)
	// Fail startup cleanly if the configured gRPC address cannot be bound.
	if err != nil {
		slog.ErrorContext(ctx, "Failed to listen for gRPC", slog.Any("error", err))
		os.Exit(1)
	}

	grpcServer := grpc.NewServer(
		grpc.StatsHandler(otelgrpc.NewServerHandler()),
		grpc.UnaryInterceptor(enginemiddleware.UnaryLicenseEnforcement),
		grpc.StreamInterceptor(enginemiddleware.StreamLicenseEnforcement),
	)
	// Bridge owns its installation authentication independently of workspace execution tokens.
	bridgev1.RegisterBridgeServiceServer(grpcServer, bridgeHost)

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

// effectiveEngineJWTIssuer resolves Engine's canonical configured JWT issuer and audience origin.
// It prefers FUSED_ENGINE_PUBLIC_URL / engine.public_url and falls back to loopback ONLY when
// development or loopback OIDC mode is explicitly enabled (never deriving from untrusted Host headers).
func effectiveEngineJWTIssuer(cfg *config.Config) string {
	// Always prefer the operator's explicit public_url configuration when provided.
	if cfg != nil {
		if trimmed := strings.TrimRight(strings.TrimSpace(cfg.Engine.PublicURL), "/"); trimmed != "" {
			return trimmed
		}
	}
	// Allow local development loopback origin only when explicitly running in development/loopback OIDC mode.
	if api.AllowLoopbackOIDC() {
		listenPort := strings.TrimSpace(port)
		if listenPort == "" {
			listenPort = "8080"
		}
		return "http://127.0.0.1:" + listenPort
	}
	return ""
}
