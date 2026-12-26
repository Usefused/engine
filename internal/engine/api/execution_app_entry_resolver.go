package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

// ErrUnifiedAppExportNotFound indicates the requested public operation name is
// absent from a Manifest v2 app's exports map (including private entry IDs).
var ErrUnifiedAppExportNotFound = errors.New("unified app export not found")

// resolvedUnifiedAppEntry holds the Engine-verified binding for one public export
// on an immutable Manifest v2 Unified App version.
type resolvedUnifiedAppEntry struct {
	AppID                uuid.UUID
	AppFamilyID          uuid.UUID
	Version              string
	ManifestVersion      int
	PublicPath           string
	EntryID              string
	EntryKind            string
	NativeOperationID    string
	AllowedOperationPins map[string]sandbox.ExactOperationBinding
	CacheMeta            map[string]operationCacheMeta
	Entry                *ManifestV2EntryDefinition
}

// internalEntryInvocation aliases the shared Go-only invocation context owned by
// sandbox so API and physical execution enforce one unforgeable contract.
type internalEntryInvocation = sandbox.InternalEntryInvocation

// withInternalEntryInvocation attaches an Engine-verified entry invocation to ctx.
func withInternalEntryInvocation(ctx context.Context, invocation internalEntryInvocation) context.Context {
	return sandbox.WithInternalEntryInvocation(ctx, invocation)
}

// internalEntryInvocationFromContext retrieves a cloned Engine-verified entry invocation.
func internalEntryInvocationFromContext(ctx context.Context) (internalEntryInvocation, bool) {
	return sandbox.InternalEntryInvocationFromContext(ctx)
}

// resolveUnifiedAppEntry validates a Manifest v2 document and resolves one public
// export path strictly through manifest.Exports before any fallback can run.
func resolveUnifiedAppEntry(manifestRaw []byte, publicPath string) (*resolvedUnifiedAppEntry, error) {
	// Parse and validate the complete v2 contract before resolving any export target.
	manifest, err := ParseUnifiedAppManifestV2(manifestRaw)
	// Abort resolution if the manifest fails v2 structural or pin validation.
	if err != nil {
		return nil, err
	}
	return resolveUnifiedAppEntryFromManifest(manifest, publicPath)
}

// resolveUnifiedAppEntryFromManifest resolves one public export path strictly
// through an already-parsed Manifest v2 without repeating structural parsing.
func resolveUnifiedAppEntryFromManifest(manifest *UnifiedAppManifestV2, publicPath string) (*resolvedUnifiedAppEntry, error) {
	// Reject nil manifests and blank paths immediately so callers cannot probe empty export keys.
	if manifest == nil || !isNonEmptyTrimmed(publicPath) {
		return nil, ErrUnifiedAppExportNotFound
	}
	entryID, exported := manifest.Exports[publicPath]
	// Private or unknown names must fail closed without falling back to entry IDs or raw operations.
	if !exported {
		return nil, ErrUnifiedAppExportNotFound
	}
	entry := findManifestV2Entry(manifest, entryID)
	// Validated manifests guarantee export targets exist, but fail closed defensively.
	if entry == nil {
		return nil, ErrUnifiedAppExportNotFound
	}
	pins, err := entryBindingsForID(manifest, entryID)
	// Refuse to expose an export whose exact operation pin set cannot be materialized.
	if err != nil {
		return nil, err
	}
	return buildResolvedUnifiedAppEntry(manifest, entry, publicPath, pins), nil
}

// buildResolvedUnifiedAppEntry constructs a defensive resolvedUnifiedAppEntry carrying
// exact per-entry operation pins and the entry's public export path (empty for non-exported triggers).
func buildResolvedUnifiedAppEntry(manifest *UnifiedAppManifestV2, entry *ManifestV2EntryDefinition, publicPath string, pins map[string]sandbox.ExactOperationBinding) *resolvedUnifiedAppEntry {
	entryCopy := *entry
	schemaVersion := UnifiedAppManifestV2SchemaVersion
	// Prefer the validated manifest's explicit schema version when provided.
	if manifest != nil && manifest.SchemaVersion != 0 {
		schemaVersion = manifest.SchemaVersion
	}
	return &resolvedUnifiedAppEntry{
		ManifestVersion:      schemaVersion,
		PublicPath:           publicPath,
		EntryID:              entryCopy.ID,
		EntryKind:            entryCopy.Kind,
		NativeOperationID:    entryCopy.NativeOperationID,
		AllowedOperationPins: pins,
		CacheMeta:            buildManifestOperationCacheMeta(manifest),
		Entry:                &entryCopy,
	}
}

