package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/google/uuid"
)

const (
	flatCatalogSchemaVersion = "1"
	maxCapabilityManifestLen = 1 << 20
	maxCapabilityFamilyPage  = 1000
)

var (
	// ErrFlatCatalogOperationInvalid signals a malformed "<target>:<activity>" flat-catalog identifier.
	ErrFlatCatalogOperationInvalid = errors.New("invalid flat-catalog operation identifier")
	// ErrFlatCatalogOperationNotFound signals that no active workspace service or public app entry matches.
	ErrFlatCatalogOperationNotFound = errors.New("flat-catalog operation not found")
	// ErrFlatCatalogVersionNotFound signals that no enabled service or app version satisfies the token's version pin.
	ErrFlatCatalogVersionNotFound = errors.New("no enabled version matches token version pin")
	// ErrFlatCatalogTargetAmbiguous signals a target slug conflict between workspace services or capability apps.
	ErrFlatCatalogTargetAmbiguous = errors.New("flat-catalog target is ambiguous")
	// ErrFlatCatalogUnavailable signals missing store dependencies needed to resolve catalog metadata.
	ErrFlatCatalogUnavailable = errors.New("flat-catalog resolver is unavailable")
)

// FlatCatalogKind distinguishes native workspace service operations from hosted capability App functions.
type FlatCatalogKind string

const (
	// FlatCatalogKindService identifies a native workspace service operation executed directly in Go.
	FlatCatalogKindService FlatCatalogKind = "service"
	// FlatCatalogKindApp identifies a public capability function exposed by a deployed App manifest.
	FlatCatalogKindApp FlatCatalogKind = "app"
)

// CatalogOperationDescriptor matches GET /v1/catalog and @fused/runtime's CatalogOperationDescriptor wire shape.
type CatalogOperationDescriptor struct {
	Operation     string         `json:"operation"`
	Kind          string         `json:"kind"`
	Target        string         `json:"target,omitempty"`
	Version       string         `json:"version,omitempty"`
	Description   string         `json:"description,omitempty"`
	Idempotency   string         `json:"idempotency,omitempty"`
	InputSchema   map[string]any `json:"input_schema,omitempty"`
	OutputSchema  map[string]any `json:"output_schema,omitempty"`
	InputOptional *bool          `json:"input_optional,omitempty"`
}

// CatalogEventDescriptor matches GET /v1/catalog and @fused/runtime's CatalogEventDescriptor wire shape.
type CatalogEventDescriptor struct {
	Event         string         `json:"event"`
	Service       string         `json:"service,omitempty"`
	WebhookName   string         `json:"webhook_name,omitempty"`
	Description   string         `json:"description,omitempty"`
	PayloadSchema map[string]any `json:"payload_schema,omitempty"`
}

// CatalogResponse is the token-filtered catalog discovery response returned by GET /v1/catalog.
type CatalogResponse struct {
	SchemaVersion string                       `json:"schema_version,omitempty"`
	Operations    []CatalogOperationDescriptor `json:"operations"`
	Events        []CatalogEventDescriptor     `json:"events"`
	Transports    []string                     `json:"transports,omitempty"`
}

// TokenExecutionSelector carries caller-supplied non-secret routing selectors for runtime execution.
type TokenExecutionSelector struct {
	EndUserRef  string `json:"end_user_ref,omitempty"`
	AuthType    string `json:"auth_type,omitempty"`
	AuthName    string `json:"auth_name,omitempty"`
	ResourceID  string `json:"resource_id,omitempty"`
	Environment string `json:"environment,omitempty"`
}

// CapabilityEntryRequest carries one authorized app:fn invocation into the QuickJS/WASM capability executor.
type CapabilityEntryRequest struct {
	Operation      string
	AppSlug        string
	AppFamilyID    uuid.UUID
	AppID          uuid.UUID
	AppVersion     string
	EntryName      string
	Bundle         *store.UnifiedAppBundle
	ManifestRaw    json.RawMessage
	Input          map[string]any
	Selector       TokenExecutionSelector
	IdempotencyKey string
	ExecutionID    uuid.UUID
	Identity       auth.ExecutionTokenIdentity
	Transport      string
	SessionID      string
}

// CapabilityEntryResult captures the validated JSON output returned by one capability execution.
type CapabilityEntryResult struct {
	Output           json.RawMessage
	StatusCode       int
	BucketID         *uuid.UUID
	AuthConnectionID *uuid.UUID
}

// CapabilityEntryExecutor executes one public capability entry ("app:fn") against the caller
// token's bound bucket(s) and fixed/dynamic bindings. Milestone 3's executionappvm bridge
// plugs directly into this interface without introducing circular imports.
type CapabilityEntryExecutor interface {
	ExecuteCapabilityEntry(ctx context.Context, req CapabilityEntryRequest) (CapabilityEntryResult, error)
}

// ResolvedFlatOperation is the immutable Engine-owned resolution of one authorized flat-catalog operation.
type ResolvedFlatOperation struct {
	Operation     string
	Kind          FlatCatalogKind
	Target        string
	Activity      string
	Version       string
	Description   string
	Idempotency   string
	InputSchema   map[string]any
	OutputSchema  map[string]any
	InputOptional *bool

	// Native service fields populated when Kind == FlatCatalogKindService.
	ServiceID        uuid.UUID
	ServiceVersionID uuid.UUID
	ServiceSlug      string
	ServiceMetadata  *fusedobject.ServiceMetadata
	Endpoint         *fusedobject.Endpoint

	// Capability App fields populated when Kind == FlatCatalogKindApp.
	AppFamilyID uuid.UUID
	AppID       uuid.UUID
	AppSlug     string
	EntryName   string
	Bundle      *store.UnifiedAppBundle
	ManifestRaw json.RawMessage
}

// CapabilityAppEntry describes one public function exported by a deployed capability App manifest.
type CapabilityAppEntry struct {
	Name          string
	Description   string
	Idempotency   string
	InputSchema   map[string]any
	OutputSchema  map[string]any
	InputOptional *bool
}

// CapabilityAppVersionSnapshot captures one runnable immutable version of a capability App.
type CapabilityAppVersionSnapshot struct {
	AppID     uuid.UUID
	Version   string
	Status    store.AppStatus
	CreatedAt time.Time
	Bundle    *store.UnifiedAppBundle
}

// CapabilityAppSnapshot groups one non-archived capability App family and its runnable versions.
type CapabilityAppSnapshot struct {
	AppFamilyID uuid.UUID
	Slug        string
	OwnerTeamID *uuid.UUID
	Versions    []CapabilityAppVersionSnapshot
}

// CapabilityAppCatalogStore is an optional narrow provider of deployed capability App snapshots.
type CapabilityAppCatalogStore interface {
	ListCapabilityApps(ctx context.Context) ([]CapabilityAppSnapshot, error)
}

// flatCatalogWorkspaceStore is the narrow service-resolution read contract required by FlatCatalogResolver.
type flatCatalogWorkspaceStore interface {
	ListWorkspaceServices(ctx context.Context, names []string) ([]store.WorkspaceService, error)
	ListWorkspaceServiceVersionsForServices(ctx context.Context, serviceIDs []uuid.UUID) (map[uuid.UUID][]store.WorkspaceServiceVersion, error)
}

// flatCatalogAppFamilyStore is the narrow app-family read contract used when CapabilityAppCatalogStore is absent.
type flatCatalogAppFamilyStore interface {
	ListAppFamilies(ctx context.Context, accountID uuid.UUID, kind string, limit, offset int) ([]store.AppFamily, int, error)
	ListApps(ctx context.Context, appFamilyID uuid.UUID) ([]store.App, error)
}

// FlatCatalogResolver resolves canonical "<target>:<activity>" identifiers and projects
// token-filtered GET /v1/catalog payloads across active workspace services and deployed capability Apps.
type FlatCatalogResolver struct {
	workspaceStore flatCatalogWorkspaceStore
	contractStore  store.ServiceContractSnapshotStore
	policyStore    store.WorkspaceExecutionPolicyStore
	webhookBatch   store.ServiceContractWebhookSelectionBatchStore
	webhookRepo    store.BucketWebhookRepository
	appCatalog     CapabilityAppCatalogStore
	appFamilies    flatCatalogAppFamilyStore
	bundles        store.UnifiedAppBundleStore
	accountID      uuid.UUID
}

// NewFlatCatalogResolver constructs a FlatCatalogResolver backed by the Engine store and workspace account ID.
func NewFlatCatalogResolver(s store.Store, accountID uuid.UUID) *FlatCatalogResolver {
	// Return a nil-safe resolver that fails closed when constructed without a backing store.
	if s == nil {
		return &FlatCatalogResolver{accountID: accountID}
	}
	resolver := &FlatCatalogResolver{
		workspaceStore: s,
		appFamilies:    s,
		accountID:      accountID,
	}
	// Wire bucket-owned webhook discovery directly against fused_bucket_webhooks when supported.
	if bwStore, ok := s.(store.BucketWebhookStore); ok {
		resolver.webhookRepo = bwStore.BucketWebhooks()
	}
	// Wire optional segregated store interfaces without requiring every test double to implement all of them.
	if contracts, ok := s.(store.ServiceContractSnapshotStore); ok {
		resolver.contractStore = contracts
	}
	// Wire workspace-local execution policy overrides (including after_hooks) when supported by the backing store.
	if ps, ok := s.(store.WorkspaceExecutionPolicyStore); ok {
		resolver.policyStore = ps
	}
	// Enable service-contract webhook schema discovery when the store exposes batch webhook lookups.
	if webhookBatch, ok := s.(store.ServiceContractWebhookSelectionBatchStore); ok {
		resolver.webhookBatch = webhookBatch
	}
	// Prefer a dedicated capability catalog source when the store provides one directly.
	if capCatalog, ok := s.(CapabilityAppCatalogStore); ok {
		resolver.appCatalog = capCatalog
	}
	// Wire immutable capability bundle reads for manifest entry projection.
	if bundleStore, ok := s.(store.UnifiedAppBundleStore); ok {
		resolver.bundles = bundleStore
	}
	return resolver
}

