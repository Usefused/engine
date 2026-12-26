package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/executionevent"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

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
	bindings          map[string]sandbox.ExactOperationBinding
	mu                sync.Mutex
	callCount         int
	called            bool
	calledServices    []string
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
	if manifest.Recovery != nil {
		if err := manifest.Recovery.Validate(); err != nil {
			return err
		} // Invalid recovery cannot acquire execution authority.
	}
	// Event-only apps have no physical methods; app config validation separately requires an inbound selection.
	if !json.Valid(manifest.InputSchema) || !json.Valid(manifest.OutputSchema) || len(manifest.SelectedOperations) > maxUnifiedAppSelectedOperations {
		return errors.New("unified app manifest is invalid")
	}
	_, err := unifiedAppBindings(manifest)
	return err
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
	// Snapshot calls share recorded replay transport without being dispatched to a provider.
	if json.Unmarshal(raw, &kind) == nil && kind["snapshot"] != nil {
		return host.executeSnapshot(ctx, raw)
	}
	// Hosted app calls retain their existing selected dependency boundary.
	if json.Unmarshal(raw, &kind) == nil && kind["unifiedApp"] != nil {
		return host.callUnifiedApp(ctx, raw)
	}
	// Local effects use the same recorded fetch channel and immutable alias admission.
	if kind["bridge"] != nil {
		return host.callBridge(ctx, raw)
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
	host.appendCalledServiceLocked(request.Service)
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

// recordCalledServices records manifest-admitted or delegated child services in invocation order without duplicates.
func (host *executionCapabilityHost) recordCalledServices(services ...string) {
	if host == nil || len(services) == 0 {
		return
	}
	host.mu.Lock()
	defer host.mu.Unlock()
	for _, svc := range services {
		host.appendCalledServiceLocked(svc)
	}
}

func (host *executionCapabilityHost) appendCalledServiceLocked(service string) {
	if service == "" {
		return
	}
	for _, existing := range host.calledServices {
		if existing == service {
			return
		}
	}
	host.calledServices = append(host.calledServices, service)
}

// calledServiceNames returns a copy of the distinct services invoked during this execution.
func (host *executionCapabilityHost) calledServiceNames() []string {
	if host == nil {
		return nil
	}
	host.mu.Lock()
	defer host.mu.Unlock()
	if len(host.calledServices) == 0 {
		return nil
	}
	return append([]string(nil), host.calledServices...)
}

// manifestSelectedServices returns the sorted distinct service keys selected by a Unified App manifest.
func manifestSelectedServices(manifest *unifiedAppManifest) []string {
	if manifest == nil || len(manifest.SelectedOperations) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(manifest.SelectedOperations))
	out := make([]string, 0, len(manifest.SelectedOperations))
	for _, selected := range manifest.SelectedOperations {
		if selected.Service == "" {
			continue
		}
		if _, dup := seen[selected.Service]; dup {
			continue
		}
		seen[selected.Service] = struct{}{}
		out = append(out, selected.Service)
	}
	if len(out) == 0 {
		return nil
	}
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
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