// soleManifestV2Export returns the single public export path when manifest declares exactly one export.
func soleManifestV2Export(manifest *UnifiedAppManifestV2) (string, bool) {
	// Require a non-nil manifest with exactly one export so multi-export and zero-export apps stay unambiguous.
	if manifest == nil || len(manifest.Exports) != 1 {
		return "", false
	}
	for exportPath := range manifest.Exports {
		return exportPath, true
	}
	return "", false
}

// exportPathForEntry returns the public export path mapped to entryID, or "" when entryID is non-exported.
func exportPathForEntry(manifest *UnifiedAppManifestV2, entryID string) string {
	// Guard nil manifests and empty IDs so lookups never match blank keys.
	if manifest == nil || entryID == "" {
		return ""
	}
	// Deterministic sorted iteration ensures stable attribution if multiple paths ever alias the same entry.
	for _, exportPath := range sortedMapKeys(manifest.Exports) {
		if manifest.Exports[exportPath] == entryID {
			return exportPath
		}
	}
	return ""
}

// indexEntriesByID builds a lookup map from entry ID to entry definition for manifest inspection and diffing.
func indexEntriesByID(entries []ManifestV2EntryDefinition) map[string]ManifestV2EntryDefinition {
	out := make(map[string]ManifestV2EntryDefinition, len(entries))
	for _, e := range entries {
		out[e.ID] = e
	}
	return out
}

// indexOperationsByID builds a lookup map from operation pin ID to pin definition for manifest verification and resolution.
func indexOperationsByID(ops []ManifestV2OperationPin) map[string]ManifestV2OperationPin {
	out := make(map[string]ManifestV2OperationPin, len(ops))
	for _, op := range ops {
		out[op.ID] = op
	}
	return out
}

// parseManifestV2OperationPin parses the immutable UUID tuple of a Manifest v2 operation pin into a sandbox binding.
func parseManifestV2OperationPin(op ManifestV2OperationPin) (sandbox.ExactOperationBinding, error) {
	serviceID, err := uuid.Parse(op.ServiceID)
	// Reject malformed service UUIDs before inserting or resolving a pin.
	if err != nil {
		return sandbox.ExactOperationBinding{}, newManifestV2Error(ManifestV2ErrInvalidField, "operations.serviceId", "serviceId must be a valid UUID")
	}
	serviceVersionID, err := uuid.Parse(op.ServiceVersionID)
	// Reject malformed version UUIDs so pin comparisons always bind an immutable snapshot.
	if err != nil {
		return sandbox.ExactOperationBinding{}, newManifestV2Error(ManifestV2ErrInvalidField, "operations.serviceVersionId", "serviceVersionId must be a valid UUID")
	}
	endpointID, err := uuid.Parse(op.EndpointID)
	// Reject malformed endpoint UUIDs to guarantee exact endpoint-level authorization.
	if err != nil {
		return sandbox.ExactOperationBinding{}, newManifestV2Error(ManifestV2ErrInvalidField, "operations.endpointId", "endpointId must be a valid UUID")
	}
	return sandbox.ExactOperationBinding{
		ServiceID:        serviceID,
		ServiceVersionID: serviceVersionID,
		EndpointID:       endpointID,
		EndpointName:     op.Operation,
		StableKey:        op.StableKey,
	}, nil
}

// entryBindingsForID builds the exact physical operation allowlist containing ONLY
// the direct and transitive operations declared for entryID.
func entryBindingsForID(manifest *UnifiedAppManifestV2, entryID string) (map[string]sandbox.ExactOperationBinding, error) {
	// Reject nil manifests or empty entry IDs rather than returning an empty silent policy.
	if manifest == nil || !isNonEmptyTrimmed(entryID) {
		return nil, ErrUnifiedAppExportNotFound
	}
	entry := findManifestV2Entry(manifest, entryID)
	// Missing entries never inherit operations from sibling entries.
	if entry == nil {
		return nil, fmt.Errorf("%w: entry %q", ErrUnifiedAppExportNotFound, entryID)
	}
	opsByID := indexOperationsByID(manifest.Operations)
	pins := make(map[string]sandbox.ExactOperationBinding, len(entry.DirectOperationIds)+len(entry.TransitiveOperationIds))
	// Union directOperationIds and transitiveOperationIds strictly for this single entry.
	for _, opID := range entry.DirectOperationIds {
		if err := addManifestV2EntryPin(pins, opsByID, opID); err != nil {
			return nil, err
		}
	}
	for _, opID := range entry.TransitiveOperationIds {
		// Propagate invalid or dangling transitive operation references instead of skipping them.
		if err := addManifestV2EntryPin(pins, opsByID, opID); err != nil {
			return nil, err
		}
	}
	return pins, nil
}

