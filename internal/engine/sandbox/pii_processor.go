package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/executionappvm"
	"github.com/Usefused/engine/internal/shared/fusedobject"
)

const piiMinSubstringMatchLen = 4

// ErrPIIHookBlocked signals that an after-hook PII plugin failed under fail-closed "block" policy.
var ErrPIIHookBlocked = errors.New("pii after-hook failed closed")

type piiSkipContextKey struct{}

// contextWithSkipPII marks ctx so internal Engine-registered PII plugin dispatches never recurse into PII hooks.
func contextWithSkipPII(ctx context.Context) context.Context {
	// Fall back to Background when callers supply a nil context defensively.
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, piiSkipContextKey{}, true)
}

// shouldSkipPII reports whether ctx belongs to an internal PII plugin invocation.
func shouldSkipPII(ctx context.Context) bool {
	// Nil contexts never opt out of PII protection.
	if ctx == nil {
		return false
	}
	skip, _ := ctx.Value(piiSkipContextKey{}).(bool)
	return skip
}

// PIITaintTable tracks raw PII string values observed across internal service calls and nested
// Capability Apps during one root capability invocation so return values are tokenized by value
// regardless of output property key names.
type PIITaintTable struct {
	mu     sync.RWMutex
	values map[string]struct{}
}

// NewPIITaintTable allocates an empty thread-safe value taint table.
func NewPIITaintTable() *PIITaintTable {
	return &PIITaintTable{
		values: make(map[string]struct{}),
	}
}

// Add records a non-empty raw PII string value in the taint table.
func (t *PIITaintTable) Add(raw string) {
	// Ignore nil tables and empty strings that carry no sensitive content.
	if t == nil || raw == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.values[raw] = struct{}{}
}

// Merge copies all tainted values from other into t without aliasing internal maps.
func (t *PIITaintTable) Merge(other *PIITaintTable) {
	// Skip nil tables and self-merges to prevent deadlocks on re-entrant mutex acquisition.
	if t == nil || other == nil || t == other {
		return
	}
	other.mu.RLock()
	// Avoid acquiring t's write lock when the source taint table is empty.
	if len(other.values) == 0 {
		other.mu.RUnlock()
		return
	}
	copied := make([]string, 0, len(other.values))
	for val := range other.values {
		copied = append(copied, val)
	}
	other.mu.RUnlock()

	t.mu.Lock()
	defer t.mu.Unlock()
	for _, val := range copied {
		t.values[val] = struct{}{}
	}
}

// Values returns all recorded tainted values sorted longest-first (breaking ties lexicographically).
func (t *PIITaintTable) Values() []string {
	// Return nil cleanly for nil or empty tables.
	if t == nil {
		return nil
	}
	t.mu.RLock()
	// Skip allocation when no values have been tainted.
	if len(t.values) == 0 {
		t.mu.RUnlock()
		return nil
	}
	out := make([]string, 0, len(t.values))
	for val := range t.values {
		out = append(out, val)
	}
	t.mu.RUnlock()
	sortLongestFirst(out)
	return out
}

// Len returns the number of distinct tainted string values currently tracked.
func (t *PIITaintTable) Len() int {
	// Treat nil tables as empty.
	if t == nil {
		return 0
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.values)
}

// snapshot returns an immutable copy of exact values and length-guarded (>= 4) longest-first substrings.
func (t *PIITaintTable) snapshot() (map[string]struct{}, []string) {
	// Return empty sets when no taint table is configured.
	if t == nil {
		return nil, nil
	}
	t.mu.RLock()
	// Avoid allocations when the taint table contains zero entries.
	if len(t.values) == 0 {
		t.mu.RUnlock()
		return nil, nil
	}
	exact := make(map[string]struct{}, len(t.values))
	substrings := make([]string, 0, len(t.values))
	for val := range t.values {
		exact[val] = struct{}{}
		// Only values of at least 4 bytes participate in substring scanning to prevent short-token false positives.
		if len(val) >= piiMinSubstringMatchLen {
			substrings = append(substrings, val)
		}
	}
	t.mu.RUnlock()
	sortLongestFirst(substrings)
	return exact, substrings
}

// PIIProcessRequest bundles inputs required to evaluate stacked service after-hooks on a native response.
type PIIProcessRequest struct {
	Hooks     []fusedobject.AfterHookPolicy
	SourceOp  string
	RawOutput []byte
	Transport string
	Identity  auth.ExecutionTokenIdentity
	Selector  TokenExecutionSelector
	Vault     *PIIVault
	Scope     PIIVaultScope
	Catalog   *FlatCatalogResolver
	Physical  *TokenPhysicalExecutor
}

// PIITaintRequest bundles inputs required to collect value-based PII taints from an internal service call
// without mutating the raw JSON payload returned to QuickJS.
type PIITaintRequest struct {
	Hooks     []fusedobject.AfterHookPolicy
	SourceOp  string
	RawOutput []byte
	Transport string
	Identity  auth.ExecutionTokenIdentity
	Selector  TokenExecutionSelector
	Catalog   *FlatCatalogResolver
	Physical  *TokenPhysicalExecutor
	Taints    *PIITaintTable
}

// ProcessNativeOutput evaluates active service after-hooks in declaration order and tokenizes
// every marked leaf and plugin-detected PII value using req.Vault scoped strictly to req.Scope.
func ProcessNativeOutput(ctx context.Context, req PIIProcessRequest) ([]byte, error) {
	// Skip processing when recursion is suppressed, no hooks exist, no payload arrived, or vault is unwired.
	if shouldSkipPII(ctx) || req.Vault == nil || len(req.Hooks) == 0 || len(req.RawOutput) == 0 {
		return req.RawOutput, nil
	}
	activeHooks := filterActiveAfterHooks(req.Hooks, req.Transport)
	// Fast-path return raw bytes with zero JSON parsing when no hooks apply to this transport.
	if len(activeHooks) == 0 {
		return req.RawOutput, nil
	}

	state, err := evaluateAfterHookPipeline(ctx, activeHooks, req.SourceOp, req.RawOutput, req.Identity, req.Selector, req.Catalog, req.Physical, false)
	// Fail closed whenever a blocking hook fails or response JSON cannot be decoded.
	if err != nil {
		return nil, err
	}
	// Preserve exact original bytes when hooks neither mutated payload nor marked any leaves or values.
	if !state.docMutated && !hasPositiveLeafMark(state.leafMarks) && len(state.valueRules) == 0 {
		return req.RawOutput, nil
	}

	tokenizedDoc, err := tokenizeNativeDocument(state.doc, nil, state.leafMarks, state.lastFalseStage, state.valueRules, req.Vault, req.Scope)
	// Fail closed on vault capacity or scope expiry errors so raw PII never leaks on failure.
	if err != nil {
		return nil, err
	}
	return encodeCompactJSON(tokenizedDoc)
}

// CollectServiceTaints runs active after-hooks on an internal service response inside a Capability App
// and adds every marked or plugin-detected PII value into req.Taints without mutating req.RawOutput.
func CollectServiceTaints(ctx context.Context, req PIITaintRequest) error {
	// Skip when recursion is suppressed, taint table is absent, or the service has no hooks or payload.
	if shouldSkipPII(ctx) || req.Taints == nil || len(req.Hooks) == 0 || len(req.RawOutput) == 0 {
		return nil
	}
	activeHooks := filterActiveAfterHooks(req.Hooks, req.Transport)
	// Skip JSON parsing completely when no hooks apply to the root transport.
	if len(activeHooks) == 0 {
		return nil
	}

	state, err := evaluateAfterHookPipeline(ctx, activeHooks, req.SourceOp, req.RawOutput, req.Identity, req.Selector, req.Catalog, req.Physical, true)
	// Propagate blocking hook failures so Capability Apps cannot receive unscrubbed data when a plugin is down.
	if err != nil {
		return err
	}

	// Record original raw values that a payload-replacing PII plugin altered or removed.
	for _, rawVal := range state.payloadChangedOriginals {
		req.Taints.Add(rawVal)
	}

	var allLeaves []piiMatchedNode
	collectSubtreeLeaves(state.doc, nil, &allLeaves)

	// Record every non-boolean primitive leaf whose final stacked mark evaluates to true.
	for _, leaf := range allLeaves {
		key := piiLeafKey(leaf.steps)
		// Only leaves explicitly remaining true after all stacked stages enter the taint table.
		if state.leafMarks[key] {
			// Skip boolean literals in value-based tainting to avoid colliding with unrelated status flags.
			if rawStr, ok := taintableLeafString(leaf.value); ok {
				req.Taints.Add(rawStr)
			}
		}
	}

	// Record plugin-detected values unless every leaf in the rule's scope was explicitly unmarked by a later hook.
	for _, rule := range state.valueRules {
		if !ruleHasActiveScopeLeaf(rule, allLeaves, state.lastFalseStage) {
			continue
		}
		for _, val := range rule.values {
			req.Taints.Add(val)
		}
	}
	return nil
}

