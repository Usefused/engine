package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

const attachedAppOperationPrefix = "unified_app:"

// AttachedUnifiedApps exposes only the current consumer's admitted public contracts.
func (s *EngineGRPCServer) AttachedUnifiedApps(ctx context.Context, identity auth.RuntimeIdentity) ([]models.UnifiedAppBinding, error) {
	// Only admitted execution adapters can read an immutable dependency scope.
	if identity.Kind != store.AppKindSDK && identity.Kind != store.AppKindMCP && identity.Kind != store.AppKindUnifiedApp {
		return nil, sandbox.ErrMCPCapabilityUnavailable
	}
	repository, ok := s.store.(store.UnifiedAppAttachmentStore)
	// Fail closed when the backing store cannot read immutable attachment bindings.
	if !ok {
		return nil, sandbox.ErrMCPCapabilityUnavailable
	}
	bindings, err := repository.ReadUnifiedAppBindings(ctx, identity.AccountID, identity.AppID)
	// Propagate store failures rather than returning an empty attachment list.
	if err != nil {
		return nil, err
	}
	allowed := make([]models.UnifiedAppBinding, 0, len(bindings))
	for _, binding := range bindings {
		// Token restrictions apply to each authored alias before any contract is advertised.
		if identity.AllowsOperation(attachedAppOperationPrefix + binding.Alias) {
			allowed = append(allowed, binding)
		}
	}
	return allowed, nil
}

// ExecuteAttachedUnifiedApp delegates one explicitly selected alias and public export through the durable Unified App executor.
func (s *EngineGRPCServer) ExecuteAttachedUnifiedApp(ctx context.Context, identity auth.RuntimeIdentity, alias string, input json.RawMessage) (json.RawMessage, error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.unified_app.attached_execute")
	defer span.End()
	span.SetAttributes(attribute.String("app.consumer_id", identity.AppID.String()))
	// Support "<aliasOrLocalId>" and "<aliasOrLocalId>:<exportPath>" while rejecting malformed colon selectors.
	baseAlias, requestedExport, validSelector := splitAttachedAppAlias(alias)
	if !validSelector {
		return nil, sandbox.ErrMCPCapabilityUnavailable
	}
	callerDep, canonicalAlias, err := s.resolveCallerAppDependency(ctx, identity, baseAlias)
	// Undeclared cross-app aliases or tampered caller bundles fail closed before attachment lookup.
	if err != nil {
		return nil, err
	}
	// An alias is a named capability, never a user-supplied app ID or credential.
	if !unifiedAppAlias.MatchString(canonicalAlias) || !identity.AllowsOperation(attachedAppOperationPrefix+canonicalAlias) {
		return nil, sandbox.ErrMCPCapabilityUnavailable
	}
	selected, err := s.selectedUnifiedAppAttachment(ctx, identity, canonicalAlias)
	// Missing membership cannot fall back to a workspace-wide app lookup.
	if err != nil {
		return nil, err
	}
	// Guard against any disagreement between the caller's sealed Manifest v2 dependency family and applied binding.
	if callerDep != nil && selected.AppFamilyID.String() != strings.TrimSpace(callerDep.TargetFamilyID) {
		return nil, sandbox.ErrMCPCapabilityUnavailable
	}
	// Hosted callers retain a bounded ancestry before any child can acquire runtime capacity.
	if identity.Kind == store.AppKindUnifiedApp {
		ctx, err = descendUnifiedAppCall(ctx, identity.AppFamilyID, selected.AppFamilyID)
		// Recursion and exhausted budgets must fail before reading or starting the target runtime.
		if err != nil {
			return nil, err
		}
	}
	scope, bundle, manifest, err := s.attachedUnifiedAppTarget(ctx, identity.AccountID, *selected, callerDep)
	// Target identity, traffic authority, and SemVer/export compatibility must hold before starting child work.
	if err != nil {
		return nil, err
	}
	// Resolve the target public export strictly through Manifest v2 exports (never private entries or "execute").
	if requestedExport == "" {
		// Auto-select only when the target app declares exactly one unambiguous public export.
		if solePath, ok := soleManifestV2Export(manifest); ok {
			requestedExport = solePath
		}
	}
	// Enforce the caller Manifest v2's approved CalledExports allowlist before resolving or invoking the export.
	if callerDep != nil && !isApprovedManifestAppExport(callerDep.CalledExports, requestedExport, manifest) {
		return nil, fmt.Errorf("attached Unified App export %q is not approved in caller manifest calledExports", requestedExport)
	}
	resolvedEntry, err := resolveUnifiedAppEntryFromManifest(manifest, requestedExport)
	// Fail closed if the requested export is missing or non-exported.
	if err != nil {
		return nil, errors.New("attached Unified App export unavailable")
	}
	resolvedEntry.AppID = scope.AppID
	resolvedEntry.AppFamilyID = scope.AppFamilyID
	resolvedEntry.Version = scope.Version
	// Plan-time app.use delegates only the target's admitted public export; the caller's token ID retains attribution.
	origin := attachedRecoveryOrigin(identity, canonicalAlias, scope.AppID)
	delegated := auth.RuntimeIdentity{
		RecoveryOrigin: origin,
		AccountID:      identity.AccountID,
		AppFamilyID:    scope.AppFamilyID,
		AppID:          scope.AppID,
		TokenID:        identity.TokenID,
		// Delegated cross-app runs retain the caller's durable principal for step checkpointing and token-rotation survival.
		PrincipalID: identity.PrincipalID,
		AppVersion:  scope.Version,
		Kind:        scope.Kind,
		Status:      scope.Status,
		TokenPolicy: store.AppTokenPolicy{AllowAll: false, AllowedOperations: []string{resolvedEntry.PublicPath}},
	}
	// Isolate the child invocation from any caller service policies or caller runtime bucket override.
	childCtx := sandbox.ClearManifestOperationExecutionPolicy(ctx)
	childCtx = sandbox.WithUnifiedAppBucket(childCtx, scope.AppID, nil)
	result, requestErr := s.dispatchUnifiedAppEntry(
		childCtx,
		delegated,
		scope.Version,
		bundle,
		resolvedEntry,
		restExecutionRequest{Operation: resolvedEntry.PublicPath, Input: input},
		nil,
		"",
		string(identity.Kind),
		0,
		false,
	)
	// Control-plane details stay private when attached execution cannot start.
	if requestErr != nil {
		return nil, errors.New("attached Unified App execution unavailable")
	}
	return json.Marshal(result)
}

