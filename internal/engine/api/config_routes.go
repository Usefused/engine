package api

import (
	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/go-chi/chi/v5"
)

// MountConfigRoutes attaches all the config-as-code endpoints to the main Engine router.
func MountConfigRoutes(r chi.Router, configStore store.ConfigRepository, s store.Store, verifier ServiceVerifier, proxy Forwarder, registryClient sandbox.RegistryClient, masterKey []byte, enginePublicGRPCURL string, revisionSinks ...authorizationRevisionSink) {
	revisionSink := firstAuthorizationRevisionSink(revisionSinks)
	revisionLoader, _ := s.(accesscontrol.AuthorizationRevisionLoader)
	// Workspace config routes (mounted alongside the existing /workspace routes)
	r.Route("/workspace/config", func(r chi.Router) {
		r.Post("/plan", WorkspaceConfigPlanHandler(configStore, s, verifier))
		r.Post("/apply", WorkspaceConfigApplyHandler(configStore, s, verifier, masterKey))
	})

	// Generic plan action routes
	r.Route("/config/plans", func(r chi.Router) {
		r.Patch("/{planId}/actions", ConfigPlanActionsHandler(configStore, s))
	})

	// SDK config routes
	packageClient, _ := registryClient.(SDKPackageClient)
	r.Route("/sdk-config", func(r chi.Router) {
		r.Post("/plan", SDKConfigPlanHandler(configStore, s, registryClient, enginePublicGRPCURL))
		r.Post("/apply", authorizationRevisionSyncHandler(revisionLoader, revisionSink, SDKConfigApplyHandler(configStore, s, proxy, registryClient)))
		// Polling is a local projection; the background finalizer exclusively owns Registry replay and lifecycle transitions.
		r.Get("/generation/{app_id}", SDKConfigGenerationHandler(s))
	})
	// Hosted Unified Apps share plan and token lifecycle with SDKs; v2 projects declaring delivery.sdk.languages also stage per-language artifacts.
	r.Route("/unified-app-config", func(r chi.Router) {
		r.Post("/plan", UnifiedAppConfigPlanHandler(configStore, s, registryClient, enginePublicGRPCURL))
		r.Post("/apply", authorizationRevisionSyncHandler(revisionLoader, revisionSink, UnifiedAppConfigApplyHandler(configStore, s, proxy, registryClient, masterKey)))
	})
	// Cross-repo published service extensions expose immutable versioned defaults for service(...) authoring.
	r.Route("/services", func(r chi.Router) {
		r.Post("/plan", PlanServiceHandler(s))
		r.Post("/publish", PublishServiceHandler(s))
		r.Get("/published", ListPublishedServicesHandler(s))
	})
	r.Get("/sdks/{app_id}/download", SDKPackageDownloadHandler(s, proxy, packageClient, enginePublicGRPCURL))
	contractStore, _ := s.(appOpenAPIContractStore)
	r.Get("/apps/{app_id}/openapi", AppOpenAPIHandler(s, contractStore, enginePublicGRPCURL))
	// Try inspects only authorized credential metadata and never dispatches provider work.
	r.Get("/apps/{app_id}/try-readiness", AppTryReadinessHandler(s, contractStore))
	// Ordinary receipt readers receive the failure message without private payloads.
	r.Get("/apps/{app_id}/executions/{execution_id}/failure", ExecutionFailureHandler(s))
	// Privileged diagnostic reads stay on the management plane, separate from runtime tokens.
	r.Get("/apps/{app_id}/executions/{execution_id}/diagnostics", ExecutionDiagnosticsHandler(s, masterKey))
	// Workflow extension reads private source locally and retains the existing plan/apply mutation path.
	r.Get("/apps/{app_id}/config", AppConfigSourceHandler(s, configStore))

	// SDK and MCP versions share lifecycle semantics. There is deliberately no
	// activate/reactivate endpoint: deactivation is an irreversible hard delete.
	r.Route("/apps/{app_id}", func(r chi.Router) {
		// Schedule inputs are private management data and never accept execution-token authentication.
		r.Get("/schedules", UnifiedAppSchedulesHandler(s, masterKey))
		r.Put("/schedules", UnifiedAppSchedulesHandler(s, masterKey))
		r.Delete("/schedules/{schedule_id}", UnifiedAppSchedulesHandler(s, masterKey))
		// Traffic switching selects a retained ready version; it never resurrects a deleted version.
		r.Get("/traffic", UnifiedAppTrafficHandler(s, masterKey))
		r.Post("/promote", UnifiedAppTrafficHandler(s, masterKey))
		r.Post("/deprecate", DeprecateAppHandler(s))
		r.Post("/undeprecate", UndeprecateAppHandler(s))
		r.Delete("/", DeactivateAppHandler(s, proxy))
	})
	// Family deletion is a separate, final lifecycle step so version tombstones
	// are complete before the reusable name moves into the Archive view.
	r.Delete("/app-families/{app_family_id}", authorizationRevisionSyncHandler(revisionLoader, revisionSink, ArchiveAppFamilyHandler(s)))

	// MCP uses the same desired-state contract and resolver as SDK configs,
	// but its apply executor creates an Engine runtime instead of source code.
	r.Route("/mcp-config", func(r chi.Router) {
		r.Post("/plan", MCPConfigPlanHandler(configStore, s, registryClient))
		r.Post("/apply", authorizationRevisionSyncHandler(revisionLoader, revisionSink, MCPConfigApplyHandler(configStore, s, registryClient)))
	})

	// kind: webhook (plans/plan-webhook-kind.md) -- completely Engine-owned,
	// unlike sdk-config/mcp-config: no registryClient, no proxy, no
	// generation. verifier is the same ServiceVerifier the workspace routes
	// already use, reused here only to fetch each referenced service's
	// webhook auth shape (resolveWebhookAuthShape).
	r.Route("/webhook-config", func(r chi.Router) {
		// A secret edit reviews the complete existing bundle without exposing its private configuration.
		r.Post("/signing-secret/plan", WebhookSigningSecretPlanHandler(configStore, s, verifier, registryClient))
		r.Post("/plan", WebhookConfigPlanHandler(configStore, s, verifier, registryClient))
		r.Post("/apply", WebhookConfigApplyHandler(configStore, s, verifier, registryClient))
	})
}
