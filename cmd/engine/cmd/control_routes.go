package cmd

import (
	"github.com/go-chi/chi/v5"

	"github.com/Usefused/engine/internal/engine/api"
)

// registerNativeRESTControlRoutes is shared by production wiring and policy
// coverage tests, so adding a native REST endpoint without a policy fails CI.
func registerNativeRESTControlRoutes(r chi.Router, deps engineRouterDeps) {
	enginePublicGRPCURL := ""
	// Populate the public gRPC URL only when startup supplied Engine configuration (omitted in route-coverage tests).
	if deps.cfg != nil {
		enginePublicGRPCURL = deps.cfg.Engine.PublicGRPCURL
	}
	// Recovery controls share native family authorization and the scheduler's durable queue.
	r.Get("/apps/{app_id}/executions/{execution_id}/attempts", api.UnifiedAppRecoveryControlHandler(deps.engineStore))
	r.Post("/apps/{app_id}/executions/{execution_id}/rerun", api.UnifiedAppRecoveryControlHandler(deps.engineStore))
	// Audited operator reconciliation resolves unresolved app request write fences.
	r.Post("/apps/{family_id}/requests/{request_id}/reconcile", api.UnifiedAppRequestReconcileHandler(deps.engineStore))
	r.Get("/audit/export", api.AuditExportHandler(deps.engineStore))
	// CLI and console share the same authenticated registration and grant endpoints.
	api.MountAgentControlRoutes(r, deps.engineStore)
	var callbackOpts []api.ConnectCallbackOption
	// Wire the Unified App connect lifecycle hook runner only when startup provided an execution server.
	if deps.connectHookRunner != nil {
		callbackOpts = append(callbackOpts, api.WithConnectHookRunner(deps.connectHookRunner))
	}
	var redirectURIs []string
	// Allowlist the Engine callback URL only when OAuth redirect configuration is supplied.
	if deps.connectRedirectURI != "" {
		redirectURIs = append(redirectURIs, deps.connectRedirectURI)
	}
	r.Mount("/workspace", api.WorkspaceHandlerWithOptions(deps.engineStore, deps.registryClient, deps.masterKey, deps.appTokenRevoker, deps.managedAuthConnectClient, redirectURIs, callbackOpts))
	api.MountConfigRoutes(r, deps.configStore, deps.engineStore, deps.registryClient, deps.registryProxy, deps.registryClient, deps.masterKey, enginePublicGRPCURL, deps.controlAuth)
}