// splitAttachedAppAlias separates "<alias>" or "<alias>:<publicExport>" while rejecting empty segments or extra colons.
func splitAttachedAppAlias(raw string) (alias, exportPath string, ok bool) {
	// Bare alias selectors contain no colon delimiter and require a non-empty identifier.
	if !strings.Contains(raw, ":") {
		return raw, "", raw != ""
	}
	idx := strings.IndexByte(raw, ':')
	// Reject leading/trailing colons and multi-colon strings so export selectors remain unambiguous.
	if idx <= 0 || idx == len(raw)-1 || strings.Contains(raw[idx+1:], ":") {
		return "", "", false
	}
	return raw[:idx], raw[idx+1:], true
}

// resolveCallerAppDependency loads a Unified App caller's verified Manifest v2 (when present)
// and resolves either `<localId>` or `<name>` to its declared ManifestV2AppDependency and canonical alias.
func (s *EngineGRPCServer) resolveCallerAppDependency(
	ctx context.Context,
	identity auth.RuntimeIdentity,
	requestedAlias string,
) (*ManifestV2AppDependency, string, error) {
	// Non-Unified-App consumers (kind: sdk / kind: mcp) use exact YAML unified_apps bindings without a caller Manifest v2.
	if identity.Kind != store.AppKindUnifiedApp || identity.AppID == uuid.Nil {
		return nil, requestedAlias, nil
	}
	_, callerManifest, found, reqErr := findVerifiedUnifiedAppBundleFromStore(ctx, s.store, identity.AppID)
	// Tampered or corrupt caller bundles must fail closed immediately.
	if reqErr != nil {
		return nil, "", sandbox.ErrMCPCapabilityUnavailable
	}
	// Preserve compatibility for direct runtime tests that pass unpersisted caller bundles without Manifest.Apps.
	if !found || callerManifest == nil || len(callerManifest.Apps) == 0 {
		return nil, requestedAlias, nil
	}
	// Prefer exact localId match first so distinct local bindings remain deterministic.
	for i := range callerManifest.Apps {
		if callerManifest.Apps[i].LocalID == requestedAlias {
			dep := callerManifest.Apps[i]
			return &dep, dep.LocalID, nil
		}
	}
	// Also accept the authored dependency app name (e.g. "support:tickets.escalate") mapped to its canonical localId.
	for i := range callerManifest.Apps {
		if callerManifest.Apps[i].Name == requestedAlias {
			dep := callerManifest.Apps[i]
			return &dep, dep.LocalID, nil
		}
	}
	return nil, "", fmt.Errorf("attached Unified App %q is not declared in caller manifest", requestedAlias)
}