// CollectExplicitMarksAsTaints extracts primitive leaf values marked by active usePii() calls on a
// nested child Capability App's output and adds them into parentTaints.
func CollectExplicitMarksAsTaints(
	rawOutput []byte,
	marks []executionappvm.CapabilityPIIMark,
	transport string,
	taints *PIITaintTable,
) error {
	// Skip when no taint table, no marks, or no output payload is present.
	if taints == nil || len(marks) == 0 || len(rawOutput) == 0 {
		return nil
	}
	exactPaths, patternRules := filterActiveCapabilityMarks(marks, transport)
	// Skip JSON parsing when zero usePii() marks are active for this transport.
	if len(exactPaths) == 0 && len(patternRules) == 0 {
		return nil
	}
	doc, err := decodeJSONUseNumber(rawOutput)
	// Fail closed on malformed JSON so marked child secrets cannot slip past taint propagation.
	if err != nil {
		return err
	}
	patternMatchedKeys := matchCapabilityPatternLeaves(doc, patternRules)
	collectMarkedCapabilityTaints(doc, "$", nil, false, exactPaths, patternMatchedKeys, taints)
	return nil
}

// ApplyCapabilityReturnPII tokenizes a root Capability App's return payload using both explicit
// usePii() marks (filtered by transport) and value-based taint matching across every returned value
// regardless of property key names.
func ApplyCapabilityReturnPII(
	rawOutput []byte,
	marks []executionappvm.CapabilityPIIMark,
	taints *PIITaintTable,
	transport string,
	vault *PIIVault,
	scope PIIVaultScope,
) ([]byte, error) {
	// Skip when vault is unwired or output is empty.
	if vault == nil || len(rawOutput) == 0 {
		return rawOutput, nil
	}
	exactPaths, patternRules := filterActiveCapabilityMarks(marks, transport)
	exactTaints, taintSubstrings := taints.snapshot()
	// Fast-path return raw output with zero JSON parsing when neither explicit marks nor taints apply.
	if len(exactPaths) == 0 && len(patternRules) == 0 && len(exactTaints) == 0 {
		return rawOutput, nil
	}

	doc, err := decodeJSONUseNumber(rawOutput)
	// Fail closed on invalid JSON output rather than passing raw PII back to the caller.
	if err != nil {
		return nil, err
	}
	patternMatchedKeys := matchCapabilityPatternLeaves(doc, patternRules)

	rewritten, changed, err := tokenizeCapabilityNode(
		doc,
		"$",
		nil,
		false,
		exactPaths,
		patternMatchedKeys,
		exactTaints,
		taintSubstrings,
		vault,
		scope,
	)
	// Fail closed on vault capacity or scope expiry errors so raw PII never escapes egress.
	if err != nil {
		return nil, err
	}
	// Preserve exact original JSON bytes when zero values matched explicit marks or taint entries.
	if !changed {
		return rawOutput, nil
	}
	return encodeCompactJSON(rewritten)
}

// filterActiveAfterHooks retains only hooks whose kind is "pii" and whose transport scope matches transport.
func filterActiveAfterHooks(hooks []fusedobject.AfterHookPolicy, transport string) []fusedobject.AfterHookPolicy {
	var active []fusedobject.AfterHookPolicy
	for _, hook := range hooks {
		// Ignore any non-PII hook kinds defensively.
		if hook.Kind != fusedobject.AfterHookKindPII {
			continue
		}
		// Skip mcpOnly hooks (the default) whenever execution did not originate on the MCP transport.
		if hook.EffectiveMCPOnly() && transport != auth.ExecutionTransportMCP {
			continue
		}
		active = append(active, hook)
	}
	return active
}

// piiScopedValueRule holds plugin-detected PII strings scoped to either specific leaf keys or the entire document.
type piiScopedValueRule struct {
	stage          int
	targetLeafKeys map[string]struct{}
	values         []string
}

// piiPipelineState captures the evolved JSON tree, leaf boolean marks, explicit unmark stages,
// scoped plugin value detections, and payload-diffed originals across stacked after-hooks.
type piiPipelineState struct {
	doc                     any
	docMutated              bool
	leafMarks               map[string]bool
	lastFalseStage          map[string]int
	valueRules              []piiScopedValueRule
	payloadChangedOriginals []string
}

// evaluateAfterHookPipeline executes active manual and Engine-service plugin hooks in exact declaration order.
func evaluateAfterHookPipeline(
	ctx context.Context,
	activeHooks []fusedobject.AfterHookPolicy,
	sourceOp string,
	rawOutput []byte,
	identity auth.ExecutionTokenIdentity,
	selector TokenExecutionSelector,
	catalog *FlatCatalogResolver,
	physical *TokenPhysicalExecutor,
	collectDiffOriginals bool,
) (*piiPipelineState, error) {
	doc, err := decodeJSONUseNumber(rawOutput)
	// Reject malformed JSON payloads fail-closed when PII hooks must evaluate them.
	if err != nil {
		return nil, fmt.Errorf("%w: invalid json response", ErrPIIHookBlocked)
	}
	state := &piiPipelineState{
		doc:            doc,
		leafMarks:      make(map[string]bool),
		lastFalseStage: make(map[string]int),
	}

	for stageIdx, hook := range activeHooks {
		// Manual fields-only stage runs purely in Go with zero network I/O.
		if strings.TrimSpace(hook.Service) == "" {
			if err := applyFieldMarksToState(state, hook.Fields, stageIdx); err != nil {
				return nil, fmt.Errorf("%w: %v", ErrPIIHookBlocked, err)
			}
			continue
		}

		// Engine-registered PII plugin stage dispatches internally under a recursion guard.
		pluginOutcome, pluginErr := dispatchPIIPluginStage(ctx, hook, sourceOp, state.doc, identity, selector, catalog, physical)
		// Apply per-hook failure policy (default "block" fails closed; "passthrough" logs and continues).
		if pluginErr != nil {
			if hook.EffectiveOnFailure() == fusedobject.AfterHookFailurePassthrough {
				slog.WarnContext(ctx, "PII plugin after-hook failed under passthrough policy",
					slog.String("service", hook.Service),
					slog.String("source_operation", sourceOp))
				continue
			}
			return nil, fmt.Errorf("%w: %v", ErrPIIHookBlocked, pluginErr)
		}
		// Skip response folding when scoped target fields were absent from this response.
		if pluginOutcome == nil {
			continue
		}

		// 1. Apply returned payload replacement first so subsequent field marks and stages inspect the updated tree.
		if pluginOutcome.hasPayload {
			if err := applyPluginPayloadReplacement(state, pluginOutcome, collectDiffOriginals); err != nil {
				if hook.EffectiveOnFailure() == fusedobject.AfterHookFailurePassthrough {
					slog.WarnContext(ctx, "PII plugin payload replacement failed under passthrough policy",
						slog.String("service", hook.Service),
						slog.String("source_operation", sourceOp))
					continue
				}
				return nil, fmt.Errorf("%w: %v", ErrPIIHookBlocked, err)
			}
		}

		// 2. Fold returned JSONPath boolean marks into the stacked leafMarks map so later manual stages can override them.
		if pluginOutcome.hasFields {
			if err := applyFieldMarksToState(state, pluginOutcome.fields, stageIdx); err != nil {
				if hook.EffectiveOnFailure() == fusedobject.AfterHookFailurePassthrough {
					slog.WarnContext(ctx, "PII plugin field marks failed under passthrough policy",
						slog.String("service", hook.Service),
						slog.String("source_operation", sourceOp))
					continue
				}
				return nil, fmt.Errorf("%w: %v", ErrPIIHookBlocked, err)
			}
		}

		// 3. Record plugin-detected PII string values scoped to the hook's targeted nodes (or full doc).
		if pluginOutcome.hasValues && len(pluginOutcome.values) > 0 {
			state.valueRules = append(state.valueRules, piiScopedValueRule{
				stage:          stageIdx,
				targetLeafKeys: pluginOutcome.targetLeafKeys,
				values:         pluginOutcome.values,
			})
		}
	}
	return state, nil
}

