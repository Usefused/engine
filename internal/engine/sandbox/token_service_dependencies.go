package sandbox

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/executionappvm"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/google/uuid"
)

const maxDependencyTraversalSteps = 4096

// TokenServiceDependencyInput carries the normalized operations, events, and version pins
// from an execution token request whose direct and transitive workspace services must be resolved.
type TokenServiceDependencyInput struct {
	AllowedOperations []string
	AllowedEvents     []string
	VersionPins       map[string]string
}

// ResolvedServiceDependency describes one workspace service reachable directly or through Capability Apps.
type ResolvedServiceDependency struct {
	ServiceID   uuid.UUID
	ServiceSlug string
	ViaApps     []string
}

// PinnedCapabilityAppVersion records the exact Capability App release resolved during dependency traversal.
type PinnedCapabilityAppVersion struct {
	AppID   uuid.UUID
	Version string
}

// ResolvedAppDependency describes one Capability App family reachable directly or transitively.
type ResolvedAppDependency struct {
	AppFamilyID uuid.UUID
	AppSlug     string
	OwnerTeamID *uuid.UUID
}

// TokenServiceDependencyResolution holds the deduplicated workspace services, Capability App families,
// and exact Capability App version pins resolved for an Execution Grant specification.
type TokenServiceDependencyResolution struct {
	Services       []ResolvedServiceDependency
	Apps           []ResolvedAppDependency
	AppVersionPins map[string]PinnedCapabilityAppVersion
}

// serviceDependencyAccumulator deduplicates one workspace service and tracks all Capability App slugs reaching it.
type serviceDependencyAccumulator struct {
	serviceID   uuid.UUID
	serviceSlug string
	viaApps     map[string]struct{}
}

// tokenDependencyTraversal holds per-request caches and cycle/depth guards during dependency resolution.
type tokenDependencyTraversal struct {
	resolver     *FlatCatalogResolver
	services     []store.WorkspaceService
	tokenPins    map[string]string
	appCache     map[string]CapabilityAppSnapshot
	appFound     map[string]bool
	resolved     map[uuid.UUID]*serviceDependencyAccumulator
	resolvedApps map[uuid.UUID]ResolvedAppDependency
	pinnedApps   map[string]PinnedCapabilityAppVersion
	activeStack  map[string]bool
	steps        int
}

// ResolveTokenServiceDependencies resolves every workspace service referenced directly by AllowedOperations
// and AllowedEvents as well as transitively through Capability App manifests (up to maxCapabilityRecursionDepth).
func (r *FlatCatalogResolver) ResolveTokenServiceDependencies(
	ctx context.Context,
	input TokenServiceDependencyInput,
) (*TokenServiceDependencyResolution, error) {
	// Fail closed when the catalog resolver is unconfigured.
	if r == nil {
		return nil, ErrFlatCatalogUnavailable
	}
	services, err := r.listWorkspaceServices(ctx)
	// Abort dependency analysis if active workspace services cannot be loaded.
	if err != nil {
		return nil, err
	}

	traversal := &tokenDependencyTraversal{
		resolver:     r,
		services:     services,
		tokenPins:    input.VersionPins,
		appCache:     make(map[string]CapabilityAppSnapshot),
		appFound:     make(map[string]bool),
		resolved:     make(map[uuid.UUID]*serviceDependencyAccumulator),
		resolvedApps: make(map[uuid.UUID]ResolvedAppDependency),
		pinnedApps:   make(map[string]PinnedCapabilityAppVersion),
		activeStack:  make(map[string]bool),
	}

	// Traverse every direct allow entry (native services and Capability Apps, including target wildcards).
	for _, rawOp := range input.AllowedOperations {
		if err := traversal.resolveOperation(ctx, rawOp, 0, nil, true); err != nil {
			return nil, err
		}
	}

	// Resolve every subscribed webhook event selector to its owning workspace service.
	for _, rawEv := range input.AllowedEvents {
		if err := traversal.resolveEvent(rawEv); err != nil {
			return nil, err
		}
	}

	return traversal.result(), nil
}