// addManifestV2EntryPin inserts one exact operation pin referenced by an entry's allowlist.
func addManifestV2EntryPin(pins map[string]sandbox.ExactOperationBinding, opsByID map[string]ManifestV2OperationPin, opID string) error {
	op, ok := opsByID[opID]
	// Reject dangling operation IDs even when entryBindingsForID is called directly.
	if !ok {
		return newManifestV2Error(ManifestV2ErrDanglingOperationID, "operationId", fmt.Sprintf("referenced operation %q does not exist", opID))
	}
	binding, err := parseManifestV2OperationPin(op)
	// Propagate malformed UUID diagnostics without weakening pin identity checks.
	if err != nil {
		return err
	}
	key := executionOperationKey(op.Service, op.Operation)
	pins[key] = binding
	return nil
}

// unifiedAppPublicExports validates a Manifest v2 document and returns its public
// export paths in deterministic sorted order.
func unifiedAppPublicExports(manifestRaw []byte) ([]string, error) {
	manifest, err := ParseUnifiedAppManifestV2(manifestRaw)
	// Abort resolution if the manifest fails v2 structural or pin validation.
	if err != nil {
		return nil, err
	}
	return sortedMapKeys(manifest.Exports), nil
}

// findManifestV2Entry locates an entry definition by exact ID without fallback matching.
func findManifestV2Entry(manifest *UnifiedAppManifestV2, entryID string) *ManifestV2EntryDefinition {
	// Return nil cleanly when callers pass an absent manifest rather than panicking on slice access.
	if manifest == nil {
		return nil
	}
	for i := range manifest.Entries {
		// Exact ID comparison prevents prefix or alias collisions with private entries.
		if manifest.Entries[i].ID == entryID {
			return &manifest.Entries[i]
		}
	}
	return nil
}

// singleExactOperationBinding extracts the sole exact physical pin required by
// a native Unified App export and fails closed for zero or multiple pins.
func singleExactOperationBinding(resolved *resolvedUnifiedAppEntry) (sandbox.ExactOperationBinding, bool) {
	// Native fast-path dispatch is valid only when one exact operation pin matches nativeOperationId.
	if resolved == nil || resolved.NativeOperationID == "" || len(resolved.AllowedOperationPins) != 1 {
		return sandbox.ExactOperationBinding{}, false
	}
	for _, binding := range resolved.AllowedOperationPins {
		return binding, true
	}
	return sandbox.ExactOperationBinding{}, false
}

// manifestHasNonNativeEntries reports whether a verified Manifest v2 contains any
// entry requiring a JS/WASM worker (function, trigger, or lifecycle).
func manifestHasNonNativeEntries(manifest *UnifiedAppManifestV2) bool {
	// Treat nil manifests as requiring no warm worker allocation.
	if manifest == nil {
		return false
	}
	for _, entry := range manifest.Entries {
		// Only native entries execute purely in Go without a JS/WASM runtime.
		if entry.Kind != "native" {
			return true
		}
	}
	return false
}

// synthesizeV2RunManifest projects only durable execution metadata (snapshot and
// recovery policy) from a resolved v2 entry into the shared run envelope.
func synthesizeV2RunManifest(resolved *resolvedUnifiedAppEntry) *unifiedAppManifest {
	manifest := &unifiedAppManifest{}
	// Populate snapshot and recovery bounds when the resolved entry enables durability.
	if resolved != nil && resolved.Entry != nil {
		manifest.Snapshot = resolved.Entry.Snapshot
		// Copy recovery bounds only when the resolved entry opts into durable retries.
		if resolved.Entry.Recovery != nil {
			manifest.Recovery = &store.ExecutionRecoveryPolicy{
				Mode:           resolved.Entry.Recovery.Mode,
				MaxAttempts:    resolved.Entry.Recovery.MaxAttempts,
				BackoffSeconds: resolved.Entry.Recovery.BackoffSeconds,
			}
		}
	}
	return manifest
}