// applyFieldMarksToState folds a single stage's JSONPath->bool marks into state.leafMarks in deterministic specificity order.
func applyFieldMarksToState(state *piiPipelineState, fields map[string]bool, stageIdx int) error {
	rules, err := parseAndSortFieldRules(fields)
	// Fail closed if any stored or plugin-returned JSONPath fails strict syntax validation.
	if err != nil {
		return err
	}
	for _, rule := range rules {
		matches := matchPIIJSONPath(state.doc, rule.segments)
		for _, match := range matches {
			var leaves []piiMatchedNode
			collectSubtreeLeaves(match.value, match.steps, &leaves)
			for _, leaf := range leaves {
				key := piiLeafKey(leaf.steps)
				state.leafMarks[key] = rule.mark
				// Track the latest explicit false stage so a later false overrides earlier plugin value detections.
				if !rule.mark {
					state.lastFalseStage[key] = stageIdx
				}
			}
		}
	}
	return nil
}

// piiPluginStageResult holds the validated response shape returned by an Engine-registered PII plugin service.
type piiPluginStageResult struct {
	selectedPaths  []string
	targetMatches  []piiMatchedNode
	targetLeafKeys map[string]struct{}

	hasFields  bool
	fields     map[string]bool
	hasValues  bool
	values     []string
	hasPayload bool
	payload    any
}

// dispatchPIIPluginStage resolves and invokes one Engine-registered workspace PII service internally
// under contextWithSkipPII so plugin calls never recurse and callers never need direct allowlist access.
func dispatchPIIPluginStage(
	ctx context.Context,
	hook fusedobject.AfterHookPolicy,
	sourceOp string,
	doc any,
	identity auth.ExecutionTokenIdentity,
	callerSelector TokenExecutionSelector,
	catalog *FlatCatalogResolver,
	physical *TokenPhysicalExecutor,
) (*piiPluginStageResult, error) {
	// Require both catalog resolver and physical executor to dispatch Engine-registered plugin services.
	if catalog == nil || physical == nil {
		return nil, errors.New("pii plugin runtime dependencies unavailable")
	}
	targetSlug, versionPin, operation, err := fusedobject.ParseAfterHookServiceRef(hook.Service)
	// Reject malformed plugin service references fail-closed.
	if err != nil {
		return nil, err
	}

	selectedPaths, targetMatches, err := extractPluginTargetMatches(doc, hook.Fields)
	// Reject invalid JSONPath selectors in hook.Fields fail-closed.
	if err != nil {
		return nil, err
	}
	// Skip plugin dispatch cleanly when hook.Fields scoped specific paths that do not exist in this response.
	if len(selectedPaths) > 0 && len(targetMatches) == 0 {
		return nil, nil
	}

	resolved, err := resolvePIIPluginServiceOperation(ctx, catalog, targetSlug, versionPin, operation, identity)
	// Fail closed when the target workspace plugin service, pinned version, or operation cannot be resolved.
	if err != nil {
		return nil, err
	}

	var targetPayload any
	var targetLeafKeys map[string]struct{}
	// Send either the extracted matched field subset or the full decoded response payload.
	if len(selectedPaths) > 0 {
		targetLeafKeys = make(map[string]struct{})
		for _, m := range targetMatches {
			var leaves []piiMatchedNode
			collectSubtreeLeaves(m.value, m.steps, &leaves)
			for _, leaf := range leaves {
				targetLeafKeys[piiLeafKey(leaf.steps)] = struct{}{}
			}
		}
		// Send the single matched value directly when one node matched, or a path-keyed map when multiple matched.
		if len(targetMatches) == 1 {
			targetPayload = targetMatches[0].value
		} else {
			subset := make(map[string]any, len(targetMatches))
			for _, m := range targetMatches {
				subset[formatPIIConcretePath(m.steps)] = m.value
			}
			targetPayload = subset
		}
	} else {
		selectedPaths = []string{}
		targetPayload = doc
	}

	pluginBody := map[string]any{
		"operation": sourceOp,
		"payload":   targetPayload,
		"fields":    selectedPaths,
	}
	pluginInput := wrapPluginRequestBody(resolved.Endpoint, pluginBody)
	pluginSelector := pluginSelectorForService(resolved.ServiceMetadata, resolved.Endpoint, callerSelector)

	nativeRes, _, execErr := executeManifestAuthorizedNativeOperation(contextWithSkipPII(ctx), physical, TokenNativeExecutionRequest{
		Identity:  identity,
		Operation: resolved,
		Input:     pluginInput,
		Selector:  pluginSelector,
	})
	// Propagate transport, credential, timeout, or non-2xx provider errors so onFailure policy decides block vs passthrough.
	if execErr != nil {
		return nil, execErr
	}

	parsed, parseErr := parsePIIPluginResponse(nativeRes.Output)
	// Reject invalid or unrecognized plugin response shapes fail-closed.
	if parseErr != nil {
		return nil, parseErr
	}
	parsed.selectedPaths = selectedPaths
	parsed.targetMatches = targetMatches
	parsed.targetLeafKeys = targetLeafKeys
	return parsed, nil
}

// resolvePIIPluginServiceOperation resolves a workspace-registered PII plugin service operation without
// checking the caller token's AllowedOperations allowlist so callers cannot invoke the scrubber directly.
func resolvePIIPluginServiceOperation(
	ctx context.Context,
	catalog *FlatCatalogResolver,
	targetSlug, hookPin, operation string,
	identity auth.ExecutionTokenIdentity,
) (ResolvedFlatOperation, error) {
	// Fail closed when catalog resolution is unavailable.
	if catalog == nil {
		return ResolvedFlatOperation{}, ErrFlatCatalogUnavailable
	}
	effectivePin := strings.TrimSpace(hookPin)
	// Fall back to a token-level version pin only when the hook itself did not pin a service version.
	if effectivePin == "" {
		tokenPin, err := lookupTokenVersionPin(identity.VersionPins, targetSlug)
		// Reject conflicting mixed-case duplicate version pins fail-closed.
		if err != nil {
			return ResolvedFlatOperation{}, err
		}
		effectivePin = tokenPin
	}

	svc, svcFound, svcErr := catalog.resolveServiceTarget(ctx, targetSlug)
	// Propagate workspace service store or ambiguity errors fail-closed.
	if svcErr != nil {
		return ResolvedFlatOperation{}, svcErr
	}
	_, appFound, appErr := catalog.resolveAppTarget(ctx, targetSlug)
	// Propagate capability app lookup errors to stay consistent with flat-catalog collision rules.
	if appErr != nil {
		return ResolvedFlatOperation{}, appErr
	}
	// Reject target slugs claimed by both a service and a Capability App.
	if svcFound && appFound {
		return ResolvedFlatOperation{}, ErrFlatCatalogTargetAmbiguous
	}
	// PII plugins must strictly resolve to an active Engine-registered workspace service.
	if !svcFound {
		return ResolvedFlatOperation{}, ErrFlatCatalogOperationNotFound
	}
	// Resolve PII plugins strictly on the primary API surface ("") because after-hooks target HTTP endpoints.
	return catalog.resolveServiceOperation(ctx, svc, targetSlug, "", operation, targetSlug+":"+operation, effectivePin, identity)
}

// wrapPluginRequestBody wraps pluginBody under Endpoint.RequestContent.PayloadParameter when declared.
func wrapPluginRequestBody(endpoint *fusedobject.Endpoint, pluginBody map[string]any) map[string]any {
	// Respect OpenAPI payload wrapper parameters (e.g. "body") so Dispatcher serializes the exact JSON payload.
	if endpoint != nil && endpoint.RequestContent != nil {
		if payloadParam := strings.TrimSpace(endpoint.RequestContent.PayloadParameter); payloadParam != "" {
			return map[string]any{payloadParam: pluginBody}
		}
	}
	return pluginBody
}

// pluginSelectorForService strips source-service-specific auth/environment/resource selectors and
// forwards EndUserRef only when the PII plugin service itself requires connected OAuth/OIDC auth.
func pluginSelectorForService(
	meta *fusedobject.ServiceMetadata,
	endpoint *fusedobject.Endpoint,
	callerSelector TokenExecutionSelector,
) TokenExecutionSelector {
	var out TokenExecutionSelector
	// Forward dynamic EndUserRef only if the plugin service actually declares connected OAuth/OIDC auth.
	if meta != nil && endpoint != nil && callerSelector.EndUserRef != "" &&
		defaultConnectedAuthName(meta.AuthConfigs, endpoint.SecurityRequirements) != "" {
		out.EndUserRef = callerSelector.EndUserRef
	}
	return out
}