// NewFlatCatalogResolverWithSources constructs a resolver with explicit capability app catalog injection for tests and extensions.
func NewFlatCatalogResolverWithSources(
	workspace flatCatalogWorkspaceStore,
	contracts store.ServiceContractSnapshotStore,
	webhookBatch store.ServiceContractWebhookSelectionBatchStore,
	webhooks store.BucketWebhookRepository,
	apps CapabilityAppCatalogStore,
) *FlatCatalogResolver {
	resolver := &FlatCatalogResolver{
		workspaceStore: workspace,
		contractStore:  contracts,
		webhookBatch:   webhookBatch,
		webhookRepo:    webhooks,
		appCatalog:     apps,
	}
	// Auto-wire workspace execution policy lookup when the injected workspace source also implements it.
	if ps, ok := workspace.(store.WorkspaceExecutionPolicyStore); ok {
		resolver.policyStore = ps
	}
	return resolver
}

// WithExecutionPolicyStore attaches an optional workspace execution policy override store to the resolver.
func (r *FlatCatalogResolver) WithExecutionPolicyStore(ps store.WorkspaceExecutionPolicyStore) *FlatCatalogResolver {
	// Guard against nil receiver so fluent chaining stays safe.
	if r != nil {
		r.policyStore = ps
	}
	return r
}

// ParseFlatOperation validates and canonicalizes one concrete "<target>:<activity>" identifier (rejecting wildcards and version suffixes).
func ParseFlatOperation(raw string) (target, activity, canonical string, err error) {
	trimmed := strings.TrimSpace(raw)
	rawTarget, rawActivity, hasColon := strings.Cut(trimmed, ":")
	// Concrete flat-catalog calls must always carry both target namespace and non-wildcard activity.
	if !hasColon {
		return "", "", "", ErrFlatCatalogOperationInvalid
	}
	target = strings.ToLower(rawTarget)
	// Reject version pin suffixes or malformed target slugs; pins belong strictly in token.VersionPins.
	if !isValidFlatTarget(target) {
		return "", "", "", ErrFlatCatalogOperationInvalid
	}
	// Concrete calls never admit wildcards or malformed activity names.
	if rawActivity == "*" || !isValidFlatActivity(rawActivity) {
		return "", "", "", ErrFlatCatalogOperationInvalid
	}
	return target, rawActivity, target + ":" + rawActivity, nil
}

// ResolveOperation resolves one canonical "<target>:<activity>" against active workspace services
// and public capability App entries while respecting token.VersionPins and failing closed on any mismatch.
func (r *FlatCatalogResolver) ResolveOperation(
	ctx context.Context,
	identity auth.ExecutionTokenIdentity,
	operation string,
) (ResolvedFlatOperation, error) {
	// Reject calls when the resolver is unconfigured.
	if r == nil {
		return ResolvedFlatOperation{}, ErrFlatCatalogUnavailable
	}
	target, activity, canonical, err := ParseFlatOperation(operation)
	// Reject malformed or wildcard operation identifiers before touching storage.
	if err != nil {
		return ResolvedFlatOperation{}, err
	}
	// Defense-in-depth: enforce token allowlist containment inside the resolver itself before touching storage.
	if !identity.AllowsOperation(canonical) {
		return ResolvedFlatOperation{}, ErrTokenOperationForbidden
	}

	serviceMatch, serviceFound, serviceErr := r.resolveServiceTarget(ctx, target)
	// Propagate storage or ambiguity errors immediately rather than falling through to apps.
	if serviceErr != nil {
		return ResolvedFlatOperation{}, serviceErr
	}
	appMatch, appFound, appErr := r.resolveAppTarget(ctx, target)
	// Propagate app lookup errors immediately so corrupted state never silently shadows a service.
	if appErr != nil {
		return ResolvedFlatOperation{}, appErr
	}
	// Fail closed when both a workspace service and a capability app claim the same target slug.
	if serviceFound && appFound {
		return ResolvedFlatOperation{}, ErrFlatCatalogTargetAmbiguous
	}

	pin := strings.TrimSpace(identity.VersionPins[target])
	// Dispatch target lookup strictly to the unique matched kind (service or capability app).
	if serviceFound {
		return r.resolveServiceOperation(ctx, serviceMatch, target, activity, canonical, pin)
	}
	// Resolve public manifest entries when the target uniquely matches a deployed capability App.
	if appFound {
		return r.resolveAppOperation(appMatch, target, activity, canonical, pin)
	}
	return ResolvedFlatOperation{}, ErrFlatCatalogOperationNotFound
}

// ProjectCatalog returns the deterministic, token-filtered GET /v1/catalog view of operations and events.
// Private/internal operations embedded in App manifests are never projected.
func (r *FlatCatalogResolver) ProjectCatalog(
	ctx context.Context,
	identity auth.ExecutionTokenIdentity,
) (CatalogResponse, error) {
	// Fail closed when the resolver is uninitialized.
	if r == nil {
		return CatalogResponse{}, ErrFlatCatalogUnavailable
	}
	response := CatalogResponse{
		SchemaVersion: flatCatalogSchemaVersion,
		Operations:    []CatalogOperationDescriptor{},
		Events:        []CatalogEventDescriptor{},
		Transports:    sortedCopy(identity.AllowedTransports),
	}

	opTargets := collectFlatOperationTargets(identity.AllowedOperations)
	// Project operations only for targets referenced by the token's allowlist to avoid scanning unrelated workspace objects.
	if len(opTargets) > 0 {
		ops, err := r.projectAllowedOperations(ctx, identity, opTargets)
		// Abort catalog projection rather than returning a partial operation list on store failure.
		if err != nil {
			return CatalogResponse{}, err
		}
		response.Operations = ops
	}

	eventTargets := collectFlatEventServiceTargets(identity.AllowedEvents)
	// Project inbound webhook events only for service targets referenced by the token's event grants.
	if len(eventTargets) > 0 {
		events, err := r.projectAllowedEvents(ctx, identity, eventTargets)
		// Abort catalog projection rather than returning a partial event list on store failure.
		if err != nil {
			return CatalogResponse{}, err
		}
		response.Events = events
	}

	return response, nil
}

// projectAllowedOperations loads matching workspace services and public capability App entries,
// strictly filtering every candidate through identity.AllowsOperation and sorting ascending by operation.
func (r *FlatCatalogResolver) projectAllowedOperations(
	ctx context.Context,
	identity auth.ExecutionTokenIdentity,
	targets map[string]struct{},
) ([]CatalogOperationDescriptor, error) {
	services, err := r.listWorkspaceServices(ctx)
	// Abort projection when workspace service lookup fails.
	if err != nil {
		return nil, err
	}
	apps, err := r.listCapabilityApps(ctx, targets)
	// Abort projection when capability App lookup fails.
	if err != nil {
		return nil, err
	}

	byOp := make(map[string]CatalogOperationDescriptor)
	sortedTargets := sortedMapKeys(targets)

	for _, target := range sortedTargets {
		svc, svcFound, svcErr := matchWorkspaceServiceByTarget(services, target)
		// Fail closed on ambiguous service aliases rather than merging unrelated services.
		if svcErr != nil {
			return nil, svcErr
		}
		appSnap, appFound, appErr := matchCapabilityAppByTarget(apps, target)
		// Fail closed on ambiguous app slugs.
		if appErr != nil {
			return nil, appErr
		}
		// Reject target collisions between a service and an app fail-closed.
		if svcFound && appFound {
			return nil, ErrFlatCatalogTargetAmbiguous
		}

		pin := strings.TrimSpace(identity.VersionPins[target])
		// Project native operations when the target resolves to an active workspace service.
		if svcFound {
			descs, err := r.projectServiceOperations(ctx, svc, target, pin, identity)
			// Propagate storage errors without silently dropping an authorized service.
			if err != nil {
				return nil, err
			}
			for _, d := range descs {
				byOp[d.Operation] = d
			}
			continue
		}
		// Project strictly public manifest entries when the target resolves to a deployed capability App.
		if appFound {
			descs, err := r.projectAppOperations(appSnap, target, pin, identity)
			// Propagate unexpected errors without silently dropping an authorized capability app.
			if err != nil {
				return nil, err
			}
			for _, d := range descs {
				byOp[d.Operation] = d
			}
		}
	}

	out := make([]CatalogOperationDescriptor, 0, len(byOp))
	for _, d := range byOp {
		out = append(out, d)
	}
	// Deterministic lexicographical ordering keeps GET /v1/catalog and fused-cli sync diffs stable.
	sort.Slice(out, func(i, j int) bool {
		return out[i].Operation < out[j].Operation
	})
	return out, nil
}