// isApprovedManifestAppExport reports whether exportPath is explicitly approved by dep.CalledExports.
func isApprovedManifestAppExport(calledExports []string, exportPath string, targetManifest *UnifiedAppManifestV2) bool {
	// Blank export paths never match an approved public export.
	if strings.TrimSpace(exportPath) == "" {
		return false
	}
	// Exact export path membership is the standard Stage R3a authorization contract.
	if slices.Contains(calledExports, exportPath) {
		return true
	}
	// Permit legacy `fused.callApp(alias, input)` single-export wildcard "*" only when the target app has a sole export.
	if slices.Contains(calledExports, "*") && targetManifest != nil && len(targetManifest.Exports) == 1 {
		_, exists := targetManifest.Exports[exportPath]
		return exists
	}
	return false
}

// selectedUnifiedAppAttachment reads only the authenticated consumer's admitted aliases.
func (s *EngineGRPCServer) selectedUnifiedAppAttachment(ctx context.Context, identity auth.RuntimeIdentity, alias string) (*models.UnifiedAppBinding, error) {
	bindings, err := s.AttachedUnifiedApps(ctx, identity)
	// Storage failure cannot fall back to discovery or caller-supplied identities.
	if err != nil {
		return nil, err
	}
	for i := range bindings {
		// Exact alias membership is the only route to a target version.
		if bindings[i].Alias == alias {
			return &bindings[i], nil
		}
	}
	return nil, sandbox.ErrMCPCapabilityUnavailable
}

// attachedUnifiedAppTarget resolves and validates the target Unified App version before starting the child:
// Manifest v2 `useApp(...)` dependencies follow the target family's active promoted version within a
// compatible `@major` / SemVer constraint and compatible `calledExports`, while legacy YAML bindings stay exact.
func (s *EngineGRPCServer) attachedUnifiedAppTarget(
	ctx context.Context,
	accountID uuid.UUID,
	selected models.UnifiedAppBinding,
	callerDep *ManifestV2AppDependency,
) (*store.AppRuntime, *store.UnifiedAppBundle, *UnifiedAppManifestV2, error) {
	// Manifest v2 `useApp` dependencies dynamically follow compatible promoted versions on selected.AppFamilyID.
	if callerDep != nil {
		return s.promotedAttachedUnifiedAppTarget(ctx, accountID, selected, *callerDep)
	}
	scope, err := s.store.GetAppRuntime(ctx, selected.AppID)
	// Deleted or cross-account runtime state cannot inherit the plan's earlier authority.
	if err != nil || !matchesAttachedUnifiedApp(scope, accountID, selected) {
		return nil, nil, nil, sandbox.ErrMCPCapabilityUnavailable
	}
	// Exact-version YAML references never follow a promoted successor implicitly.
	if s.admitUnifiedAppTraffic(ctx, selected.AppID) != nil {
		return nil, nil, nil, errors.New("attached Unified App version is not receiving traffic")
	}
	bundle, manifest, found, requestErr := s.findUnifiedAppBundle(ctx, selected.AppID)
	// Both the immutable source and its compiled declaration must still match the reviewed binding.
	if requestErr != nil || !found || bundle == nil || manifest == nil || bundle.SourceHash != selected.SourceHash {
		return nil, nil, nil, sandbox.ErrMCPCapabilityUnavailable
	}
	return scope, bundle, manifest, nil
}