// resolveOperation resolves one flat-catalog operation (service or Capability App) and recurses through manifests.
func (t *tokenDependencyTraversal) resolveOperation(
	ctx context.Context,
	rawOp string,
	depth int,
	viaChain []string,
	allowWildcard bool,
) error {
	// Guard against pathological diamond fan-out while still supporting legitimate multi-hop graphs.
	t.steps++
	if t.steps > maxDependencyTraversalSteps {
		return ErrCapabilityRecursionLimitExceeded
	}

	baseTarget, hasSurface, activity, effectivePin, err := parseDependencyOperation(rawOp, t.tokenPins, allowWildcard)
	// Fail closed on malformed operation syntax or conflicting version pins.
	if err != nil {
		return err
	}

	svc, svcFound, svcErr := matchWorkspaceServiceByTarget(t.services, baseTarget)
	// Fail closed on ambiguous bare-slug suffix collisions across workspace services.
	if svcErr != nil {
		return svcErr
	}
	appSnap, appFound, appErr := t.lookupCapabilityApp(ctx, baseTarget)
	// Propagate capability app lookup or ambiguity failures fail-closed.
	if appErr != nil {
		return appErr
	}
	// Reject targets where both a workspace service and a Capability App claim the same slug.
	if svcFound && appFound {
		return ErrFlatCatalogTargetAmbiguous
	}
	// Secondary surfaces (/mcp and /a2a) apply strictly to workspace services, never Capability Apps.
	if hasSurface && !svcFound {
		return ErrFlatCatalogOperationNotFound
	}
	// Record leaf native service dependencies with any transitive Capability App lineage,
	// then traverse any workspace-local after_hooks PII plugin service dependencies.
	if svcFound {
		t.recordService(svc, baseTarget, viaChain)
		return t.resolveServiceAfterHookDependencies(ctx, svc, effectivePin, viaChain)
	}
	// Traverse sealed v1 Capability App manifests when target uniquely matches a Capability App.
	if appFound {
		return t.resolveCapabilityApp(ctx, appSnap, baseTarget, activity, effectivePin, depth, viaChain)
	}
	return ErrFlatCatalogOperationNotFound
}

// resolveCapabilityApp pins the resolved Capability App release, parses its full sealed v1 manifest
// (including entry.Operations), and recursively resolves all referenced downstream operations.
func (t *tokenDependencyTraversal) resolveCapabilityApp(
	ctx context.Context,
	appSnap CapabilityAppSnapshot,
	target, activity, pin string,
	depth int,
	viaChain []string,
) error {
	// Enforce the exact runtime recursion ceiling (maxCapabilityRecursionDepth = 8) before parsing manifests.
	if depth > maxCapabilityRecursionDepth {
		return ErrCapabilityRecursionLimitExceeded
	}
	version, err := selectCapabilityAppVersion(appSnap.Versions, pin)
	// Fail closed when no runnable Capability App release matches the effective version pin.
	if err != nil {
		return err
	}
	// Missing bundles or manifests cannot prove downstream dependencies and must fail closed.
	if version.Bundle == nil || len(version.Bundle.Manifest) == 0 {
		return ErrCapabilityBundleInvalid
	}
	// Parse with ParseCapabilityAppManifest (never parsePublicCapabilityManifest) so entry.Operations are preserved.
	manifest, err := executionappvm.ParseCapabilityAppManifest(version.Bundle.Manifest)
	// Reject corrupt, legacy, or tampered manifests fail-closed.
	if err != nil || manifest.App.Name != target {
		return ErrCapabilityBundleInvalid
	}

	// Pin the resolved Capability App release and reject contradictory multi-version references in one token.
	pinned := PinnedCapabilityAppVersion{AppID: version.AppID, Version: version.Version}
	if existing, exists := t.pinnedApps[target]; exists {
		if existing.AppID != pinned.AppID || existing.Version != pinned.Version {
			return ErrFlatCatalogVersionNotFound
		}
	} else {
		t.pinnedApps[target] = pinned
	}
	// Record the resolved Capability App family so team-owned Capability Apps can require owning-team approval.
	if appSnap.AppFamilyID != uuid.Nil {
		var ownerCopy *uuid.UUID
		// Copy optional owner team UUID defensively so callers cannot mutate shared snapshot state.
		if appSnap.OwnerTeamID != nil && *appSnap.OwnerTeamID != uuid.Nil {
			copied := *appSnap.OwnerTeamID
			ownerCopy = &copied
		}
		t.resolvedApps[appSnap.AppFamilyID] = ResolvedAppDependency{
			AppFamilyID: appSnap.AppFamilyID,
			AppSlug:     target,
			OwnerTeamID: ownerCopy,
		}
	}

	entryNames, err := selectManifestEntryNames(manifest, activity)
	// Fail closed when a named Capability App entry does not exist in the sealed manifest.
	if err != nil {
		return err
	}

	nextVia := make([]string, len(viaChain)+1)
	copy(nextVia, viaChain)
	nextVia[len(viaChain)] = target

	for _, entryName := range entryNames {
		entryManifest := manifest.Entries[entryName]
		// Re-validate entry operation syntax defensively before traversing downstream targets.
		if err := executionappvm.ValidateCapabilityEntryManifest(entryName, entryManifest); err != nil {
			return ErrCapabilityBundleInvalid
		}
		stackKey := target + "@" + version.Version + ":" + entryName
		// Break cyclic Capability App references cleanly without infinite recursion while still collecting all reachable services.
		if t.activeStack[stackKey] {
			continue
		}
		t.activeStack[stackKey] = true
		for _, downstreamOp := range entryManifest.Operations {
			// Manifest operations are always concrete ("<target>[@ver]:<op>"), never wildcards.
			if err := t.resolveOperation(ctx, downstreamOp, depth+1, nextVia, false); err != nil {
				delete(t.activeStack, stackKey)
				return err
			}
		}
		delete(t.activeStack, stackKey)
	}
	return nil
}

