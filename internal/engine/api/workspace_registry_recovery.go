package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/engine/workspaceplan"
	"github.com/google/uuid"
)

// workspaceRegistryFailure keeps private transport causes out of the public apply result.
func workspaceRegistryFailure(ctx context.Context, planID uuid.UUID, phase string, err error) workspaceConfigHTTPError {
	var response *sandbox.RegistryResponseError
	var transport *url.Error
	reason := "registry_error"
	// Report only bounded classifications. Neither an upstream body nor a request URL is safe client output.
	switch {
	// Cancellation does not establish whether the remote write landed.
	case errors.Is(err, context.DeadlineExceeded):
		reason = "registry_timeout"
	// A lost request or lease can also interrupt the response independently of a timeout.
	case errors.Is(err, context.Canceled):
		reason = "registry_canceled"
	// Hybrid routing can reject an operation before it leaves the Engine.
	case errors.Is(err, sandbox.ErrLocalRegistryUnauthorized):
		reason = "local_registry_unauthorized"
	// Preserve the same non-disclosing classification for missing and inaccessible services.
	case errors.Is(err, sandbox.ErrServiceNotFound):
		reason = "service_unavailable"
	// HTTP errors and GraphQL failures have different recovery paths, even with HTTP 200.
	case errors.As(err, &response):
		reason = "registry_graphql_error"
		// A negative owner check identifies a rejected write without disclosing another tenant.
		if response.NotOwned {
			reason = "registry_not_found_or_not_owned"
		} else if response.Status != 0 {
			// Status alone is safe to surface even when an intermediary supplied the body.
			reason = fmt.Sprintf("registry_http_%d", response.Status)
		}
	// Preserve a network diagnosis without reflecting transport credentials.
	case errors.As(err, &transport):
		reason = "registry_transport_error"
	}
	slog.ErrorContext(ctx, "WorkspaceConfigApplyHandler: Registry step failed", "plan_id", planID, "phase", phase, "reason", reason, "error_type", fmt.Sprintf("%T", err))
	return workspaceConfigHTTPError{status: http.StatusBadGateway, message: "workspace Registry action failed", phase: phase, details: map[string]any{"reason": reason}, cause: err}
}

// workspaceVisibilityOnly excludes mixed groups whose non-visibility side effects cannot be proven by a catalog read.
func workspaceVisibilityOnly(actions []workspacePlanAction) bool {
	for _, action := range actions {
		// New kinds of Registry writes must opt into recovery with their own proof.
		if action.Type != workspaceplan.ActionSetServicePublic && action.Type != workspaceplan.ActionSetServicePrivate && !isVersionVisibilityChange(action) {
			return false
		}
	}
	return len(actions) > 0
}

// isVersionVisibilityChange requires version-specific evidence even when the saved version fields are incomplete.
func isVersionVisibilityChange(action workspacePlanAction) bool {
	return action.Type == workspaceplan.ActionSetServiceVersionPublic || action.Type == workspaceplan.ActionSetServiceVersionPrivate
}

// workspaceVisibilityReader uses the write route, since an ordinary catalog lookup can fall back to another Registry.
type workspaceVisibilityReader interface {
	FetchMutationVisibility(context.Context, uuid.UUID, bool, string) (sandbox.MutationVisibility, error)
}