// projectServiceOperations projects all contract endpoints for one resolved service version that satisfy identity.AllowsOperation.
func (r *FlatCatalogResolver) projectServiceOperations(
	ctx context.Context,
	svc store.WorkspaceService,
	target, pin string,
	identity auth.ExecutionTokenIdentity,
) ([]CatalogOperationDescriptor, error) {
	version, err := r.resolveWorkspaceServiceVersion(ctx, svc.ServiceID, pin)
	// Omit targets whose pinned version is absent from catalog projection rather than leaking unpinned versions.
	if errors.Is(err, ErrFlatCatalogVersionNotFound) {
		return nil, nil
	}
	// Propagate database or resolver errors fail-closed.
	if err != nil {
		return nil, err
	}
	// Without a contract snapshot store, no native service schemas can be projected.
	if r.contractStore == nil {
		return nil, nil
	}
	endpoints, err := r.contractStore.ListServiceContractOperations(ctx, svc.ServiceID, version.ServiceVersionID)
	// Missing snapshot yields zero operations rather than guessing from unverified sources.
	if errors.Is(err, store.ErrServiceContractSnapshotNotFound) {
		return nil, nil
	}
	// Propagate unexpected contract read failures rather than serving an incomplete catalog.
	if err != nil {
		return nil, fmt.Errorf("list service contract operations: %w", err)
	}

	out := make([]CatalogOperationDescriptor, 0, len(endpoints))
	for _, ep := range endpoints {
		opKey := target + ":" + ep.Name
		// Enforce the token's exact allowlist so ungranted or private operations never appear in /v1/catalog.
		if !identity.AllowsOperation(opKey) {
			continue
		}
		inputSchema, inputOptional := buildEndpointInputSchema(ep)
		out = append(out, CatalogOperationDescriptor{
			Operation:     opKey,
			Kind:          string(FlatCatalogKindService),
			Target:        target,
			Version:       version.Version,
			Description:   strings.TrimSpace(ep.Description),
			Idempotency:   defaultServiceIdempotency(ep.Method),
			InputSchema:   inputSchema,
			OutputSchema:  buildEndpointOutputSchema(ep),
			InputOptional: inputOptional,
		})
	}
	return out, nil
}

// projectAppOperations projects ONLY public manifest entries for one resolved capability App version.
func (r *FlatCatalogResolver) projectAppOperations(
	appSnap CapabilityAppSnapshot,
	target, pin string,
	identity auth.ExecutionTokenIdentity,
) ([]CatalogOperationDescriptor, error) {
	version, err := selectCapabilityAppVersion(appSnap.Versions, pin)
	// Omit apps whose pinned version is absent rather than falling back to another version.
	if errors.Is(err, ErrFlatCatalogVersionNotFound) {
		return nil, nil
	}
	// Surface unexpected selection failures fail-closed.
	if err != nil {
		return nil, err
	}
	// Apps without an attached immutable bundle expose no public capability entries.
	if version.Bundle == nil {
		return nil, nil
	}
	entries, err := parsePublicCapabilityManifest(version.Bundle.Manifest)
	// Corrupt or invalid manifests fail closed by exposing zero entries in catalog projection.
	if err != nil {
		return nil, nil
	}

	out := make([]CatalogOperationDescriptor, 0, len(entries))
	for _, entry := range entries {
		opKey := target + ":" + entry.Name
		// Expose only entries explicitly authorized by the presenting token.
		if !identity.AllowsOperation(opKey) {
			continue
		}
		out = append(out, CatalogOperationDescriptor{
			Operation:     opKey,
			Kind:          string(FlatCatalogKindApp),
			Target:        target,
			Version:       version.Version,
			Description:   entry.Description,
			Idempotency:   entry.Idempotency,
			InputSchema:   entry.InputSchema,
			OutputSchema:  entry.OutputSchema,
			InputOptional: entry.InputOptional,
		})
	}
	return out, nil
}

// projectAllowedEvents projects service webhook events visible to identity.AllowsEvent sorted ascending by event name.
func (r *FlatCatalogResolver) projectAllowedEvents(
	ctx context.Context,
	identity auth.ExecutionTokenIdentity,
	serviceTargets map[string]struct{},
) ([]CatalogEventDescriptor, error) {
	services, err := r.listWorkspaceServices(ctx)
	// Abort event projection if workspace services cannot be loaded.
	if err != nil {
		return nil, err
	}
	// Without a contract webhook store, no provider webhook schemas can be projected.
	if r.webhookBatch == nil {
		return []CatalogEventDescriptor{}, nil
	}

	type resolvedWebhookTarget struct {
		target      string
		serviceID   uuid.UUID
		versionID   uuid.UUID
		webhookList []string
	}
	selections := make([]store.ServiceContractWebhookSelection, 0, len(serviceTargets))
	metaByIndex := make(map[int]resolvedWebhookTarget, len(serviceTargets))

	for _, target := range sortedMapKeys(serviceTargets) {
		svc, found, matchErr := matchWorkspaceServiceByTarget(services, target)
		// Fail closed on ambiguous service references.
		if matchErr != nil {
			return nil, matchErr
		}
		// Skip unknown services without leaking workspace membership.
		if !found {
			continue
		}
		pin := strings.TrimSpace(identity.VersionPins[target])
		version, verErr := r.resolveWorkspaceServiceVersion(ctx, svc.ServiceID, pin)
		// Skip services whose pinned version is absent rather than leaking unpinned event schemas.
		if errors.Is(verErr, ErrFlatCatalogVersionNotFound) {
			continue
		}
		// Propagate version store errors fail-closed.
		if verErr != nil {
			return nil, verErr
		}
		webhookNames, hookErr := r.loadServiceWebhookLabels(ctx, identity, svc.ServiceID, target, svc.ServiceSlug)
		// Propagate webhook registration lookup errors fail-closed instead of inventing a default webhook slot.
		if hookErr != nil {
			return nil, hookErr
		}
		// Skip services whose caller token has no bound webhook bucket or matching bucket webhook slots.
		if len(webhookNames) == 0 {
			continue
		}
		idx := len(selections)
		selections = append(selections, store.ServiceContractWebhookSelection{
			SelectionIndex:   idx,
			ServiceID:        svc.ServiceID,
			ServiceVersionID: version.ServiceVersionID,
			SelectAll:        true,
		})
		metaByIndex[idx] = resolvedWebhookTarget{
			target:      target,
			serviceID:   svc.ServiceID,
			versionID:   version.ServiceVersionID,
			webhookList: webhookNames,
		}
	}

	// Skip the batch webhook query when no eligible services matched.
	if len(selections) == 0 {
		return []CatalogEventDescriptor{}, nil
	}
	matches, err := r.webhookBatch.ListServiceContractWebhooksForSelections(ctx, selections)
	// Abort event catalog projection on batch contract read errors.
	if err != nil {
		return nil, fmt.Errorf("list service contract webhooks: %w", err)
	}

	byEvent := make(map[string]CatalogEventDescriptor)
	for _, m := range matches {
		meta, ok := metaByIndex[m.SelectionIndex]
		// Ignore defensive index mismatches.
		if !ok {
			continue
		}
		payloadSchema := buildWebhookPayloadSchema(m.Webhook)
		for _, hookLabel := range meta.webhookList {
			eventKey := meta.target + ":" + m.Webhook.Name
			webhookName := hookLabel
			// Disambiguate non-default named webhooks using "<service>/<webhook_name>:<event>".
			if hookLabel != "" && hookLabel != messaging.DefaultBucketWebhookName {
				eventKey = meta.target + "/" + hookLabel + ":" + m.Webhook.Name
			}
			// Emit only events strictly permitted by the presenting token's event allowlist.
			if !identity.AllowsEvent(eventKey) {
				continue
			}
			byEvent[eventKey] = CatalogEventDescriptor{
				Event:         eventKey,
				Service:       meta.target,
				WebhookName:   webhookName,
				Description:   strings.TrimSpace(m.Webhook.Description),
				PayloadSchema: payloadSchema,
			}
		}
	}

	out := make([]CatalogEventDescriptor, 0, len(byEvent))
	for _, ev := range byEvent {
		out = append(out, ev)
	}
	// Deterministic lexicographical ordering keeps catalog output stable across runs.
	sort.Slice(out, func(i, j int) bool {
		return out[i].Event < out[j].Event
	})
	return out, nil
}

// loadServiceWebhookLabels resolves normalized named webhooks for serviceID strictly from the
// caller token's bound webhook bucket (WebhookBuckets[service] -> DefaultBucketID) in fused_bucket_webhooks.
func (r *FlatCatalogResolver) loadServiceWebhookLabels(
	ctx context.Context,
	identity auth.ExecutionTokenIdentity,
	serviceID uuid.UUID,
	target, serviceSlug string,
) ([]string, error) {
	bucketID, err := resolveTokenWebhookBucket(identity, serviceID, target, serviceSlug)
	// Fail closed on conflicting webhook bucket bindings across UUID and slug aliases.
	if err != nil {
		return nil, err
	}
	// Tokens without a bound webhook bucket for this service cannot receive events from any bucket webhook.
	if bucketID == uuid.Nil {
		// Preserve default slot projection only when no bucket webhook repository is wired in minimal tests.
		if r.webhookRepo == nil {
			return []string{messaging.DefaultBucketWebhookName}, nil
		}
		return nil, nil
	}
	// Default to the canonical unnamed/default webhook slot when no bucket webhook repository is wired.
	if r.webhookRepo == nil {
		return []string{messaging.DefaultBucketWebhookName}, nil
	}
	regs, err := r.webhookRepo.ListBucketWebhooks(ctx, bucketID)
	// A deleted or nonexistent bound bucket exposes zero webhooks rather than failing unrelated services.
	if errors.Is(err, store.ErrBucketNotFound) {
		return nil, nil
	}
	// Fail closed on bucket webhook repository outages rather than masking failures with an assumed default slot.
	if err != nil {
		return nil, fmt.Errorf("list bucket webhooks: %w", err)
	}
	seen := make(map[string]struct{})
	labels := make([]string, 0)
	for _, reg := range regs {
		// Isolate catalog event discovery strictly to webhooks registered for this service inside the bound bucket.
		if reg.ServiceID != serviceID {
			continue
		}
		label := strings.ToLower(strings.TrimSpace(reg.Name))
		// Normalize blank registration names to the canonical default webhook name.
		if label == "" {
			label = messaging.DefaultBucketWebhookName
		}
		// Deduplicate webhook names cleanly.
		if _, dup := seen[label]; dup {
			continue
		}
		seen[label] = struct{}{}
		labels = append(labels, label)
	}
	// Fall back to the canonical default webhook name only when zero bucket webhook rows exist for this service.
	if len(labels) == 0 {
		return []string{messaging.DefaultBucketWebhookName}, nil
	}
	sort.Strings(labels)
	return labels, nil
}

