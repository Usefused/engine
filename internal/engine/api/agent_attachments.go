package api

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/agentcard"
	"github.com/Usefused/engine/internal/shared/canonical"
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

// resolveAgentAttachments requires the existing consumer's approved direct grants before creating a plan.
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
	canonicalName, _, err := canonical.AppName(doc.Name)
	// Consumer identity is resolved by the same canonical naming rules as publication.
	if err != nil {
		return nil, err
	}
	family, err := s.GetAppFamilyByIdentity(ctx, account, doc.Kind, canonicalName)
	// A new family must first have an identity against which a target administrator can grant access.
	if errors.Is(err, store.ErrAppFamilyNotFound) || (err == nil && family == nil) {
		return nil, workspaceConfigHTTPError{status: http.StatusConflict, code: "agent_app_family_required", category: "conflict", message: "Agent access requires an existing app family.", remediation: "Create the app, then have an access manager grant its family access to the selected agents before planning."}
	}
	// A storage failure must not be reported as a missing family or an authorization denial.
	if err != nil {
		return nil, err
	}
	bindings, err := repository.ResolveBindings(ctx, account, family.AppFamilyID, doc.Agents)
	// A missing grant is a pending dependency and blocks this version's publication.
	if errors.Is(err, store.ErrAgentUnavailable) {
		return nil, workspaceConfigHTTPError{status: http.StatusForbidden, code: "agent_access_denied", category: "authorization", message: "Access to a selected agent is unavailable or not granted.", remediation: "Have an access manager approve this app family's selected agent grants, then plan again.", cause: err}
	}
	return bindings, err
}

// verifyAgentAttachments rechecks grants and the reviewed destination before a saved plan can publish.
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
	// Revocation and card/binding changes require a fresh review, never automatic retargeting.
	if err != nil {
		return err
	}
	// The saved review must describe the same exact deployments and revisions.
	if !reflect.DeepEqual(fresh, payload.Agents) {
		return workspaceConfigHTTPError{status: http.StatusConflict, code: "agent_attachment_changed", category: "conflict", message: "A selected agent changed after this plan was reviewed.", remediation: "Plan again to review the current agent deployment."}
	}
	return nil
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