// resolveEvent resolves one normalized `<service>:<event>`, `<service>/<hook>:<event>`,
// `@<provider>/<slug>:<event>`, or `@<provider>/<slug>/<hook>:<event>` selector to its owning workspace service.
func (t *tokenDependencyTraversal) resolveEvent(rawEv string) error {
	trimmed := strings.TrimSpace(rawEv)
	source, eventName, hasColon := strings.Cut(trimmed, ":")
	// Event selectors require both a source and an event name (or '*').
	if !hasColon || source == "" || eventName == "" {
		return ErrFlatCatalogOperationInvalid
	}
	serviceTarget, _, _, valid := auth.SplitEventSource(source)
	// Validate plain or provider-scoped service target and optional single-segment webhook name fail-closed.
	if !valid {
		return ErrFlatCatalogOperationInvalid
	}
	svc, found, err := matchWorkspaceServiceByTarget(t.services, serviceTarget)
	// Fail closed on ambiguous bare-slug suffix collisions across workspace services.
	if err != nil {
		return err
	}
	// Unknown event services cannot prove ownership state and must fail closed.
	if !found {
		return ErrFlatCatalogOperationNotFound
	}
	t.recordService(svc, serviceTarget, nil)
	return nil
}

// lookupCapabilityApp loads and caches a Capability App snapshot for target without scanning unrelated families.
func (t *tokenDependencyTraversal) lookupCapabilityApp(ctx context.Context, target string) (CapabilityAppSnapshot, bool, error) {
	// Reuse already-loaded snapshots so multi-entry and nested graphs avoid duplicate database queries.
	if found, cached := t.appFound[target]; cached {
		return t.appCache[target], found, nil
	}
	apps, err := t.resolver.listCapabilityApps(ctx, map[string]struct{}{target: {}})
	// Surface capability app store errors fail-closed.
	if err != nil {
		return CapabilityAppSnapshot{}, false, err
	}
	snap, found, err := matchCapabilityAppByTarget(apps, target)
	// Surface ambiguous capability app slugs fail-closed.
	if err != nil {
		return CapabilityAppSnapshot{}, false, err
	}
	t.appFound[target] = found
	if found {
		t.appCache[target] = snap
	}
	return snap, found, nil
}

// recordService adds a resolved workspace service and merges any Capability App slugs that reached it.
func (t *tokenDependencyTraversal) recordService(svc store.WorkspaceService, target string, viaChain []string) {
	acc, exists := t.resolved[svc.ServiceID]
	if !exists {
		acc = &serviceDependencyAccumulator{
			serviceID:   svc.ServiceID,
			serviceSlug: normalizeRawServiceSlug(svc.ServiceSlug, target),
			viaApps:     make(map[string]struct{}),
		}
		t.resolved[svc.ServiceID] = acc
	}
	for _, appSlug := range viaChain {
		// Record every Capability App along the transitive chain for reviewer visibility.
		if appSlug != "" {
			acc.viaApps[appSlug] = struct{}{}
		}
	}
}

