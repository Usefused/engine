package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/paginationpolicy"
	"github.com/google/uuid"
)

const (
	maxAppOpenAPIBytes       = 16 << 20
	maxOpenAPISchemaRefDepth = 32
)

// appOpenAPIContractStore is the narrow immutable-snapshot read used by the
// export handler without widening the general Engine Store interface.
type appOpenAPIContractStore interface {
	ListServiceContractEndpointsForSelections(context.Context, []store.ServiceContractEndpointSelection, []string) ([]store.ServiceContractEndpointMatch, error)
}

type appOpenAPIOperation struct {
	name           string
	requestSchema  map[string]any
	responseSchema map[string]any
}

// AppOpenAPIHandler exports one exact SDK or Unified App as an OpenAPI 3.1 document.
func AppOpenAPIHandler(engineStore store.Store, contracts appOpenAPIContractStore, publicGRPCURL ...string) http.HandlerFunc {
	grpcURL := ""
	if len(publicGRPCURL) > 0 {
		grpcURL = strings.TrimSpace(publicGRPCURL[0])
	}
	return func(response http.ResponseWriter, request *http.Request) {
		actor, app, err := lifecycleActorAndApp(request.Context(), engineStore, request)
		if err != nil {
			writeSDKConfigError(response, err)
			return
		}
		family, err := loadAppOpenAPIFamily(request.Context(), engineStore, actor.AccountID, app)
		if err != nil {
			writeSDKConfigError(response, err)
			return
		}
		if contracts == nil {
			writeSDKConfigError(response, workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "app schema export is unavailable"})
			return
		}
		bundles, _ := engineStore.(store.UnifiedAppBundleStore)
		document, err := buildStoredAppOpenAPIDocument(request.Context(), engineStore, contracts, bundles, app, family, request.URL.Query().Get("operation"))
		if err != nil {
			writeSDKConfigError(response, err)
			return
		}
		response.Header().Set("Content-Type", "application/vnd.oai.openapi+json;version=3.1.0")
		response.Header().Set("Cache-Control", "no-store")
		response.Header().Set("X-Content-Type-Options", "nosniff")
		if grpcURL != "" {
			response.Header().Set("X-Fused-GRPC-URL", grpcURL)
		}
		_, _ = response.Write(document)
	}
}

// loadAppOpenAPIFamily verifies one exact SDK or Unified App family in the authenticated workspace.
func loadAppOpenAPIFamily(ctx context.Context, engineStore store.Store, accountID uuid.UUID, app *store.App) (*store.AppFamily, error) {
	if app == nil || app.AppFamilyID == uuid.Nil {
		return nil, workspaceConfigHTTPError{status: http.StatusNotFound, message: "app not found"}
	}
	family, err := engineStore.GetAppFamily(ctx, app.AppFamilyID)
	if err != nil || family == nil {
		return nil, workspaceConfigHTTPError{status: http.StatusNotFound, message: "app family not found"}
	}
	if !validAppOpenAPIFamilyIdentity(family, app, accountID) {
		return nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "OpenAPI export requires an SDK or Unified App"}
	}
	// A Unified App without approved hosted code cannot advertise only its internal service scope.
	if family.Kind == store.AppKindUnifiedApp && app.BundleDigest == "" {
		return nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "Unified App bundle is unavailable"}
	}
	if !app.Status.Runnable() {
		return nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "OpenAPI export requires a runnable app version"}
	}
	return family, nil
}

// validAppOpenAPIFamilyIdentity keeps kind and tenant checks together before any schema projection.
func validAppOpenAPIFamilyIdentity(family *store.AppFamily, app *store.App, accountID uuid.UUID) bool {
	return family.AppFamilyID == app.AppFamilyID && family.AccountID == accountID && family.AccountID == app.AccountID &&
		(family.Kind == store.AppKindSDK || family.Kind == store.AppKindUnifiedApp)
}

// buildAppOpenAPIDocument composes the one stable REST route from immutable
// selected service operations, then enforces the response cap.
func buildAppOpenAPIDocument(ctx context.Context, contracts appOpenAPIContractStore, app *store.App, family *store.AppFamily, operationFilter string, bridges ...models.BridgeBinding) ([]byte, error) {
	return buildAppOpenAPIDocumentWithBundle(ctx, contracts, nil, app, family, operationFilter, bridges...)
}

// buildAppOpenAPIDocumentWithBundle combines exact provider, Bridge, and authored contracts in one export.
func buildAppOpenAPIDocumentWithBundle(ctx context.Context, contracts appOpenAPIContractStore, bundles store.UnifiedAppBundleStore, app *store.App, family *store.AppFamily, operationFilter string, bridges ...models.BridgeBinding) ([]byte, error) {
	return buildAppOpenAPIWithAgents(ctx, contracts, bundles, app, family, operationFilter, bridges, nil)
}

// buildAppOpenAPIWithAgents exports admitted agent communication alongside existing provider and authored contracts.
func buildAppOpenAPIWithAgents(ctx context.Context, contracts appOpenAPIContractStore, bundles store.UnifiedAppBundleStore, app *store.App, family *store.AppFamily, operationFilter string, bridges []models.BridgeBinding, agents []models.AgentBinding) ([]byte, error) {
	return buildAppOpenAPIWithAttachments(ctx, nil, contracts, bundles, app, family, operationFilter, bridges, agents, nil)
}

// buildAppOpenAPIWithAttachments exports provider, Bridge, Agent, and attached Unified App contracts in one OpenAPI 3.1 document.
func buildAppOpenAPIWithAttachments(ctx context.Context, engineStore store.Store, contracts appOpenAPIContractStore, bundles store.UnifiedAppBundleStore, app *store.App, family *store.AppFamily, operationFilter string, bridges []models.BridgeBinding, agents []models.AgentBinding, unifiedApps []models.UnifiedAppBinding) ([]byte, error) {
	filter, err := validateAppOpenAPIOperationFilter(operationFilter)
	// Invalid selectors cannot widen an export to unrelated operations.
	if err != nil {
		return nil, err
	}
	// Unified Apps project strictly from verified Manifest v2 exports and never expose private app.Selections.
	if family.Kind == store.AppKindUnifiedApp {
		return buildUnifiedAppOpenAPIDocument(ctx, contracts, bundles, app, family, filter)
	}
	export, err := loadAppOpenAPIOperationsWithUnifiedApps(ctx, engineStore, contracts, bundles, app, filter, bridges, agents, unifiedApps)
	// Every selected capability must have a usable immutable descriptor.
	if err != nil {
		return nil, err
	}
	if len(export.operations) == 0 {
		return nil, missingAppOpenAPIOperationError(filter)
	}
	// REST API overrides are advertised only when this exact version opted into permitted buckets.
	if err := addAPIRuntimeBucketSchema(ctx, bundles, app, family, export); err != nil {
		return nil, err
	}
	document := composeAppOpenAPIDocument(app, family, export)
	return marshalAppOpenAPIDocument(document)
}