// resolveTokenWebhookBucket resolves the caller token's single bound webhook bucket for one service
// strictly from WebhookBuckets -> DefaultBucketID (never ServiceBuckets), failing closed on alias conflicts.
func resolveTokenWebhookBucket(
	identity auth.ExecutionTokenIdentity,
	serviceID uuid.UUID,
	target, serviceSlug string,
) (uuid.UUID, error) {
	// Require a concrete non-nil service identity before inspecting per-service webhook overrides.
	if serviceID == uuid.Nil {
		return uuid.Nil, nil
	}
	idKey := strings.ToLower(serviceID.String())
	targetKey := strings.ToLower(strings.TrimSpace(target))
	rawSlugKey := strings.ToLower(strings.TrimSpace(serviceSlug))
	var bareSlugKey string
	// Derive the bare service slug alias when the workspace stores a provider-qualified "@provider/<slug>" slug.
	if strings.HasPrefix(rawSlugKey, "@") {
		// Accept non-empty single-slash suffixes so bare webhook_buckets keys match scoped targets cleanly.
		if _, bare, hasSlash := strings.Cut(rawSlugKey, "/"); hasSlash && bare != "" && !strings.Contains(bare, "/") {
			bareSlugKey = bare
		}
	}

	var matched uuid.UUID
	hasMatch := false
	for rawKey, bktID := range identity.WebhookBuckets {
		key := strings.ToLower(strings.TrimSpace(rawKey))
		// Match exact service UUID, canonical flat target slug, provider-qualified raw slug, or bare suffix alias.
		if key != idKey &&
			(targetKey == "" || key != targetKey) &&
			(rawSlugKey == "" || key != rawSlugKey) &&
			(bareSlugKey == "" || key != bareSlugKey) {
			continue
		}
		// Reject nil bucket IDs or contradictory alias overrides deterministically.
		if bktID == uuid.Nil || (hasMatch && matched != bktID) {
			return uuid.Nil, ErrFlatCatalogTargetAmbiguous
		}
		matched = bktID
		hasMatch = true
	}
	// Explicit per-service webhook_buckets override takes precedence over default_bucket_id.
	if hasMatch {
		return matched, nil
	}
	// Fall back to default_bucket_id only when no per-service webhook bucket override applies.
	if identity.DefaultBucketID != nil && *identity.DefaultBucketID != uuid.Nil {
		return *identity.DefaultBucketID, nil
	}
	return uuid.Nil, nil
}

// resolveServiceTarget locates a unique active workspace service matching target.
func (r *FlatCatalogResolver) resolveServiceTarget(ctx context.Context, target string) (store.WorkspaceService, bool, error) {
	services, err := r.listWorkspaceServices(ctx)
	// Surface workspace store failures before matching targets.
	if err != nil {
		return store.WorkspaceService{}, false, err
	}
	return matchWorkspaceServiceByTarget(services, target)
}

// resolveAppTarget locates a unique deployed capability App matching target without loading unrelated families.
func (r *FlatCatalogResolver) resolveAppTarget(ctx context.Context, target string) (CapabilityAppSnapshot, bool, error) {
	apps, err := r.listCapabilityApps(ctx, map[string]struct{}{target: {}})
	// Surface capability app catalog read failures fail-closed.
	if err != nil {
		return CapabilityAppSnapshot{}, false, err
	}
	return matchCapabilityAppByTarget(apps, target)
}

// resolveServiceOperation loads the pinned service version metadata and exact contract endpoint.
func (r *FlatCatalogResolver) resolveServiceOperation(
	ctx context.Context,
	svc store.WorkspaceService,
	target, activity, canonical, pin string,
) (ResolvedFlatOperation, error) {
	// Require contract snapshot persistence before dispatching native service operations.
	if r.contractStore == nil {
		return ResolvedFlatOperation{}, ErrFlatCatalogUnavailable
	}
	version, err := r.resolveWorkspaceServiceVersion(ctx, svc.ServiceID, pin)
	// Fail closed when no enabled service version satisfies the pin.
	if err != nil {
		return ResolvedFlatOperation{}, err
	}
	metadata, err := r.contractStore.GetServiceContractMetadata(ctx, svc.ServiceID, version.ServiceVersionID)
	// Missing service metadata prevents safe URL/auth construction.
	if errors.Is(err, store.ErrServiceContractSnapshotNotFound) || metadata == nil {
		return ResolvedFlatOperation{}, ErrFlatCatalogOperationNotFound
	}
	// Propagate database failures distinctly from missing contract rows.
	if err != nil {
		return ResolvedFlatOperation{}, fmt.Errorf("load service contract metadata: %w", err)
	}
	// Overlay workspace-local execution policy overrides (including after_hooks) fail-closed so PII hooks are never bypassed.
	if r.policyStore != nil && metadata != nil {
		override, policyErr := r.policyStore.GetEffectiveWorkspaceExecutionPolicyOverride(ctx, svc.ServiceID, version.ServiceVersionID)
		// Abort resolution on policy read errors rather than serving raw responses without configured PII hooks.
		if policyErr != nil {
			return ResolvedFlatOperation{}, fmt.Errorf("load workspace execution policy override: %w", policyErr)
		}
		metadata = mergeExecutionPolicyOverride(metadata, override)
	}
	endpoint, err := r.contractStore.GetServiceContractEndpointByName(ctx, svc.ServiceID, version.ServiceVersionID, activity)
	// Unknown endpoints fail closed without fuzzy matching or Registry fallbacks.
	if errors.Is(err, store.ErrServiceContractEndpointNotFound) || endpoint == nil {
		return ResolvedFlatOperation{}, ErrFlatCatalogOperationNotFound
	}
	// Propagate endpoint query failures fail-closed.
	if err != nil {
		return ResolvedFlatOperation{}, fmt.Errorf("load service contract endpoint: %w", err)
	}

	inputSchema, inputOptional := buildEndpointInputSchema(*endpoint)
	return ResolvedFlatOperation{
		Operation:        canonical,
		Kind:             FlatCatalogKindService,
		Target:           target,
		Activity:         activity,
		Version:          version.Version,
		Description:      strings.TrimSpace(endpoint.Description),
		Idempotency:      defaultServiceIdempotency(endpoint.Method),
		InputSchema:      inputSchema,
		OutputSchema:     buildEndpointOutputSchema(*endpoint),
		InputOptional:    inputOptional,
		ServiceID:        svc.ServiceID,
		ServiceVersionID: version.ServiceVersionID,
		ServiceSlug:      normalizeRawServiceSlug(svc.ServiceSlug, target),
		ServiceMetadata:  metadata,
		Endpoint:         endpoint,
	}, nil
}

// resolveAppOperation resolves one public capability function from the pinned or highest active App version.
func (r *FlatCatalogResolver) resolveAppOperation(
	appSnap CapabilityAppSnapshot,
	target, activity, canonical, pin string,
) (ResolvedFlatOperation, error) {
	version, err := selectCapabilityAppVersion(appSnap.Versions, pin)
	// Fail closed when no active version matches the token's version pin.
	if err != nil {
		return ResolvedFlatOperation{}, err
	}
	// Fail closed when the selected app version has no attached immutable bundle.
	if version.Bundle == nil {
		return ResolvedFlatOperation{}, ErrFlatCatalogOperationNotFound
	}
	entries, err := parsePublicCapabilityManifest(version.Bundle.Manifest)
	// Fail closed on corrupt manifests instead of exposing unverified operations.
	if err != nil {
		return ResolvedFlatOperation{}, ErrFlatCatalogOperationNotFound
	}
	for _, entry := range entries {
		// Match ONLY explicitly exported public manifest entries; private internal operations are never addressable here.
		if entry.Name != activity {
			continue
		}
		return ResolvedFlatOperation{
			Operation:     canonical,
			Kind:          FlatCatalogKindApp,
			Target:        target,
			Activity:      activity,
			Version:       version.Version,
			Description:   entry.Description,
			Idempotency:   entry.Idempotency,
			InputSchema:   entry.InputSchema,
			OutputSchema:  entry.OutputSchema,
			InputOptional: entry.InputOptional,
			AppFamilyID:   appSnap.AppFamilyID,
			AppID:         version.AppID,
			AppSlug:       target,
			EntryName:     entry.Name,
			Bundle:        version.Bundle,
			ManifestRaw:   append(json.RawMessage(nil), version.Bundle.Manifest...),
		}, nil
	}
	return ResolvedFlatOperation{}, ErrFlatCatalogOperationNotFound
}