// resolveServiceAfterHookDependencies inspects svc's effective WorkspaceExecutionPolicyOverride.AfterHooks
// and recursively traverses any PII plugin service targets into t.resolved with cycle and step guards.
func (t *tokenDependencyTraversal) resolveServiceAfterHookDependencies(
	ctx context.Context,
	svc store.WorkspaceService,
	pin string,
	viaChain []string,
) error {
	// Skip hook dependency traversal when the resolver was constructed without a policy store.
	if t.resolver == nil || t.resolver.policyStore == nil {
		return nil
	}
	versionID, err := t.resolveServiceVersionIDForPolicy(ctx, svc, pin)
	// Propagate genuine version-store failures fail-closed.
	if err != nil {
		return err
	}
	stackKey := "service-after-hooks:" + svc.ServiceID.String() + ":" + versionID.String()
	// Terminate cyclic after_hooks service references safely without infinite recursion.
	if t.activeStack[stackKey] {
		return nil
	}
	t.activeStack[stackKey] = true
	defer delete(t.activeStack, stackKey)

	override, err := t.resolver.policyStore.GetEffectiveWorkspaceExecutionPolicyOverride(ctx, svc.ServiceID, versionID)
	// Fail closed on policy lookup failures so required PII plugin service dependencies cannot be omitted.
	if err != nil {
		return err
	}
	// Services without an execution policy override or without after_hooks add no plugin dependencies.
	if override == nil || len(override.AfterHooks) == 0 {
		return nil
	}

	for _, hook := range override.AfterHooks {
		// Manual fields-only hooks do not invoke a custom PII plugin service.
		if strings.TrimSpace(hook.Service) == "" {
			continue
		}
		// Enforce the shared step ceiling against pathological fan-out graphs.
		t.steps++
		if t.steps > maxDependencyTraversalSteps {
			return ErrCapabilityRecursionLimitExceeded
		}
		hookTarget, hookPin, _, parseErr := fusedobject.ParseAfterHookServiceRef(hook.Service)
		// Reject malformed stored hook references fail-closed.
		if parseErr != nil {
			return ErrFlatCatalogOperationInvalid
		}
		hookSvc, hookFound, matchErr := matchWorkspaceServiceByTarget(t.services, hookTarget)
		// Fail closed on ambiguous bare-slug suffix collisions across workspace services.
		if matchErr != nil {
			return matchErr
		}
		// Check for Capability App slug collisions to stay consistent with flat-catalog resolution.
		_, appFound, appErr := t.lookupCapabilityApp(ctx, hookTarget)
		if appErr != nil {
			return appErr
		}
		if hookFound && appFound {
			return ErrFlatCatalogTargetAmbiguous
		}
		// Missing PII plugin workspace services cannot be resolved or authorized and must fail closed.
		if !hookFound {
			return ErrFlatCatalogOperationNotFound
		}
		effectiveHookPin := hookPin
		// Fall back to any token-level pin for the plugin service only when the hook did not pin a version itself.
		if effectiveHookPin == "" {
			tokenPin, pinErr := lookupTokenVersionPin(t.tokenPins, hookTarget)
			// Reject contradictory mixed-case duplicate pins on the token fail-closed.
			if pinErr != nil {
				return pinErr
			}
			effectiveHookPin = tokenPin
		}
		t.recordService(hookSvc, hookTarget, viaChain)
		// Recursively traverse any nested after_hooks configured on the PII plugin service.
		if err := t.resolveServiceAfterHookDependencies(ctx, hookSvc, effectiveHookPin, viaChain); err != nil {
			return err
		}
	}
	return nil
}

// resolveServiceVersionIDForPolicy resolves the enabled ServiceVersionID matching pin for effective policy lookup,
// falling back to svc.ServiceVersionID (or uuid.Nil for service-default lookup) when version rows are absent.
func (t *tokenDependencyTraversal) resolveServiceVersionIDForPolicy(
	ctx context.Context,
	svc store.WorkspaceService,
	pin string,
) (uuid.UUID, error) {
	// Without a workspace store, fall back to any version ID already stamped on the service row.
	if t.resolver == nil || t.resolver.workspaceStore == nil {
		return svc.ServiceVersionID, nil
	}
	version, err := t.resolver.resolveWorkspaceServiceVersion(ctx, svc.ServiceID, pin)
	// Minimal test fixtures that omit version rows still resolve service-default policy overrides cleanly.
	if errors.Is(err, ErrFlatCatalogVersionNotFound) {
		return svc.ServiceVersionID, nil
	}
	// Propagate genuine version-store failures fail-closed.
	if err != nil {
		return uuid.Nil, err
	}
	return version.ServiceVersionID, nil
}