// buildUnifiedAppOpenAPIDocument exports strictly the verified Manifest v2 public
// exports (never raw app.Selections or private entries) using the v2 response envelope.
func buildUnifiedAppOpenAPIDocument(ctx context.Context, contracts appOpenAPIContractStore, bundles store.UnifiedAppBundleStore, app *store.App, family *store.AppFamily, filter string) ([]byte, error) {
	export := &appOpenAPIExport{components: make(map[string]any)}
	authored, err := hostedUnifiedAppOpenAPIOperations(ctx, contracts, bundles, app, export, filter)
	// Abort schema export if any public operation failed to load or verify.
	if err != nil {
		return nil, err
	}
	// Enforce deterministic sorted order and reject duplicate export names.
	export.operations, err = rejectAmbiguousAppOpenAPIOperations(authored)
	if err != nil {
		return nil, err
	}
	// Propagate any deferred component-schema error collected while expanding refs.
	if export.err != nil {
		return nil, export.err
	}
	// Return 404/empty error when the filter or manifest yields zero exportable operations.
	if len(export.operations) == 0 {
		return nil, missingAppOpenAPIOperationError(filter)
	}
	document := composeAppOpenAPIDocument(app, family, export)
	return marshalAppOpenAPIDocument(document)
}

// marshalAppOpenAPIDocument encodes an assembled OpenAPI document and enforces the shared byte cap.
func marshalAppOpenAPIDocument(document map[string]any) ([]byte, error) {
	encoded, err := json.Marshal(document)
	// Surface encoding failures as internal server errors without exposing partial output.
	if err != nil {
		return nil, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to encode app schema"}
	}
	// Cap exported document size so clients can narrow large apps via the operation filter.
	if len(encoded) > maxAppOpenAPIBytes {
		return nil, workspaceConfigHTTPError{status: http.StatusRequestEntityTooLarge, message: "app schema exceeds the export limit; use the operation filter"}
	}
	return encoded, nil
}

// combineSuccessResultSchemas merges documented 2xx schemas into one inline schema or oneOf union.
func combineSuccessResultSchemas(resultSchemas []map[string]any, fallback map[string]any) map[string]any {
	// Single documented 2xx response maps directly without a redundant oneOf wrapper.
	if len(resultSchemas) == 1 {
		return resultSchemas[0]
	}
	// Multiple 2xx representations combine into a oneOf union preserving every variant.
	if len(resultSchemas) > 1 {
		variants := make([]any, len(resultSchemas))
		for i := range resultSchemas {
			variants[i] = resultSchemas[i]
		}
		return map[string]any{"oneOf": variants}
	}
	return fallback
}

// hostedUnifiedAppOpenAPIOperations projects strictly Manifest v2 public exports
// (resolving only pinned endpoints for native exports) and omits all private operations.
func hostedUnifiedAppOpenAPIOperations(
	ctx context.Context,
	contracts appOpenAPIContractStore,
	bundles store.UnifiedAppBundleStore,
	app *store.App,
	export *appOpenAPIExport,
	filter string,
) ([]appOpenAPIOperation, error) {
	// Unified Apps require an immutable verified bundle; never fall back to app.Selections.
	if app == nil || app.BundleDigest == "" {
		return nil, unavailableAppOpenAPISchemaError()
	}
	manifest, err := verifiedUnifiedAppOpenAPIManifest(ctx, bundles, app)
	// Fail closed when the sealed Manifest v2 bundle cannot be verified.
	if err != nil {
		return nil, err
	}
	entriesByID := indexEntriesByID(manifest.Entries)
	opsByID := indexOperationsByID(manifest.Operations)
	exportPaths := sortedMapKeys(manifest.Exports)
	// Pre-filter export paths so filtered OpenAPI exports only resolve the requested public op.
	selectedPaths := make([]string, 0, len(exportPaths))
	for _, exportPath := range exportPaths {
		// Skip non-matching public paths when exporting a single filtered operation.
		if filter != "" && filter != exportPath {
			continue
		}
		selectedPaths = append(selectedPaths, exportPath)
	}
	nativeMatches, nativeSelections, nativeMeta, err := loadNativeExportContracts(ctx, contracts, selectedPaths, manifest, entriesByID, opsByID)
	// Abort OpenAPI export if any pinned native endpoint contract is unavailable.
	if err != nil {
		return nil, err
	}
	scopes := make(map[store.ServiceContractMetadataRef]*appOpenAPISchemaScope)
	ops := make([]appOpenAPIOperation, 0, len(selectedPaths))
	for idx, exportPath := range selectedPaths {
		entry, ok := entriesByID[manifest.Exports[exportPath]]
		// Validated manifests guarantee targets exist; fail closed if inconsistent.
		if !ok {
			return nil, unavailableAppOpenAPISchemaError()
		}
		var op appOpenAPIOperation
		// Native exports project pinned endpoint schemas while authored functions emit closed manifest schemas.
		if entry.Kind == "native" {
			sel, hasSel := nativeSelections[idx]
			match, hasMatch := nativeMatches[idx]
			// Every exported native entry must have a verified exact-endpoint match before schema emission.
			if !hasSel || !hasMatch {
				return nil, unavailableAppOpenAPISchemaError()
			}
			ref := store.ServiceContractMetadataRef{ServiceID: sel.ServiceID, ServiceVersionID: sel.ServiceVersionID}
			scope := scopes[ref]
			// Reuse one schema scope per service version so shared component refs deduplicate deterministically.
			if scope == nil {
				scope = &appOpenAPISchemaScope{export: export, namespace: "Version_" + strings.ReplaceAll(ref.ServiceVersionID.String(), "-", "") + "_"}
				// Attach the version's definition index when available so local $ref pointers resolve.
				if owner := nativeMeta[ref]; owner != nil {
					scope.index = owner.DefinitionIndex
				}
				scopes[ref] = scope
			}
			op, err = buildNativeExportOpenAPIOperation(ctx, bundles, app, exportPath, entry, match.Endpoint, nativeMeta[ref], scope)
		} else {
			op, err = buildFunctionExportOpenAPIOperation(ctx, bundles, app, exportPath, entry)
		}
		// Stop building the document immediately if any exported operation fails schema projection.
		if err != nil {
			return nil, err
		}
		ops = append(ops, op)
	}
	return ops, nil
}

