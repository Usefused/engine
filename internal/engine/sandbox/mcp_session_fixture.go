package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
)

// buildSessionFixture derives one MCP session's operation catalog from the
// connecting app version's AppRuntime.Selections. Every shared-runtime session
// gets its own scoped fixture: only the endpoints its owner actually selected
// are discoverable via search_docs or callable via call(), matching the per-app
// enforcement engineExecuteCore/findEndpointInScope apply at dispatch time --
// this makes the *catalog* match the *enforcement*, not just the enforcement
// alone.
func buildSessionFixture(ctx context.Context, cache ObjectCache, appID string, selections []models.SDKSelection, policy store.AppTokenPolicy) (*Fixture, error) {
	names := policy.AllowedOperations
	// Unrestricted tokens preserve the existing nil predicate that asks SQL for
	// every physical operation selected by the immutable app version.
	if policy.IsUnrestricted() {
		names = nil
	}
	fixture, err := buildBatchedSessionFixture(ctx, cache, selections, names)
	// Physical catalogue failure remains authoritative and must not be hidden by
	// an independently available logical descriptor.
	if err != nil {
		return nil, err
	}
	// Retired graph descriptors stay out of discovery, including for older immutable versions.
	serverMeta, err := loadValidatedMCPServerMetadata(ctx, cache, appID)
	// Missing or invalid server metadata stops session creation rather than inventing generic identity.
	if err != nil {
		return nil, err
	}
	fixture.Server = serverMeta
	return fixture, nil
}

// loadValidatedMCPServerMetadata loads and validates exact immutable server identity for an MCP session.
func loadValidatedMCPServerMetadata(ctx context.Context, cache ObjectCache, appID string) (FixtureServerMetadata, error) {
	metadataLoader, ok := cache.(mcpServerMetadataLoader)
	// Server identity must describe the same immutable app version as the catalogue, never a process-wide runtime.
	if !ok {
		return FixtureServerMetadata{}, fmt.Errorf("MCP server metadata lookup unavailable")
	}
	metadata, err := metadataLoader.GetMCPServerMetadata(ctx, appID)
	// Persistence failures must not silently relabel one app as a generic shared server.
	if err != nil {
		return FixtureServerMetadata{}, err
	}
	validated, err := validateMCPServerMetadata(metadata)
	// Missing authored identity is an invalid app version, not a reason to invent generic server capabilities.
	if err != nil {
		return FixtureServerMetadata{}, err
	}
	return validated, nil
}

type mcpServerMetadataLoader interface {
	GetMCPServerMetadata(context.Context, string) (FixtureServerMetadata, error)
}

// GetMCPServerMetadata reads the exact immutable runtime identity without retaining another metadata cache.
func (c *LocalObjectCache) GetMCPServerMetadata(ctx context.Context, appID string) (FixtureServerMetadata, error) {
	parsedAppID, err := uuid.Parse(appID)
	// A malformed transport identifier cannot be allowed to select a different app record.
	if err != nil {
		return FixtureServerMetadata{}, fmt.Errorf("invalid MCP app id: %w", err)
	}
	runtime, err := c.db.GetAppRuntime(ctx, parsedAppID)
	// The session must advertise only metadata belonging to its successfully loaded app version.
	if err != nil {
		return FixtureServerMetadata{}, fmt.Errorf("load MCP server metadata: %w", err)
	}
	return FixtureServerMetadata{
		Name: runtime.Name, Title: runtime.Name, Version: runtime.Version, Description: runtime.Description, FusedIntelligentClassifier: runtime.FusedIntelligentClassifier,
	}, nil
}

// validateMCPServerMetadata requires complete authored identity for every runnable MCP app version.
func validateMCPServerMetadata(metadata FixtureServerMetadata) (FixtureServerMetadata, error) {
	metadata.Name = strings.TrimSpace(metadata.Name)
	metadata.Title = strings.TrimSpace(metadata.Title)
	metadata.Version = strings.TrimSpace(metadata.Version)
	metadata.Description = strings.TrimSpace(metadata.Description)
	// Every field is part of the advertised immutable version; partial metadata must stop session creation.
	if metadata.Name == "" || metadata.Title == "" || metadata.Version == "" || metadata.Description == "" {
		return FixtureServerMetadata{}, fmt.Errorf("MCP app version is missing required server metadata")
	}
	// Defensive runtime admission mirrors config planning even when a fixture comes from another adapter.
	if len(metadata.Description) > models.MCPServerDescriptionMaxBytes {
		return FixtureServerMetadata{}, fmt.Errorf("MCP server description exceeds %d bytes", models.MCPServerDescriptionMaxBytes)
	}
	return metadata, nil
}