// extractPluginTargetMatches extracts sorted true field patterns from hookFields and returns matching
// non-null nodes in doc while respecting any false exclusions declared in the same hookFields map.
func extractPluginTargetMatches(doc any, hookFields map[string]bool) ([]string, []piiMatchedNode, error) {
	var truePaths []string
	var falsePaths []string
	for path, mark := range hookFields {
		// Partition explicit selection targets from explicit carve-out exclusions.
		if mark {
			truePaths = append(truePaths, path)
		} else {
			falsePaths = append(falsePaths, path)
		}
	}
	// Empty truePaths means the plugin inspects the full decoded response payload.
	if len(truePaths) == 0 {
		return nil, nil, nil
	}
	sort.Strings(truePaths)
	sort.Strings(falsePaths)

	excluded := make(map[string]struct{})
	for _, path := range falsePaths {
		segs, err := parsePIIJSONPath(path)
		// Validate exclusion path syntax strictly before skipping nodes.
		if err != nil {
			return nil, nil, err
		}
		for _, m := range matchPIIJSONPath(doc, segs) {
			excluded[piiLeafKey(m.steps)] = struct{}{}
		}
	}

	seen := make(map[string]struct{})
	var matches []piiMatchedNode
	for _, path := range truePaths {
		segs, err := parsePIIJSONPath(path)
		// Validate target path syntax strictly before traversing doc.
		if err != nil {
			return nil, nil, err
		}
		for _, m := range matchPIIJSONPath(doc, segs) {
			// Skip null targets since JSON null carries no PII for plugins to scan.
			if m.value == nil {
				continue
			}
			key := piiLeafKey(m.steps)
			// Skip explicitly excluded or already-collected concrete nodes.
			if _, skip := excluded[key]; skip {
				continue
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			matches = append(matches, m)
		}
	}
	return truePaths, matches, nil
}

// parsePIIPluginResponse strictly decodes a plugin service's JSON object into fields, values, and/or payload directives.
func parsePIIPluginResponse(raw []byte) (*piiPluginStageResult, error) {
	decoded, err := decodeJSONUseNumber(raw)
	// Reject non-JSON plugin outputs fail-closed.
	if err != nil {
		return nil, errors.New("pii plugin returned invalid json")
	}
	obj, ok := decoded.(map[string]any)
	// Plugin responses must always be a JSON object carrying fields, values, and/or payload.
	if !ok || obj == nil {
		return nil, errors.New("pii plugin response must be a JSON object")
	}

	res := &piiPluginStageResult{}

	// Parse optional "fields": map[string]bool marks for stacked JSONPath tokenization.
	if rawFields, exists := obj["fields"]; exists {
		fieldsObj, ok := rawFields.(map[string]any)
		// Reject non-object "fields" directives fail-closed.
		if !ok || fieldsObj == nil {
			return nil, errors.New("pii plugin fields must be a JSON object of boolean marks")
		}
		parsedFields := make(map[string]bool, len(fieldsObj))
		for path, rawBool := range fieldsObj {
			boolVal, ok := rawBool.(bool)
			// Every value in plugin-returned fields must be a strict JSON boolean.
			if !ok {
				return nil, fmt.Errorf("pii plugin fields[%q] must be a boolean", path)
			}
			// Every key in plugin-returned fields must obey canonical JSONPath grammar.
			if _, pathErr := parsePIIJSONPath(path); pathErr != nil {
				return nil, fmt.Errorf("pii plugin fields[%q]: %w", path, pathErr)
			}
			parsedFields[path] = boolVal
		}
		res.hasFields = true
		res.fields = parsedFields
	}

	// Parse optional "values": []string PII substrings detected by the plugin.
	if rawValues, exists := obj["values"]; exists {
		valSlice, ok := rawValues.([]any)
		// Reject non-array "values" directives fail-closed.
		if !ok {
			return nil, errors.New("pii plugin values must be a JSON array of strings")
		}
		seen := make(map[string]struct{}, len(valSlice))
		vals := make([]string, 0, len(valSlice))
		for _, item := range valSlice {
			strVal, ok := item.(string)
			// Every element of plugin-returned values must be a strict JSON string.
			if !ok {
				return nil, errors.New("pii plugin values entries must be strings")
			}
			// Ignore empty strings and duplicate entries cleanly.
			if strVal == "" {
				continue
			}
			if _, dup := seen[strVal]; !dup {
				seen[strVal] = struct{}{}
				vals = append(vals, strVal)
			}
		}
		sortLongestFirst(vals)
		res.hasValues = true
		res.values = vals
	}

	// Parse optional "payload": replacement value for selected fields or the entire response document.
	if rawPayload, exists := obj["payload"]; exists {
		res.hasPayload = true
		res.payload = rawPayload
	}

	// Require at least one recognized plugin response directive so accidental error envelopes never silently passthrough.
	if !res.hasFields && !res.hasValues && !res.hasPayload {
		return nil, errors.New("pii plugin response must contain at least one of fields, values, or payload")
	}
	return res, nil
}

// applyPluginPayloadReplacement applies a plugin's returned "payload" back onto state.doc and records
// any replaced or removed original leaf values when collecting Capability App taints.
func applyPluginPayloadReplacement(state *piiPipelineState, outcome *piiPluginStageResult, collectDiffOriginals bool) error {
	// Full-document replacement when the hook did not scope specific fields.
	if len(outcome.selectedPaths) == 0 {
		// Diff original vs replacement leaves before overwriting state.doc during taint collection.
		if collectDiffOriginals {
			state.payloadChangedOriginals = append(state.payloadChangedOriginals, diffChangedOriginalLeaves(state.doc, outcome.payload)...)
		}
		state.doc = outcome.payload
		state.docMutated = true
		return nil
	}

	// Single-target replacement supports both a direct replacement value and a path-keyed map.
	if len(outcome.targetMatches) == 1 {
		target := outcome.targetMatches[0]
		replacement := outcome.payload
		concretePath := formatPIIConcretePath(target.steps)
		// Unwrap path-keyed singleton maps returned by plugins that always mirror path->value envelopes.
		if payloadMap, ok := outcome.payload.(map[string]any); ok {
			if mappedVal, hasKey := payloadMap[concretePath]; hasKey && len(payloadMap) == 1 {
				replacement = mappedVal
			}
		}
		// Record altered original leaves when collecting taints for Capability Apps.
		if collectDiffOriginals {
			state.payloadChangedOriginals = append(state.payloadChangedOriginals, diffChangedOriginalLeaves(target.value, replacement)...)
		}
		state.doc = setJSONValueAtSteps(state.doc, target.steps, replacement)
		state.docMutated = true
		return nil
	}

	// Multi-target replacement requires a concrete-path-keyed JSON object mapping each modified field.
	payloadMap, ok := outcome.payload.(map[string]any)
	// Reject incompatible non-object payloads fail-closed when multiple targets were sent to the plugin.
	if !ok {
		return errors.New("pii plugin payload must be a path-keyed object when multiple fields are selected")
	}
	for _, target := range outcome.targetMatches {
		concretePath := formatPIIConcretePath(target.steps)
		replacement, hasKey := payloadMap[concretePath]
		// Leave untouched any selected field omitted by the plugin's replacement map.
		if !hasKey {
			continue
		}
		// Record altered original leaves for value-based taint tracking.
		if collectDiffOriginals {
			state.payloadChangedOriginals = append(state.payloadChangedOriginals, diffChangedOriginalLeaves(target.value, replacement)...)
		}
		state.doc = setJSONValueAtSteps(state.doc, target.steps, replacement)
		state.docMutated = true
	}
	return nil
}

// diffChangedOriginalLeaves returns original taintable leaf string values that changed or were removed in replaced.
func diffChangedOriginalLeaves(original, replaced any) []string {
	var origLeaves []piiMatchedNode
	collectSubtreeLeaves(original, nil, &origLeaves)
	var newLeaves []piiMatchedNode
	collectSubtreeLeaves(replaced, nil, &newLeaves)

	newByKey := make(map[string]string, len(newLeaves))
	for _, leaf := range newLeaves {
		if strVal, ok := taintableLeafString(leaf.value); ok {
			newByKey[piiLeafKey(leaf.steps)] = strVal
		}
	}

	var changed []string
	for _, leaf := range origLeaves {
		origStr, ok := taintableLeafString(leaf.value)
		// Skip nil, empty, and boolean leaves.
		if !ok {
			continue
		}
		newStr, exists := newByKey[piiLeafKey(leaf.steps)]
		// Any leaf whose content was altered, masked, or removed by the plugin is treated as tainted PII.
		if !exists || newStr != origStr {
			changed = append(changed, origStr)
		}
	}
	return changed
}

// tokenizeNativeDocument walks doc recursively and replaces every leaf matching final leafMarks == true
// or active scoped plugin values with session tokens from vault.
func tokenizeNativeDocument(
	node any,
	steps []piiConcreteStep,
	leafMarks map[string]bool,
	lastFalseStage map[string]int,
	valueRules []piiScopedValueRule,
	vault *PIIVault,
	scope PIIVaultScope,
) (any, error) {
	// Walk containers deterministically and rewrite primitive leaves in place on our decoded tree.
	switch typed := node.(type) {
	case map[string]any:
		keys := sortedMapStringKeys(typed)
		for _, k := range keys {
			childSteps := appendConcreteStep(steps, piiConcreteStep{key: k})
			updated, err := tokenizeNativeDocument(typed[k], childSteps, leafMarks, lastFalseStage, valueRules, vault, scope)
			// Abort immediately on vault errors so partial untokenized responses never return.
			if err != nil {
				return nil, err
			}
			typed[k] = updated
		}
		return typed, nil

	case []any:
		for i := range typed {
			childSteps := appendConcreteStep(steps, piiConcreteStep{isIndex: true, index: i})
			updated, err := tokenizeNativeDocument(typed[i], childSteps, leafMarks, lastFalseStage, valueRules, vault, scope)
			// Abort immediately on vault errors so partial untokenized responses never return.
			if err != nil {
				return nil, err
			}
			typed[i] = updated
		}
		return typed, nil

	case nil:
		return nil, nil

	default:
		key := piiLeafKey(steps)
		// Explicitly marked true leaves tokenize their entire primitive representation.
		if leafMarks[key] {
			rawStr, ok := explicitMarkLeafString(typed)
			// Skip empty values that carry no sensitive content.
			if !ok {
				return typed, nil
			}
			return vault.Tokenize(scope, rawStr)
		}
		// Apply any plugin-detected value rules active for this leaf (and not overridden by a later false mark).
		activeVals := activePluginValuesForLeaf(key, lastFalseStage, valueRules)
		// Fast-path return when no plugin value rules target this leaf.
		if len(activeVals) == 0 {
			return typed, nil
		}
		return applyValueListToLeaf(typed, activeVals, vault, scope)
	}
}

// activePluginValuesForLeaf collects deduplicated longest-first values from plugin rules whose scope includes leafKey
// and that were not overridden by a later explicit false mark on leafKey.
func activePluginValuesForLeaf(leafKey string, lastFalseStage map[string]int, valueRules []piiScopedValueRule) []string {
	// Skip scanning when no plugin emitted value lists.
	if len(valueRules) == 0 {
		return nil
	}
	falseStage, hasFalse := lastFalseStage[leafKey]
	var seen map[string]struct{}
	var out []string
	for _, rule := range valueRules {
		// Honor later explicit false overrides against earlier plugin detections.
		if hasFalse && falseStage > rule.stage {
			continue
		}
		// Restrict scoped plugin rules to their selected target leaves.
		if rule.targetLeafKeys != nil {
			if _, inScope := rule.targetLeafKeys[leafKey]; !inScope {
				continue
			}
		}
		// Lazily initialize dedup map only when at least one rule matches this leaf.
		if seen == nil {
			seen = make(map[string]struct{})
		}
		for _, val := range rule.values {
			if _, dup := seen[val]; !dup {
				seen[val] = struct{}{}
				out = append(out, val)
			}
		}
	}
	sortLongestFirst(out)
	return out
}

// ruleHasActiveScopeLeaf reports whether at least one leaf in rule's scope survived later explicit false overrides.
func ruleHasActiveScopeLeaf(rule piiScopedValueRule, leaves []piiMatchedNode, lastFalseStage map[string]int) bool {
	// Whole-document plugin rules with empty leaf sets (e.g. non-primitive docs) still keep their values unless explicitly unmarked.
	if len(leaves) == 0 {
		return rule.targetLeafKeys == nil
	}
	for _, leaf := range leaves {
		key := piiLeafKey(leaf.steps)
		// Check only leaves within the plugin rule's target scope when scoped.
		if rule.targetLeafKeys != nil {
			if _, inScope := rule.targetLeafKeys[key]; !inScope {
				continue
			}
		}
		falseStage, hasFalse := lastFalseStage[key]
		// If any target leaf was not unmarked by a later hook, the rule remains active.
		if !hasFalse || falseStage < rule.stage {
			return true
		}
	}
	return false
}

// applyValueListToLeaf tokenizes a primitive leaf if it exactly equals any value in vals,
// or (for string leaves) replaces every substring in vals of length >= 4 longest-first without corrupting emitted tokens.
func applyValueListToLeaf(leaf any, vals []string, vault *PIIVault, scope PIIVaultScope) (any, error) {
	rawStr, ok := taintableLeafString(leaf)
	// Non-string/non-number leaves (e.g. booleans) do not participate in value-list replacement.
	if !ok {
		return leaf, nil
	}
	for _, v := range vals {
		// Exact match tokenizes even values shorter than piiMinSubstringMatchLen (e.g. 3-char names).
		if rawStr == v {
			return vault.Tokenize(scope, rawStr)
		}
	}
	strLeaf, isString := leaf.(string)
	// Substring scanning applies only to string leaves, never numeric literals.
	if !isString {
		return leaf, nil
	}
	substrings := make([]string, 0, len(vals))
	for _, v := range vals {
		// Guard substring matching to values of at least 4 bytes to prevent short-token false positives.
		if len(v) >= piiMinSubstringMatchLen {
			substrings = append(substrings, v)
		}
	}
	// Skip scanning when no values meet the substring length threshold.
	if len(substrings) == 0 {
		return leaf, nil
	}
	replaced, _, err := replaceSubstringsWithVault(strLeaf, substrings, vault, scope)
	// Propagate vault errors fail-closed.
	if err != nil {
		return nil, err
	}
	return replaced, nil
}

// piiTextSegment represents one piece of a string during multi-substring replacement,
// marking already-emitted "{{pii:tok_...}}" tokens immutable so shorter substrings cannot corrupt them.
type piiTextSegment struct {
	text     string
	replaced bool
}

// replaceSubstringsWithVault replaces all occurrences of longest-first substrings (len >= 4) in s
// with session tokens from vault using segment partitioning so emitted tokens are never re-matched.
func replaceSubstringsWithVault(s string, sortedSubstrings []string, vault *PIIVault, scope PIIVaultScope) (string, bool, error) {
	// Skip empty strings or empty candidate lists immediately.
	if s == "" || len(sortedSubstrings) == 0 {
		return s, false, nil
	}
	segments := []piiTextSegment{{text: s, replaced: false}}
	anyReplaced := false

	for _, sub := range sortedSubstrings {
		// Enforce minimum length defensively even if callers pass unfiltered slices.
		if len(sub) < piiMinSubstringMatchLen {
			continue
		}
		var tok string
		tokResolved := false
		var nextSegments []piiTextSegment
		matchedThisSub := false

		for idx, seg := range segments {
			// Never scan inside already-emitted PII tokens.
			if seg.replaced || !strings.Contains(seg.text, sub) {
				// Append untouched segments only once we've allocated nextSegments.
				if matchedThisSub {
					nextSegments = append(nextSegments, seg)
				}
				continue
			}
			// Lazily allocate nextSegments and copy prior untouched segments only on first match.
			if !matchedThisSub {
				nextSegments = make([]piiTextSegment, 0, len(segments)+2)
				nextSegments = append(nextSegments, segments[:idx]...)
				matchedThisSub = true
			}
			// Tokenize sub lazily only when it actually occurs in an untouched segment of s.
			if !tokResolved {
				var err error
				tok, err = vault.Tokenize(scope, sub)
				// Fail closed on vault capacity or scope expiry errors.
				if err != nil {
					return "", false, err
				}
				tokResolved = true
			}
			rem := seg.text
			for {
				pos := strings.Index(rem, sub)
				// Emit trailing unmatched text once all occurrences in this segment are replaced.
				if pos < 0 {
					if rem != "" {
						nextSegments = append(nextSegments, piiTextSegment{text: rem, replaced: false})
					}
					break
				}
				// Preserve unmatched prefix text before the matched substring.
				if pos > 0 {
					nextSegments = append(nextSegments, piiTextSegment{text: rem[:pos], replaced: false})
				}
				nextSegments = append(nextSegments, piiTextSegment{text: tok, replaced: true})
				anyReplaced = true
				rem = rem[pos+len(sub):]
			}
		}
		// Swap in partitioned segments only when this substring matched at least once.
		if matchedThisSub {
			segments = nextSegments
		}
	}

	// Return original string with zero extra allocations when no substrings matched.
	if !anyReplaced {
		return s, false, nil
	}
	var b strings.Builder
	for _, seg := range segments {
		b.WriteString(seg.text)
	}
	return b.String(), true, nil
}

// filterActiveCapabilityMarks splits active CapabilityPIIMark entries into O(1) exact canonical paths
// and optional pattern rules (for any mark containing wildcards or recursive descent).
func filterActiveCapabilityMarks(marks []executionappvm.CapabilityPIIMark, transport string) (map[string]struct{}, [][]piiPathSegment) {
	var exact map[string]struct{}
	var patterns [][]piiPathSegment
	for _, mark := range marks {
		// Skip mcpOnly marks when execution originated outside the MCP transport.
		if mark.MCPOnly && transport != auth.ExecutionTransportMCP {
			continue
		}
		// Route wildcard or recursive-descent paths to the pattern matcher and concrete paths to exact lookup.
		if strings.Contains(mark.Path, "[*]") || strings.Contains(mark.Path, "..") {
			if segs, err := parsePIIJSONPath(mark.Path); err == nil {
				patterns = append(patterns, segs)
			}
			continue
		}
		if exact == nil {
			exact = make(map[string]struct{})
		}
		exact[mark.Path] = struct{}{}
	}
	return exact, patterns
}

// matchCapabilityPatternLeaves expands any wildcard/descent capability marks into matched concrete leaf keys.
func matchCapabilityPatternLeaves(doc any, patterns [][]piiPathSegment) map[string]struct{} {
	// Skip work when all marks are concrete paths (the common QuickJS usePii case).
	if len(patterns) == 0 {
		return nil
	}
	matched := make(map[string]struct{})
	for _, segs := range patterns {
		for _, m := range matchPIIJSONPath(doc, segs) {
			var leaves []piiMatchedNode
			collectSubtreeLeaves(m.value, m.steps, &leaves)
			for _, leaf := range leaves {
				matched[piiLeafKey(leaf.steps)] = struct{}{}
			}
		}
	}
	return matched
}

// collectMarkedCapabilityTaints walks a nested child app's decoded output and records primitive leaf values
// under any active explicit usePii() mark into parent taints.
func collectMarkedCapabilityTaints(
	node any,
	curPath string,
	steps []piiConcreteStep,
	markedByAncestor bool,
	exactPaths map[string]struct{},
	patternMatchedKeys map[string]struct{},
	taints *PIITaintTable,
) {
	isMarked := markedByAncestor
	// Activate subtree marking when the current concrete path matches an explicit usePii() wrapper.
	if !isMarked {
		_, isMarked = exactPaths[curPath]
	}

	// Recurse through objects and arrays deterministically while recording marked primitive leaves.
	switch typed := node.(type) {
	case map[string]any:
		for _, k := range sortedMapStringKeys(typed) {
			collectMarkedCapabilityTaints(
				typed[k],
				curPath+"."+k,
				appendConcreteStep(steps, piiConcreteStep{key: k}),
				isMarked,
				exactPaths,
				patternMatchedKeys,
				taints,
			)
		}
	case []any:
		for i, elem := range typed {
			collectMarkedCapabilityTaints(
				elem,
				curPath+"["+strconv.Itoa(i)+"]",
				appendConcreteStep(steps, piiConcreteStep{isIndex: true, index: i}),
				isMarked,
				exactPaths,
				patternMatchedKeys,
				taints,
			)
		}
	case nil:
		return
	default:
		// Also honor wildcard/descent mark matches on the concrete leaf key.
		if !isMarked && len(patternMatchedKeys) > 0 {
			_, isMarked = patternMatchedKeys[piiLeafKey(steps)]
		}
		// Record non-boolean primitive leaves under active marks into the parent's taint table.
		if isMarked {
			if rawStr, ok := taintableLeafString(typed); ok {
				taints.Add(rawStr)
			}
		}
	}
}

// tokenizeCapabilityNode recursively walks a root Capability App's return JSON tree, tokenizing:
// (1) any leaf at or under an active explicit CapabilityPIIMark,
// (2) any string/number leaf whose exact string representation exists in exactTaints, and
// (3) any tainted substring (>= 4 bytes, longest-first) embedded inside a string leaf.
func tokenizeCapabilityNode(
	node any,
	curPath string,
	steps []piiConcreteStep,
	markedByAncestor bool,
	exactPaths map[string]struct{},
	patternMatchedKeys map[string]struct{},
	exactTaints map[string]struct{},
	taintSubstrings []string,
	vault *PIIVault,
	scope PIIVaultScope,
) (any, bool, error) {
	isMarked := markedByAncestor
	// Activate subtree marking whenever the current concrete path matches an active usePii() mark.
	if !isMarked {
		_, isMarked = exactPaths[curPath]
	}

	// Recursively walk containers and evaluate every primitive leaf regardless of property key names.
	switch typed := node.(type) {
	case map[string]any:
		changed := false
		for _, k := range sortedMapStringKeys(typed) {
			nextVal, childChanged, err := tokenizeCapabilityNode(
				typed[k],
				curPath+"."+k,
				appendConcreteStep(steps, piiConcreteStep{key: k}),
				isMarked,
				exactPaths,
				patternMatchedKeys,
				exactTaints,
				taintSubstrings,
				vault,
				scope,
			)
			// Fail closed immediately on vault tokenization errors.
			if err != nil {
				return nil, false, err
			}
			// Record mutations only when a descendant actually changed.
			if childChanged {
				typed[k] = nextVal
				changed = true
			}
		}
		return typed, changed, nil

	case []any:
		changed := false
		for i, elem := range typed {
			nextVal, childChanged, err := tokenizeCapabilityNode(
				elem,
				curPath+"["+strconv.Itoa(i)+"]",
				appendConcreteStep(steps, piiConcreteStep{isIndex: true, index: i}),
				isMarked,
				exactPaths,
				patternMatchedKeys,
				exactTaints,
				taintSubstrings,
				vault,
				scope,
			)
			// Fail closed immediately on vault tokenization errors.
			if err != nil {
				return nil, false, err
			}
			// Record mutations only when an array element actually changed.
			if childChanged {
				typed[i] = nextVal
				changed = true
			}
		}
		return typed, changed, nil

	case nil:
		return nil, false, nil

	default:
		// Check wildcard/descent pattern matches for this concrete leaf when present.
		if !isMarked && len(patternMatchedKeys) > 0 {
			_, isMarked = patternMatchedKeys[piiLeafKey(steps)]
		}
		// 1. Explicit usePii() mark tokenizes the leaf value directly.
		if isMarked {
			rawStr, ok := explicitMarkLeafString(typed)
			// Skip empty strings that carry no PII.
			if !ok {
				return typed, false, nil
			}
			tok, err := vault.Tokenize(scope, rawStr)
			// Fail closed on vault capacity or expired scope errors.
			if err != nil {
				return nil, false, err
			}
			return tok, tok != rawStr || !isStringValue(typed), nil
		}

		// 2. Exact value-based taint match (ignores property key names completely).
		rawStr, ok := taintableLeafString(typed)
		// Booleans and empty strings do not participate in value-based taint matching.
		if !ok {
			return typed, false, nil
		}
		if _, exactHit := exactTaints[rawStr]; exactHit {
			tok, err := vault.Tokenize(scope, rawStr)
			// Fail closed on vault capacity or expired scope errors.
			if err != nil {
				return nil, false, err
			}
			return tok, true, nil
		}

		// 3. Length-guarded (>= 4 bytes, longest-first) substring taint match inside returned strings.
		strLeaf, isString := typed.(string)
		// Substring scanning applies strictly to string leaves with at least one eligible tainted substring.
		if !isString || len(taintSubstrings) == 0 {
			return typed, false, nil
		}
		replaced, didReplace, err := replaceSubstringsWithVault(strLeaf, taintSubstrings, vault, scope)
		// Fail closed on vault capacity or expired scope errors.
		if err != nil {
			return nil, false, err
		}
		return replaced, didReplace, nil
	}
}

// piiPathSegKind enumerates the four supported JSONPath traversal primitives.
type piiPathSegKind int

const (
	piiPathSegProp piiPathSegKind = iota
	piiPathSegDescentProp
	piiPathSegWildcard
	piiPathSegIndex
)

// piiPathSegment represents one compiled step in a validated JSONPath expression.
type piiPathSegment struct {
	kind  piiPathSegKind
	prop  string
	index int
}

// piiFieldRule pairs a parsed JSONPath expression with its original source string and boolean mark.
type piiFieldRule struct {
	raw        string
	mark       bool
	segments   []piiPathSegment
	hasDescent bool
	wildcards  int
}

// piiConcreteStep identifies one concrete object key or array index along a resolved JSON node path.
type piiConcreteStep struct {
	isIndex bool
	key     string
	index   int
}

// piiMatchedNode pairs a matched JSON value with its exact concrete path from the document root.
type piiMatchedNode struct {
	steps []piiConcreteStep
	value any
}

// parseAndSortFieldRules parses all JSONPath keys in fields and orders them deterministically from
// most general to most specific so single-hook carve-outs (e.g. "$.customer": true + "$.customer.id": false)
// behave identically regardless of Go map iteration order.
func parseAndSortFieldRules(fields map[string]bool) ([]piiFieldRule, error) {
	rules := make([]piiFieldRule, 0, len(fields))
	for raw, mark := range fields {
		segs, err := parsePIIJSONPath(raw)
		// Reject malformed JSONPath selectors fail-closed.
		if err != nil {
			return nil, err
		}
		hasDescent := false
		wildcards := 0
		for _, seg := range segs {
			// Track recursive-descent segments as the broadest selector class.
			if seg.kind == piiPathSegDescentProp {
				hasDescent = true
			}
			// Count array wildcards so concrete array indices override "[*]" deterministically.
			if seg.kind == piiPathSegWildcard {
				wildcards++
			}
		}
		rules = append(rules, piiFieldRule{
			raw:        raw,
			mark:       mark,
			segments:   segs,
			hasDescent: hasDescent,
			wildcards:  wildcards,
		})
	}
	// Order general selectors before specific ones, and true marks before false carve-outs at equal specificity.
	sort.Slice(rules, func(i, j int) bool {
		// Recursive-descent patterns apply before anchored paths.
		if rules[i].hasDescent != rules[j].hasDescent {
			return rules[i].hasDescent
		}
		// Shallower ancestor paths apply before deeper descendant paths.
		if len(rules[i].segments) != len(rules[j].segments) {
			return len(rules[i].segments) < len(rules[j].segments)
		}
		// More wildcards apply before concrete index paths of the same length.
		if rules[i].wildcards != rules[j].wildcards {
			return rules[i].wildcards > rules[j].wildcards
		}
		// Positive marks apply before explicit false unmarks at equal specificity.
		if rules[i].mark != rules[j].mark {
			return rules[i].mark
		}
		return rules[i].raw < rules[j].raw
	})
	return rules, nil
}

// parsePIIJSONPath parses the supported Fused JSONPath subset ("$", ".prop", "..prop", "[*]", "[<idx>]").
func parsePIIJSONPath(path string) ([]piiPathSegment, error) {
	// Reject empty, oversized, or non-root-anchored paths fail-closed.
	if len(path) == 0 || len(path) > fusedobject.MaxAfterHookPathBytes || path[0] != '$' {
		return nil, fmt.Errorf("invalid JSONPath %q", path)
	}
	var segs []piiPathSegment
	for i := 1; i < len(path); {
		// Parse each segment strictly according to its leading delimiter ('.' or '[').
		switch path[i] {
		case '.':
			kind := piiPathSegProp
			i++
			// Recognize recursive descent ("..prop") when a second dot immediately follows.
			if i < len(path) && path[i] == '.' {
				kind = piiPathSegDescentProp
				i++
			}
			start := i
			for i < len(path) && path[i] != '.' && path[i] != '[' {
				// Reject whitespace, control bytes, or unsupported punctuation inside property segments.
				if !isPIIPathIdentByte(path[i]) {
					return nil, fmt.Errorf("invalid JSONPath character %q in %q", path[i], path)
				}
				i++
			}
			// Reject trailing dots or empty property names such as "$." or "$...a".
			if i == start {
				return nil, fmt.Errorf("empty property segment in JSONPath %q", path)
			}
			segs = append(segs, piiPathSegment{kind: kind, prop: path[start:i]})

		case '[':
			closeRel := strings.IndexByte(path[i+1:], ']')
			// Reject unclosed bracket selectors.
			if closeRel < 0 {
				return nil, fmt.Errorf("unclosed bracket in JSONPath %q", path)
			}
			inside := path[i+1 : i+1+closeRel]
			// Distinguish wildcard array traversal "[*]" from non-negative integer index "[<idx>]".
			if inside == "*" {
				segs = append(segs, piiPathSegment{kind: piiPathSegWildcard})
			} else {
				// Require a non-empty bounded non-negative base-10 integer index.
				if len(inside) == 0 || len(inside) > 10 {
					return nil, fmt.Errorf("invalid bracket selector %q in JSONPath %q", inside, path)
				}
				for j := 0; j < len(inside); j++ {
					// Reject signs, spaces, and non-digit characters inside numeric brackets.
					if inside[j] < '0' || inside[j] > '9' {
						return nil, fmt.Errorf("invalid array index %q in JSONPath %q", inside, path)
					}
				}
				idx, err := strconv.Atoi(inside)
				// Reject overflowing integer indices fail-closed.
				if err != nil || idx < 0 {
					return nil, fmt.Errorf("invalid array index %q in JSONPath %q", inside, path)
				}
				segs = append(segs, piiPathSegment{kind: piiPathSegIndex, index: idx})
			}
			i = i + 1 + closeRel + 1

		default:
			return nil, fmt.Errorf("unexpected character %q in JSONPath %q", path[i], path)
		}
	}
	return segs, nil
}

// isPIIPathIdentByte reports whether b is valid inside a dot-delimited JSONPath property name.
func isPIIPathIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '-'
}