// loadNativeExportContracts queries strictly the single pinned endpoint for each
// exported native entry so unselected private operations never leave storage.
func loadNativeExportContracts(
	ctx context.Context,
	contracts appOpenAPIContractStore,
	selectedPaths []string,
	manifest *UnifiedAppManifestV2,
	entriesByID map[string]ManifestV2EntryDefinition,
	opsByID map[string]ManifestV2OperationPin,
) (map[int]store.ServiceContractEndpointMatch, map[int]models.SDKSelection, map[store.ServiceContractMetadataRef]*fusedobject.ServiceMetadata, error) {
	requests := make([]store.ServiceContractEndpointSelection, 0)
	selList := make([]models.SDKSelection, 0)
	denseToPathIdx := make([]int, 0)
	expectedEndpoints := make(map[int]uuid.UUID)
	for pathIdx, exportPath := range selectedPaths {
		entry, ok := entriesByID[manifest.Exports[exportPath]]
		// Authored function exports carry inline schemas and need no physical endpoint lookup.
		if !ok || entry.Kind != "native" {
			continue
		}
		pin, ok := opsByID[entry.NativeOperationID]
		// Reject dangling nativeOperationId references before issuing store queries.
		if !ok {
			return nil, nil, nil, unavailableAppOpenAPISchemaError()
		}
		binding, err := parseManifestV2OperationPin(pin)
		// Fail closed if any immutable UUID on the pin is malformed.
		if err != nil {
			return nil, nil, nil, unavailableAppOpenAPISchemaError()
		}
		// Use a dense index so store matches stay aligned with selList even when function exports sort earlier.
		denseIdx := len(selList)
		requests = append(requests, store.ServiceContractEndpointSelection{
			SelectionIndex:   denseIdx,
			ServiceID:        binding.ServiceID,
			ServiceVersionID: binding.ServiceVersionID,
			EndpointIDs:      []uuid.UUID{binding.EndpointID},
			OperationNames:   []string{binding.EndpointName},
		})
		selList = append(selList, models.SDKSelection{
			SchemaVersion:    models.AppSelectionSchemaVersion,
			ServiceID:        binding.ServiceID,
			ServiceVersionID: binding.ServiceVersionID,
			EndpointIDs:      []uuid.UUID{binding.EndpointID},
			OperationNames:   []string{binding.EndpointName},
		})
		denseToPathIdx = append(denseToPathIdx, pathIdx)
		expectedEndpoints[denseIdx] = binding.EndpointID
	}
	// Skip contract store queries altogether when the filtered export set contains only functions.
	if len(requests) == 0 {
		return nil, nil, nil, nil
	}
	// Native exports require immutable contract storage and cannot fall back to untyped objects.
	if contracts == nil {
		return nil, nil, nil, unavailableAppOpenAPISchemaError()
	}
	matches, err := contracts.ListServiceContractEndpointsForSelections(ctx, requests, nil)
	// Surface store errors as schema-unavailable so partial native contracts are never published.
	if err != nil {
		return nil, nil, nil, unavailableAppOpenAPISchemaError()
	}
	matchedByIdx := make(map[int]store.ServiceContractEndpointMatch, len(matches))
	selectionsByIdx := make(map[int]models.SDKSelection, len(selList))
	for _, match := range matches {
		expectedID, wanted := expectedEndpoints[match.SelectionIndex]
		// Reject any row outside the single pinned endpoint requested; wanted also bounds-checks selList and denseToPathIdx.
		if !wanted || match.Endpoint.ID != expectedID {
			return nil, nil, nil, unavailableAppOpenAPISchemaError()
		}
		// Remap the dense store index back to the caller's selectedPaths position.
		pathIdx := denseToPathIdx[match.SelectionIndex]
		matchedByIdx[pathIdx] = match
		selectionsByIdx[pathIdx] = selList[match.SelectionIndex]
	}
	// Require every requested native export to match its pinned endpoint before publishing.
	if len(matchedByIdx) != len(expectedEndpoints) {
		return nil, nil, nil, unavailableAppOpenAPISchemaError()
	}
	meta, err := loadAppOpenAPIMetadata(ctx, contracts, selList, matches)
	// Shared metadata lookup failures prevent resolving endpoint component references safely.
	if err != nil {
		return nil, nil, nil, err
	}
	return matchedByIdx, selectionsByIdx, meta, nil
}

// buildFunctionExportOpenAPIOperation builds a closed request/response contract for
// an authored function export without exposing selector or pagination controls.
func buildFunctionExportOpenAPIOperation(ctx context.Context, bundles store.UnifiedAppBundleStore, app *store.App, exportPath string, entry ManifestV2EntryDefinition) (appOpenAPIOperation, error) {
	input := entry.InputSchema
	// Default omitted function input schemas to an object so the envelope stays valid OpenAPI.
	if input == nil {
		input = map[string]any{"type": "object"}
	}
	output := entry.OutputSchema
	// Default omitted function output schemas to an object so consumers receive a typed envelope.
	if output == nil {
		output = map[string]any{"type": "object"}
	}
	properties, err := unifiedAppRequestProperties(ctx, bundles, app, exportPath, input)
	// Propagate bundle/property resolution errors instead of emitting a malformed request schema.
	if err != nil {
		return appOpenAPIOperation{}, err
	}
	return appOpenAPIOperation{
		name: exportPath,
		requestSchema: map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"operation", "input"},
			"properties": properties,
		},
		responseSchema: unifiedAppOpenAPIResponseSchema(exportPath, output),
	}, nil
}

// buildNativeExportOpenAPIOperation builds a native export contract from its single
// pinned endpoint, exposing pagination only on eligible read methods with pagination policy.
func buildNativeExportOpenAPIOperation(
	ctx context.Context,
	bundles store.UnifiedAppBundleStore,
	app *store.App,
	exportPath string,
	entry ManifestV2EntryDefinition,
	endpoint fusedobject.Endpoint,
	serviceMeta *fusedobject.ServiceMetadata,
	scope *appOpenAPISchemaScope,
) (appOpenAPIOperation, error) {
	input, err := physicalOpenAPIInputSchema(endpoint, scope)
	// Abort native export emission when the pinned endpoint's physical input schema cannot be projected.
	if err != nil {
		return appOpenAPIOperation{}, err
	}
	properties, err := unifiedAppRequestProperties(ctx, bundles, app, exportPath, input)
	// Propagate envelope property construction failures before attaching selector or pagination fields.
	if err != nil {
		return appOpenAPIOperation{}, err
	}
	properties["selector"] = map[string]any{"$ref": "#/components/schemas/ExecutionSelector"}
	// Advertise pagination only on read-only endpoints backed by an effective pagination policy.
	hasPagination := endpoint.Pagination != nil || (serviceMeta != nil && serviceMeta.Pagination != nil)
	isRead := strings.EqualFold(strings.TrimSpace(endpoint.Method), "GET") || strings.EqualFold(strings.TrimSpace(endpoint.Method), "HEAD")
	if isRead && hasPagination {
		properties["pagination"] = map[string]any{"$ref": "#/components/schemas/PaginationIntent"}
	}
	resultSchemas := physicalSuccessSchemas(endpoint, scope)
	fallback := map[string]any{"type": "object"}
	// Prefer the manifest's authored outputSchema when the endpoint defines no 2xx response schema.
	if entry.OutputSchema != nil {
		fallback = entry.OutputSchema
	}
	output := combineSuccessResultSchemas(resultSchemas, fallback)
	return appOpenAPIOperation{
		name: exportPath,
		requestSchema: map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"operation", "input"},
			"properties": properties,
		},
		responseSchema: unifiedAppOpenAPIResponseSchema(exportPath, output),
	}, nil
}

// verifiedUnifiedAppOpenAPIManifest reads only Manifest v2 code pinned to the immutable app source and digest.
func verifiedUnifiedAppOpenAPIManifest(ctx context.Context, bundles store.UnifiedAppBundleStore, app *store.App) (*UnifiedAppManifestV2, error) {
	// Missing immutable storage must not publish an unverified authored contract.
	if bundles == nil {
		return nil, unavailableAppOpenAPISchemaError()
	}
	bundle, err := bundles.GetUnifiedAppBundle(ctx, app.AppID)
	// Fail closed unless the stored bundle matches both the immutable source hash and compiled digest.
	if err != nil || bundle == nil || bundle.SourceHash != app.SourceHash || store.UnifiedAppBundleDigest([]byte(bundle.BundleJS)) != app.BundleDigest {
		return nil, unavailableAppOpenAPISchemaError()
	}
	manifest, err := ParseUnifiedAppManifestV2(bundle.Manifest)
	// Reject non-v2 or corrupt manifests rather than guessing public export contracts.
	if err != nil {
		return nil, unavailableAppOpenAPISchemaError()
	}
	return manifest, nil
}

