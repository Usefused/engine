package api

import "github.com/Usefused/engine/internal/engine/accesscontrol"

// appPermissionTestSnapshot expands generic app action permissions into concrete Capability App grants for test fixtures.
func appPermissionTestSnapshot(revision int64, grants ...accesscontrol.Grant) (accesscontrol.AuthorizationSnapshot, error) {
	explicit := make([]accesscontrol.Grant, 0, len(grants))
	for _, grant := range grants {
		// Only trusted test shorthand expands generic app actions; production requires explicit grants.
		if accesscontrol.IsAppAction(grant.Permission) {
			for _, permission := range accesscontrol.AppPermissions(grant.Permission) {
				explicit = append(explicit, accesscontrol.Grant{Permission: permission, Resource: grant.Resource})
			}
		} else {
			explicit = append(explicit, grant)
		}
	}
	return accesscontrol.NewAuthorizationSnapshot(revision, explicit...)
}
