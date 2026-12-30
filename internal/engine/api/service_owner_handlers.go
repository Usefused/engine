package api

import (
	"context"
	"sort"
	"strings"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

// workspaceServiceOwnerRepo unwraps the additive WorkspaceServiceOwnerStore capability fail-closed.
func workspaceServiceOwnerRepo(s store.Store) store.WorkspaceServiceOwnerStore {
	repo, ok := s.(store.WorkspaceServiceOwnerStore)
	// Refuse operations when the configured store does not support workspace service ownership locks.
	if !ok {
		return nil
	}
	return repo
}

// appFamilyOwnerRepo unwraps the additive AppFamilyOwnerStore capability fail-closed.
func appFamilyOwnerRepo(s store.Store) store.AppFamilyOwnerStore {
	repo, ok := s.(store.AppFamilyOwnerStore)
	// Return nil cleanly when a minimal test store omits Capability App family ownership lookups.
	if !ok {
		return nil
	}
	return repo
}

// actorHasAnyServicePermission checks whether actor holds at least one of permissions on serviceID (or workspace-wide).
func actorHasAnyServicePermission(ctx context.Context, actor accesscontrol.Actor, serviceID uuid.UUID, permissions ...accesscontrol.Permission) bool {
	authorizer := accesscontrol.SnapshotAuthorizer{}
	for _, perm := range permissions {
		// Workspace-wide grants automatically satisfy resource-scoped CheckAll evaluations.
		if err := authorizer.CheckAll(ctx, actor, accesscontrol.Requirement{
			Permission: perm,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceService, ID: serviceID},
		}); err == nil {
			return true
		}
	}
	return false
}

// canonicalControlActorKey derives a collision-free identity key across bootstrap, user, service_account, and app actors.
func canonicalControlActorKey(actor accesscontrol.Actor) string {
	// Bootstrap admin uses a distinct "bootstrap" namespace so it never collides with user subjects.
	if actor.Kind == accesscontrol.SubjectBootstrap {
		if actor.SubjectID != uuid.Nil {
			return "bootstrap:" + actor.SubjectID.String()
		}
		return "bootstrap"
	}
	kind := strings.TrimSpace(string(actor.Kind))
	// Default unspecified actor kinds to "subject" so valid subject UUIDs stay collision-free.
	if kind == "" {
		kind = "subject"
	}
	// Subject-backed actors key on kind + canonical subject UUID.
	if actor.SubjectID != uuid.Nil {
		return kind + ":" + actor.SubjectID.String()
	}
	// Fall back to credential or account identity only if a fixture omitted SubjectID.
	if actor.CredentialID != uuid.Nil {
		return kind + ":cred:" + actor.CredentialID.String()
	}
	return kind + ":account:" + actor.AccountID.String()
}

// activeTeamIDsForActor loads active team memberships for non-bootstrap actors.
// Bootstrap admin deliberately receives an empty set so even bootstrap admin must obtain team approval
// before granting access to team-locked services or Capability Apps.
func activeTeamIDsForActor(ctx context.Context, ownerStore store.WorkspaceServiceOwnerStore, actor accesscontrol.Actor) ([]uuid.UUID, error) {
	// Bootstrap admin and nil-subject fixtures never auto-approve or act as members of user teams.
	if actor.Kind == accesscontrol.SubjectBootstrap || actor.SubjectID == uuid.Nil {
		return []uuid.UUID{}, nil
	}
	return ownerStore.ListActiveTeamIDsForSubject(ctx, actor.SubjectID)
}

// actorHasWorkspacePermission checks whether actor holds perm on the workspace resource.
func actorHasWorkspacePermission(ctx context.Context, actor accesscontrol.Actor, perm accesscontrol.Permission) bool {
	// Require a valid workspace ID before evaluating workspace-scoped authorization.
	if actor.WorkspaceID == uuid.Nil {
		return false
	}
	err := accesscontrol.SnapshotAuthorizer{}.CheckAll(ctx, actor, accesscontrol.Requirement{
		Permission: perm,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: actor.WorkspaceID},
	})
	return err == nil
}

// sortedUUIDSlice returns the UUIDs of a set sorted lexicographically for deterministic authorization checks.
func sortedUUIDSlice(set map[uuid.UUID]struct{}) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].String() < out[j].String()
	})
	return out
}
