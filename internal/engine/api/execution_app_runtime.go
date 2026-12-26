package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/executionevent"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/google/uuid"
)

const maxUnifiedAppSelectedOperations = 64

type unifiedAppManifest struct {
	Snapshot           bool                           `json:"snapshot,omitempty"`
	Recovery           *store.ExecutionRecoveryPolicy `json:"recovery,omitempty"`
	SchemaVersion      int                            `json:"schemaVersion"`
	InputSchema        json.RawMessage                `json:"inputSchema"`
	OutputSchema       json.RawMessage                `json:"outputSchema"`
	Searchable         []string                       `json:"searchable"`
	SelectedOperations []unifiedAppManifestOperation  `json:"selectedOperations"`
}

type unifiedAppManifestOperation struct {
	Service          string    `json:"service"`
	Operation        string    `json:"operation"`
	ServiceID        uuid.UUID `json:"serviceId"`
	ServiceVersionID uuid.UUID `json:"serviceVersionId"`
	EndpointID       uuid.UUID `json:"endpointId"`
}

type capabilityHostFetchRequest struct {
	IdempotencyKey string                      `json:"idempotencyKey,omitempty"`
	Service        string                      `json:"service"`
	Operation      string                      `json:"operation"`
	Input          map[string]any              `json:"input"`
	Selector       capabilityHostFetchSelector `json:"selector"`
	Pagination     *capabilityHostPagination   `json:"pagination,omitempty"`
}

type capabilityHostPagination struct {
	MaxPages int `json:"maxPages"`
}

type capabilityHostFetchSelector struct {
	Environment string `json:"environment"`
	EndUserRef  string `json:"endUserRef"`
	AuthType    string `json:"authType"`
	AuthName    string `json:"authName"`
	ResourceID  string `json:"resourceId"`
}

type executionCapabilityHost struct {
	automaticSnapshot bool
	snapshotRunID     uuid.UUID
	recovery          store.ExecutionRecoveryStore
	snapshotMu        sync.Mutex
	cancelAttempt     context.CancelFunc
	apps              *EngineGRPCServer
	runtime           *sandbox.EngineGRPCServer
	identity          auth.RuntimeIdentity
	executionID       uuid.UUID
	entryID           string
	publicOperation   string
	bindings          map[string]sandbox.ExactOperationBinding
	mu                sync.Mutex
	callCount         int
	called            bool
}

// parseRawSchemaVersion extracts a literal non-negative integer schemaVersion from raw JSON bytes
// that have already passed canonicaljson validation (preserving exact number spelling so 2.0 is rejected).
func parseRawSchemaVersion(raw []byte) (int, error) {
	var envelope map[string]json.RawMessage
	// Non-object roots cannot carry a schemaVersion header.
	if err := json.Unmarshal(raw, &envelope); err != nil || envelope == nil {
		return 0, newManifestV2Error(ManifestV2ErrInvalidJSON, "", "manifest root must be a JSON object")
	}
	rawVersion, ok := envelope["schemaVersion"]
	// Omitted schemaVersion cannot default silently to v1 or v2.
	if !ok {
		return 0, newManifestV2Error(ManifestV2ErrUnsupportedSchema, "schemaVersion", "schemaVersion is required")
	}
	versionText := strings.TrimSpace(string(rawVersion))
	// Reject non-integer spellings such as strings, floats, booleans, signs, or null before integer conversion.
	if versionText == "" {
		return 0, newManifestV2Error(ManifestV2ErrUnsupportedSchema, "schemaVersion", "schemaVersion must be an integer")
	}
	for i := 0; i < len(versionText); i++ {
		if versionText[i] < '0' || versionText[i] > '9' {
			return 0, newManifestV2Error(ManifestV2ErrUnsupportedSchema, "schemaVersion", "schemaVersion must be an integer")
		}
	}
	version, err := strconv.Atoi(versionText)
	// Reject digit sequences that overflow Go int rather than wrapping silently.
	if err != nil {
		return 0, newManifestV2Error(ManifestV2ErrUnsupportedSchema, "schemaVersion", "schemaVersion integer out of range")
	}
	return version, nil
}