// workspaceVisibilityConfirmed requires proof of every reviewed change before completing the grouped receipt.
func workspaceVisibilityConfirmed(ctx context.Context, verifier ServiceVerifier, call workspaceApplyCall, actions []workspacePlanAction) (bool, error) {
	reader, ok := verifier.(workspaceVisibilityReader)
	// A missing reader or a non-visibility side effect leaves the original marker intact.
	if !ok || !workspaceVisibilityOnly(actions) {
		return false, nil
	}
	grouped := make(map[uuid.UUID][]workspacePlanAction)
	includeVersions := make(map[uuid.UUID]bool)
	for _, action := range actions {
		id, err := uuid.Parse(action.ServiceID)
		// Never substitute a slug or a newly resolved target for the reviewed UUID.
		if err != nil || id == uuid.Nil {
			return false, nil
		}
		grouped[id] = append(grouped[id], action)
		// Fetch one summary list per affected service, even when multiple versions changed.
		if isVersionVisibilityChange(action) {
			includeVersions[id] = true
		}
	}
	for id, changes := range grouped {
		snapshot, err := reader.FetchMutationVisibility(ctx, id, includeVersions[id], call.apiKey)
		// Failed reads are not evidence of privacy.
		if err != nil {
			return false, err
		}
		// Only an owner can confirm changes, including a plan that changes versions alone.
		if len(snapshot.Services) != 1 || snapshot.Services[0].ID != id || !snapshot.Services[0].IsOwner {
			return false, nil
		}
		for _, change := range changes {
			flag := snapshot.Services[0].IsPublic
			// A version flag must come from the exact reviewed row, never the parent service.
			if isVersionVisibilityChange(change) {
				flag = reviewedVersionVisibility(snapshot, id, change)
			}
			// A missing or null field must not count as a confirmed private setting.
			if flag == nil || *flag != workspaceVisibilityTarget(change) {
				return false, nil
			}
		}
	}
	return true, nil
}

// reviewedVersionVisibility requires one unambiguous match for the label used by the mutation and its immutable plan ID.
func reviewedVersionVisibility(snapshot sandbox.MutationVisibility, serviceID uuid.UUID, change workspacePlanAction) *bool {
	var flag *bool
	for _, version := range snapshot.Versions {
		// Unrelated siblings cannot supply evidence about this mutation.
		if version.Name != change.Version {
			continue
		}
		// Missing flags, duplicate names, and same-name replacements require manual inspection.
		if flag != nil || change.Version == "" || version.ServiceID != serviceID || version.ID == uuid.Nil ||
			version.ID.String() != change.ServiceVersionID || version.IsPublic == nil {
			return nil
		}
		flag = version.IsPublic
	}
	return flag
}

// reconcileWorkspaceVisibility completes only the receipt, under the same revision and lease checks as first dispatch.
func reconcileWorkspaceVisibility(ctx context.Context, progress store.WorkspaceApplyProgressStore, step store.WorkspaceApplyStep, verifier ServiceVerifier, call workspaceApplyCall, actions []workspacePlanAction) error {
	confirmed, err := workspaceVisibilityConfirmed(ctx, verifier, call, actions)
	// Read failures retain the original uncertain outcome.
	if err != nil {
		return workspaceRegistryFailure(ctx, step.PlanID, "visibility_readback", err)
	}
	// A missing proof cannot authorize success or another dispatch.
	if !confirmed {
		return workspaceConfigHTTPError{phase: "registry_reconciliation", message: "Registry outcome requires reconciliation", details: map[string]any{"reason": "needs_reconciliation"}}
	}
	// The receipt write also fences any workspace edits that raced the readback.
	if err := progress.RecordWorkspaceApplyStep(ctx, step, "succeeded", ""); err != nil {
		return workspaceRegistryFailure(ctx, step.PlanID, "registry_receipt", err)
	}
	return nil
}

// workspaceVisibilityRejected excludes transport errors, timeouts, server errors and malformed responses from safe replanning.
func workspaceVisibilityRejected(err error) bool {
	var response *sandbox.RegistryResponseError
	// These routing checks reject the mutation before dispatch.
	if errors.Is(err, sandbox.ErrLocalRegistryUnauthorized) || errors.Is(err, sandbox.ErrServiceNotFound) {
		return true
	}
	// Only authentication failures and the owner-scoped zero-row result are definitive remote rejections.
	return errors.As(err, &response) && (response.NotOwned || response.Status == http.StatusUnauthorized || response.Status == http.StatusForbidden)
}
