package api

import (
	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/go-chi/chi/v5"
)

// MountConfigRoutes attaches workspace and v1 Capability App config-as-code endpoints to the Engine router.
func MountConfigRoutes(r chi.Router, configStore store.ConfigRepository, s store.Store, verifier ServiceVerifier, proxy Forwarder, masterKey []byte, revisionSinks ...authorizationRevisionSink) {
	revisionSink := firstAuthorizationRevisionSink(revisionSinks)
	revisionLoader, _ := s.(accesscontrol.AuthorizationRevisionLoader)

	// Workspace config plan/apply endpoints.
	r.Route("/workspace/config", func(r chi.Router) {
		r.Post("/plan", WorkspaceConfigPlanHandler(configStore, s, verifier))
		r.Post("/apply", WorkspaceConfigApplyHandler(configStore, s, verifier, masterKey))
	})

	// Generic plan action toggle route.
	r.Route("/config/plans", func(r chi.Router) {
		r.Patch("/{planId}/actions", ConfigPlanActionsHandler(configStore, s))
	})

	// Clean v1 Capability App plan/apply routes.
	r.Route("/unified-app-config", func(r chi.Router) {
		r.Post("/plan", UnifiedAppConfigPlanHandler(configStore, s))
		r.Post("/apply", authorizationRevisionSyncHandler(revisionLoader, revisionSink, UnifiedAppConfigApplyHandler(configStore, s)))
	})

	// Immutable Capability App version lifecycle and traffic promotion routes.
	r.Route("/apps/{app_id}", func(r chi.Router) {
		r.Get("/traffic", UnifiedAppTrafficHandler(s))
		r.Post("/promote", UnifiedAppTrafficHandler(s))
		r.Post("/deprecate", DeprecateAppHandler(s))
		r.Post("/undeprecate", UndeprecateAppHandler(s))
		r.Delete("/", DeactivateAppHandler(s, proxy))
	})

	// Logical family archive route after all versions have been tombstoned.
	r.Delete("/app-families/{app_family_id}", authorizationRevisionSyncHandler(revisionLoader, revisionSink, ArchiveAppFamilyHandler(s)))

	// Published service extension plan/publish mutation routes (reads live strictly on /engine/graphql).
	r.Route("/services", func(r chi.Router) {
		r.Post("/plan", PlanServiceHandler(s))
		r.Post("/publish", PublishServiceHandler(s))
	})
}