// parseUnifiedAppManifestVersionHeader reads and validates the top-level schemaVersion within the 1 MiB ceiling.
func parseUnifiedAppManifestVersionHeader(raw []byte) (int, error) {
	// Bound inspection to the canonical JSON ordinary input limit before allocating parser state.
	if len(raw) == 0 || len(raw) > canonicaljson.MaxInputBytes {
		return 0, newManifestV2Error(ManifestV2ErrTooLarge, "", fmt.Sprintf("manifest exceeds %d bytes or is empty", canonicaljson.MaxInputBytes))
	}
	// Reject duplicate keys (including duplicate schemaVersion), invalid UTF-8, and trailing tokens before version dispatch.
	if _, err := canonicaljson.Canonicalize(raw); err != nil {
		return 0, newManifestV2Error(ManifestV2ErrInvalidJSON, "", err.Error())
	}
	return parseRawSchemaVersion(raw)
}

// validateUnifiedAppManifestAnyVersion dispatches manifest validation strictly by schemaVersion while keeping v1 intact for Phase 0.
func validateUnifiedAppManifestAnyVersion(raw []byte) (int, error) {
	version, err := parseUnifiedAppManifestVersionHeader(raw)
	// Abort dispatch on invalid JSON, duplicate keys, or oversized manifests.
	if err != nil {
		return 0, err
	}
	// Dispatch only known closed schema versions; everything else fails with unsupported_schema_version.
	switch version {
	case 1:
		if _, err := parseUnifiedAppManifest(raw); err != nil {
			return 0, err
		}
		return 1, nil
	case UnifiedAppManifestV2SchemaVersion:
		// Skip repeating canonicalization and schemaVersion header parsing already completed above.
		if _, err := parseUnifiedAppManifestV2AfterHeader(raw); err != nil {
			return 0, err
		}
		return UnifiedAppManifestV2SchemaVersion, nil
	default:
		return 0, newManifestV2Error(ManifestV2ErrUnsupportedSchema, "schemaVersion", fmt.Sprintf("unsupported manifest schemaVersion %d", version))
	}
}

// validateRecoveryPolicy shares bounded retry policy validation between Manifest v1 and v2.
func validateRecoveryPolicy(policy *store.ExecutionRecoveryPolicy) error {
	// Absent recovery policies are valid when snapshot durability is not enabled.
	if policy == nil {
		return nil
	}
	return policy.Validate()
}

// parseUnifiedAppManifest admits one bounded app-level execute descriptor shared by deployment and execution.
func parseUnifiedAppManifest(raw json.RawMessage) (*unifiedAppManifest, error) {
	// Oversized manifests cannot establish a bounded public execute contract.
	if len(raw) == 0 || len(raw) > 1<<20 {
		return nil, errors.New("unified app manifest is invalid")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var manifest unifiedAppManifest
	// Reject malformed JSON and any manifest schema version other than the pinned contract.
	if err := decoder.Decode(&manifest); err != nil || manifest.SchemaVersion != 1 {
		return nil, errors.New("unified app manifest is invalid")
	}
	// A trailing document cannot add undeclared authority after the admitted manifest.
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, errors.New("unified app manifest has trailing data")
	}
	if err := validateUnifiedAppManifest(&manifest); err != nil {
		return nil, err
	}
	return &manifest, nil
}

// validateUnifiedAppManifest requires one typed execute contract and a bounded physical method set.
func validateUnifiedAppManifest(manifest *unifiedAppManifest) error {
	// Automatic provider checkpoints require a durable logical run.
	if manifest.Snapshot && manifest.Recovery == nil {
		return errors.New("snapshot requires recovery")
	}
	// Authored retry policy must be finite before an immutable bundle can be accepted.
	if err := validateRecoveryPolicy(manifest.Recovery); err != nil {
		return err
	} // Invalid recovery cannot acquire execution authority.
	// Event-only apps have no physical methods; app config validation separately requires an inbound selection.
	if !json.Valid(manifest.InputSchema) || !json.Valid(manifest.OutputSchema) || len(manifest.SelectedOperations) > maxUnifiedAppSelectedOperations {
		return errors.New("unified app manifest is invalid")
	}
	// Search only accepts bounded scalar paths approved when the compiled bundle is admitted.
	if err := validateUnifiedAppSearchable(manifest.Searchable); err != nil {
		return err
	}
	_, err := unifiedAppBindings(manifest)
	return err
}

