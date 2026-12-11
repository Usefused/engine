package cmd

import (
	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

// agentWorkspaceRequirements separates catalogue visibility during publication from runtime caller grants.
func agentWorkspaceRequirements(kind store.ConfigType, workspaceID uuid.UUID, count int) ([]accesscontrol.Requirement, error) {
	// Apps without agents retain their original authorization requirements.
	if count == 0 {
		return nil, nil
	}
	// Match agent contract admission limits without accepting an unbound workspace.
	if count > 64 || workspaceID == uuid.Nil {
		return nil, accesscontrol.ErrPolicyDenied
	}
	// Only SDK and MCP apps currently expose registered agent adapters.
	switch kind {
	case store.ConfigTypeSDK, store.ConfigTypeMCP:
		return []accesscontrol.Requirement{workspaceAccessRequirement(workspaceID, accesscontrol.PermissionAgentRead)}, nil
	default:
		return nil, accesscontrol.ErrPolicyDenied
	}
}