// promotedAttachedUnifiedAppTarget resolves the target family's currently active promoted version
// (`unified_active_app_id`), verifying SemVer constraint and `calledExports` contract compatibility.
func (s *EngineGRPCServer) promotedAttachedUnifiedAppTarget(
	ctx context.Context,
	accountID uuid.UUID,
	selected models.UnifiedAppBinding,
	dep ManifestV2AppDependency,
) (*store.AppRuntime, *store.UnifiedAppBundle, *UnifiedAppManifestV2, error) {
	activeAppID, err := s.resolveAttachedFamilyActiveAppID(ctx, selected)
	// Missing or cleared traffic pointers fail closed without falling back to stale versions.
	if err != nil {
		return nil, nil, nil, err
	}
	scope, err := s.store.GetAppRuntime(ctx, activeAppID)
	// Reject deleted, archived, non-runnable, or cross-account/cross-family target scopes.
	if err != nil || !matchesPromotedAttachedUnifiedApp(scope, accountID, selected.AppFamilyID, activeAppID) {
		return nil, nil, nil, sandbox.ErrMCPCapabilityUnavailable
	}
	// Confirm the resolved target remains the live traffic target when UnifiedAppTargetStore is wired.
	if _, hasTargetCheck := s.store.(store.UnifiedAppTargetStore); hasTargetCheck {
		if s.admitUnifiedAppTraffic(ctx, activeAppID) != nil {
			return nil, nil, nil, errors.New("attached Unified App version is not receiving traffic")
		}
	}
	bundle, manifest, found, requestErr := s.findUnifiedAppBundle(ctx, activeAppID)
	// Require a verified, approval-sealed Manifest v2 bundle matching the active runtime's BundleDigest.
	if requestErr != nil || !found || bundle == nil || manifest == nil {
		return nil, nil, nil, sandbox.ErrMCPCapabilityUnavailable
	}
	if scope.BundleDigest != store.UnifiedAppBundleDigest([]byte(bundle.BundleJS)) {
		return nil, nil, nil, sandbox.ErrMCPCapabilityUnavailable
	}
	// 1. Verify active promoted version satisfies the caller dependency's `@major` or SemVer constraint.
	if err := verifyAttachedAppVersionConstraint(manifest.App.Version, dep.VersionConstraint, dep.Name); err != nil {
		return nil, nil, nil, err
	}
	// 2. Verify every export in dep.CalledExports still exists and remains schema-compatible on the promoted manifest.
	if err := s.verifyAttachedAppExportCompatibility(ctx, selected, dep, activeAppID, manifest); err != nil {
		return nil, nil, nil, err
	}
	return scope, bundle, manifest, nil
}

// resolveAttachedFamilyActiveAppID queries the target family's active promoted app ID (`unified_active_app_id`).
func (s *EngineGRPCServer) resolveAttachedFamilyActiveAppID(ctx context.Context, selected models.UnifiedAppBinding) (uuid.UUID, error) {
	if targets, ok := s.store.(unifiedAppTrafficReader); ok {
		activeAppID, err := targets.UnifiedAppTrafficTarget(ctx, selected.AppFamilyID)
		// Database outages, missing families, and unpromoted families all fail closed.
		if err != nil || activeAppID == uuid.Nil {
			return uuid.Nil, errors.New("attached Unified App family has no active promoted version")
		}
		return activeAppID, nil
	}
	// Narrow unit-test fixtures implementing only IsUnifiedAppTrafficTarget verify selected.AppID remains active.
	if s.admitUnifiedAppTraffic(ctx, selected.AppID) != nil {
		return uuid.Nil, errors.New("attached Unified App version is not receiving traffic")
	}
	return selected.AppID, nil
}

// verifyAttachedAppVersionConstraint enforces major-line (`@2`, `2`, `2.x`, `^2.0.0`) or exact SemVer compatibility.
func verifyAttachedAppVersionConstraint(actualVersion, rawConstraint, depName string) error {
	normalized := strings.TrimSpace(rawConstraint)
	normalized = strings.TrimPrefix(normalized, "@")
	// Forbid empty or wildcard constraints at runtime so `@` alone never admits an arbitrary major version.
	if normalized == "" || normalized == "*" || strings.EqualFold(normalized, "latest") {
		return fmt.Errorf("attached Unified App %q has invalid version constraint %q", depName, rawConstraint)
	}
	if !majorVersionCompatible(actualVersion, normalized) {
		return fmt.Errorf("attached Unified App %q active version %q is incompatible with constraint %q", depName, actualVersion, rawConstraint)
	}
	return nil
}