// unifiedAppBundleInspectionError separates unavailable worker isolation from invalid authored code.
func unifiedAppBundleInspectionError(err error) error {
	// Global inspection admission failures should be retried rather than blamed on authored code.
	if errors.Is(err, sandbox.ErrCapabilityWorkerOverloaded) {
		return workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "unified app worker is busy; retry later"}
	}
	// A missing OS isolation boundary is an Engine deployment fault, so retrying other bundle bytes cannot help.
	if errors.Is(err, sandbox.ErrCapabilityWorkerUnavailable) {
		return workspaceConfigHTTPError{status: http.StatusServiceUnavailable, message: "unified app worker is unavailable"}
	}
	return workspaceConfigHTTPError{status: http.StatusBadRequest, message: "bundle declaration is invalid"}
}

// validateUnifiedAppSearchable bounds immutable data filters to scalar object paths.
func validateUnifiedAppSearchable(paths []string) error {
	// Search index policy shares the Manifest v2 authored data path ceiling per app version.
	if len(paths) > MaxManifestV2SearchablePaths {
		return errors.New("too many searchable data paths")
	}
	seen := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		// The same path syntax is enforced again by execution-result search.
		if !store.ValidExecutionDataPath(path) {
			return errors.New("invalid searchable data path")
		}
		// Duplicate searchable paths waste index budget and make manifest declarations ambiguous.
		if _, duplicate := seen[path]; duplicate {
			return errors.New("duplicate searchable data path")
		}
		seen[path] = struct{}{}
	}
	return nil
}

// executionOperationKey keeps the author-facing service and operation pair exact and collision-free.
func executionOperationKey(service, operation string) string {
	return service + "\x00" + operation
}

// unifiedAppBindings converts only pinned manifest entries into Engine-owned physical identities.
func unifiedAppBindings(manifest *unifiedAppManifest) (map[string]sandbox.ExactOperationBinding, error) {
	bindings := make(map[string]sandbox.ExactOperationBinding, len(manifest.SelectedOperations))
	for _, selected := range manifest.SelectedOperations {
		// An incomplete identity cannot be repaired from worker-supplied names or URLs.
		if selected.Service == "" || selected.Operation == "" || selected.ServiceID == uuid.Nil || selected.ServiceVersionID == uuid.Nil || selected.EndpointID == uuid.Nil {
			return nil, errors.New("unified app selected operation is invalid")
		}
		key := executionOperationKey(selected.Service, selected.Operation)
		// Each author-facing pair must select exactly one physical endpoint.
		if _, exists := bindings[key]; exists {
			return nil, errors.New("unified app selected operation is duplicated")
		}
		bindings[key] = sandbox.ExactOperationBinding{
			ServiceID: selected.ServiceID, ServiceVersionID: selected.ServiceVersionID,
			EndpointID: selected.EndpointID, EndpointName: selected.Operation,
		}
	}
	return bindings, nil
}

// Fetch routes recorded effects through either the selected app or physical operation boundary.
func (host *executionCapabilityHost) Fetch(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	// Every host effect rechecks recovery ownership before reaching provider or snapshot storage.
	if host.recovery != nil {
		if err := host.recovery.CheckExecutionAttempt(ctx, host.identity.AccountID, host.identity.AppID, host.executionID); err != nil {
			host.cancelAttempt()
			return nil, errors.New("execution attempt is no longer active")
		} // A lost fence cancels even if authored code catches this error.
	}
	// A dedicated discriminator keeps hosted inputs separate from provider selectors and credentials.
	var kind map[string]json.RawMessage
	// Decode the discriminator once so malformed payloads fall through to strict workspace request parsing.
	if json.Unmarshal(raw, &kind) == nil {
		// Snapshot calls share recorded replay transport without being dispatched to a provider.
		if kind["snapshot"] != nil {
			return host.executeSnapshot(ctx, raw)
		}
		// Hosted app calls retain their existing selected dependency boundary.
		if kind["unifiedApp"] != nil {
			return host.callUnifiedApp(ctx, raw)
		}
		// Local effects use the same recorded fetch channel and immutable alias admission.
		if kind["bridge"] != nil {
			return host.callBridge(ctx, raw)
		}
	}
	return host.fetchWorkspaceOperation(ctx, raw)
}