// resolveWorkspaceServiceVersion selects the enabled workspace service version matching pin (major, exact, or latest).
func (r *FlatCatalogResolver) resolveWorkspaceServiceVersion(
	ctx context.Context,
	serviceID uuid.UUID,
	pin string,
) (store.WorkspaceServiceVersion, error) {
	// Guard against missing workspace store.
	if r.workspaceStore == nil {
		return store.WorkspaceServiceVersion{}, ErrFlatCatalogUnavailable
	}
	grouped, err := r.workspaceStore.ListWorkspaceServiceVersionsForServices(ctx, []uuid.UUID{serviceID})
	// Propagate version lookup failures fail-closed.
	if err != nil {
		return store.WorkspaceServiceVersion{}, fmt.Errorf("list workspace service versions: %w", err)
	}
	return selectWorkspaceServiceVersion(grouped[serviceID], pin)
}

// listWorkspaceServices loads active workspace services from the configured workspace store.
func (r *FlatCatalogResolver) listWorkspaceServices(ctx context.Context) ([]store.WorkspaceService, error) {
	// Return empty slice when no workspace service store is wired (e.g. app-only unit tests).
	if r.workspaceStore == nil {
		return nil, nil
	}
	return r.workspaceStore.ListWorkspaceServices(ctx, nil)
}

// listCapabilityApps loads deployed capability Apps via CapabilityAppCatalogStore or standard AppFamily/Bundle repositories.
// When targetFilter is non-empty, unrelated capability app families are skipped before loading versions or bundles.
func (r *FlatCatalogResolver) listCapabilityApps(ctx context.Context, targetFilter map[string]struct{}) ([]CapabilityAppSnapshot, error) {
	// Prefer dedicated capability catalog store when provided.
	if r.appCatalog != nil {
		apps, err := r.appCatalog.ListCapabilityApps(ctx)
		// Propagate capability catalog errors fail-closed.
		if err != nil {
			return nil, err
		}
		// Return all loaded apps when no target filter was requested.
		if len(targetFilter) == 0 {
			return apps, nil
		}
		filtered := make([]CapabilityAppSnapshot, 0, len(apps))
		for _, app := range apps {
			// Retain only capability apps whose canonical slug matches the caller's target filter.
			if _, wanted := targetFilter[strings.ToLower(strings.TrimSpace(app.Slug))]; wanted {
				filtered = append(filtered, app)
			}
		}
		return filtered, nil
	}
	// Skip database family scan when account identity or app/bundle repositories are unavailable.
	if r.appFamilies == nil || r.bundles == nil || r.accountID == uuid.Nil {
		return nil, nil
	}
	families, _, err := r.appFamilies.ListAppFamilies(ctx, r.accountID, string(store.AppKindUnifiedApp), maxCapabilityFamilyPage, 0)
	// Propagate family query failures fail-closed.
	if err != nil {
		return nil, fmt.Errorf("list capability app families: %w", err)
	}
	snapshots := make([]CapabilityAppSnapshot, 0, len(families))
	for _, family := range families {
		// Archived capability families are never resolvable at runtime.
		if family.ArchivedAt != nil {
			continue
		}
		slug := strings.ToLower(strings.TrimSpace(family.CanonicalName))
		// Skip families lacking a valid flat-catalog target slug.
		if !isValidFlatTarget(slug) {
			continue
		}
		// Skip unrelated families before querying versions and bundles to avoid N+1 database reads.
		if len(targetFilter) > 0 {
			// Filter strictly by canonical lowercase target slug.
			if _, wanted := targetFilter[slug]; !wanted {
				continue
			}
		}
		apps, err := r.appFamilies.ListApps(ctx, family.AppFamilyID)
		// Propagate version listing failures rather than skipping an active capability family.
		if err != nil {
			return nil, fmt.Errorf("list capability app versions: %w", err)
		}
		versions := make([]CapabilityAppVersionSnapshot, 0, len(apps))
		for _, app := range apps {
			// Admit only runnable active or deprecated versions; deactivated and building versions fail closed.
			if app.Status != store.AppStatusActive && app.Status != store.AppStatusDeprecated {
				continue
			}
			bundle, bundleErr := r.bundles.GetUnifiedAppBundle(ctx, app.AppID)
			// Versions lacking an immutable attached bundle cannot execute or project schemas.
			if errors.Is(bundleErr, store.ErrUnifiedAppBundleNotFound) || bundle == nil {
				continue
			}
			// Propagate bundle storage errors rather than silently omitting an active capability version.
			if bundleErr != nil {
				return nil, fmt.Errorf("load capability app bundle: %w", bundleErr)
			}
			versions = append(versions, CapabilityAppVersionSnapshot{
				AppID:     app.AppID,
				Version:   app.Version,
				Status:    app.Status,
				CreatedAt: app.CreatedAt,
				Bundle:    bundle,
			})
		}
		// Include only families with at least one runnable version.
		if len(versions) > 0 {
			var ownerTeamID *uuid.UUID
			// Preserve optional team ownership so Execution Grants can gate team-owned Capability Apps.
			if family.OwnerTeamID != uuid.Nil {
				copied := family.OwnerTeamID
				ownerTeamID = &copied
			}
			snapshots = append(snapshots, CapabilityAppSnapshot{
				AppFamilyID: family.AppFamilyID,
				Slug:        slug,
				OwnerTeamID: ownerTeamID,
				Versions:    versions,
			})
		}
	}
	return snapshots, nil
}

// matchWorkspaceServiceByTarget matches a lowercase target slug against workspace services with exact-slug precedence
// and unambiguous "@provider/<slug>" suffix matching, failing closed on collisions.
func matchWorkspaceServiceByTarget(services []store.WorkspaceService, target string) (store.WorkspaceService, bool, error) {
	var exactMatches []store.WorkspaceService
	var suffixMatches []store.WorkspaceService
	for _, svc := range services {
		slug := strings.ToLower(strings.TrimSpace(svc.ServiceSlug))
		// Ignore rows lacking a canonical slug; display names can never impersonate a catalog target.
		if slug == "" {
			continue
		}
		// Exact lowercase slug match always takes top priority.
		if slug == target {
			exactMatches = append(exactMatches, svc)
			continue
		}
		// Qualified "@provider/<slug>" services match bare "<slug>" only when unambiguous.
		if strings.HasPrefix(slug, "@") {
			// Extract the bare suffix after '/' and compare strictly against the requested target.
			if _, bare, ok := strings.Cut(slug, "/"); ok && bare == target {
				suffixMatches = append(suffixMatches, svc)
			}
		}
	}
	// Resolve exact matches before falling back to bare-suffix matches.
	if len(exactMatches) == 1 {
		return exactMatches[0], true, nil
	}
	// Multiple services claiming the same exact slug fail closed as ambiguous.
	if len(exactMatches) > 1 {
		return store.WorkspaceService{}, false, ErrFlatCatalogTargetAmbiguous
	}
	// Admit a bare suffix match only when uniquely resolved across all active services.
	if len(suffixMatches) == 1 {
		return suffixMatches[0], true, nil
	}
	// Multiple "@provider/<slug>" services sharing one bare slug fail closed rather than guessing.
	if len(suffixMatches) > 1 {
		return store.WorkspaceService{}, false, ErrFlatCatalogTargetAmbiguous
	}
	return store.WorkspaceService{}, false, nil
}

// matchCapabilityAppByTarget resolves a unique capability App snapshot by canonical lowercase slug.
func matchCapabilityAppByTarget(apps []CapabilityAppSnapshot, target string) (CapabilityAppSnapshot, bool, error) {
	var matches []CapabilityAppSnapshot
	for _, app := range apps {
		// Compare canonical lowercase slugs strictly.
		if strings.ToLower(strings.TrimSpace(app.Slug)) == target {
			matches = append(matches, app)
		}
	}
	// Admit only a single unique capability App target.
	if len(matches) == 1 {
		return matches[0], true, nil
	}
	// Multiple apps sharing one slug fail closed as ambiguous.
	if len(matches) > 1 {
		return CapabilityAppSnapshot{}, false, ErrFlatCatalogTargetAmbiguous
	}
	return CapabilityAppSnapshot{}, false, nil
}

// selectWorkspaceServiceVersion picks the enabled version matching pin ("" for latest, "1" for highest 1.x.y, "1.0.0" for exact).
func selectWorkspaceServiceVersion(versions []store.WorkspaceServiceVersion, pin string) (store.WorkspaceServiceVersion, error) {
	candidates := make([]store.WorkspaceServiceVersion, 0, len(versions))
	for _, v := range versions {
		// Exclude deprecated, disabled, or removed service versions so revoked specs never execute.
		if !isEnabledWorkspaceServiceVersion(v.Status) {
			continue
		}
		// Apply exact or major version pin filtering before choosing the winner.
		if !versionMatchesPin(v.Version, pin) {
			continue
		}
		candidates = append(candidates, v)
	}
	// Fail closed when zero enabled versions match the requested pin.
	if len(candidates) == 0 {
		return store.WorkspaceServiceVersion{}, ErrFlatCatalogVersionNotFound
	}
	sort.Slice(candidates, func(i, j int) bool {
		return compareVersionPreference(
			candidates[i].Version, candidates[i].EnabledAt, candidates[i].ID.String(),
			candidates[j].Version, candidates[j].EnabledAt, candidates[j].ID.String(),
		)
	})
	return candidates[0], nil
}