// verifyAttachedAppExportCompatibility ensures every export in dep.CalledExports remains exported
// and schema-compatible on the promoted target Manifest v2, failing closed if the baseline bundle
// or baseline export cannot be loaded whenever publicContractDigest changed.
func (s *EngineGRPCServer) verifyAttachedAppExportCompatibility(
	ctx context.Context,
	selected models.UnifiedAppBinding,
	dep ManifestV2AppDependency,
	_ uuid.UUID,
	targetManifest *UnifiedAppManifestV2,
) error {
	// A dependency with zero approved exports cannot authorize any cross-app invocation.
	if len(dep.CalledExports) == 0 {
		return fmt.Errorf("attached Unified App %q declares no approved calledExports", dep.Name)
	}
	var baseManifest *UnifiedAppManifestV2
	// Require a verified baseline bundle whenever the active target's publicContractDigest differs from dep.ContractDigest.
	if targetManifest.Delivery.PublicContractDigest != dep.ContractDigest {
		// Fail closed if the attachment binding carries no immutable baseline version UUID.
		if selected.AppID == uuid.Nil {
			return fmt.Errorf("attached Unified App %q baseline version is missing for contract compatibility verification", dep.Name)
		}
		_, loadedBase, found, reqErr := findVerifiedUnifiedAppBundleFromStore(ctx, s.store, selected.AppID)
		// Never skip schema compatibility checks when the baseline bundle is missing, corrupt, or unsealed.
		if reqErr != nil || !found || loadedBase == nil {
			return fmt.Errorf("attached Unified App %q baseline bundle is unavailable for contract compatibility verification", dep.Name)
		}
		baseManifest = loadedBase
	}
	for _, exp := range dep.CalledExports {
		// Single-export wildcard "*" (from legacy `fused.callApp(alias, input)`) requires the target to remain unambiguous
		// and schema-compatible with the baseline sole export whenever publicContractDigest changed.
		if exp == "*" {
			targetSolePath, hasSoleTarget := soleManifestV2Export(targetManifest)
			// Reject promotions that removed all exports or added extra exports making "*" ambiguous.
			if !hasSoleTarget {
				return fmt.Errorf("attached Unified App %q active version %q no longer exposes a single unambiguous export", dep.Name, targetManifest.App.Version)
			}
			candEntry := findManifestV2Entry(targetManifest, targetManifest.Exports[targetSolePath])
			// Guard against dangling export targets defensively even after Manifest v2 validation.
			if candEntry == nil {
				return fmt.Errorf("attached Unified App %q active version %q export %q has no entry", dep.Name, targetManifest.App.Version, targetSolePath)
			}
			// Enforce sole-export input/output schema compatibility whenever publicContractDigest changed.
			if baseManifest != nil {
				baseSolePath, hasSoleBase := soleManifestV2Export(baseManifest)
				// Fail closed if the baseline version did not expose a single unambiguous export.
				if !hasSoleBase {
					return fmt.Errorf("attached Unified App %q baseline version does not expose a single unambiguous export", dep.Name)
				}
				baseEntry := findManifestV2Entry(baseManifest, baseManifest.Exports[baseSolePath])
				// Fail closed if the baseline sole export references a missing entry descriptor.
				if baseEntry == nil {
					return fmt.Errorf("attached Unified App %q baseline export %q has no entry", dep.Name, baseSolePath)
				}
				// Reject candidate promotions that tighten input contracts or weaken output contracts on the sole export.
				if !attachedExportSchemasCompatible(baseEntry.InputSchema, baseEntry.OutputSchema, candEntry.InputSchema, candEntry.OutputSchema) {
					return fmt.Errorf("attached Unified App %q active version %q has incompatible schema change on export %q", dep.Name, targetManifest.App.Version, "*")
				}
			}
			continue
		}
		targetEntryID, exported := targetManifest.Exports[exp]
		// Reject promotions that removed any export locked by the caller's Manifest v2.
		if !exported {
			return fmt.Errorf("attached Unified App %q active version %q removed required export %q", dep.Name, targetManifest.App.Version, exp)
		}
		candEntry := findManifestV2Entry(targetManifest, targetEntryID)
		// Guard against dangling export targets defensively even after Manifest v2 validation.
		if candEntry == nil {
			return fmt.Errorf("attached Unified App %q active version %q export %q has no entry", dep.Name, targetManifest.App.Version, exp)
		}
		// Enforce per-export input/output schema compatibility whenever publicContractDigest changed.
		if baseManifest != nil {
			baseEntryID, baseExported := baseManifest.Exports[exp]
			// Fail closed if the baseline version lacks an export claimed by dep.CalledExports.
			if !baseExported {
				return fmt.Errorf("attached Unified App %q baseline version is missing export %q", dep.Name, exp)
			}
			baseEntry := findManifestV2Entry(baseManifest, baseEntryID)
			// Fail closed if the baseline export references a missing entry descriptor.
			if baseEntry == nil {
				return fmt.Errorf("attached Unified App %q baseline export %q has no entry", dep.Name, exp)
			}
			// Reject candidate promotions that tighten input contracts or weaken output contracts.
			if !attachedExportSchemasCompatible(baseEntry.InputSchema, baseEntry.OutputSchema, candEntry.InputSchema, candEntry.OutputSchema) {
				return fmt.Errorf("attached Unified App %q active version %q has incompatible schema change on export %q", dep.Name, targetManifest.App.Version, exp)
			}
		}
	}
	return nil
}