// unifiedAppOpenAPIResponseSchema describes the v2 execution envelope keyed by public
// operation name and appFamilyId (never leaking internal exact appId).
func unifiedAppOpenAPIResponseSchema(exportPath string, output map[string]any) map[string]any {
	return map[string]any{
		"type": "object", "required": []string{"operation", "executionId", "appFamilyId", "version", "status", "mode", "createdAt"},
		"properties": map[string]any{
			"operation":         map[string]any{"type": "string", "const": exportPath},
			"bucketId":          map[string]any{"type": "string", "format": "uuid", "description": "Explicit runtime bucket selected for this execution, when present."},
			"executionId":       map[string]any{"type": "string", "format": "uuid"},
			"runId":             map[string]any{"type": "string", "format": "uuid", "description": "Logical run shared by recovery attempts."},
			"attempt":           map[string]any{"type": "integer", "minimum": 1, "maximum": 10},
			"appFamilyId":       map[string]any{"type": "string", "format": "uuid"},
			"version":           map[string]any{"type": "string"},
			"status":            map[string]any{"type": "string"},
			"mode":              map[string]any{"type": "string"},
			"output":            output,
			"calledServices":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Configured workspace services invoked during this execution."},
			"readHandle":        map[string]any{"type": "string"},
			"sourceExecutionId": map[string]any{"type": "string", "format": "uuid"},
			"createdAt":         map[string]any{"type": "string", "format": "date-time"},
			"completedAt":       map[string]any{"type": "string", "format": "date-time"},
		},
	}
}

// loadAppOpenAPIOperations exports only immutable provider and local capabilities selected by this app.
func loadAppOpenAPIOperations(ctx context.Context, contracts appOpenAPIContractStore, app *store.App, operationFilter string, bridges []models.BridgeBinding, agents ...models.AgentBinding) (*appOpenAPIExport, error) {
	return loadAppOpenAPIOperationsWithUnifiedApps(ctx, nil, contracts, nil, app, operationFilter, bridges, agents, nil)
}

// loadAppOpenAPIOperationsWithUnifiedApps exports immutable provider, Bridge, attached Unified App, and agent operations selected by this app.
func loadAppOpenAPIOperationsWithUnifiedApps(ctx context.Context, engineStore store.Store, contracts appOpenAPIContractStore, bundles store.UnifiedAppBundleStore, app *store.App, operationFilter string, bridges []models.BridgeBinding, agents []models.AgentBinding, unifiedApps []models.UnifiedAppBinding) (*appOpenAPIExport, error) {
	// Unknown scope versions cannot safely establish operation membership.
	if app == nil || app.ScopeSchemaVersion != models.AppScopeSchemaVersion {
		return nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "app scope is incompatible"}
	}
	selections, err := decodeAppOpenAPISelections(app.Selections)
	// Malformed provider scope cannot be hidden by valid Bridge attachments.
	if err != nil {
		return nil, err
	}
	// Local and hosted attachments are real execution scope; entirely empty apps remain invalid.
	if len(selections)+len(bridges)+len(agents)+len(unifiedApps) == 0 {
		return nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "app selections are unavailable"}
	}
	export := &appOpenAPIExport{components: make(map[string]any)}
	export.operations, err = loadPhysicalAppOpenAPIOperations(ctx, contracts, export, selections, operationFilter)
	// A partial physical projection must never be published as a complete mixed app.
	if err != nil {
		return nil, err
	}
	// Include webhook declarations only on full-app exports, never when projecting a single operation.
	if operationFilter == "" {
		export.webhooks, err = loadPhysicalAppOpenAPIWebhooks(ctx, contracts, export, selections)
		// Fail closed if immutable webhook schemas cannot be loaded for an unfiltered export.
		if err != nil {
			return nil, err
		}
	}
	// Abort export if any attached Bridge capability has an invalid alias or unrewritable schema.
	if err := appendBridgeOpenAPIOperations(export, bridges, operationFilter); err != nil {
		return nil, err
	}
	// Abort export if any attached Unified App capability fails validation or schema projection.
	if err := appendAttachedUnifiedAppOpenAPIOperations(ctx, engineStore, bundles, export, app.AccountID, unifiedApps, operationFilter); err != nil {
		return nil, err
	}
	appendAgentOpenAPIOperations(export, agents, operationFilter)
	// Provider, local, hosted, and agent aliases share the same REST operation namespace.
	export.operations, err = rejectAmbiguousAppOpenAPIOperations(export.operations)
	// Reject colliding operation names across provider and attached capabilities so dispatch stays unambiguous.
	if err != nil {
		return nil, err
	}
	return export, export.err
}

// loadPhysicalAppOpenAPIOperations avoids provider storage lookups for Bridge-only apps.
func loadPhysicalAppOpenAPIOperations(ctx context.Context, contracts appOpenAPIContractStore, export *appOpenAPIExport, selections []models.SDKSelection, filter string) ([]appOpenAPIOperation, error) {
	// No provider grants means there are no provider schemas to discover.
	if len(selections) == 0 {
		return nil, nil
	}
	matches, err := loadAppOpenAPIEndpointMatches(ctx, contracts, selections, filter)
	// Snapshot failures cannot yield a partial projection.
	if err != nil {
		return nil, err
	}
	metadata, err := loadAppOpenAPIMetadata(ctx, contracts, selections, matches)
	// Shared references require one complete exact-version dictionary batch.
	if err != nil {
		return nil, err
	}
	return physicalAppOpenAPIOperations(export, selections, matches, metadata)
}

// loadAppOpenAPIEndpointMatches keeps one exact batch query and validates its complete selected scope.
func loadAppOpenAPIEndpointMatches(ctx context.Context, contracts appOpenAPIContractStore, selections []models.SDKSelection, filter string) ([]store.ServiceContractEndpointMatch, error) {
	matches, err := contracts.ListServiceContractEndpointsForSelections(ctx, openAPIEndpointSelections(selections), optionalOperationNames(filter))
	// Store failures mean the immutable schema projection is unavailable outside this read path.
	if err != nil {
		return nil, workspaceConfigHTTPError{
			status: http.StatusServiceUnavailable, code: "app_openapi_schema_unavailable", category: "dependency",
			message:     "failed to load immutable operation schemas",
			remediation: "Restore Engine immutable service-contract storage, then retry the OpenAPI export.",
		}
	}
	if err := validateAppOpenAPIMatches(selections, matches, filter); err != nil {
		return nil, err
	}
	return matches, nil
}

// decodeAppOpenAPISelections rejects stale or malformed app selection state
// before it can widen the exported operation catalogue.
func decodeAppOpenAPISelections(payload []byte) ([]models.SDKSelection, error) {
	var selections []models.SDKSelection
	if len(payload) == 0 || json.Unmarshal(payload, &selections) != nil {
		return nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "app selections are unavailable"}
	}
	identities := make(map[store.ServiceContractMetadataRef]struct{}, len(selections))
	for _, selection := range selections {
		if selection.SchemaVersion != models.AppSelectionSchemaVersion || selection.ServiceID == uuid.Nil || selection.ServiceVersionID == uuid.Nil {
			return nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "app selections are incompatible"}
		}
		identity := store.ServiceContractMetadataRef{ServiceID: selection.ServiceID, ServiceVersionID: selection.ServiceVersionID}
		if _, duplicate := identities[identity]; duplicate || hasDuplicateAppOpenAPISelectionValues(selection) {
			return nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "app selections are ambiguous"}
		}
		identities[identity] = struct{}{}
	}
	return selections, nil
}