// selectCapabilityAppVersion picks the runnable capability App version matching pin ("" for latest, "1" for highest 1.x.y, "1.0.0" for exact).
func selectCapabilityAppVersion(versions []CapabilityAppVersionSnapshot, pin string) (CapabilityAppVersionSnapshot, error) {
	candidates := make([]CapabilityAppVersionSnapshot, 0, len(versions))
	for _, v := range versions {
		// Admit only active or deprecated versions; deactivated/building versions fail closed.
		if v.Status != store.AppStatusActive && v.Status != store.AppStatusDeprecated {
			continue
		}
		// Enforce the token's version pin strictly.
		if !versionMatchesPin(v.Version, pin) {
			continue
		}
		candidates = append(candidates, v)
	}
	// Fail closed when no runnable app version satisfies the pin.
	if len(candidates) == 0 {
		return CapabilityAppVersionSnapshot{}, ErrFlatCatalogVersionNotFound
	}
	sort.Slice(candidates, func(i, j int) bool {
		// Prefer active versions over deprecated versions when both satisfy an unpinned or major-pinned selector.
		if candidates[i].Status != candidates[j].Status {
			return candidates[i].Status == store.AppStatusActive
		}
		return compareVersionPreference(
			candidates[i].Version, candidates[i].CreatedAt, candidates[i].AppID.String(),
			candidates[j].Version, candidates[j].CreatedAt, candidates[j].AppID.String(),
		)
	})
	return candidates[0], nil
}

// isEnabledWorkspaceServiceVersion returns true only for enabled workspace service version rows,
// including PostgreSQL's canonical "public" and "private" visibility statuses while rejecting
// deprecated, disabled, removed, and unknown statuses fail-closed.
func isEnabledWorkspaceServiceVersion(status string) bool {
	// Normalize workspace version status and admit only enabled/public/private rows fail-closed.
	switch strings.ToLower(strings.TrimSpace(status)) {
	// Blank status appears in in-memory fixtures; PostgreSQL rows use "public" or "private" when enabled.
	case "", "active", "enabled", "public", "private":
		return true
	default:
		return false
	}
}

// parsedSemver stores numeric components extracted from a major.minor.patch version string.
type parsedSemver struct {
	major int
	minor int
	patch int
	pre   string
	valid bool
}

// parseSemver parses optional leading "v" plus major.minor.patch with optional prerelease/build suffix.
func parseSemver(raw string) parsedSemver {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.TrimPrefix(trimmed, "v")
	trimmed = strings.TrimPrefix(trimmed, "V")
	// Strip optional build metadata (+...) before comparing semantic versions.
	core, _, _ := strings.Cut(trimmed, "+")
	core, pre, _ := strings.Cut(core, "-")
	parts := strings.Split(core, ".")
	// Require canonical 3-part major.minor.patch semver for numeric comparison.
	if len(parts) != 3 {
		return parsedSemver{}
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	patch, err3 := strconv.Atoi(parts[2])
	// Reject negative or non-numeric components.
	if err1 != nil || err2 != nil || err3 != nil || major < 0 || minor < 0 || patch < 0 {
		return parsedSemver{}
	}
	return parsedSemver{major: major, minor: minor, patch: patch, pre: pre, valid: true}
}

// versionMatchesPin reports whether candidateVersion satisfies pin ("" = any, "1" = major 1, "1.0.0" = exact).
func versionMatchesPin(candidateVersion, pin string) bool {
	trimmedPin := strings.TrimSpace(pin)
	// Empty pin permits any enabled version so caller gets the latest enabled version.
	if trimmedPin == "" {
		return true
	}
	normCandidate := strings.TrimPrefix(strings.TrimSpace(candidateVersion), "v")
	// Major-only pin (no dot) requires exact major integer match on a valid semver candidate.
	if !strings.Contains(trimmedPin, ".") {
		wantMajor, err := strconv.Atoi(trimmedPin)
		// Malformed non-numeric major pins fail closed.
		if err != nil || wantMajor < 0 {
			return false
		}
		sv := parseSemver(normCandidate)
		return sv.valid && sv.major == wantMajor
	}
	// Exact pin requires identical normalized major.minor.patch (and matching prerelease if present).
	normPin := strings.TrimPrefix(trimmedPin, "v")
	// Fast-path exact string equality after stripping optional leading "v".
	if normCandidate == normPin {
		return true
	}
	candSV := parseSemver(normCandidate)
	pinSV := parseSemver(normPin)
	// Allow equivalent canonical numeric forms while never matching different prerelease tags.
	return candSV.valid && pinSV.valid &&
		candSV.major == pinSV.major && candSV.minor == pinSV.minor && candSV.patch == pinSV.patch &&
		candSV.pre == pinSV.pre
}

// compareVersionPreference orders higher semver versions first, breaking ties by timestamp DESC then ID DESC.
func compareVersionPreference(vA string, tsA time.Time, idA string, vB string, tsB time.Time, idB string) bool {
	svA := parseSemver(vA)
	svB := parseSemver(vB)
	// Compare valid semver versions numerically so 1.10.0 beats 1.9.0.
	if svA.valid && svB.valid {
		// Higher major version takes precedence first.
		if svA.major != svB.major {
			return svA.major > svB.major
		}
		// Higher minor version wins within the same major line.
		if svA.minor != svB.minor {
			return svA.minor > svB.minor
		}
		// Higher patch version wins within the same major.minor line.
		if svA.patch != svB.patch {
			return svA.patch > svB.patch
		}
		// Release versions outrank prerelease versions with identical major.minor.patch.
		if (svA.pre == "") != (svB.pre == "") {
			return svA.pre == ""
		}
		// Order distinct prerelease identifiers deterministically.
		if svA.pre != svB.pre {
			return svA.pre > svB.pre
		}
	}
	// Prefer valid semver versions over non-semver labels when mixing formats.
	if svA.valid != svB.valid {
		return svA.valid
	}
	// Break equal-version ties by newest activation/creation timestamp.
	if !tsA.Equal(tsB) {
		return tsA.After(tsB)
	}
	return idA > idB
}

// parsePublicCapabilityManifest extracts ONLY public capability entries from a sealed App manifest.
// Internal/private operations (selectedOperations, entry.operations, visibility=private/internal) are NEVER exposed.
func parsePublicCapabilityManifest(raw json.RawMessage) ([]CapabilityAppEntry, error) {
	// Reject empty or oversized manifests fail-closed before decoding JSON.
	if len(raw) == 0 || len(raw) > maxCapabilityManifestLen {
		return nil, errors.New("capability manifest is empty or oversized")
	}
	var doc map[string]json.RawMessage
	// Manifests must be plain JSON objects.
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		return nil, errors.New("capability manifest must be a JSON object")
	}
	schemaVersion, err := decodeManifestSchemaVersion(doc)
	// Enforce manifest schema version 1 fail-closed with zero legacy/draft fallbacks.
	if err != nil || schemaVersion != 1 {
		return nil, errors.New("unsupported capability manifest schema version")
	}

	// Clean-slate v1 Capability App manifests MUST explicitly declare `entries` with zero legacy single-entry fallback.
	entriesRaw, hasEntries := doc["entries"]
	// Fail closed when a manifest omits the v1 `entries` declaration instead of synthesizing a legacy "execute" entry.
	if !hasEntries {
		return nil, errors.New("capability manifest must declare entries")
	}
	return decodePublicManifestEntries(entriesRaw)
}

// decodeManifestSchemaVersion accepts either schemaVersion or schema_version == 1.
func decodeManifestSchemaVersion(doc map[string]json.RawMessage) (int, error) {
	raw := doc["schemaVersion"]
	// Support snake_case schema_version alongside camelCase schemaVersion.
	if len(raw) == 0 {
		raw = doc["schema_version"]
	}
	// Missing schema version fails closed.
	if len(raw) == 0 {
		return 0, errors.New("missing schemaVersion")
	}
	var v int
	// Reject non-integer schemaVersion values fail-closed.
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, err
	}
	return v, nil
}

// decodePublicManifestEntries parses `entries` from either a JSON array or a name-keyed JSON object,
// filtering out any private/internal entries and discarding internal operation lists.
func decodePublicManifestEntries(raw json.RawMessage) ([]CapabilityAppEntry, error) {
	trimmed := strings.TrimSpace(string(raw))
	// Reject null or non-collection entries declarations.
	if trimmed == "" || trimmed == "null" {
		return nil, errors.New("manifest entries cannot be null")
	}
	var rawObjects []struct {
		name string
		obj  map[string]json.RawMessage
	}
	// Support both array form (`[{ "name": "refundInvoice", ... }]`) and map form (`{ "refundInvoice": { ... } }`).
	if strings.HasPrefix(trimmed, "[") {
		var items []map[string]json.RawMessage
		// Require every array item to decode as a plain entry object.
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, errors.New("invalid manifest entries array")
		}
		for _, item := range items {
			rawObjects = append(rawObjects, struct {
				name string
				obj  map[string]json.RawMessage
			}{name: decodeOptionalManifestString(item["name"]), obj: item})
		}
	} else if strings.HasPrefix(trimmed, "{") {
		// Decode name-keyed manifest entries object in deterministic key order.
		var keyed map[string]map[string]json.RawMessage
		// Require every map entry to decode as a plain entry object.
		if err := json.Unmarshal(raw, &keyed); err != nil {
			return nil, errors.New("invalid manifest entries map")
		}
		for _, k := range sortedMapKeysAny(keyed) {
			obj := keyed[k]
			name := decodeOptionalManifestString(obj["name"])
			// Default omitted object entry name to its map key.
			if name == "" {
				name = k
			}
			rawObjects = append(rawObjects, struct {
				name string
				obj  map[string]json.RawMessage
			}{name: name, obj: obj})
		}
	} else {
		return nil, errors.New("manifest entries must be an array or object")
	}

	seen := make(map[string]struct{}, len(rawObjects))
	entries := make([]CapabilityAppEntry, 0, len(rawObjects))
	for _, item := range rawObjects {
		// Reject private or internal entries unconditionally so internal helpers are never exposed publicly.
		if isPrivateManifestEntry(item.obj) {
			continue
		}
		name := strings.TrimSpace(item.name)
		// Validate every public entry name against flat-catalog activity syntax.
		if !isValidFlatActivity(name) {
			return nil, errors.New("invalid public capability entry name")
		}
		// Reject duplicate entry names inside one app manifest.
		if _, dup := seen[name]; dup {
			return nil, errors.New("duplicate capability entry name")
		}
		seen[name] = struct{}{}

		inputSchema, err := decodeOptionalSchemaObject(item.obj["inputSchema"], item.obj["input_schema"])
		// Reject invalid entry input schema definitions fail-closed.
		if err != nil {
			return nil, err
		}
		outputSchema, err := decodeOptionalSchemaObject(item.obj["outputSchema"], item.obj["output_schema"])
		// Reject invalid entry output schema definitions fail-closed.
		if err != nil {
			return nil, err
		}
		inputOpt, err := decodeOptionalManifestBool(item.obj["inputOptional"], item.obj["input_optional"])
		// Reject non-boolean inputOptional flags fail-closed.
		if err != nil {
			return nil, err
		}
		// Derive input optionality from input schema required fields when not explicitly declared.
		if inputOpt == nil {
			inputOpt = schemaInputOptional(inputSchema)
		}
		entries = append(entries, CapabilityAppEntry{
			Name:          name,
			Description:   decodeOptionalManifestString(item.obj["description"]),
			Idempotency:   normalizeIdempotencyMode(decodeOptionalManifestString(item.obj["idempotency"])),
			InputSchema:   inputSchema,
			OutputSchema:  outputSchema,
			InputOptional: inputOpt,
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name < entries[j].Name
	})
	return entries, nil
}