// attachedExportSchemasCompatible verifies backward-compatible evolution for one called export:
// candidate input cannot add new required fields or narrow accepted property types, and candidate
// output cannot drop baseline required fields or widen emitted property types.
func attachedExportSchemasCompatible(baseIn, baseOut, candIn, candOut map[string]any) bool {
	return inputSchemaBackwardCompatible(baseIn, candIn) && outputSchemaBackwardCompatible(baseOut, candOut)
}

// inputSchemaBackwardCompatible enforces contravariant input compatibility (candidate types must
// accept every baseline type, and candidate required fields must be a subset of baseline required fields).
func inputSchemaBackwardCompatible(base, cand map[string]any) bool {
	// Root input type set on candidate must accept all root types accepted by baseline.
	if !inputSchemaTypeCompatible(base, cand) {
		return false
	}
	baseReq := schemaRequiredSet(base)
	for reqField := range schemaRequiredSet(cand) {
		// Adding a new required input field breaks existing callers compiled against base.
		if _, existed := baseReq[reqField]; !existed {
			return false
		}
	}
	baseProps := schemaPropertiesMap(base)
	candProps := schemaPropertiesMap(cand)
	for propName, baseProp := range baseProps {
		// Retained input properties must continue accepting every type accepted by the baseline property.
		if candProp, exists := candProps[propName]; exists {
			if !inputSchemaTypeCompatible(baseProp, candProp) {
				return false
			}
		}
	}
	for _, candProp := range candProps {
		// Validate newly added optional input property type declarations so malformed schemas fail closed.
		if _, _, valid := extractSchemaTypeSet(candProp); !valid {
			return false
		}
	}
	return true
}

// outputSchemaBackwardCompatible enforces covariant output compatibility (candidate types must be
// a subset of baseline types, and baseline required fields must remain required on candidate).
func outputSchemaBackwardCompatible(base, cand map[string]any) bool {
	// Root output type set on candidate must be a subset of baseline's accepted output types.
	if !outputSchemaTypeCompatible(base, cand) {
		return false
	}
	candReq := schemaRequiredSet(cand)
	for reqField := range schemaRequiredSet(base) {
		// Dropping a required output field breaks callers expecting that property to be non-optional.
		if _, stillRequired := candReq[reqField]; !stillRequired {
			return false
		}
	}
	baseProps := schemaPropertiesMap(base)
	candProps := schemaPropertiesMap(cand)
	// When the candidate declares explicit properties, every baseline property must remain present with a compatible subset type.
	if len(baseProps) > 0 && len(candProps) > 0 {
		for propName, baseProp := range baseProps {
			candProp, exists := candProps[propName]
			if !exists || !outputSchemaTypeCompatible(baseProp, candProp) {
				return false
			}
		}
		for _, candProp := range candProps {
			// Reject malformed `"type"` declarations on newly added output properties fail-closed.
			if _, _, valid := extractSchemaTypeSet(candProp); !valid {
				return false
			}
		}
	} else if len(baseProps) > 0 && len(schemaRequiredSet(base)) > 0 && len(candProps) == 0 {
		// Replacing a typed required-property output object with an empty property map breaks the output contract.
		return false
	}
	return true
}