// matchPIIJSONPath evaluates parsed JSONPath segments against root and returns deduplicated matched nodes
// in deterministic traversal order.
func matchPIIJSONPath(root any, segs []piiPathSegment) []piiMatchedNode {
	var rawMatches []piiMatchedNode
	matchPIIJSONPathRec(root, nil, segs, &rawMatches)
	// Deduplicate concrete node paths that could be visited twice by overlapping descent patterns.
	if len(rawMatches) <= 1 {
		return rawMatches
	}
	seen := make(map[string]struct{}, len(rawMatches))
	out := make([]piiMatchedNode, 0, len(rawMatches))
	for _, m := range rawMatches {
		key := piiLeafKey(m.steps)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, m)
	}
	return out
}

// matchPIIJSONPathRec recursively matches remaining JSONPath segments from node at steps.
func matchPIIJSONPathRec(node any, steps []piiConcreteStep, segs []piiPathSegment, out *[]piiMatchedNode) {
	// Reaching the end of the segment list records the current node as a match.
	if len(segs) == 0 {
		*out = append(*out, piiMatchedNode{steps: cloneConcreteSteps(steps), value: node})
		return
	}
	seg := segs[0]
	rest := segs[1:]

	// Advance according to the active JSONPath segment kind.
	switch seg.kind {
	case piiPathSegProp:
		obj, ok := node.(map[string]any)
		// Direct property selectors match only JSON objects containing seg.prop.
		if !ok {
			return
		}
		child, exists := obj[seg.prop]
		// Missing properties produce zero matches without error.
		if !exists {
			return
		}
		matchPIIJSONPathRec(child, appendConcreteStep(steps, piiConcreteStep{key: seg.prop}), rest, out)

	case piiPathSegWildcard:
		arr, ok := node.([]any)
		// Array wildcard "[*]" traverses every element of a JSON array in index order.
		if !ok {
			return
		}
		for i, elem := range arr {
			matchPIIJSONPathRec(elem, appendConcreteStep(steps, piiConcreteStep{isIndex: true, index: i}), rest, out)
		}

	case piiPathSegIndex:
		arr, ok := node.([]any)
		// Numeric bracket indices match only in-bounds array elements.
		if !ok || seg.index < 0 || seg.index >= len(arr) {
			return
		}
		matchPIIJSONPathRec(arr[seg.index], appendConcreteStep(steps, piiConcreteStep{isIndex: true, index: seg.index}), rest, out)

	case piiPathSegDescentProp:
		matchRecursiveDescentProp(node, steps, seg.prop, rest, out)
	}
}