// buildUnifiedAppSessionFixture constructs an MCP fixture strictly from the
// Unified App's verified Manifest v2 public exports filtered by identity.
// Private app.Selections (e.g., internal Slack calls) never enter the fixture.
func buildUnifiedAppSessionFixture(ctx context.Context, cache ObjectCache, appID string, identity auth.RuntimeIdentity) (*Fixture, error) {
	adapter := loadMCPCapabilityAdapter()
	// Fail closed when the shared Unified App executor is not wired on this Engine process.
	if adapter == nil {
		return nil, ErrMCPCapabilityUnavailable
	}
	publicOps, err := adapter.ListUnifiedAppMCPOperations(ctx, identity)
	// Missing or stale traffic targets must not fall back to raw app.Selections.
	if err != nil {
		return nil, err
	}
	operations, referencedSelections, err := buildUnifiedAppFixtureOperations(ctx, cache, appID, identity, publicOps)
	// Abort session initialization if any exported operation pin cannot be resolved safely.
	if err != nil {
		return nil, err
	}
	fixture := newFixtureFromOperations(ctx, operations)
	// Attach shared schema definitions only for service versions owned by exported native pins.
	if len(referencedSelections) > 0 {
		// Fail closed if referenced schema definitions cannot be loaded for native exports.
		if err := attachMCPDefinitions(fixture, cache, referencedSelections); err != nil {
			return nil, err
		}
	}
	serverMeta, err := loadValidatedMCPServerMetadata(ctx, cache, appID)
	// Server identity must describe the same immutable app version as the catalogue.
	if err != nil {
		return nil, err
	}
	fixture.Server = serverMeta
	return fixture, nil
}

// buildUnifiedAppFixtureOperations projects only token-allowed public exports into
// FixtureOperation entries without ever exposing unselected service endpoints.
func buildUnifiedAppFixtureOperations(
	ctx context.Context,
	cache ObjectCache,
	appID string,
	identity auth.RuntimeIdentity,
	publicOps []MCPUnifiedAppOperation,
) ([]FixtureOperation, []models.SDKSelection, error) {
	// Pre-filter exports once against the live token policy and collect native pins needing exact lookup.
	allowedOps := make([]MCPUnifiedAppOperation, 0, len(publicOps))
	var nativeBindings []ExactOperationBinding
	for _, op := range publicOps {
		// Defense-in-depth token allowlist check keeps unauthorized exports out of discovery.
		if !identity.AllowsOperation(op.OperationID) {
			continue
		}
		allowedOps = append(allowedOps, op)
		// Only native exports require immutable endpoint contract lookup from storage.
		if op.Kind == "native" {
			nativeBindings = append(nativeBindings, ExactOperationBinding{
				ServiceID:        op.ServiceID,
				ServiceVersionID: op.ServiceVersionID,
				EndpointID:       op.EndpointID,
				EndpointName:     op.EndpointName,
			})
		}
	}
	var nativeResolved map[int]fusedobject.Endpoint
	var alignedSelections []models.SDKSelection
	var nativePagination map[int]*fusedobject.PaginationConfig
	// Perform a single exact-binding batch lookup only when native exports exist.
	if len(nativeBindings) > 0 {
		selections, err := validateAndParseScope(ctx, cache, appID)
		// Abort if the immutable app selection scope cannot be loaded or parsed.
		if err != nil {
			return nil, nil, fmt.Errorf("load unified app scope: %w", err)
		}
		alignedSelections, err = alignExactBindingsToScope(selections, nativeBindings)
		// Reject pins outside the app version's persisted selection scope.
		if err != nil {
			return nil, nil, err
		}
		nativeResolved, err = listExactBindingEndpoints(ctx, cache, alignedSelections, nativeBindings)
		// Abort on missing or unreadable endpoint contract rows.
		if err != nil {
			return nil, nil, err
		}
		nativePagination, err = mcpPaginationForSelections(ctx, cache, alignedSelections)
		// Abort when effective service pagination metadata cannot be loaded.
		if err != nil {
			return nil, nil, err
		}
	}
	operations := make([]FixtureOperation, 0, len(allowedOps))
	referencedSelections := make([]models.SDKSelection, 0, len(alignedSelections))
	seenRef := make(map[store.ServiceContractMetadataRef]struct{}, len(alignedSelections))
	nativeIdx := 0
	for _, op := range allowedOps {
		// Project function exports from authored schemas and native exports from verified endpoint contracts.
		switch op.Kind {
		case "function":
			// Function exports expose authored schemas with no HTTP metadata and no pagination.
			operations = append(operations, FixtureOperation{
				Kind:         "function",
				OperationID:  op.OperationID,
				ServiceID:    "",
				Name:         op.OperationID,
				Description:  op.Description,
				InputSchema:  op.InputSchema,
				OutputSchema: op.OutputSchema,
				Pagination:   FixturePagination{Supported: false, CallerBoundSupported: false},
			})
		case "native":
			idx := nativeIdx
			nativeIdx++
			endpoint, found := nativeResolved[idx]
			binding := nativeBindings[idx]
			selection := alignedSelections[idx]
			// Fail closed if the pinned endpoint cannot be verified against the exact binding.
			if !found || endpoint.ID != binding.EndpointID || endpoint.Name != binding.EndpointName {
				return nil, nil, fmt.Errorf("native export %q pin is unavailable", op.OperationID)
			}
			// Populate pagination only on eligible read methods; mutations always advertise unsupported.
			isRead := isMCPReadMethod(endpoint.Method)
			var svcPagination *fusedobject.PaginationConfig
			if isRead {
				svcPagination = nativePagination[idx]
			}
			fixtureOp, err := endpointToFixtureOperation(selection.ServiceID.String(), endpoint, svcPagination)
			// Abort fixture construction if the endpoint schema cannot be projected cleanly.
			if err != nil {
				return nil, nil, fmt.Errorf("convert native export %s: %w", op.OperationID, err)
			}
			// Override endpoint-level pagination on non-read exports so callers never attempt paging mutations.
			if !isRead {
				fixtureOp.Pagination = FixturePagination{Supported: false, CallerBoundSupported: false}
			}
			stripMCPAuthParameters(&fixtureOp, selection.AuthName)
			// Key the fixture operation strictly by the public export path, never the raw endpoint name.
			fixtureOp.Kind = "native"
			fixtureOp.OperationID = op.OperationID
			fixtureOp.Name = op.OperationID
			fixtureOp.ServiceVersionID = selection.ServiceVersionID.String()
			// Prefer the manifest's authored export description when provided.
			if op.Description != "" {
				fixtureOp.Description = op.Description
			}
			operations = append(operations, fixtureOp)
			ref := store.ServiceContractMetadataRef{ServiceID: selection.ServiceID, ServiceVersionID: selection.ServiceVersionID}
			// Track each referenced service version once so shared schema definitions attach without duplicates.
			if _, dup := seenRef[ref]; !dup {
				seenRef[ref] = struct{}{}
				referencedSelections = append(referencedSelections, selection)
			}
		}
	}
	return operations, referencedSelections, nil
}