// hasDuplicateAppOpenAPISelectionValues rejects duplicate immutable selectors
// before a malformed scope can duplicate rows in the set-based snapshot read.
func hasDuplicateAppOpenAPISelectionValues(selection models.SDKSelection) bool {
	endpointIDs := make(map[uuid.UUID]struct{}, len(selection.EndpointIDs))
	for _, endpointID := range selection.EndpointIDs {
		if endpointID == uuid.Nil {
			return true
		}
		if _, duplicate := endpointIDs[endpointID]; duplicate {
			return true
		}
		endpointIDs[endpointID] = struct{}{}
	}
	return hasDuplicateStrings(selection.OperationNames)
}

// hasDuplicateStrings reports empty or repeated exact operation selectors.
func hasDuplicateStrings(values []string) bool {
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if value == "" {
			return true
		}
		if _, duplicate := seen[value]; duplicate {
			return true
		}
		seen[value] = struct{}{}
	}
	return false
}

// openAPIEndpointSelections preserves exact selection order and identities for
// the set-based immutable endpoint lookup.
func openAPIEndpointSelections(selections []models.SDKSelection) []store.ServiceContractEndpointSelection {
	requests := make([]store.ServiceContractEndpointSelection, len(selections))
	for index, selection := range selections {
		requests[index] = store.ServiceContractEndpointSelection{
			SelectionIndex: index, ServiceID: selection.ServiceID, ServiceVersionID: selection.ServiceVersionID,
			SelectAll: selection.SelectAll, EndpointIDs: selection.EndpointIDs, OperationNames: selection.OperationNames,
		}
	}
	return requests
}

// validateAppOpenAPIMatches fails closed if a contract store returns rows
// outside the exact immutable selection or omits an explicitly named row.
func validateAppOpenAPIMatches(selections []models.SDKSelection, matches []store.ServiceContractEndpointMatch, filter string) error {
	foundNames := make([]map[string]struct{}, len(selections))
	foundIDs := make([]map[uuid.UUID]struct{}, len(selections))
	for index := range selections {
		foundNames[index], foundIDs[index] = make(map[string]struct{}), make(map[uuid.UUID]struct{})
	}
	for _, match := range matches {
		// Any row outside the exact selection invalidates the whole immutable projection.
		if !validAppOpenAPIMatch(selections, match, filter, foundNames, foundIDs) {
			return unavailableAppOpenAPISchemaError()
		}
	}
	// Missing selected rows cannot be exported as a silently narrowed REST API.
	if missingExplicitAppOpenAPISelection(selections, foundNames, foundIDs, filter) {
		return unavailableAppOpenAPISchemaError()
	}
	return nil
}

// validAppOpenAPIMatch verifies selection index, exact filter, membership, and
// duplicate identity while recording rows used by completeness checks.
func validAppOpenAPIMatch(selections []models.SDKSelection, match store.ServiceContractEndpointMatch, filter string, foundNames []map[string]struct{}, foundIDs []map[uuid.UUID]struct{}) bool {
	if match.SelectionIndex < 0 || match.SelectionIndex >= len(selections) || match.Endpoint.ID == uuid.Nil || match.Endpoint.Name == "" {
		return false
	}
	if filter != "" && match.Endpoint.Name != filter {
		return false
	}
	selection := selections[match.SelectionIndex]
	if !appOpenAPISelectionContains(selection, match.Endpoint) {
		return false
	}
	if _, duplicate := foundIDs[match.SelectionIndex][match.Endpoint.ID]; duplicate {
		return false
	}
	foundIDs[match.SelectionIndex][match.Endpoint.ID] = struct{}{}
	foundNames[match.SelectionIndex][match.Endpoint.Name] = struct{}{}
	return true
}

// appOpenAPISelectionContains applies the same explicit ID/name/select-all
// admission semantics as runtime enforcement via models.SDKSelection.AllowsEndpoint.
func appOpenAPISelectionContains(selection models.SDKSelection, endpoint fusedobject.Endpoint) bool {
	return selection.AllowsEndpoint(endpoint.ID, endpoint.Name)
}

// missingExplicitAppOpenAPISelection checks only selectors the bounded query
// can prove should be present; an ID for another filtered name is not missing.
func missingExplicitAppOpenAPISelection(selections []models.SDKSelection, foundNames []map[string]struct{}, foundIDs []map[uuid.UUID]struct{}, filter string) bool {
	for index, selection := range selections {
		for _, name := range selection.OperationNames {
			if (filter == "" || filter == name) && !openAPIStringSetContains(foundNames[index], name) {
				return true
			}
		}
		if filter == "" && missingEndpointID(selection.EndpointIDs, foundIDs[index]) {
			return true
		}
	}
	return false
}

// openAPIStringSetContains reports exact membership in a string set.
func openAPIStringSetContains(values map[string]struct{}, value string) bool {
	_, ok := values[value]
	return ok
}

// missingEndpointID reports whether an explicit immutable endpoint ID was not
// returned by the full snapshot query.
func missingEndpointID(expected []uuid.UUID, found map[uuid.UUID]struct{}) bool {
	for _, endpointID := range expected {
		if _, ok := found[endpointID]; !ok {
			return true
		}
	}
	return false
}

// rejectAmbiguousAppOpenAPIOperations keeps the discriminator honest when an
// app contains duplicate physical names or a physical/Unified collision.
func rejectAmbiguousAppOpenAPIOperations(operations []appOpenAPIOperation) ([]appOpenAPIOperation, error) {
	seen := make(map[string]struct{}, len(operations))
	for _, operation := range operations {
		// Duplicate public names cannot be represented by a truthful discriminator branch.
		if _, exists := seen[operation.name]; exists {
			return nil, invalidAppOpenAPIProjectionError("app contains an ambiguous operation name")
		}
		seen[operation.name] = struct{}{}
	}
	sort.Slice(operations, func(i, j int) bool { return operations[i].name < operations[j].name })
	return operations, nil
}

// validateAppOpenAPIOperationFilter validates the exact optional name before
// it influences either the physical snapshot query or Unified projection.
func validateAppOpenAPIOperationFilter(filter string) (string, error) {
	if filter == "" {
		return "", nil
	}
	if filter != strings.TrimSpace(filter) || len(filter) > 512 {
		return "", workspaceConfigHTTPError{status: http.StatusBadRequest, message: "operation filter is invalid"}
	}
	return filter, nil
}

// optionalOperationNames converts the optional exact filter into the bounded
// store allowlist while nil continues to mean the full immutable selection.
func optionalOperationNames(filter string) []string {
	if filter == "" {
		return nil
	}
	return []string{filter}
}

// missingAppOpenAPIOperationError distinguishes an empty app from an absent
// exact filter without revealing any operation beyond the authorized app.
func missingAppOpenAPIOperationError(filter string) error {
	if filter != "" {
		return workspaceConfigHTTPError{status: http.StatusNotFound, message: "operation not found"}
	}
	return workspaceConfigHTTPError{status: http.StatusUnprocessableEntity, message: "app has no executable operations"}
}