// inputSchemaTypeCompatible checks that cand's `"type"` set is a superset of base's `"type"` set,
// failing closed whenever either `"type"` field is malformed.
func inputSchemaTypeCompatible(base, cand map[string]any) bool {
	baseSet, baseHas, baseValid := extractSchemaTypeSet(base)
	candSet, candHas, candValid := extractSchemaTypeSet(cand)
	// Malformed `"type"` values on either baseline or candidate fail closed immediately.
	if !baseValid || !candValid {
		return false
	}
	// Narrowing an unconstrained (`{}`) baseline input to a restricted type set breaks callers.
	if !baseHas && candHas {
		return false
	}
	// An unconstrained candidate input accepts every baseline value type.
	if !candHas {
		return true
	}
	for t := range baseSet {
		// Every type accepted by baseline input must still be accepted by candidate input.
		if !schemaTypeSetContains(candSet, t) {
			return false
		}
	}
	return true
}

// outputSchemaTypeCompatible checks that cand's `"type"` set is a subset of base's `"type"` set,
// failing closed whenever either `"type"` field is malformed.
func outputSchemaTypeCompatible(base, cand map[string]any) bool {
	baseSet, baseHas, baseValid := extractSchemaTypeSet(base)
	candSet, candHas, candValid := extractSchemaTypeSet(cand)
	// Malformed `"type"` values on either baseline or candidate fail closed immediately.
	if !baseValid || !candValid {
		return false
	}
	// Widening a typed baseline output to an unconstrained (`{}`) schema breaks callers expecting that type.
	if baseHas && !candHas {
		return false
	}
	// An unconstrained baseline output tolerates any valid candidate output type set.
	if !baseHas {
		return true
	}
	for t := range candSet {
		// Every type emitted by candidate output must be permitted by baseline output.
		if !schemaTypeSetContains(baseSet, t) {
			return false
		}
	}
	return true
}

// extractSchemaTypeSet normalizes scalar string or string-array JSON Schema `"type"` declarations,
// distinguishing omitted `"type"` (`hasType=false, valid=true`) from malformed values (`valid=false`).
func extractSchemaTypeSet(schema map[string]any) (types map[string]struct{}, hasType bool, valid bool) {
	// Nil or empty schema maps omit `"type"` and remain valid unconstrained schemas.
	if len(schema) == 0 {
		return nil, false, true
	}
	raw, exists := schema["type"]
	// Key absence means `"type"` was omitted (unconstrained), not malformed.
	if !exists {
		return nil, false, true
	}
	switch v := raw.(type) {
	case string:
		trimmed := strings.TrimSpace(v)
		// Reject blank or unrecognized JSON Schema primitive type names fail-closed.
		if !isValidJSONSchemaPrimitiveType(trimmed) {
			return nil, true, false
		}
		return map[string]struct{}{trimmed: {}}, true, true
	case []string:
		// Empty `"type": []` arrays are invalid in JSON Schema.
		if len(v) == 0 {
			return nil, true, false
		}
		set := make(map[string]struct{}, len(v))
		for _, item := range v {
			trimmed := strings.TrimSpace(item)
			// Reject blank or unrecognized JSON Schema primitive type names inside union arrays fail-closed.
			if !isValidJSONSchemaPrimitiveType(trimmed) {
				return nil, true, false
			}
			set[trimmed] = struct{}{}
		}
		return set, true, true
	case []any:
		// Empty `"type": []` arrays are invalid in JSON Schema.
		if len(v) == 0 {
			return nil, true, false
		}
		set := make(map[string]struct{}, len(v))
		for _, item := range v {
			s, ok := item.(string)
			// Every element of a JSON Schema `"type"` union array must be a valid primitive type string.
			if !ok || !isValidJSONSchemaPrimitiveType(strings.TrimSpace(s)) {
				return nil, true, false
			}
			set[strings.TrimSpace(s)] = struct{}{}
		}
		return set, true, true
	default:
		// Non-string, non-array `"type"` values (null, numbers, booleans, objects) fail closed.
		return nil, true, false
	}
}