// resolveUnifiedAppPublicSurface returns the manifest version and permitted public
// export names strictly for Manifest v2 (manifest.Exports keys).
func resolveUnifiedAppPublicSurface(manifestRaw []byte) (int, []string, error) {
	version, err := parseUnifiedAppManifestVersionHeader(manifestRaw)
	// Fail closed when the schemaVersion header is absent or malformed.
	if err != nil {
		return 0, nil, err
	}
	// Reject legacy v1 and unknown schema versions rather than guessing a public export surface.
	if version != UnifiedAppManifestV2SchemaVersion {
		return 0, nil, newManifestV2Error(ManifestV2ErrUnsupportedSchema, "schemaVersion", fmt.Sprintf("unsupported manifest schemaVersion %d; Manifest v2 is required", version))
	}
	exports, err := unifiedAppPublicExports(manifestRaw)
	// Reject v2 manifests that fail structural or export validation.
	if err != nil {
		return 0, nil, err
	}
	return UnifiedAppManifestV2SchemaVersion, exports, nil
}

// syntheticTriggerBridgeOperations returns the exact non-event bridge:<alias> operations pinned
// to an immutable app version for Engine-owned webhook and schedule triggers. Manifest v2 does not
// yet record per-entry bridge lists, so this strictly enumerates verified immutable app bindings
// without ever granting wildcard bridge:* authority or exposing event subscriptions.
func (s *EngineGRPCServer) syntheticTriggerBridgeOperations(ctx context.Context, accountID, appID uuid.UUID) []string {
	repository, ok := s.store.(store.BridgeBindingStore)
	// Skip bridge enumeration when the backing store cannot hold Bridge bindings.
	if !ok {
		return nil
	}
	bindings, err := repository.ReadBridgeBindings(ctx, accountID, appID)
	// Fail closed to zero bridge capabilities if immutable bindings cannot be verified.
	if err != nil || len(bindings) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(bindings))
	ops := make([]string, 0, len(bindings))
	for _, b := range bindings {
		// Event subscriptions are non-executable and invalid aliases never become token grants.
		if b.Kind == "event" || !unifiedAppAlias.MatchString(b.Alias) {
			continue
		}
		op := "bridge:" + b.Alias
		// Deduplicate repeated aliases so synthetic token policies remain minimal and deterministic.
		if _, dup := seen[op]; dup {
			continue
		}
		seen[op] = struct{}{}
		ops = append(ops, op)
	}
	sort.Strings(ops)
	return ops
}

// buildSyntheticTriggerRunSpec constructs the single-entry capabilityRunSpec and scoped
// runtime identity shared by Engine-owned schedule and webhook trigger dispatchers.
func buildSyntheticTriggerRunSpec(
	accountID, familyID, appID uuid.UUID,
	version string,
	bundle *store.UnifiedAppBundle,
	manifest *UnifiedAppManifestV2,
	entry *ManifestV2EntryDefinition,
	pins map[string]sandbox.ExactOperationBinding,
	input json.RawMessage,
	transport string,
	bridgeOps ...string,
) capabilityRunSpec {
	// Leave PublicPath/PublicOperation empty for non-exported entries so internal IDs are not reported as public exports.
	publicOp := exportPathForEntry(manifest, entry.ID)
	resolvedEntry := buildResolvedUnifiedAppEntry(manifest, entry, publicOp, pins)
	resolvedEntry.AppID = appID
	resolvedEntry.AppFamilyID = familyID
	resolvedEntry.Version = version
	// Scope the synthetic identity strictly to the public export path when exported, or entry ID when private.
	allowedOp := publicOp
	if allowedOp == "" {
		allowedOp = entry.ID
	}
	allowedOps := make([]string, 0, 1+len(bridgeOps))
	allowedOps = append(allowedOps, allowedOp)
	for _, op := range bridgeOps {
		// Never admit wildcard bridge:* or malformed alias grants into synthetic trigger identities.
		if strings.HasPrefix(op, "bridge:") && op != "bridge:*" && unifiedAppAlias.MatchString(strings.TrimPrefix(op, "bridge:")) {
			allowedOps = append(allowedOps, op)
		}
	}
	return capabilityRunSpec{
		identity: auth.RuntimeIdentity{
			AccountID:   accountID,
			AppFamilyID: familyID,
			AppID:       appID,
			// Engine-issued trigger identities ensure webhook/schedule runs with default stepRecovery: true never fail with a nil principal.
			PrincipalID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fused:trigger:"+familyID.String()+":"+transport+":"+entry.ID)),
			AppVersion:  version,
			Kind:        store.AppKindUnifiedApp,
			TokenPolicy: store.AppTokenPolicy{AllowAll: false, AllowedOperations: allowedOps},
		},
		version:         version,
		bundle:          bundle,
		manifest:        synthesizeV2RunManifest(resolvedEntry),
		resolvedEntry:   resolvedEntry,
		EntryID:         entry.ID,
		PublicOperation: publicOp,
		input:           input,
		mode:            "live",
		transport:       transport,
	}
}