// physicalAppOpenAPIOperation builds the flat Engine input contract used by
// generated SDK calls and the direct REST execution route.
func physicalAppOpenAPIOperation(endpoint fusedobject.Endpoint, scope *appOpenAPISchemaScope) (appOpenAPIOperation, error) {
	// An invalid operation selector cannot be normalized without changing the immutable source contract.
	if endpoint.Name == "" || endpoint.Name != strings.TrimSpace(endpoint.Name) || len(endpoint.Name) > maxRESTOperationBytes {
		return appOpenAPIOperation{}, invalidAppOpenAPIProjectionError("physical operation name is unavailable")
	}
	input, err := physicalOpenAPIInputSchema(endpoint, scope)
	if err != nil {
		return appOpenAPIOperation{}, err
	}
	return appOpenAPIOperation{
		name:           endpoint.Name,
		requestSchema:  executionRequestSchema(endpoint.Name, input),
		responseSchema: physicalOpenAPIResponseSchema(endpoint, scope),
	}, nil
}

// executionRequestSchema describes the physical execution envelope exported by the app.
func executionRequestSchema(operation string, input map[string]any) map[string]any {
	properties := map[string]any{
		"operation": map[string]any{"type": "string", "const": operation, "enum": []string{operation}},
		"input":     input,
	}
	required := []string{"operation", "input"}
	properties["selector"] = map[string]any{"$ref": "#/components/schemas/ExecutionSelector"}
	properties["pagination"] = map[string]any{"$ref": "#/components/schemas/PaginationIntent"}
	return map[string]any{"type": "object", "additionalProperties": false, "required": required, "properties": properties}
}

// physicalOpenAPIInputSchema flattens declared provider parameters and body
// fields exactly as Engine execution accepts them.
func physicalOpenAPIInputSchema(endpoint fusedobject.Endpoint, scope *appOpenAPISchemaScope) (map[string]any, error) {
	properties := make(map[string]any, len(endpoint.Parameters)+1)
	required := make([]string, 0, len(endpoint.Parameters))
	for _, parameter := range endpoint.Parameters {
		// The execution envelope reserves this control field and cannot safely rename an immutable provider parameter.
		if parameter.Name == "_headers" {
			return nil, invalidAppOpenAPIProjectionError("physical operation uses a reserved input name")
		}
		properties[parameter.Name] = parameterOpenAPISchema(parameter, scope)
		if parameter.Required {
			required = append(required, parameter.Name)
		}
	}
	additionalProperties, err := addOpenAPIBodyFields(properties, &required, endpoint.RequestContent, scope)
	// Ambiguous or reserved request shapes cannot be flattened without inventing a provider schema.
	if err != nil {
		return nil, invalidAppOpenAPIProjectionError("physical operation request schema is unavailable")
	}
	properties["_headers"] = map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}}
	sort.Strings(required)
	return map[string]any{
		"type": "object", "additionalProperties": additionalProperties,
		"required": uniqueStrings(required), "properties": properties,
	}, nil
}

// parameterOpenAPISchema uses the selected version's canonical schema scope,
// retaining raw references and falling back only when a raw schema is absent.
func parameterOpenAPISchema(parameter fusedobject.Parameter, scope *appOpenAPISchemaScope) map[string]any {
	if parameter.Schema != nil {
		return scope.schema(parameter.Schema)
	}
	media := make([]string, 0, len(parameter.Content))
	for name := range parameter.Content {
		media = append(media, name)
	}
	sort.Strings(media)
	for _, name := range media {
		if parameter.Content[name].Schema != nil {
			return scope.schema(parameter.Content[name].Schema)
		}
	}
	if parameter.Type != "" {
		return map[string]any{"type": parameter.Type}
	}
	return map[string]any{}
}

// addOpenAPIBodyFields merges the selected reviewed request representation into
// the same flat input object used by the Engine dispatcher.
func addOpenAPIBodyFields(properties map[string]any, required *[]string, content *fusedobject.RequestContent, scope *appOpenAPISchemaScope) (any, error) {
	if content == nil {
		return false, nil
	}
	representation, err := selectOpenAPIRequestRepresentation(content)
	if err != nil {
		return false, err
	}
	if representation.ItemSchema != nil {
		return addOpenAPIItemBody(properties, required, content, representation.ItemSchema, scope)
	}
	return addOpenAPISchemaBody(properties, required, content, representation, scope)
}

// addOpenAPIItemBody exposes sequential request items under the exact runtime
// payload parameter instead of assuming the historical default name.
func addOpenAPIItemBody(properties map[string]any, required *[]string, content *fusedobject.RequestContent, itemSchema *fusedobject.SchemaContract, scope *appOpenAPISchemaScope) (any, error) {
	name := openAPIPayloadParameter(content)
	if name == "_headers" {
		return false, errors.New("reserved payload parameter")
	}
	properties[name] = map[string]any{"type": "array", "items": scope.schema(itemSchema)}
	if content.Required {
		*required = append(*required, name)
	}
	return false, nil
}

// addOpenAPISchemaBody exposes object declarations as flat input fields and
// uses one payload field only when the schema has no object declarations.
func addOpenAPISchemaBody(properties map[string]any, required *[]string, content *fusedobject.RequestContent, representation fusedobject.RequestRepresentation, scope *appOpenAPISchemaScope) (any, error) {
	schema := scope.schema(representation.Schema)
	bodyProperties, bodyRequired, additionalProperties := collectOpenAPIBodySchema(schema, representation, scope)
	if _, reserved := bodyProperties["_headers"]; reserved {
		return false, errors.New("reserved body field")
	}
	if len(bodyProperties) > 0 || !isFalseOpenAPIAdditionalProperties(additionalProperties) {
		mergeOpenAPIBodyProperties(properties, bodyProperties)
		*required = append(*required, bodyRequired...)
		return additionalProperties, nil
	}
	name := openAPIPayloadParameter(content)
	if name == "_headers" {
		return false, errors.New("reserved payload parameter")
	}
	properties[name] = schema
	if content.Required {
		*required = append(*required, name)
	}
	return false, nil
}

// openAPIPayloadParameter returns the same default flat payload key used by
// Engine request building when a non-object body has no explicit name.
func openAPIPayloadParameter(content *fusedobject.RequestContent) string {
	name := strings.TrimSpace(content.PayloadParameter)
	if name == "" {
		return "body"
	}
	return name
}

// collectOpenAPIBodySchema discovers flat body fields through the same bounded
// composition traversal as runtime admission and includes encoding-only keys.
func collectOpenAPIBodySchema(schema map[string]any, representation fusedobject.RequestRepresentation, scope *appOpenAPISchemaScope) (map[string]any, []string, any) {
	properties := make(map[string]any)
	required := make([]string, 0)
	additionalProperties := any(false)
	collectOpenAPIBodyBranches(schema, properties, &required, &additionalProperties, scope, make(map[string]bool), 0)
	for name := range representation.Encoding {
		if _, ok := properties[name]; !ok {
			properties[name] = map[string]any{}
		}
	}
	sort.Strings(required)
	return properties, uniqueStrings(required), additionalProperties
}