// matchRecursiveDescentProp searches node and every descendant object/array for property prop,
// continuing segment matching with rest at each occurrence.
func matchRecursiveDescentProp(node any, steps []piiConcreteStep, prop string, rest []piiPathSegment, out *[]piiMatchedNode) {
	// Recursively walk both objects and arrays in deterministic key/index order.
	switch typed := node.(type) {
	case map[string]any:
		for _, k := range sortedMapStringKeys(typed) {
			child := typed[k]
			childSteps := appendConcreteStep(steps, piiConcreteStep{key: k})
			// Match this property whenever its key equals the recursive-descent target name.
			if k == prop {
				matchPIIJSONPathRec(child, childSteps, rest, out)
			}
			// Continue descending into every child value in case nested objects also contain prop.
			matchRecursiveDescentProp(child, childSteps, prop, rest, out)
		}
	case []any:
		for i, elem := range typed {
			matchRecursiveDescentProp(elem, appendConcreteStep(steps, piiConcreteStep{isIndex: true, index: i}), prop, rest, out)
		}
	}
}

// collectSubtreeLeaves recursively appends every non-nil primitive leaf under node in deterministic order.
func collectSubtreeLeaves(node any, steps []piiConcreteStep, out *[]piiMatchedNode) {
	// Recurse through objects and arrays; record non-nil primitives directly.
	switch typed := node.(type) {
	case map[string]any:
		for _, k := range sortedMapStringKeys(typed) {
			collectSubtreeLeaves(typed[k], appendConcreteStep(steps, piiConcreteStep{key: k}), out)
		}
	case []any:
		for i, elem := range typed {
			collectSubtreeLeaves(elem, appendConcreteStep(steps, piiConcreteStep{isIndex: true, index: i}), out)
		}
	case nil:
		return
	default:
		*out = append(*out, piiMatchedNode{steps: cloneConcreteSteps(steps), value: typed})
	}
}

