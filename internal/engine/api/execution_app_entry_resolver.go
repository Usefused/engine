package api

import (
	"context"
	"errors"
	"fmt"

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
	// Reject blank paths immediately so callers cannot probe empty export keys.
	if !isNonEmptyTrimmed(publicPath) {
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
	entryCopy := *entry
	return &resolvedUnifiedAppEntry{
		ManifestVersion:      UnifiedAppManifestV2SchemaVersion,
		PublicPath:           publicPath,
		EntryID:              entryID,
		EntryKind:            entryCopy.Kind,
		NativeOperationID:    entryCopy.NativeOperationID,
		AllowedOperationPins: pins,
		Entry:                &entryCopy,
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
	opsByID := make(map[string]ManifestV2OperationPin, len(manifest.Operations))
	for _, op := range manifest.Operations {
		opsByID[op.ID] = op
	}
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
	serviceID, err := uuid.Parse(op.ServiceID)
	// Reject malformed service UUIDs before inserting a pin into the allowlist.
	if err != nil {
		return newManifestV2Error(ManifestV2ErrInvalidField, "operations.serviceId", "serviceId must be a valid UUID")
	}
	serviceVersionID, err := uuid.Parse(op.ServiceVersionID)
	// Reject malformed version UUIDs so pin comparisons always bind an immutable snapshot.
	if err != nil {
		return newManifestV2Error(ManifestV2ErrInvalidField, "operations.serviceVersionId", "serviceVersionId must be a valid UUID")
	}
	endpointID, err := uuid.Parse(op.EndpointID)
	// Reject malformed endpoint UUIDs to guarantee exact endpoint-level authorization.
	if err != nil {
		return newManifestV2Error(ManifestV2ErrInvalidField, "operations.endpointId", "endpointId must be a valid UUID")
	}
	key := executionOperationKey(op.Service, op.Operation)
	pins[key] = sandbox.ExactOperationBinding{
		ServiceID:        serviceID,
		ServiceVersionID: serviceVersionID,
		EndpointID:       endpointID,
		EndpointName:     op.Operation,
		StableKey:        op.StableKey,
	}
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
	for i := range manifest.Entries {
		// Exact ID comparison prevents prefix or alias collisions with private entries.
		if manifest.Entries[i].ID == entryID {
			return &manifest.Entries[i]
		}
	}
	return nil
}

// synthesizeV2RunManifest projects only durable execution metadata (snapshot and
// recovery policy) from a resolved v2 entry into the shared run envelope.
func synthesizeV2RunManifest(resolved *resolvedUnifiedAppEntry) *unifiedAppManifest {
	manifest := &unifiedAppManifest{SchemaVersion: UnifiedAppManifestV2SchemaVersion}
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
// export names for either v1 ("execute") or v2 (manifest.Exports keys).
func resolveUnifiedAppPublicSurface(manifestRaw []byte) (int, []string, error) {
	version, err := parseUnifiedAppManifestVersionHeader(manifestRaw)
	// Fail closed when the schemaVersion header is absent or malformed.
	if err != nil {
		return 0, nil, err
	}
	// Dispatch strictly by declared schemaVersion so v1 and v2 export rules never mix.
	switch version {
	case 1:
		// Validate the full v1 manifest before declaring its single "execute" export.
		if _, err := parseUnifiedAppManifest(manifestRaw); err != nil {
			return 0, nil, err
		}
		return 1, []string{"execute"}, nil
	case UnifiedAppManifestV2SchemaVersion:
		exports, err := unifiedAppPublicExports(manifestRaw)
		// Reject v2 manifests that fail structural or export validation.
		if err != nil {
			return 0, nil, err
		}
		return UnifiedAppManifestV2SchemaVersion, exports, nil
	default:
		// Reject unknown schema versions rather than guessing a public export surface.
		return 0, nil, newManifestV2Error(ManifestV2ErrUnsupportedSchema, "schemaVersion", fmt.Sprintf("unsupported manifest schemaVersion %d", version))
	}
}