// isPrivateManifestEntry reports whether an entry is explicitly marked private, internal, or non-public.
func isPrivateManifestEntry(obj map[string]json.RawMessage) bool {
	// Reject entries explicitly marked private or internal.
	if boolFlagTrue(obj["private"]) || boolFlagTrue(obj["internal"]) {
		return true
	}
	// Reject entries explicitly marked public: false.
	if raw, ok := obj["public"]; ok {
		var pub bool
		// Explicit public:false always hides the entry from external callers.
		if json.Unmarshal(raw, &pub) == nil && !pub {
			return true
		}
	}
	// Reject entries whose visibility is anything other than empty or "public".
	if vis := strings.ToLower(strings.TrimSpace(decodeOptionalManifestString(obj["visibility"]))); vis != "" && vis != "public" {
		return true
	}
	return false
}

// boolFlagTrue reports whether a raw JSON value decodes to boolean true.
func boolFlagTrue(raw json.RawMessage) bool {
	// Absent flags evaluate to false.
	if len(raw) == 0 {
		return false
	}
	var b bool
	return json.Unmarshal(raw, &b) == nil && b
}

// decodeOptionalManifestString decodes a JSON string field, returning empty string when absent or non-string.
func decodeOptionalManifestString(raw json.RawMessage) string {
	// Absent optional metadata strings default cleanly to empty.
	if len(raw) == 0 {
		return ""
	}
	var s string
	// Ignore non-string optional prose rather than panicking on unexpected types.
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return strings.TrimSpace(s)
}

// decodeOptionalManifestBool decodes an optional boolean pointer from camelCase or snake_case JSON fields.
func decodeOptionalManifestBool(primary, alternate json.RawMessage) (*bool, error) {
	raw := primary
	// Fall back to alternate key when primary is absent.
	if len(raw) == 0 {
		raw = alternate
	}
	// Preserve nil when the optional flag is omitted or explicit JSON null.
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return nil, nil
	}
	var b bool
	// Reject non-boolean values without truthy coercion.
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, errors.New("manifest boolean field is invalid")
	}
	return &b, nil
}

// decodeOptionalSchemaObject decodes an optional JSON Schema plain object from camelCase or snake_case fields.
func decodeOptionalSchemaObject(primary, alternate json.RawMessage) (map[string]any, error) {
	raw := primary
	// Fall back to alternate key when primary is absent.
	if len(raw) == 0 {
		raw = alternate
	}
	// Preserve nil when no schema object was supplied.
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return nil, nil
	}
	var obj map[string]any
	// Require a plain JSON object for JSON Schema declarations.
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, errors.New("manifest schema must be a JSON object")
	}
	return obj, nil
}

// normalizeIdempotencyMode returns one of the canonical runtime idempotency modes ("on", "off", "required").
func normalizeIdempotencyMode(raw string) string {
	// Admit only the three canonical runtime idempotency modes, defaulting omitted values to "on".
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "required":
		return "required"
	case "off":
		return "off"
	case "on":
		return "on"
	default:
		// Default capability entries to idempotency "on" so caller keys deduplicate safely.
		return "on"
	}
}

// defaultServiceIdempotency classifies safe read methods as "off" and mutating HTTP methods as "on".
func defaultServiceIdempotency(method string) string {
	// Safe read-only HTTP verbs do not require caller idempotency keys; mutating verbs enable idempotency.
	switch strings.ToUpper(strings.TrimSpace(method)) {
	case "GET", "HEAD", "OPTIONS":
		return "off"
	default:
		return "on"
	}
}

// buildEndpointInputSchema projects a service endpoint's parameters and request body into one flat JSON Schema object.
func buildEndpointInputSchema(ep fusedobject.Endpoint) (map[string]any, *bool) {
	properties := make(map[string]any, len(ep.Parameters)+1)
	required := make([]string, 0, len(ep.Parameters)+1)

	for _, param := range ep.Parameters {
		name := strings.TrimSpace(param.Name)
		// Skip unnamed parameters defensively.
		if name == "" {
			continue
		}
		propSchema := schemaFromParameter(param)
		// Preserve human-readable parameter descriptions in generated types and search_docs.
		if desc := strings.TrimSpace(param.Description); desc != "" {
			// Avoid overwriting an explicit description already embedded in the parameter's JSON Schema.
			if _, exists := propSchema["description"]; !exists {
				propSchema["description"] = desc
			}
		}
		properties[name] = propSchema
		// Mark required path/query/header parameters in the flat input schema.
		if param.Required {
			required = append(required, name)
		}
	}

	// Attach the primary request body contract under its payload parameter name (defaulting to "body").
	if ep.RequestContent != nil && len(ep.RequestContent.Representations) > 0 {
		bodyKey := strings.TrimSpace(ep.RequestContent.PayloadParameter)
		// Default unnamed request payloads to "body" matching Dispatcher parameter extraction.
		if bodyKey == "" {
			bodyKey = "body"
		}
		rep := selectPrimaryRequestRepresentation(ep.RequestContent)
		bodySchema := schemaFromContract(rep.Schema)
		// Supply a generic object schema when the request representation omitted a detailed schema.
		if bodySchema == nil {
			bodySchema = map[string]any{"type": "object"}
		}
		properties[bodyKey] = bodySchema
		// Include bodyKey in required properties only when the request contract mandates a payload.
		if ep.RequestContent.Required {
			required = append(required, bodyKey)
		}
	}

	sort.Strings(required)
	schema := map[string]any{
		"type":       "object",
		"properties": properties,
	}
	// Omit empty required arrays to keep generated schemas clean.
	if len(required) > 0 {
		schema["required"] = required
	}
	optional := len(required) == 0
	return schema, &optional
}

// buildEndpointOutputSchema extracts the primary 2xx JSON response schema for one service endpoint.
func buildEndpointOutputSchema(ep fusedobject.Endpoint) map[string]any {
	// Return nil when the endpoint declares no response contracts.
	if len(ep.Responses) == 0 {
		return nil
	}
	preferredStatuses := []string{"200", "201", "202"}
	for _, status := range preferredStatuses {
		// Prefer standard 200/201/202 success response schemas first.
		if resp, ok := ep.Responses[status]; ok {
			// Return the first preferred response carrying a valid schema object.
			if schema := responseJSONSchema(resp); schema != nil {
				return schema
			}
		}
	}
	// Fall back to any remaining 2xx response in deterministic key order.
	statuses := make([]string, 0, len(ep.Responses))
	for status := range ep.Responses {
		// Consider only 2xx success status codes as operation output schemas.
		if strings.HasPrefix(status, "2") {
			statuses = append(statuses, status)
		}
	}
	sort.Strings(statuses)
	for _, status := range statuses {
		// Return the first remaining 2xx response declaring a schema object.
		if schema := responseJSONSchema(ep.Responses[status]); schema != nil {
			return schema
		}
	}
	return nil
}

// buildWebhookPayloadSchema extracts a JSON Schema object describing a webhook event payload.
func buildWebhookPayloadSchema(wh fusedobject.Webhook) map[string]any {
	// Prefer the structured inbound operation contract when present.
	if wh.Contract != nil && wh.Contract.RequestContent != nil && len(wh.Contract.RequestContent.Representations) > 0 {
		rep := selectPrimaryRequestRepresentation(wh.Contract.RequestContent)
		// Return contract schema immediately when available.
		if schema := schemaFromContract(rep.Schema); schema != nil {
			return schema
		}
	}
	// Fall back to the projected webhook request body schema.
	if wh.RequestBody != nil {
		return schemaFromFusedSchema(*wh.RequestBody)
	}
	return nil
}