// result materializes the deterministically sorted deduplicated service dependencies and Capability App pins.
func (t *tokenDependencyTraversal) result() *TokenServiceDependencyResolution {
	out := make([]ResolvedServiceDependency, 0, len(t.resolved))
	for _, acc := range t.resolved {
		var viaApps []string
		// Preserve nil ViaApps for direct-only dependencies so JSON omits the empty field cleanly.
		if len(acc.viaApps) > 0 {
			viaApps = sortedMapKeys(acc.viaApps)
		}
		out = append(out, ResolvedServiceDependency{
			ServiceID:   acc.serviceID,
			ServiceSlug: acc.serviceSlug,
			ViaApps:     viaApps,
		})
	}
	// Deterministic ordering keeps approval snapshots, audit diffs, and CLI output stable.
	sort.Slice(out, func(i, j int) bool {
		if out[i].ServiceSlug != out[j].ServiceSlug {
			return out[i].ServiceSlug < out[j].ServiceSlug
		}
		return out[i].ServiceID.String() < out[j].ServiceID.String()
	})
	appsOut := make([]ResolvedAppDependency, 0, len(t.resolvedApps))
	for _, appDep := range t.resolvedApps {
		appsOut = append(appsOut, appDep)
	}
	// Deterministic ordering keeps Capability App approval snapshots and CLI plans reproducible.
	sort.Slice(appsOut, func(i, j int) bool {
		if appsOut[i].AppSlug != appsOut[j].AppSlug {
			return appsOut[i].AppSlug < appsOut[j].AppSlug
		}
		return appsOut[i].AppFamilyID.String() < appsOut[j].AppFamilyID.String()
	})
	return &TokenServiceDependencyResolution{
		Services:       out,
		Apps:           appsOut,
		AppVersionPins: t.pinnedApps,
	}
}

// parseDependencyOperation parses "<target>[/mcp|/a2a][@version]:<activity>" (optionally permitting '*' activity)
// and reconciles any inline version pin against tokenPins keyed on the base service/app target.
func parseDependencyOperation(rawOp string, tokenPins map[string]string, allowWildcard bool) (baseTarget string, hasSurface bool, activity, effectivePin string, err error) {
	trimmed := strings.TrimSpace(rawOp)
	rawTarget, rawActivity, hasColon := strings.Cut(trimmed, ":")
	// Every catalog operation requires an explicit "<target>:<activity>" separator.
	if !hasColon || rawTarget == "" || rawActivity == "" {
		return "", false, "", "", ErrFlatCatalogOperationInvalid
	}
	// Admit wildcard '*' only on top-level token allowlists, never inside sealed app manifests.
	if rawActivity == "*" {
		if !allowWildcard {
			return "", false, "", "", ErrFlatCatalogOperationInvalid
		}
	} else if !isValidFlatActivity(rawActivity) {
		return "", false, "", "", ErrFlatCatalogOperationInvalid
	}

	// Split optional '@<pin>' BEFORE lowercasing (after '/' for scoped targets) so prerelease tag case stays intact.
	rawBase, inlinePin, hasAt, splitOK := auth.SplitCatalogTargetAndPin(rawTarget)
	// Reject malformed scoped targets missing '/' or carrying extra '@' delimiters fail-closed.
	if !splitOK {
		return "", false, "", "", ErrFlatCatalogOperationInvalid
	}
	opTarget := strings.ToLower(rawBase)
	resolvedBase, _, surfacePresent, validTarget := auth.SplitOperationTarget(opTarget)
	// Validate base target slug and optional /mcp or /a2a surface, and reject empty trailing '@' suffixes.
	if !validTarget || (hasAt && strings.TrimSpace(inlinePin) == "") {
		return "", false, "", "", ErrFlatCatalogOperationInvalid
	}
	tokenPin, err := lookupTokenVersionPin(tokenPins, resolvedBase)
	// Reject contradictory mixed-case duplicate pins fail-closed.
	if err != nil {
		return "", false, "", "", err
	}
	effectivePin, err = reconcileCapabilityVersionPin(strings.TrimSpace(inlinePin), tokenPin)
	// Reject incompatible inline and token-level version pins fail-closed.
	if err != nil {
		return "", false, "", "", err
	}
	return resolvedBase, surfacePresent, rawActivity, effectivePin, nil
}

// selectManifestEntryNames returns the sorted list of manifest entry names selected by activity ('*' or exact name).
func selectManifestEntryNames(manifest executionappvm.CapabilityAppManifest, activity string) ([]string, error) {
	// Target wildcards ("app:*") authorize every exported entry in the resolved Capability App release.
	if activity == "*" {
		names := make([]string, 0, len(manifest.Entries))
		for name := range manifest.Entries {
			names = append(names, name)
		}
		sort.Strings(names)
		return names, nil
	}
	// Concrete function selectors require an exact match in manifest.Entries.
	if _, exists := manifest.Entries[activity]; !exists {
		return nil, ErrFlatCatalogOperationNotFound
	}
	return []string{activity}, nil
}