type endpointBatchLister interface {
	ListEndpointsForSelections(context.Context, []models.SDKSelection, []string) (map[int][]fusedobject.Endpoint, error)
}

// buildBatchedSessionFixture reuses the connected app metadata cache beside one set-based endpoint query.
func buildBatchedSessionFixture(ctx context.Context, cache ObjectCache, selections []models.SDKSelection, allowedOperations []string) (*Fixture, error) {
	lister, ok := cache.(endpointBatchLister)
	// Per-service fallback queries would reintroduce N+1 catalogue loading.
	if !ok {
		return nil, fmt.Errorf("app-scoped endpoint lookup unavailable")
	}
	endpointsBySelection, err := lister.ListEndpointsForSelections(ctx, selections, allowedOperations)
	// A failed batch cannot safely produce a partially authorized catalogue.
	if err != nil {
		return nil, fmt.Errorf("list app-scoped endpoints: %w", err)
	}
	servicePagination, err := mcpPaginationForSelections(ctx, cache, selections)
	// Effective policy documentation must come from the same immutable metadata already loaded for execution.
	if err != nil {
		return nil, err
	}
	var operations []FixtureOperation
	for index, selection := range selections {
		operations, err = appendFixtureOperations(operations, selection, endpointsBySelection[index], servicePagination[index])
		// Rejection of one selected operation prevents the entire unsafe fixture from reaching Node.
		if err != nil {
			return nil, err
		}
	}
	// Imported tools share the same indexed catalog after exact token filtering.
	operations, err = appendImportedFixtureOperations(operations, selections, store.AppTokenPolicy{AllowAll: allowedOperations == nil, AllowedOperations: allowedOperations})
	if err != nil {
		return nil, err
	}
	fixture := newFixtureFromOperations(ctx, operations)
	fixture.ImportedCapabilities = importedProtocolCapabilities(selections, auth.RuntimeIdentity{TokenPolicy: store.AppTokenPolicy{AllowAll: allowedOperations == nil, AllowedOperations: allowedOperations}})
	// Dictionary lookup is an in-memory batch over metadata preloaded during app connection.
	if err := attachMCPDefinitions(fixture, cache, selections); err != nil {
		return nil, err
	}
	return fixture, nil
}