// selectPrimaryRequestRepresentation chooses the default or JSON request representation deterministically.
func selectPrimaryRequestRepresentation(rc *fusedobject.RequestContent) fusedobject.RequestRepresentation {
	// Prefer the declared default media type when present.
	if rc.DefaultMediaType != "" {
		for _, rep := range rc.Representations {
			// Match default media type case-insensitively per RFC 9110.
			if strings.EqualFold(rep.MediaType, rc.DefaultMediaType) {
				return rep
			}
		}
	}
	// Prefer JSON representations over form or raw encodings.
	for _, rep := range rc.Representations {
		// Select the first JSON representation for typed runtime generation.
		if rep.Serialization == fusedobject.RequestSerializationJSON || strings.Contains(strings.ToLower(rep.MediaType), "json") {
			return rep
		}
	}
	return rc.Representations[0]
}

// responseJSONSchema returns the schema map for the first JSON representation of a response contract.
func responseJSONSchema(resp fusedobject.ResponseContract) map[string]any {
	for _, rep := range resp.Representations {
		// Prefer explicit JSON media types before falling back to any other representation.
		if strings.Contains(strings.ToLower(rep.MediaType), "json") {
			// Return the first non-nil JSON representation schema.
			if schema := schemaFromContract(rep.Schema); schema != nil {
				return schema
			}
		}
	}
	for _, rep := range resp.Representations {
		// Fall back to the first non-JSON representation that still defines a structured schema.
		if schema := schemaFromContract(rep.Schema); schema != nil {
			return schema
		}
	}
	return nil
}

// schemaFromParameter converts one fusedobject.Parameter into a plain JSON Schema object.
func schemaFromParameter(param fusedobject.Parameter) map[string]any {
	// Use the canonical SchemaContract when available.
	if schema := schemaFromContract(param.Schema); schema != nil {
		return schema
	}
	// Fall back to scalar parameter type when no full schema contract is attached.
	paramType := strings.TrimSpace(param.Type)
	// Default untyped OpenAPI parameters to string matching JSON Schema conventions.
	if paramType == "" {
		paramType = "string"
	}
	return map[string]any{"type": paramType}
}

// schemaFromContract decodes a SchemaContract's raw JSON Schema or falls back to its projected Schema struct.
func schemaFromContract(contract *fusedobject.SchemaContract) map[string]any {
	// Absent schema contracts return nil cleanly.
	if contract == nil {
		return nil
	}
	// Prefer the raw JSON Schema document when it parses as a plain object.
	if len(contract.Raw) > 0 {
		var rawObj map[string]any
		// Use decoded raw JSON Schema directly when valid; otherwise fall back to projected fields.
		if json.Unmarshal(contract.Raw, &rawObj) == nil && rawObj != nil {
			return rawObj
		}
	}
	return schemaFromFusedSchema(contract.Projection)
}

// schemaFromFusedSchema converts a projected fusedobject.Schema struct into a JSON Schema map.
func schemaFromFusedSchema(s fusedobject.Schema) map[string]any {
	out := make(map[string]any)
	// Preserve JSON Schema $ref pointers when projected.
	if s.Ref != "" {
		out["$ref"] = s.Ref
	}
	// Preserve scalar/container JSON Schema type.
	if s.Type != "" {
		out["type"] = s.Type
	}
	// Preserve optional format annotations (e.g., uuid, date-time).
	if s.Format != "" {
		out["format"] = s.Format
	}
	// Recursively project object properties.
	if len(s.Properties) > 0 {
		props := make(map[string]any, len(s.Properties))
		for k, v := range s.Properties {
			props[k] = schemaFromFusedSchema(v)
		}
		out["properties"] = props
	}
	// Recursively project array item schemas.
	if s.Items != nil {
		out["items"] = schemaFromFusedSchema(*s.Items)
	}
	// Recursively project dictionary value schemas.
	if s.AdditionalProperties != nil {
		out["additionalProperties"] = schemaFromFusedSchema(*s.AdditionalProperties)
	}
	// Preserve required property lists defensively.
	if len(s.Required) > 0 {
		out["required"] = append([]string(nil), s.Required...)
	}
	// Avoid emitting an empty schema object when the projection was completely blank.
	if len(out) == 0 {
		return nil
	}
	return out
}

// schemaInputOptional computes whether a JSON Schema object has zero required properties.
func schemaInputOptional(schema map[string]any) *bool {
	// Absent input schema allows omitting input.
	if schema == nil {
		v := true
		return &v
	}
	rawReq, hasReq := schema["required"]
	// Missing required array means all properties are optional.
	if !hasReq || rawReq == nil {
		v := true
		return &v
	}
	// Handle both Go-constructed []string and JSON-decoded []any required arrays.
	switch req := rawReq.(type) {
	case []string:
		v := len(req) == 0
		return &v
	case []any:
		v := len(req) == 0
		return &v
	default:
		v := false
		return &v
	}
}

// normalizeRawServiceSlug preserves the normalized raw workspace service slug (including "@provider/<slug>")
// so per-service bucket override lookups can match both provider-qualified and bare keys accurately.
func normalizeRawServiceSlug(serviceSlug, fallbackTarget string) string {
	lower := strings.ToLower(strings.TrimSpace(serviceSlug))
	// Preserve the exact normalized workspace slug whenever present.
	if lower != "" {
		return lower
	}
	return fallbackTarget
}

// collectFlatOperationTargets extracts normalized target slugs from a token's AllowedOperations list.
func collectFlatOperationTargets(ops []string) map[string]struct{} {
	targets := make(map[string]struct{}, len(ops))
	for _, op := range ops {
		// Parse "<target>:<activity>" entries while ignoring malformed strings safely.
		if target, _, ok := strings.Cut(strings.TrimSpace(op), ":"); ok {
			norm := strings.ToLower(target)
			// Admit only syntactically valid flat-catalog target slugs.
			if isValidFlatTarget(norm) {
				targets[norm] = struct{}{}
			}
		}
	}
	return targets
}

// collectFlatEventServiceTargets extracts normalized service targets from a token's AllowedEvents list,
// supporting `<svc>:<ev>`, `<svc>/<hook>:<ev>`, `@<provider>/<slug>:<ev>`, and `@<provider>/<slug>/<hook>:<ev>`.
func collectFlatEventServiceTargets(events []string) map[string]struct{} {
	targets := make(map[string]struct{}, len(events))
	for _, ev := range events {
		// Parse event sources via auth.SplitEventSource so scoped `@<provider>/<slug>` targets stay intact.
		if source, _, ok := strings.Cut(strings.TrimSpace(ev), ":"); ok {
			// Admit only syntactically valid service and optional webhook sources.
			if svc, _, _, valid := auth.SplitEventSource(source); valid {
				targets[svc] = struct{}{}
			}
		}
	}
	return targets
}

// splitFlatTargetAndPin splits `<slug>[@<pin>]` or `@<provider>/<slug>[@<pin>]` without confusing
// the leading `@` of a provider-scoped target for an inline version pin delimiter.
func splitFlatTargetAndPin(rawTarget string) (rawBase, inlinePin string, hasPin, ok bool) {
	// Provider-scoped targets start with `@<provider>/<slug>`, so an inline version `@` may appear only after `/`.
	if strings.HasPrefix(rawTarget, "@") {
		slashIdx := strings.IndexByte(rawTarget, '/')
		// Reject missing `/`, empty provider segment, or extra `@` before `/` fail-closed.
		if slashIdx <= 1 || strings.Contains(rawTarget[1:slashIdx], "@") {
			return "", "", false, false
		}
		afterSlash := rawTarget[slashIdx+1:]
		// Split optional `@<pin>` suffix strictly after the provider/slug `/` delimiter.
		if atOffset := strings.IndexByte(afterSlash, '@'); atOffset >= 0 {
			splitAt := slashIdx + 1 + atOffset
			pin := rawTarget[splitAt+1:]
			// Reject extra `@` delimiters inside the inline version pin suffix.
			if strings.Contains(pin, "@") {
				return "", "", false, false
			}
			return rawTarget[:splitAt], pin, true, true
		}
		return rawTarget, "", false, true
	}
	// Plain targets split optional `@<pin>` on the first `@` while rejecting extra `@` characters.
	rawBase, inlinePin, hasPin = strings.Cut(rawTarget, "@")
	if hasPin && strings.Contains(inlinePin, "@") {
		return "", "", false, false
	}
	return rawBase, inlinePin, hasPin, true
}

// isValidFlatTarget validates lowercase flat-catalog target slugs (plain or `@<provider>/<slug>`)
// matching ExecutionTokenPolicy grammar without inline version suffixes, traversal, or extra slashes.
func isValidFlatTarget(s string) bool {
	return auth.IsValidCatalogTarget(s)
}

// isValidFlatActivity validates concrete operation or function names on the right side of ':'.
func isValidFlatActivity(s string) bool {
	// Reject empty or excessively long operation/function names before character validation.
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	// Activities start with an alphanumeric character and exclude wildcards or whitespace.
	if !((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= '0' && s[0] <= '9')) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		// Restrict remaining activity characters strictly to catalog-safe ASCII tokens.
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '/') {
			return false
		}
	}
	return true
}

// sortedMapKeys returns keys of a string set sorted ascending.
func sortedMapKeys(set map[string]struct{}) []string {
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// sortedMapKeysAny returns keys of a generic string-keyed map sorted ascending.
func sortedMapKeysAny[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// sortedCopy returns a sorted defensive copy of a string slice.
func sortedCopy(values []string) []string {
	// Return nil for empty transport slices so omitempty works cleanly.
	if len(values) == 0 {
		return nil
	}
	out := append([]string(nil), values...)
	sort.Strings(out)
	return out
}