// isValidJSONSchemaPrimitiveType reports whether name is one of the 7 standard JSON Schema primitive types.
func isValidJSONSchemaPrimitiveType(name string) bool {
	switch name {
	case "null", "boolean", "object", "array", "number", "string", "integer":
		return true
	default:
		return false
	}
}

// schemaTypeSetContains reports whether set accepts want, treating `"number"` as accepting `"integer"`.
func schemaTypeSetContains(set map[string]struct{}, want string) bool {
	// Direct membership satisfies the type check immediately.
	if _, ok := set[want]; ok {
		return true
	}
	// JSON Schema treats integer values as a subset of number values.
	if want == "integer" {
		_, hasNumber := set["number"]
		return hasNumber
	}
	return false
}

// schemaRequiredSet extracts a JSON Schema's `required` array into a set of property names.
func schemaRequiredSet(schema map[string]any) map[string]struct{} {
	out := make(map[string]struct{})
	// Absent schemas declare no required properties.
	if len(schema) == 0 {
		return out
	}
	// Accept both Go string slices from unit fixtures and JSON-decoded []any slices.
	switch req := schema["required"].(type) {
	case []string:
		for _, item := range req {
			out[item] = struct{}{}
		}
	case []any:
		for _, item := range req {
			// Ignore malformed non-string entries inside JSON-decoded required arrays.
			if s, ok := item.(string); ok {
				out[s] = struct{}{}
			}
		}
	}
	return out
}

// schemaPropertiesMap extracts a JSON Schema's `properties` object into `map[string]map[string]any`.
func schemaPropertiesMap(schema map[string]any) map[string]map[string]any {
	// Nil or empty schemas expose no named object properties.
	if len(schema) == 0 {
		return nil
	}
	rawProps, ok := schema["properties"].(map[string]any)
	// Return nil when properties are absent, non-object, or empty.
	if !ok || len(rawProps) == 0 {
		return nil
	}
	out := make(map[string]map[string]any, len(rawProps))
	for k, v := range rawProps {
		// Retain only object-shaped property subschemas for recursive type checks.
		if propObj, isMap := v.(map[string]any); isMap {
			out[k] = propObj
		}
	}
	return out
}

// matchesPromotedAttachedUnifiedApp verifies account, pinned family, adapter kind, and runnable state for a promoted target.
func matchesPromotedAttachedUnifiedApp(scope *store.AppRuntime, accountID, familyID, activeAppID uuid.UUID) bool {
	return scope != nil &&
		scope.AppID == activeAppID &&
		scope.AccountID == accountID &&
		scope.AppFamilyID == familyID &&
		scope.Kind == store.AppKindUnifiedApp &&
		scope.Status.Runnable()
}

// matchesAttachedUnifiedApp keeps the delegated scope tied to the consumer's exact account and bundle.
func matchesAttachedUnifiedApp(scope *store.AppRuntime, accountID uuid.UUID, selected models.UnifiedAppBinding) bool {
	return scope != nil && scope.AppID == selected.AppID && scope.AccountID == accountID && scope.AppFamilyID == selected.AppFamilyID && scope.Kind == store.AppKindUnifiedApp && scope.Status.Runnable() && scope.BundleDigest == selected.BundleDigest
}

// tryAttachedUnifiedAppRun keeps attachment calls on the authenticated consumer REST endpoint.
func (s *EngineGRPCServer) tryAttachedUnifiedAppRun(w http.ResponseWriter, r *http.Request, identity auth.RuntimeIdentity, decoded restExecutionRequest) bool {
	// Ordinary operations preserve their existing dispatcher and request semantics.
	if !strings.HasPrefix(decoded.Operation, attachedAppOperationPrefix) {
		return false
	}
	if requestErr := validateUnifiedAppRESTControls(decoded, "function"); requestErr != nil {
		writeRESTExecutionError(w, requestErr)
		return true
	}
	result, err := s.ExecuteAttachedUnifiedApp(r.Context(), identity, strings.TrimPrefix(decoded.Operation, attachedAppOperationPrefix), decoded.Input)
	// Do not leak dependency existence or route a rejected alias into physical execution.
	if err != nil {
		writeRESTExecutionError(w, newRESTExecutionError(http.StatusConflict, "unified_app_unavailable", "attached Unified App is unavailable; check access and the version receiving traffic"))
		return true
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(result)
	return true
}