// fetchWorkspaceOperation preserves exact provider selection and supplies opt-in replay identity.
func (host *executionCapabilityHost) fetchWorkspaceOperation(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	request, err := decodeCapabilityWorkspaceRequest(raw)
	// Malformed inputs cannot reach either binding lookup or physical dispatch.
	if err != nil {
		return nil, err
	}
	pagination, err := capabilityProviderPagination(request)
	// Invalid page limits cannot reach provider resolution.
	if err != nil {
		return nil, err
	}
	binding, allowed := host.bindings[executionOperationKey(request.Service, request.Operation)]
	// Manifest admission precedes any physical resolver or outbound traffic.
	if !allowed {
		return nil, errors.New("unified app workspace operation is not selected")
	}
	host.mu.Lock()
	host.callCount++
	callNumber := host.callCount
	host.mu.Unlock()
	// An invocation gets distinct physical idempotency keys for its selected calls.
	if callNumber > maxCapabilityFetchCalls {
		return nil, errors.New("unified app workspace operation limit exceeded")
	}
	selectors := sandbox.PhysicalExecutionSelectors{
		Environment: request.Selector.Environment, EndUserRef: request.Selector.EndUserRef,
		AuthType: request.Selector.AuthType, AuthName: request.Selector.AuthName, ResourceID: request.Selector.ResourceID,
	}
	host.mu.Lock()
	host.called = true
	host.mu.Unlock()
	// Unified App calls wait for shared provider capacity instead of failing
	// when another invocation currently occupies the account's physical slots.
	ctx = sandbox.WithUnifiedAppPhysicalQueue(ctx)
	// Link the existing provider receipt to the authored run without creating another provider event.
	ordinal, hasOrdinal := sandbox.CapabilityCallOrdinal(ctx)
	// Worker ordinals also include database calls and stay stable when concurrent calls race.
	if !hasOrdinal {
		ordinal = callNumber
	}
	ctx = executionevent.WithUnifiedChild(ctx, host.executionID, fmt.Sprintf("call_%d", ordinal), "forward")
	key, err := host.providerIdempotencyKey(request, ordinal)
	// Invalid authored keys cannot dispatch or alias another call's retained response.
	if err != nil {
		return nil, err
	}
	// Retention belongs to the logical run, independently of its individual attempt IDs.
	if host.automaticSnapshot {
		ctx = sandbox.WithIdempotencyRun(ctx, host.snapshotRunID)
	}
	// Fail closed when physical dispatch lacks an Engine-issued entry invocation context.
	if _, hasInvocation := internalEntryInvocationFromContext(ctx); !hasInvocation {
		return nil, errors.New("missing trusted entry invocation context")
	}
	result, callErr := host.runtime.ExecuteCapabilityWorkspaceOperation(ctx, host.identity, sandbox.CapabilityWorkspaceOperationRequest{
		Binding: binding, Input: request.Input, Selectors: selectors, Pagination: pagination,
		IdempotencyKey: key,
	})
	// A caught provider/checkpoint error cannot turn an uncertain automatic attempt into success.
	if host.automaticSnapshot && callErr != nil {
		host.cancelAttempt()
	}
	return result, callErr
}

// decodeCapabilityWorkspaceRequest admits named provider input without caller-controlled routing fields.
func decodeCapabilityWorkspaceRequest(raw json.RawMessage) (capabilityHostFetchRequest, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var request capabilityHostFetchRequest
	// Names and an object input are mandatory; physical IDs, URLs and credentials remain Engine-owned.
	if err := decoder.Decode(&request); err != nil || request.Service == "" || request.Operation == "" || request.Input == nil {
		return request, errors.New("unified app workspace operation request is invalid")
	}
	return request, nil
}

const maxCapabilityFetchCalls = 32

// DBGet rejects direct access because only the buffered wrapper owns an execution's mutable document.
func (host *executionCapabilityHost) DBGet(context.Context) (json.RawMessage, error) {
	return nil, errors.New("unified app data requires the buffered execution host")
}

// DBSet rejects direct writes so no intermediate document can escape the atomic terminal commit.
func (host *executionCapabilityHost) DBSet(context.Context, json.RawMessage) error {
	return errors.New("unified app data requires the buffered execution host")
}

// providerCallsStarted indicates that a failure may follow a provider side effect.
func (host *executionCapabilityHost) providerCallsStarted() bool {
	host.mu.Lock()
	defer host.mu.Unlock()
	return host.called
}

// capabilityProviderPagination translates the caller's page ceiling without changing Engine-owned pagination policy.
func capabilityProviderPagination(request capabilityHostFetchRequest) (*engine.PaginationIntent, error) {
	// Omission preserves the selected operation's default page policy.
	if request.Pagination == nil {
		return nil, nil
	}
	pagination := &engine.PaginationIntent{MaxPages: request.Pagination.MaxPages}
	return pagination, engine.ValidatePaginationIntent(pagination)
}
