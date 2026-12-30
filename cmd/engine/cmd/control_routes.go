package cmd

import (
	"github.com/go-chi/chi/v5"

	"github.com/Usefused/engine/internal/engine/api"
)

// registerNativeRESTControlRoutes is shared by production wiring and policy
// coverage tests, so adding a native REST endpoint without a policy fails CI.
func registerNativeRESTControlRoutes(r chi.Router, deps engineRouterDeps) {
	r.Get("/audit/export", api.AuditExportHandler(deps.engineStore))
	// Workspace execution token revocation uses native control-plane authorization (reads live on /engine/graphql).
	api.MountExecutionTokenControlRoutes(r, deps.engineStore, deps.executionTokenRevoker)
	// Engine signing key, OIDC provider, and Execution Grant mutations share native control-plane authorization.
	api.MountSigningKeyControlRoutes(r, api.SigningKeyControlDeps{
		Store:       deps.engineStore,
		KeyRing:     deps.signingKeyRing,
		Invalidator: deps.signingKeyInvalidator,
		Publisher:   deps.signingKeyPublisher,
	})
	api.MountOIDCProviderControlRoutes(r, api.OIDCProviderControlDeps{
		Store:     deps.engineStore,
		JWKSCache: deps.oidcJWKSCache,
		Publisher: deps.oidcProviderPublisher,
		PublicURL: deps.effectiveJWTIssuer,
	})
	grantDeps := api.ExecutionGrantControlDeps{
		Store:         deps.engineStore,
		KeyRing:       deps.signingKeyRing,
		Broadcaster:   deps.grantBroadcaster,
		TokenExecutor: deps.tokenRuntimeExecutor,
		PublicURL:     deps.effectiveJWTIssuer,
	}
	api.MountExecutionGrantControlRoutes(r, grantDeps)
	// Declarative Execution Grant plan/apply shares the same Grant dependencies and ConfigRepository boundary.
	api.MountGrantConfigRoutes(r, deps.configStore, grantDeps)
	// Bucket-owned named webhooks and decoupled triggers share native control-plane authorization.
	api.MountBucketWebhookControlRoutes(r, deps.engineStore)
	api.MountTriggerControlRoutes(r, deps.engineStore)
	r.Mount("/workspace", api.WorkspaceHandler(deps.engineStore, deps.registryClient, deps.masterKey, deps.managedAuthConnectClient, deps.connectRedirectURI))
	api.MountConfigRoutes(r, deps.configStore, deps.engineStore, deps.registryClient, deps.registryProxy, deps.masterKey, deps.controlAuth)
}