// collectOpenAPIBodyBranches recursively merges direct and composed object
// declarations without treating arbitrary nested object properties as flat.
func collectOpenAPIBodyBranches(schema map[string]any, properties map[string]any, required *[]string, additionalProperties *any, scope *appOpenAPISchemaScope, seen map[string]bool, depth int) {
	// Only root references/compositions are inspected; nested property graphs stay shared.
	if depth > maxOpenAPISchemaRefDepth {
		scope.export.err = unavailableAppOpenAPISchemaError()
		return
	}
	collectOpenAPIBodyReference(schema, properties, required, additionalProperties, scope, seen, depth)
	if direct, ok := schema["properties"].(map[string]any); ok {
		for name, property := range direct {
			mergeOpenAPIProperty(properties, name, property)
		}
	}
	*required = append(*required, stringSlice(schema["required"])...)
	mergeOpenAPIAdditionalProperties(additionalProperties, schema)
	for _, keyword := range []string{"allOf", "anyOf", "oneOf"} {
		for _, branch := range openAPISchemaArray(schema[keyword]) {
			collectOpenAPIBodyBranches(branch, properties, required, additionalProperties, scope, seen, depth+1)
		}
	}
}

// mergeOpenAPIProperty preserves every composed declaration for a flat field
// rather than selecting a branch based on map iteration order.
func mergeOpenAPIProperty(properties map[string]any, name string, property any) {
	existing, found := properties[name]
	if !found {
		properties[name] = property
		return
	}
	properties[name] = map[string]any{"anyOf": []any{existing, property}}
}

// mergeOpenAPIAdditionalProperties retains a declared schema where possible;
// runtime admission treats any permissive composed branch as allowing fields.
func mergeOpenAPIAdditionalProperties(destination *any, schema map[string]any) {
	for _, keyword := range []string{"additionalProperties", "unevaluatedProperties"} {
		value, declared := schema[keyword]
		if !declared || value == false {
			continue
		}
		if value == true {
			*destination = true
			return
		}
		if allowed, ok := (*destination).(bool); ok && allowed {
			return
		}
		if existing, ok := (*destination).(map[string]any); ok {
			*destination = map[string]any{"anyOf": []any{existing, value}}
		} else {
			*destination = value
		}
	}
}

// mergeOpenAPIBodyProperties adds body declarations without overwriting an
// exact provider parameter that runtime dispatch will route first.
func mergeOpenAPIBodyProperties(destination, body map[string]any) {
	for name, property := range body {
		if _, parameter := destination[name]; !parameter {
			destination[name] = property
		}
	}
}

// isFalseOpenAPIAdditionalProperties recognizes the closed default used when
// no raw or projected body branch admits undeclared flat fields.
func isFalseOpenAPIAdditionalProperties(value any) bool {
	allowed, ok := value.(bool)
	return ok && !allowed
}

// openAPISchemaArray returns only object schema branches from a composition.
func openAPISchemaArray(value any) []map[string]any {
	items, _ := value.([]any)
	result := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if schema, ok := item.(map[string]any); ok {
			result = append(result, schema)
		}
	}
	return result
}

// selectOpenAPIRequestRepresentation mirrors Engine's sole/default selection
// rule without inferring from array order when multiple media are declared.
func selectOpenAPIRequestRepresentation(content *fusedobject.RequestContent) (fusedobject.RequestRepresentation, error) {
	if len(content.Representations) == 1 {
		return content.Representations[0], nil
	}
	for _, representation := range content.Representations {
		if content.DefaultMediaType != "" && strings.EqualFold(content.DefaultMediaType, representation.MediaType) {
			return representation, nil
		}
	}
	return fusedobject.RequestRepresentation{}, errors.New("request representation is ambiguous")
}

// projectionOpenAPISchema maps the bounded execution projection back onto
// standard JSON Schema field names without inventing unsupported semantics.
func projectionOpenAPISchema(schema fusedobject.Schema) map[string]any {
	result := make(map[string]any)
	if schema.Ref != "" {
		result["$ref"] = schema.Ref
	}
	if schema.Type != "" {
		result["type"] = schema.Type
	}
	if schema.Format != "" {
		result["format"] = schema.Format
	}
	if len(schema.Required) > 0 {
		result["required"] = append([]string(nil), schema.Required...)
	}
	if len(schema.Properties) > 0 {
		properties := make(map[string]any, len(schema.Properties))
		for name, property := range schema.Properties {
			properties[name] = projectionOpenAPISchema(property)
		}
		result["properties"] = properties
	}
	if schema.Items != nil {
		result["items"] = projectionOpenAPISchema(*schema.Items)
	}
	if schema.AdditionalProperties != nil {
		result["additionalProperties"] = projectionOpenAPISchema(*schema.AdditionalProperties)
	}
	return result
}

// physicalOpenAPIResponseSchema describes the one buffered JSON value returned
// by successful physical REST execution.
func physicalOpenAPIResponseSchema(endpoint fusedobject.Endpoint, scope *appOpenAPISchemaScope) map[string]any {
	resultSchemas := physicalSuccessSchemas(endpoint, scope)
	itemSchema := combineSuccessResultSchemas(resultSchemas, map[string]any{})
	return map[string]any{
		"type": "object", "additionalProperties": false,
		"required": []string{"app_id", "operation", "kind", "status_code", "results"},
		"properties": map[string]any{
			"app_id":      map[string]any{"type": "string", "format": "uuid"},
			"operation":   map[string]any{"type": "string", "const": endpoint.Name, "enum": []string{endpoint.Name}},
			"kind":        map[string]any{"type": "string", "const": "physical", "enum": []string{"physical"}},
			"status_code": map[string]any{"type": "integer", "minimum": 200, "maximum": 299},
			"results":     map[string]any{"type": "array", "minItems": 1, "maxItems": 1, "items": itemSchema},
		},
	}
}

// physicalSuccessSchemas returns deterministic schemas for every documented
// successful provider representation.
func physicalSuccessSchemas(endpoint fusedobject.Endpoint, scope *appOpenAPISchemaScope) []map[string]any {
	statuses := make([]string, 0, len(endpoint.Responses))
	for status := range endpoint.Responses {
		if strings.HasPrefix(status, "2") {
			statuses = append(statuses, status)
		}
	}
	sort.Strings(statuses)
	var schemas []map[string]any
	for _, status := range statuses {
		for _, representation := range endpoint.Responses[status].Representations {
			if representation.Schema != nil {
				schemas = append(schemas, scope.schema(representation.Schema))
			}
		}
	}
	return schemas
}

