package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

// ListUnifiedAppMCPOperations returns the token-filtered Manifest v2 public exports
// for an exact hosted MCP Unified App version without exposing private selections.
func (s *EngineGRPCServer) ListUnifiedAppMCPOperations(ctx context.Context, identity auth.RuntimeIdentity) ([]sandbox.MCPUnifiedAppOperation, error) {
	// Direct adapter calls cannot widen the route's immutable hosted MCP authority.
	if !admittedUnifiedAppMCPIdentity(s, identity) {
		return nil, sandbox.ErrMCPCapabilityUnavailable
	}
	// An old pinned MCP version cannot advertise operations after promotion.
	if s.admitUnifiedAppTraffic(ctx, identity.AppID) != nil {
		return nil, sandbox.ErrMCPCapabilityUnavailable
	}
	_, manifest, found, requestErr := s.findUnifiedAppBundle(ctx, identity.AppID)
	// Missing or invalid bundles fail closed instead of falling back to raw app.Selections.
	if requestErr != nil || !found {
		return nil, sandbox.ErrMCPCapabilityUnavailable
	}
	entriesByID := indexEntriesByID(manifest.Entries)
	opsByID := indexOperationsByID(manifest.Operations)
	exportPaths := sortedMapKeys(manifest.Exports)
	out := make([]sandbox.MCPUnifiedAppOperation, 0, len(exportPaths))
	for _, exportPath := range exportPaths {
		// Filter strictly against the live token policy before advertising any export.
		if !identity.AllowsOperation(exportPath) {
			continue
		}
		entry, ok := entriesByID[manifest.Exports[exportPath]]
		// Validated manifests guarantee targets exist; fail closed if inconsistent.
		if !ok {
			return nil, sandbox.ErrMCPCapabilityUnavailable
		}
		item, err := buildMCPUnifiedAppOperation(exportPath, entry, opsByID)
		// Abort catalogue construction if any exported entry has corrupt or missing pin metadata.
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}

// buildMCPUnifiedAppOperation projects one verified Manifest v2 export entry into
// the narrow transport DTO shared with the sandbox package.
func buildMCPUnifiedAppOperation(exportPath string, entry ManifestV2EntryDefinition, opsByID map[string]ManifestV2OperationPin) (sandbox.MCPUnifiedAppOperation, error) {
	item := sandbox.MCPUnifiedAppOperation{
		OperationID: exportPath,
		Kind:        entry.Kind,
		Description: entry.Description,
	}
	// Native exports expose their sole exact operation pin so sandbox loads only that endpoint.
	if entry.Kind == "native" {
		pin, ok := opsByID[entry.NativeOperationID]
		// Reject dangling nativeOperationId references instead of advertising an uncallable export.
		if !ok {
			return sandbox.MCPUnifiedAppOperation{}, sandbox.ErrMCPCapabilityUnavailable
		}
		binding, err := parseManifestV2OperationPin(pin)
		// Fail closed if any immutable UUID on the pin is malformed.
		if err != nil {
			return sandbox.MCPUnifiedAppOperation{}, sandbox.ErrMCPCapabilityUnavailable
		}
		item.ServiceID = binding.ServiceID
		item.ServiceVersionID = binding.ServiceVersionID
		item.EndpointID = binding.EndpointID
		item.EndpointName = binding.EndpointName
		return item, nil
	}
	// Function exports carry authored JSON schemas with no physical pin metadata.
	if entry.InputSchema != nil {
		raw, err := json.Marshal(entry.InputSchema)
		// Reject unserializable authored schemas rather than advertising an empty input object.
		if err != nil {
			return sandbox.MCPUnifiedAppOperation{}, sandbox.ErrMCPCapabilityUnavailable
		}
		item.InputSchema = raw
	}
	if entry.OutputSchema != nil {
		raw, err := json.Marshal(entry.OutputSchema)
		// Reject unserializable authored output schemas instead of silently omitting them.
		if err != nil {
			return sandbox.MCPUnifiedAppOperation{}, sandbox.ErrMCPCapabilityUnavailable
		}
		item.OutputSchema = raw
	}
	return item, nil
}

// ExecuteUnifiedAppMCPOperation resolves one public Manifest v2 export and dispatches
// it through the shared native-vs-function Unified App executor used by REST.
func (s *EngineGRPCServer) ExecuteUnifiedAppMCPOperation(
	ctx context.Context,
	identity auth.RuntimeIdentity,
	operation string,
	params json.RawMessage,
	pagination *engine.PaginationIntent,
) (json.RawMessage, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.unified_app.execute")
	defer span.End()
	span.SetAttributes(attribute.String("execution.trigger", "mcp"), attribute.String("execution.mode", "live"), attribute.String("app.id", identity.AppID.String()))
	// Only an exact runnable Unified App opted into hosted MCP may invoke exports over MCP.
	if !admittedUnifiedAppMCPIdentity(s, identity) {
		span.SetStatus(codes.Error, "mcp_unified_app_denied")
		return nil, sandbox.ErrMCPCapabilityUnavailable
	}
	// Recheck the family traffic target on every call so promoted-over sessions stop immediately.
	if s.admitUnifiedAppTraffic(ctx, identity.AppID) != nil {
		span.SetStatus(codes.Error, "mcp_unified_app_not_current")
		return nil, sandbox.ErrMCPCapabilityUnavailable
	}
	bundle, resolvedEntry, found, requestErr := s.findUnifiedAppBundleForOperation(ctx, identity, identity.AppVersion, operation)
	// Reject missing, stale, or unauthorized exports before dispatching any runtime call.
	if requestErr != nil || !found {
		span.SetStatus(codes.Error, "mcp_unified_app_rejected")
		return nil, mcpSentinelFromRESTError(requestErr)
	}
	var restPagination *restPaginationIntent
	// Convert MCP pagination intent into the REST representation and enforce identical MaxPages bounds.
	if pagination != nil {
		restPagination = &restPaginationIntent{MaxPages: pagination.MaxPages}
		if requestErr = validateRESTPaginationIntent(restPagination); requestErr != nil {
			span.SetStatus(codes.Error, "mcp_unified_app_pagination_invalid")
			return nil, mcpSentinelFromRESTError(requestErr)
		}
	}
	// Forward MCP handshake connected-auth selectors onto native exports (function exports read context inside fetchWorkspaceOperation).
	var selector *restExecutionSelector
	if resolvedEntry.EntryKind == "native" {
		selector, requestErr = mcpAuthSelectors(ctx)
		if requestErr != nil {
			span.SetStatus(codes.Error, "mcp_unified_app_selector_invalid")
			return nil, mcpSentinelFromRESTError(requestErr)
		}
	}
	decoded := restExecutionRequest{
		Operation:  resolvedEntry.PublicPath,
		Input:      params,
		Selector:   selector,
		Pagination: restPagination,
	}
	rawKey, keyHash, keyErr := validateOptionalAppRequestIdempotencyKey(sandbox.MCPIdempotencyKeyFromContext(ctx))
	// Reject malformed MCP idempotency keys before reserving fences or dispatching provider work.
	if keyErr != nil {
		span.SetStatus(codes.Error, "mcp_unified_app_idempotency_key_invalid")
		return nil, mcpSentinelFromRESTError(keyErr)
	}
	var runtimeScope *store.AppRuntime
	// Load AppRuntime when available so default runtime bucket attribution enters AuthScopeJSON.
	if rt, rtErr := s.store.GetAppRuntime(ctx, identity.AppID); rtErr == nil && rt != nil {
		runtimeScope = rt
	}
	handled, result, requestErr := s.executeUnifiedAppWithRequestFence(nil, nil, appRequestAdmissionContext{
		ctx:           ctx,
		transport:     models.EngineExecutionTransportMCP,
		scope:         runtimeScope,
		identity:      identity,
		bundle:        bundle,
		resolvedEntry: resolvedEntry,
		decoded:       decoded,
		rawKey:        rawKey,
		keyHash:       keyHash,
	})
	// Fall through to unfenced dispatch only when entry idempotency is "off" or keyless "on";
	// omit rawKey so idempotency: "off" native exports never deduplicate in SDK idempotency storage.
	if !handled {
		result, requestErr = s.dispatchUnifiedAppEntry(ctx, identity, identity.AppVersion, bundle, resolvedEntry, decoded, nil, "", models.EngineExecutionTransportMCP, 0, false)
	}
	// Map dispatcher or fence failures onto typed MCP errors without exposing internal details.
	if requestErr != nil {
		span.SetStatus(codes.Error, "mcp_unified_app_failed")
		return nil, mcpSentinelFromRESTError(requestErr)
	}
	span.SetAttributes(attribute.String("execution.id", result.ExecutionID.String()), attribute.String("execution.status", result.Status))
	return json.Marshal(result)
}

// mcpSentinelFromRESTError maps shared dispatcher and request-fence REST errors onto the typed
// sentinel and structured errors expected by /mcp/call without leaking internal details.
func mcpSentinelFromRESTError(err *restExecutionError) error {
	// Treat nil REST errors defensively as unavailable rather than panicking.
	if err == nil {
		return sandbox.ErrMCPCapabilityUnavailable
	}
	// Preserve deterministic Phase 4 idempotency fence error codes and non-replayable recovery fields.
	switch err.code {
	case "idempotency_key_required":
		return &sandbox.MCPUnifiedAppCallError{
			Status:            http.StatusBadRequest,
			Code:              err.code,
			Message:           err.message,
			RecoveryAction:    "correct_execute_arguments",
			ExecuteRequest:    "correct_arguments",
			ProviderExecution: "not_started",
		}
	case "idempotency_conflict":
		return &sandbox.MCPUnifiedAppCallError{
			Status:            http.StatusConflict,
			Code:              err.code,
			Message:           err.message,
			RecoveryAction:    "correct_execute_arguments",
			ExecuteRequest:    "correct_arguments",
			ProviderExecution: "not_started",
		}
	case "idempotency_unresolved", "idempotency_in_progress":
		return &sandbox.MCPUnifiedAppCallError{
			Status:            http.StatusConflict,
			Code:              err.code,
			Message:           err.message,
			RecoveryAction:    "do_not_replay",
			ExecuteRequest:    "do_not_replay",
			ProviderExecution: "not_started",
		}
	}
	// Map REST status codes onto the closed set of MCP bridge sentinel and conflict errors.
	switch err.status {
	case http.StatusConflict:
		return &sandbox.MCPUnifiedAppCallError{
			Status:            http.StatusConflict,
			Code:              err.code,
			Message:           err.message,
			RecoveryAction:    "do_not_replay",
			ExecuteRequest:    "do_not_replay",
			ProviderExecution: "not_started",
		}
	case http.StatusForbidden:
		// Preserve specific auth-scope mismatch codes (access_denied, bucket_selection_denied, service_disabled)
		// while wrapping ErrMCPCapabilityForbidden via MCPUnifiedAppCallError.Unwrap.
		if err.code != "" && err.code != "operation_not_allowed" {
			return &sandbox.MCPUnifiedAppCallError{
				Status:  http.StatusForbidden,
				Code:    err.code,
				Message: err.message,
			}
		}
		return sandbox.ErrMCPCapabilityForbidden
	case http.StatusNotFound:
		return sandbox.ErrMCPCapabilityNotFound
	case http.StatusBadRequest:
		return errors.Join(sandbox.ErrMCPCapabilityInvalidInput, errors.New(err.message))
	default:
		return sandbox.ErrMCPCapabilityUnavailable
	}
}

// mcpAuthSelectors extracts and validates connected-auth routing selectors from
// the MCP handshake context so native and function exports enforce identical bounds.
func mcpAuthSelectors(ctx context.Context) (*restExecutionSelector, *restExecutionError) {
	mcpAuth := sandbox.MCPAuthContextFromContext(ctx)
	// Skip selector allocation when the call carries no MCP handshake auth context.
	if len(mcpAuth) == 0 {
		return nil, nil
	}
	endUserRef, _ := mcpAuth["fused_end_user_ref"].(string)
	resourceID, _ := mcpAuth["fused_resource_id"].(string)
	// Omit the selector struct when neither connected-auth claim is present.
	if endUserRef == "" && resourceID == "" {
		return nil, nil
	}
	selector := &restExecutionSelector{EndUserRef: endUserRef, ResourceID: resourceID}
	// Enforce the shared REST selector bounds and UUID syntax before dispatch.
	if err := validateRESTSelector(selector); err != nil {
		return nil, err
	}
	return selector, nil
}

// admittedUnifiedAppMCPIdentity checks the exact Unified App token scope before reading authored code.
func admittedUnifiedAppMCPIdentity(s *EngineGRPCServer, identity auth.RuntimeIdentity) bool {
	return s != nil && s.store != nil && identity.Kind == store.AppKindUnifiedApp && identity.HostedMCP && identity.Status.Runnable()
}