// setJSONValueAtSteps writes newVal at the exact concrete path steps inside root and returns the updated root.
func setJSONValueAtSteps(root any, steps []piiConcreteStep, newVal any) any {
	// Empty steps replace the root JSON document directly.
	if len(steps) == 0 {
		return newVal
	}
	cur := root
	for i := 0; i < len(steps)-1; i++ {
		step := steps[i]
		// Navigate down concrete index or object-property containers.
		if step.isIndex {
			arr, ok := cur.([]any)
			// Stop safely if an earlier mutation changed the container shape or length.
			if !ok || step.index < 0 || step.index >= len(arr) {
				return root
			}
			cur = arr[step.index]
		} else {
			obj, ok := cur.(map[string]any)
			// Stop safely if an earlier mutation replaced the parent object.
			if !ok {
				return root
			}
			next, exists := obj[step.key]
			// Stop safely if the intermediate key no longer exists.
			if !exists {
				return root
			}
			cur = next
		}
	}
	last := steps[len(steps)-1]
	// Mutate the target slot inside its direct parent container.
	if last.isIndex {
		if arr, ok := cur.([]any); ok && last.index >= 0 && last.index < len(arr) {
			arr[last.index] = newVal
		}
	} else {
		if obj, ok := cur.(map[string]any); ok {
			obj[last.key] = newVal
		}
	}
	return root
}

