package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/agentcard"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
)

// validateAgentReferences keeps whole-agent selections portable and separate from card skills.
func validateAgentReferences(doc sdkConfigDocument) error {
	// Agent attachments currently belong to the existing SDK and MCP consumer interfaces.
	if len(doc.Agents) > 64 || (len(doc.Agents) > 0 && doc.Kind != "sdk" && doc.Kind != "mcp") {
		return errors.New("agents requires an SDK or MCP app and at most 64 selections")
	}
	for alias, ref := range doc.Agents {
		// Reserved names cannot shadow generated SDK members or language syntax.
		if !agentcard.AliasPattern.MatchString(alias) || strings.Contains(" false true null none self cls async await and as assert break class continue def del elif else except finally for from global if import in is lambda nonlocal not or pass raise return try while with yield constructor then execute __proto__ discover ", " "+alias+" ") || !agentcard.NamePattern.MatchString(ref.Agent) || !agentcard.NamePattern.MatchString(ref.Environment) {
			return errors.New("agents requires portable aliases and registered agent/environment names")
		}
	}
	return nil
}

// resolveAgentAttachments reviews visible agent destinations independently from the app's future caller grants.
func resolveAgentAttachments(ctx context.Context, s store.Store, account uuid.UUID, doc sdkConfigDocument) ([]models.AgentBinding, error) {
	// Existing app configurations remain independent from agent registry availability.
	if len(doc.Agents) == 0 {
		return nil, nil
	}
	repository := agentRepository(s)
	// Missing storage cannot turn agent names into implicit execution permissions.
	if repository == nil {
		return nil, errors.New("agent registry unavailable")
	}
	actor, ok := accesscontrol.ActorFromContext(ctx)
	// Reading registered descriptions requires the same account and catalogue authority as the picker.
	if !ok || actor.AccountID != account {
		return nil, accesscontrol.ErrAuthenticationRequired
	}
	// Creating an app never substitutes for permission to inspect its selected agent registrations.
	if err := accesscontrol.AuthorizeAll(ctx, accesscontrol.SnapshotAuthorizer{}, accesscontrol.Requirement{Permission: accesscontrol.PermissionAgentRead, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: actor.WorkspaceID}}); err != nil {
		return nil, err
	}
	bindings, err := repository.ResolveBindings(ctx, account, doc.Agents)
	// Publication needs a real active destination, while runtime access can be approved after creation.
	if errors.Is(err, store.ErrAgentUnavailable) {
		return nil, workspaceConfigHTTPError{status: http.StatusBadRequest, code: "agent_selection_unavailable", category: "validation", message: "A selected agent is unavailable.", remediation: "Select an active registered agent and environment, then plan again.", cause: err}
	}
	return bindings, err
}

// verifyAgentAttachments rechecks catalogue authority and reviewed destinations before a saved plan publishes.
func verifyAgentAttachments(ctx context.Context, s store.Store, doc sdkConfigDocument, payload appResolvedPayload) error {
	// Older plans without agent attachments retain their original admission behavior.
	if len(doc.Agents) == 0 && len(payload.Agents) == 0 {
		return nil
	}
	actor, ok := accesscontrol.ActorFromContext(ctx)
	// Saved-plan replay cannot supply its own account or consumer authorization context.
	if !ok {
		return errors.New("agent attachment authorization unavailable")
	}
	fresh, err := resolveAgentAttachments(ctx, s, actor.AccountID, doc)
	// Missing destinations and unreadable registrations cannot be replaced or omitted automatically.
	if err != nil {
		return err
	}
	// The saved review must describe the same exact deployments and revisions.
	if !reflect.DeepEqual(fresh, payload.Agents) {
		return workspaceConfigHTTPError{status: http.StatusConflict, code: "agent_attachment_changed", category: "conflict", message: "A selected agent changed after this plan was reviewed.", remediation: "Plan again to review the current agent deployment."}
	}
	return nil
}

// agentAttachmentPermissions persists catalogue-read authority for both the applying actor and app owner.
func agentAttachmentPermissions(ctx context.Context, raw json.RawMessage, bindings []models.AgentBinding) (json.RawMessage, int, error) {
	var requirements []accesscontrol.RequiredPermission
	// A malformed permission snapshot must not be replaced with a smaller valid one.
	if err := json.Unmarshal(raw, &requirements); err != nil {
		return nil, 0, err
	}
	// Ordinary apps retain their exact existing requirements and labels.
	if len(bindings) == 0 {
		return raw, len(requirements), nil
	}
	workspaceID, err := requiredPermissionWorkspaceID(ctx)
	// The stored requirement is bound to the authenticated workspace, never to client-supplied IDs.
	if err != nil {
		return nil, 0, err
	}
	requirements = append(requirements, accesscontrol.RequiredPermission{Permission: accesscontrol.PermissionAgentRead, ResourceType: accesscontrol.ResourceWorkspace, ResourceID: workspaceID, DisplayName: "workspace"})
	encoded, err := json.Marshal(requirements)
	return encoded, len(requirements), err
}

// withAgentSelectionNotice explains the separate grant step without mutating permissions during publication.
func withAgentSelectionNotice(inbox notificationInbox, bindings []models.AgentBinding) notificationInbox {
	// Apps without agents need no agent-specific setup guidance.
	if len(bindings) > 0 {
		inbox.Warnings = append(inbox.Warnings, "Creating this app does not grant agent access. Approve its app family under Agents → Allowed callers; discovery and calls remain blocked until granted.")
	}
	return inbox
}

// validateAgentAppRuntimeSelections permits agent-only consumers while retaining provider-schema validation.
func validateAgentAppRuntimeSelections(p persistAppRuntimeParams) error {
	// Existing provider and Bridge apps retain their established validation path.
	if len(p.agents) == 0 {
		return validateAppRuntimeSelections(p.scopeSchemaVersion, p.selections, p.bundleDigest, p.bridges...)
	}
	// Admitted agent bindings supply explicit scope; malformed provider JSON still fails closed.
	if err := models.ValidateAppSelections(p.scopeSchemaVersion, p.selections); err != nil {
		return appSelectionSchemaMismatchError()
	}
	return nil
}