// appendFixtureOperations pins each documentation operation to the same version as its shared schema dictionary.
func appendFixtureOperations(operations []FixtureOperation, selection models.SDKSelection, endpoints []fusedobject.Endpoint, servicePagination *fusedobject.PaginationConfig) ([]FixtureOperation, error) {
	for _, endpoint := range endpoints {
		operation, err := endpointToFixtureOperation(selection.ServiceID.String(), endpoint, servicePagination)
		// Conversion failures retain exact operation context without dropping a selected callable silently.
		if err != nil {
			return nil, fmt.Errorf("convert endpoint %s: %w", endpoint.Name, err)
		}
		stripMCPAuthParameters(&operation, selection.AuthName)
		operation.ServiceVersionID = selection.ServiceVersionID.String()
		operations = append(operations, operation)
	}
	return operations, nil
}

// stripMCPAuthParameters removes credential-shaped inputs before the operation
// reaches search_docs. Auth is injected after scope resolution, so advertising
// these fields only invites an agent to hallucinate or override credentials.
func stripMCPAuthParameters(operation *FixtureOperation, authName string) {
	filtered := operation.Parameters[:0]
	for _, parameter := range operation.Parameters {
		name := strings.TrimSpace(parameter.Name)
		if strings.EqualFold(name, "Authorization") || strings.EqualFold(name, authName) || strings.HasPrefix(strings.ToLower(name), "fused_") {
			continue
		}
		filtered = append(filtered, parameter)
	}
	operation.Parameters = filtered
}

// endpointToFixtureOperation maps a locally snapshotted endpoint onto the
// fixture shape search_docs/call() expect. fusedobject.Endpoint and
// FixtureOperation/models.* are structurally identical on the wire (same
// json tags) but distinct Go types in different packages -- round-tripping
// through JSON reuses that shared shape without a hand-duplicated
// field-by-field converter that would silently drift if either side gains a
// field later (same reasoning mcp_fixture.go's own doc comment gives for
// reusing models.Parameter/models.Schema in the first place).
//
// OperationID is set explicitly to the endpoint's own Name, not left to the
// JSON round-trip (fusedobject.Endpoint has no operation_id field): this
// must match exactly what dispatch resolves against
// (mcp_shared_runtime.go's dispatchMCPCall passes call()'s operation_id
// straight through as engineExecuteCore's endpointName), so a session's
// fixture and its live dispatch path always mean the same thing by the same
// identifier.
func endpointToFixtureOperation(serviceID string, ep fusedobject.Endpoint, servicePagination *fusedobject.PaginationConfig) (FixtureOperation, error) {
	// Source schemas cross a JSON conversion before fixture admission, so the
	// same bounded preflight must run before that conversion can allocate or recurse.
	if err := validateMCPSourceEndpointSchemas(ep); err != nil {
		return FixtureOperation{}, err
	}
	raw, err := json.Marshal(ep)
	// Conversion errors are distinct from policy rejection and retain their existing classification.
	if err != nil {
		return FixtureOperation{}, fmt.Errorf("marshal endpoint: %w", err)
	}
	var op FixtureOperation
	// The shared wire shape must decode completely before the operation becomes discoverable.
	if err := json.Unmarshal(raw, &op); err != nil {
		return FixtureOperation{}, fmt.Errorf("unmarshal endpoint into fixture operation: %w", err)
	}
	op.OperationID = ep.Name
	op.ServiceID = serviceID
	op.Pagination = fixturePagination(ep.Pagination, servicePagination)
	return op, nil
}

// newFixtureFromOperations indexes operations by OperationID for a
// dynamically-built session fixture, tolerating (and logging) a duplicate
// name across two selected services rather than failing the whole session.
// findEndpointInScope's own dispatch resolution already has this same
// "first match across selections wins" semantics for duplicate endpoint
// names (sandbox.go), so the fixture describing that dispatch path
// shouldn't be stricter than the path itself. LoadFixture keeps its own
// hard-fail-on-duplicate behavior for fixture files, where a duplicate is an
// authoring mistake rather than a live scope's cross-service name collision.
func newFixtureFromOperations(ctx context.Context, ops []FixtureOperation) *Fixture {
	// A fully narrowed token may expose no physical operations; Node still requires the catalogue field to be an array.
	f := &Fixture{Operations: make([]FixtureOperation, 0, len(ops))}
	seen := make(map[string]struct{}, len(ops))
	for _, op := range ops {
		// Live cross-service collisions preserve the first callable to match dispatch's existing resolution order.
		if _, exists := seen[op.OperationID]; exists {
			slog.WarnContext(ctx, "duplicate operation_id building session fixture; keeping first",
				slog.String("operation_id", op.OperationID))
			continue
		}
		seen[op.OperationID] = struct{}{}
		f.Operations = append(f.Operations, op)
	}

	f.byOperationID = make(map[string]*FixtureOperation, len(f.Operations))
	for i := range f.Operations {
		f.byOperationID[f.Operations[i].OperationID] = &f.Operations[i]
	}
	return f
}