// piiLeafKey encodes steps into a collision-free internal key distinguishing nested keys from keys containing dots.
func piiLeafKey(steps []piiConcreteStep) string {
	// Root document encodes directly as "$".
	if len(steps) == 0 {
		return "$"
	}
	var b strings.Builder
	b.WriteByte('$')
	for _, s := range steps {
		// Encode array indices as "[i]" and object keys with length prefixes to prevent separator collisions.
		if s.isIndex {
			b.WriteByte('[')
			b.WriteString(strconv.Itoa(s.index))
			b.WriteByte(']')
		} else {
			b.WriteByte('.')
			b.WriteString(strconv.Itoa(len(s.key)))
			b.WriteByte(':')
			b.WriteString(s.key)
		}
	}
	return b.String()
}

// formatPIIConcretePath renders concrete steps into human-readable canonical JSONPath notation (e.g. "$.items[0].email").
func formatPIIConcretePath(steps []piiConcreteStep) string {
	var b strings.Builder
	b.WriteByte('$')
	for _, s := range steps {
		// Render array elements with bracket indices and object properties with dot notation.
		if s.isIndex {
			b.WriteByte('[')
			b.WriteString(strconv.Itoa(s.index))
			b.WriteByte(']')
		} else {
			b.WriteByte('.')
			b.WriteString(s.key)
		}
	}
	return b.String()
}

// appendConcreteStep returns a newly allocated slice extending steps with next so sibling recursions never alias.
func appendConcreteStep(steps []piiConcreteStep, next piiConcreteStep) []piiConcreteStep {
	out := make([]piiConcreteStep, len(steps)+1)
	copy(out, steps)
	out[len(steps)] = next
	return out
}

// cloneConcreteSteps copies steps defensively so recorded matches remain immutable.
func cloneConcreteSteps(steps []piiConcreteStep) []piiConcreteStep {
	// Preserve nil for root matches cleanly.
	if len(steps) == 0 {
		return nil
	}
	out := make([]piiConcreteStep, len(steps))
	copy(out, steps)
	return out
}

// decodeJSONUseNumber decodes one complete JSON document using json.Number to preserve exact numeric precision.
func decodeJSONUseNumber(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	// Reject syntactically invalid JSON fail-closed.
	if err := dec.Decode(&val); err != nil {
		return nil, err
	}
	// Reject trailing tokens after the root JSON document fail-closed.
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected trailing JSON data")
	}
	return val, nil
}

// encodeCompactJSON marshals val into compact JSON without HTML escaping.
func encodeCompactJSON(val any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	// Propagate unexpected serialization errors fail-closed.
	if err := enc.Encode(val); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// explicitMarkLeafString converts a primitive leaf at an explicitly marked path to a non-empty raw string.
func explicitMarkLeafString(val any) (string, bool) {
	// Support strings, exact JSON numbers, and explicitly marked booleans while skipping empty strings.
	switch typed := val.(type) {
	case string:
		// Empty strings carry no sensitive content.
		if typed == "" {
			return "", false
		}
		return typed, true
	case json.Number:
		s := typed.String()
		// Empty number literals cannot exist in valid JSON, guard defensively.
		if s == "" {
			return "", false
		}
		return s, true
	case bool:
		return strconv.FormatBool(typed), true
	default:
		return "", false
	}
}

// taintableLeafString extracts a non-empty string representation for value-based tainting (strings and JSON numbers only).
func taintableLeafString(val any) (string, bool) {
	// Exclude booleans from value-based tainting so "true"/"false" never collide with unrelated response flags.
	switch typed := val.(type) {
	case string:
		// Empty strings carry no sensitive content.
		if typed == "" {
			return "", false
		}
		return typed, true
	case json.Number:
		s := typed.String()
		// Guard against empty json.Number defensively.
		if s == "" {
			return "", false
		}
		return s, true
	default:
		return "", false
	}
}

// isStringValue reports whether val is already a Go string.
func isStringValue(val any) bool {
	_, ok := val.(string)
	return ok
}

// hasPositiveLeafMark reports whether at least one leaf mark in marks is true.
func hasPositiveLeafMark(marks map[string]bool) bool {
	for _, marked := range marks {
		// Return early as soon as any positive mark is found.
		if marked {
			return true
		}
	}
	return false
}

// sortedMapStringKeys returns the keys of m sorted lexicographically for deterministic traversal.
func sortedMapStringKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// sortLongestFirst orders strings descending by byte length, breaking ties lexicographically for determinism.
func sortLongestFirst(vals []string) {
	sort.Slice(vals, func(i, j int) bool {
		// Match longer values first so compound values (e.g. full email) supersede shorter substrings.
		if len(vals[i]) != len(vals[j]) {
			return len(vals[i]) > len(vals[j])
		}
		return vals[i] < vals[j]
	})
}