// composeAppOpenAPIDocument assembles one path with discriminator branches for
// all exact app operations, setup guidance, and stable shared selector/error components.
func composeAppOpenAPIDocument(app *store.App, family *store.AppFamily, export *appOpenAPIExport) map[string]any {
	securityName, bearerFormat := "SDKExecutionToken", "Fused SDK execution token"
	// A distinct Unified App kind should not advertise an SDK credential type in its public contract.
	if family.Kind == store.AppKindUnifiedApp {
		securityName, bearerFormat = "UnifiedAppToken", "Fused Unified App token"
	}
	components := map[string]any{
		"ExecutionSelector": executionSelectorOpenAPISchema(),
		"PaginationIntent":  paginationIntentOpenAPISchema(),
		"ExecutionError":    executionErrorOpenAPISchema(),
	}
	for key, schema := range export.components {
		components[key] = schema
	}
	requestRefs, responseRefs, mapping := operationOpenAPIComponents(components, export.operations)
	doc := map[string]any{
		"openapi": "3.1.0", "jsonSchemaDialect": "https://json-schema.org/draft/2020-12/schema",
		"info": map[string]any{
			"title": family.DisplayName + " execution API", "version": app.Version,
			"description": appRuntimeSetupOverview(app.AppID),
		},
		"servers": []any{map[string]any{"url": "/"}},
		"paths":   map[string]any{"/v1/apps/{app_id}/executions": executionOpenAPIPath(app.AppID, requestRefs, responseRefs, mapping, securityName)},
		"components": map[string]any{
			"securitySchemes": map[string]any{securityName: map[string]any{"type": "http", "scheme": "bearer", "bearerFormat": bearerFormat}},
			"schemas":         components,
		},
		"x-fused-app-id": app.AppID.String(), "x-fused-app-family-id": app.AppFamilyID.String(),
		"x-fused-app-name": family.DisplayName, "x-fused-app-version": app.Version,
		"x-fused-operation-count": len(export.operations),
	}
	// Emit the public operation list extension for Unified Apps so callers discover the closed surface.
	if family.Kind == store.AppKindUnifiedApp {
		publicOps := make([]string, 0, len(export.operations))
		for _, op := range export.operations {
			publicOps = append(publicOps, op.name)
		}
		doc["x-fused-public-operations"] = publicOps
	}
	if len(export.webhooks) > 0 {
		doc["webhooks"] = openAPIWebhooksMap(export.webhooks)
		doc["x-fused-webhook-count"] = len(export.webhooks)
	}
	return doc
}

// paginationIntentOpenAPISchema exposes only the request-level page cap and the shared hard ceiling.
func paginationIntentOpenAPISchema() map[string]any {
	return map[string]any{
		"type": "object", "additionalProperties": false, "required": []string{"max_pages"},
		"properties": map[string]any{
			"max_pages": map[string]any{"type": "integer", "minimum": 1, "maximum": paginationpolicy.CeilingMaxPages},
		},
	}
}

// operationOpenAPIComponents assigns collision-proof deterministic component
// names and discriminator mappings to operation request/response branches.
func operationOpenAPIComponents(components map[string]any, operations []appOpenAPIOperation) ([]any, []any, map[string]any) {
	requestRefs := make([]any, 0, len(operations))
	responseRefs := make([]any, 0, len(operations))
	mapping := make(map[string]any, len(operations))
	for _, operation := range operations {
		key := openAPIOperationComponentKey(operation.name)
		requestName, responseName := key+"Request", key+"Response"
		components[requestName], components[responseName] = operation.requestSchema, operation.responseSchema
		requestRef := "#/components/schemas/" + requestName
		requestRefs = append(requestRefs, map[string]any{"$ref": requestRef})
		responseRefs = append(responseRefs, map[string]any{"$ref": "#/components/schemas/" + responseName})
		mapping[operation.name] = requestRef
	}
	return requestRefs, responseRefs, mapping
}

// openAPIOperationComponentKey creates a readable component label with a hash
// suffix so punctuation normalization cannot collide.
func openAPIOperationComponentKey(operation string) string {
	var label strings.Builder
	for _, character := range operation {
		if character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' {
			label.WriteRune(character)
		} else {
			label.WriteByte('_')
		}
		if label.Len() >= 48 {
			break
		}
	}
	if label.Len() == 0 {
		label.WriteString("Operation")
	}
	digest := sha256.Sum256([]byte(operation))
	return label.String() + "_" + hex.EncodeToString(digest[:6])
}

// executionOpenAPIPath describes the single real Engine route rather than
// manufacturing virtual per-operation paths that no-code tools could not call.
func executionOpenAPIPath(appID uuid.UUID, requests, responses []any, mapping map[string]any, securityName string) map[string]any {
	return map[string]any{
		"post": map[string]any{
			"operationId": "executeFusedApp", "summary": "Execute one app operation",
			"security": []any{map[string]any{securityName: []any{}}},
			"parameters": []any{
				map[string]any{"name": "app_id", "in": "path", "required": true, "schema": map[string]any{"type": "string", "format": "uuid", "enum": []string{appID.String()}}},
				map[string]any{"name": "Idempotency-Key", "in": "header", "required": false, "schema": map[string]any{"type": "string", "maxLength": 256}},
			},
			"requestBody": map[string]any{"required": true, "content": map[string]any{"application/json": map[string]any{"schema": map[string]any{
				"oneOf": requests, "discriminator": map[string]any{"propertyName": "operation", "mapping": mapping},
			}}}},
			"responses": executionOpenAPIResponses(responses),
		},
	}
}

// executionOpenAPIResponses uses one stable error envelope across every
// documented Engine classification.
func executionOpenAPIResponses(successes []any) map[string]any {
	responses := map[string]any{
		"200": map[string]any{"description": "Execution completed", "content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"oneOf": successes}}}},
	}
	for _, status := range []string{"400", "401", "403", "404", "409", "429", "500", "502", "503", "504"} {
		responses[status] = map[string]any{"description": "Engine execution error", "content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/ExecutionError"}}}}
	}
	return responses
}

// executionSelectorOpenAPISchema freezes the only routing fields accepted by
// REST execution and deliberately excludes credentials and arbitrary headers.
func executionSelectorOpenAPISchema() map[string]any {
	return map[string]any{
		"type": "object", "additionalProperties": false,
		"properties": map[string]any{
			"environment":  map[string]any{"type": "string", "maxLength": 256},
			"end_user_ref": map[string]any{"type": "string", "maxLength": 256},
			"auth_type":    map[string]any{"type": "string", "enum": []string{"api_key", "oauth", "oidc", "basic", "bearer", "mtls"}},
			"auth_name":    map[string]any{"type": "string", "maxLength": 256},
			"resource_id":  map[string]any{"type": "string", "format": "uuid"},
		},
	}
}

// executionErrorOpenAPISchema documents only the bounded public error envelope;
// provider response bodies and credentials never appear in this shape.
func executionErrorOpenAPISchema() map[string]any {
	return map[string]any{
		"type": "object", "additionalProperties": false, "required": []string{"error"},
		"properties": map[string]any{"error": map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"code", "message"},
			"properties": map[string]any{
				"code": map[string]any{"type": "string"}, "message": map[string]any{"type": "string"},
				"details": map[string]any{"type": "object", "additionalProperties": true},
			},
		}},
	}
}

// stringSlice converts decoded JSON string arrays without accepting mixed
// values that could corrupt required-field projection.
func stringSlice(value any) []string {
	if values, ok := value.([]string); ok {
		return append([]string(nil), values...)
	}
	items, ok := value.([]any)
	if !ok {
		return nil
	}
	values := make([]string, 0, len(items))
	for _, item := range items {
		if text, ok := item.(string); ok {
			values = append(values, text)
		}
	}
	return values
}

// uniqueStrings preserves deterministic required-field output after provider
// parameters and body declarations are merged.
func uniqueStrings(values []string) []string {
	unique := values[:0]
	for index, value := range values {
		if index == 0 || values[index-1] != value {
			unique = append(unique, value)
		}
	}
	return unique
}
