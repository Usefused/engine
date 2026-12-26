package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/strictjson"
	"github.com/google/uuid"
)

const (
	webhookHookTimeout  = 20 * time.Second
	maxWebhookHookCalls = 8
)

var (
	// Compile-time check that EngineGRPCServer satisfies sandbox.LifecycleHookExecutor.
	_ sandbox.LifecycleHookExecutor = (*EngineGRPCServer)(nil)

	// webhookRegisterURLKeys lists provider request fields overridden to the Engine-owned callbackURL.
	webhookRegisterURLKeys = map[string]struct{}{
		"url":          {},
		"callback_url": {},
		"callbackurl":  {},
		"webhook_url":  {},
		"webhookurl":   {},
		"target_url":   {},
		"targeturl":    {},
		"address":      {},
		"endpoint":     {},
	}
	// webhookRegisterEventKeys lists provider request fields overridden to the Engine-owned events list.
	webhookRegisterEventKeys = map[string]struct{}{
		"events":      {},
		"event_types": {},
		"eventtypes":  {},
		"topics":      {},
	}
	// webhookRemoveIDKeys lists provider request fields pinned to the exact stored remote_id on removal.
	webhookRemoveIDKeys = map[string]struct{}{
		"id":              {},
		"subscription_id": {},
		"subscriptionid":  {},
		"remote_id":       {},
		"remoteid":        {},
		"hook_id":         {},
		"hookid":          {},
		"webhook_id":      {},
		"webhookid":       {},
		"channel_id":      {},
		"channelid":       {},
	}
)

// RegisterWebhookHook executes a Manifest v2 webhook_register hook inside the sandbox while
// enforcing the Engine-owned callbackURL, events, scope, and non-weakenable Go secret scrubbing.
func (s *EngineGRPCServer) RegisterWebhookHook(ctx context.Context, req sandbox.WebhookLifecycleHookRegisterRequest) (sandbox.WebhookLifecycleHookRegisterResult, error) {
	var result sandbox.WebhookLifecycleHookRegisterResult
	hookCtx, cancel := context.WithTimeout(ctx, webhookHookTimeout)
	defer cancel()

	// Reject any attempt to weaken Engine-owned secret extraction via an author-supplied seal flag.
	if req.SealRequested {
		result.ErrorCode = "webhook_seal_override_forbidden"
		return result, errors.New("webhook seal option cannot be overridden")
	}
	// Reject registration without an Engine-owned ingress callback URL.
	if strings.TrimSpace(req.CallbackURL) == "" {
		result.ErrorCode = "callback_url_missing"
		return result, errors.New("engine callback URL is required")
	}
	// Require immutable registering app and handler entry identity before looking up the bundle.
	if req.Subscription.RegisteringAppID == nil || *req.Subscription.RegisteringAppID == uuid.Nil ||
		req.Subscription.RegisterHookEntryID == nil || strings.TrimSpace(*req.Subscription.RegisterHookEntryID) == "" {
		result.ErrorCode = "webhook_hook_binding_invalid"
		return result, errors.New("webhook register hook binding is incomplete")
	}
	// Fail closed when the caller did not supply an operation dispatcher.
	if req.DispatchOperation == nil {
		result.ErrorCode = "webhook_hook_dispatcher_unavailable"
		return result, errors.New("webhook hook dispatcher is unavailable")
	}

	appID := *req.Subscription.RegisteringAppID
	entryID := strings.TrimSpace(*req.Subscription.RegisterHookEntryID)
	bundle, manifest, found, reqErr := findVerifiedUnifiedAppBundleFromStore(hookCtx, s.store, appID)
	// Missing or tampered bundles fail closed before executing any authored hook code.
	if reqErr != nil || !found || manifest == nil {
		result.ErrorCode = "webhook_hook_bundle_unavailable"
		return result, errors.New("webhook register hook bundle is unavailable")
	}
	binding, err := findPinnedWebhookLifecycleBinding(manifest, "webhook_register", req.Subscription.ServiceID, entryID)
	// Refuse execution when the manifest does not declare this exact lifecycle binding.
	if err != nil {
		result.ErrorCode = "webhook_hook_binding_invalid"
		return result, err
	}
	allowedOps := resolveWebhookHookAllowedOps(manifest, binding, req.Subscription)
	events := req.Events
	// Encode empty events as [] rather than JSON null so authored hooks can iterate safely.
	if events == nil {
		events = []string{}
	}
	// Pass ONLY Engine-owned non-secret inputs into JS; channel tokens stay strictly in Go.
	inputJSON, err := json.Marshal(struct {
		URL    string   `json:"url"`
		Events []string `json:"events"`
		Scope  string   `json:"scope"`
	}{
		URL:    req.CallbackURL,
		Events: events,
		Scope:  req.Scope,
	})
	// Abort before starting the sandbox if Engine-owned hook input cannot be serialized.
	if err != nil {
		result.ErrorCode = "webhook_hook_input_invalid"
		return result, err
	}
	controls, err := sandbox.NewCapabilityDeterminism()
	// Refuse hook execution if sandbox determinism controls cannot be initialized.
	if err != nil {
		result.ErrorCode = "webhook_hook_runtime_unavailable"
		return result, err
	}
	host := &webhookHookHost{
		mode:         "register",
		webhook:      req.Webhook,
		subscription: req.Subscription,
		allowedOps:   allowedOps,
		callbackURL:  req.CallbackURL,
		events:       events,
		scope:        req.Scope,
		secretPaths:  append([]string(nil), req.SecretPaths...),
		extraSecrets: nonEmptySlice(req.ChannelToken),
		dispatch:     req.DispatchOperation,
	}
	familyID := uuid.Nil
	// Propagate the registering app family ID into runtime identity when recorded on the subscription.
	if req.Subscription.RegisteringAppFamilyID != nil {
		familyID = *req.Subscription.RegisteringAppFamilyID
	}
	identity := auth.RuntimeIdentity{
		AccountID:   req.Webhook.AccountID,
		AppFamilyID: familyID,
		AppID:       appID,
		Kind:        store.AppKindUnifiedApp,
	}
	rawOutput, runErr := s.runUnifiedAppWorker(hookCtx, identity, []byte(bundle.BundleJS), entryID, inputJSON, host, controls)

	host.mu.Lock()
	result.StatusCode = host.lastStatus
	result.Ambiguous = host.ambiguous
	result.ExtractedSecrets = append([]string(nil), host.extractedSecrets...)
	secretErr := host.secretErr
	host.mu.Unlock()

	// Preserve secret-missing / secret-ambiguous errors distinctly from generic JS runtime failures.
	if secretErr != nil {
		result.ErrorCode = classifyWebhookSecretError(secretErr)
		return result, secretErr
	}
	// Surface transport uncertainty explicitly so callers reconcile instead of blindly duplicating subscriptions.
	if result.Ambiguous {
		result.ErrorCode = "register_outcome_ambiguous"
		return result, errors.New("webhook registration outcome is ambiguous")
	}
	// Always set the bounded failure code directly when the JS worker failed after passing earlier checks.
	if runErr != nil {
		result.ErrorCode = "webhook_register_hook_failed"
		return result, errors.New("webhook register hook execution failed")
	}

	parsed, err := decodeWebhookRegisterOutput(rawOutput, append(result.ExtractedSecrets, req.ChannelToken)...)
	// Reject malformed hook outputs or responses that echoed secret material out of the sandbox.
	if err != nil {
		result.ErrorCode = "webhook_register_output_invalid"
		return result, err
	}
	// Require a secret to have been extracted in Go when the contract declares a secret path.
	if len(req.SecretPaths) > 0 && len(result.ExtractedSecrets) == 0 {
		result.ErrorCode = "webhook_secret_missing"
		return result, sandbox.ErrWebhookSecretMissing
	}
	result.RemoteID = parsed.RemoteID
	result.ResourceID = parsed.ResourceID
	result.ExpiresAt = parsed.ExpiresAt
	return result, nil
}

// RemoveWebhookHook executes a Manifest v2 webhook_remove hook pinned strictly to the
// subscription's original registering_app_id, remove_hook_entry_id, and remote_id.
func (s *EngineGRPCServer) RemoveWebhookHook(ctx context.Context, req sandbox.WebhookLifecycleHookRemoveRequest) (sandbox.WebhookLifecycleHookRemoveResult, error) {
	var result sandbox.WebhookLifecycleHookRemoveResult
	hookCtx, cancel := context.WithTimeout(ctx, webhookHookTimeout)
	defer cancel()

	// Refuse removal without immutable registering app, entry, and remote subscription identity.
	if req.RegisteringAppID == uuid.Nil || strings.TrimSpace(req.RemoveHookEntryID) == "" || strings.TrimSpace(req.RemoteSubscriptionID) == "" {
		result.ErrorCode = "webhook_remove_binding_invalid"
		return result, errors.New("webhook remove hook binding is incomplete")
	}
	// Fail closed when the caller did not supply an operation dispatcher.
	if req.DispatchOperation == nil {
		result.ErrorCode = "webhook_hook_dispatcher_unavailable"
		return result, errors.New("webhook hook dispatcher is unavailable")
	}
	bundle, manifest, found, reqErr := findVerifiedUnifiedAppBundleFromStore(hookCtx, s.store, req.RegisteringAppID)
	// Never reinterpret an old subscription using a newer promoted deployment if its original bundle is unavailable.
	if reqErr != nil || !found || manifest == nil {
		result.ErrorCode = "webhook_hook_bundle_unavailable"
		return result, errors.New("webhook remove hook bundle is unavailable")
	}
	entryID := strings.TrimSpace(req.RemoveHookEntryID)
	binding, err := findPinnedWebhookLifecycleBinding(manifest, "webhook_remove", req.Subscription.ServiceID, entryID)
	// Refuse teardown when the original manifest does not declare this exact remove hook binding.
	if err != nil {
		result.ErrorCode = "webhook_remove_binding_invalid"
		return result, err
	}
	allowedOps := resolveWebhookHookAllowedOps(manifest, binding, req.Subscription)
	inputJSON, err := json.Marshal(struct {
		RemoteSubscriptionID string `json:"remoteSubscriptionId"`
		Scope                string `json:"scope"`
	}{
		RemoteSubscriptionID: req.RemoteSubscriptionID,
		Scope:                string(req.Subscription.Scope),
	})
	// Abort before starting the sandbox if teardown input cannot be serialized.
	if err != nil {
		result.ErrorCode = "webhook_hook_input_invalid"
		return result, err
	}
	controls, err := sandbox.NewCapabilityDeterminism()
	// Refuse hook execution if sandbox determinism controls cannot be initialized.
	if err != nil {
		result.ErrorCode = "webhook_hook_runtime_unavailable"
		return result, err
	}
	host := &webhookHookHost{
		mode:                 "remove",
		webhook:              req.Webhook,
		subscription:         req.Subscription,
		allowedOps:           allowedOps,
		remoteSubscriptionID: strings.TrimSpace(req.RemoteSubscriptionID),
		dispatch:             req.DispatchOperation,
	}
	familyID := uuid.Nil
	// Propagate the registering app family ID into runtime identity when recorded on the subscription.
	if req.Subscription.RegisteringAppFamilyID != nil {
		familyID = *req.Subscription.RegisteringAppFamilyID
	}
	identity := auth.RuntimeIdentity{
		AccountID:   req.Webhook.AccountID,
		AppFamilyID: familyID,
		AppID:       req.RegisteringAppID,
		Kind:        store.AppKindUnifiedApp,
	}
	_, runErr := s.runUnifiedAppWorker(hookCtx, identity, []byte(bundle.BundleJS), entryID, inputJSON, host, controls)

	host.mu.Lock()
	result.StatusCode = host.lastStatus
	result.Blocked = host.blocked
	result.CleanupBlockedReason = host.cleanupBlockedReason
	lastErr := host.lastDispatchErr
	host.mu.Unlock()

	// Check 404/410 FIRST so a vanished remote subscription completes idempotently even if
	// the hook or dispatcher also surfaced an error alongside the status code.
	if result.StatusCode == http.StatusNotFound || result.StatusCode == http.StatusGone {
		return result, nil
	}
	// Map revoked or forbidden teardown outcomes directly to bounded cleanup-blocked codes.
	if result.Blocked {
		// Distinguish permission denial (403) from revoked/expired auth (401) for operator remediation.
		if result.StatusCode == http.StatusForbidden {
			result.ErrorCode = "provider_forbidden"
		} else {
			result.ErrorCode = "provider_unauthorized"
		}
		return result, errors.New("webhook cleanup blocked by revoked credentials")
	}
	// Sanitize dispatch errors rather than returning raw h.lastDispatchErr so provider secrets never leak.
	if lastErr != nil {
		var reconnectErr *sandbox.ReconnectRequiredError
		// Treat reconnect-required errors and missing connections as blocked teardown pending user re-auth.
		if errors.As(lastErr, &reconnectErr) || strings.Contains(strings.ToLower(lastErr.Error()), "auth connection not found") {
			result.Blocked = true
			result.CleanupBlockedReason = "credential_revoked"
			result.ErrorCode = "provider_unauthorized"
			return result, errors.New("webhook cleanup blocked by revoked credentials")
		}
		// Preserve secret-free context sentinels for retry classification.
		if errors.Is(lastErr, context.DeadlineExceeded) {
			result.ErrorCode = "provider_timeout"
			return result, context.DeadlineExceeded
		}
		// Preserve cancellation distinctly so callers do not classify shutdown as a provider failure.
		if errors.Is(lastErr, context.Canceled) {
			result.ErrorCode = "context_canceled"
			return result, context.Canceled
		}
		result.ErrorCode = "webhook_remove_hook_failed"
		return result, errors.New("webhook remove hook dispatch failed")
	}
	// Return a bounded error code when the JS hook exited abnormally after dispatch checks passed.
	if runErr != nil {
		result.ErrorCode = "webhook_remove_hook_failed"
		return result, errors.New("webhook remove hook execution failed")
	}
	return result, nil
}

// findPinnedWebhookLifecycleBinding verifies that the manifest declares the exact
// (phase, service, handlerEntryId) lifecycle hook binding before execution.
func findPinnedWebhookLifecycleBinding(manifest *UnifiedAppManifestV2, phase string, serviceID uuid.UUID, entryID string) (ManifestV2LifecycleBinding, error) {
	serviceIDsByLocal := make(map[string]string, len(manifest.Services))
	for _, svc := range manifest.Services {
		serviceIDsByLocal[svc.LocalID] = svc.ServiceID
	}
	wantService := serviceID.String()
	for _, lc := range manifest.Lifecycle {
		// Match only the requested lifecycle phase and pinned handler entry ID.
		if lc.Phase != phase || lc.HandlerEntryID != entryID {
			continue
		}
		// Require the binding's local service alias to resolve to the subscription's exact service ID.
		if !strings.EqualFold(serviceIDsByLocal[lc.ServiceLocalID], wantService) {
			continue
		}
		// Reject bindings pointing at an entry missing from the verified manifest.
		if findManifestV2Entry(manifest, lc.HandlerEntryID) == nil {
			return ManifestV2LifecycleBinding{}, fmt.Errorf("%s handler entry %q is missing", phase, entryID)
		}
		return lc, nil
	}
	return ManifestV2LifecycleBinding{}, fmt.Errorf("%s lifecycle binding %q not found for service", phase, entryID)
}

// resolveWebhookHookAllowedOps indexes ONLY the operation pins explicitly approved on the hook binding.
func resolveWebhookHookAllowedOps(manifest *UnifiedAppManifestV2, binding ManifestV2LifecycleBinding, sub store.WebhookSubscription) map[string]ManifestV2OperationPin {
	opsByID := indexOperationsByID(manifest.Operations)
	allowed := make(map[string]ManifestV2OperationPin, len(binding.OperationIDs))
	for _, opID := range binding.OperationIDs {
		pin, ok := opsByID[opID]
		// Ignore dangling operation IDs so unresolved references never widen the allowlist.
		if !ok {
			continue
		}
		// Keep webhook lifecycle operations strictly pinned to the subscription's service and version.
		if !strings.EqualFold(pin.ServiceID, sub.ServiceID.String()) || !strings.EqualFold(pin.ServiceVersionID, sub.ServiceVersionID.String()) {
			continue
		}
		allowed[executionOperationKey(pin.Service, pin.Operation)] = pin
	}
	return allowed
}

// webhookHookHost confines JS `useWebhook` hooks to approved operations, enforces Engine-owned
// callbackURL/scope/remote_id parameters, and scrubs provider responses and errors before JS sees them.
type webhookHookHost struct {
	mode                 string
	webhook              store.WorkspaceWebhook
	subscription         store.WebhookSubscription
	allowedOps           map[string]ManifestV2OperationPin
	callbackURL          string
	events               []string
	scope                string
	remoteSubscriptionID string
	secretPaths          []string
	extraSecrets         []string
	dispatch             sandbox.WebhookLifecycleOperationExecutor

	mu                   sync.Mutex
	callCount            int
	lastStatus           int
	lastDispatchErr      error
	ambiguous            bool
	blocked              bool
	cleanupBlockedReason string
	extractedSecrets     []string
	secretErr            error
}

// decodeLifecycleHookOperationRequest rejects non-operation host channels (snapshot, unifiedApp,
// bridge) case-insensitively and decodes the strict workspace operation payload shared by connect
// and webhook lifecycle hook hosts.
func decodeLifecycleHookOperationRequest(raw json.RawMessage, label string) (capabilityHostFetchRequest, error) {
	var discriminator map[string]json.RawMessage
	// Reject non-operation host channels case-insensitively because encoding/json matches field names loosely.
	if json.Unmarshal(raw, &discriminator) == nil {
		for key := range discriminator {
			switch strings.ToLower(key) {
			case "snapshot", "unifiedapp", "bridge":
				return capabilityHostFetchRequest{}, fmt.Errorf("%s permits only approved service operations", label)
			}
		}
	}
	request, err := decodeCapabilityWorkspaceRequest(raw)
	// Reject malformed host requests before checking operation allowlists.
	if err != nil {
		return capabilityHostFetchRequest{}, fmt.Errorf("%s operation request is invalid", label)
	}
	return request, nil
}

// Fetch enforces operation allowlists, Engine-owned request overrides, and mandatory secret scrubbing.
func (h *webhookHookHost) Fetch(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	request, err := decodeLifecycleHookOperationRequest(raw, "webhook hook")
	// Reject disallowed host channels and malformed requests before evaluating operation allowlists.
	if err != nil {
		return nil, err
	}
	pin, allowed := h.allowedOps[executionOperationKey(request.Service, request.Operation)]
	// Refuse any operation not explicitly granted to this webhook lifecycle entry.
	if !allowed {
		return nil, errors.New("webhook hook operation is not approved")
	}
	h.mu.Lock()
	h.callCount++
	calls := h.callCount
	h.mu.Unlock()
	// Bound outbound requests per lifecycle hook execution to prevent runaway loops.
	if calls > maxWebhookHookCalls {
		return nil, errors.New("webhook hook operation limit exceeded")
	}

	params := flattenWebhookHookParams(request.Input)
	// Strip caller-injected internal headers so authored code cannot override auth credentials.
	delete(params, "_headers")
	// Apply phase-specific Engine-owned parameter overrides before dispatching to the provider.
	if h.mode == "register" {
		enforceRegisterMap(params, h.callbackURL, h.events, h.scope)
	} else if h.mode == "remove" {
		// Reject attempts to retarget teardown at a different remote subscription ID.
		if err := enforceWebhookRemoveParams(params, h.remoteSubscriptionID); err != nil {
			return nil, err
		}
	}

	status, body, execErr := h.dispatch(ctx, h.webhook, h.subscription, pin.Operation, params)
	h.mu.Lock()
	h.lastStatus = status
	h.lastDispatchErr = execErr
	h.mu.Unlock()

	// Scrub error responses BEFORE returning errors or recording diagnostics; never pass raw secrets to JS.
	if execErr != nil || status < 200 || status >= 300 {
		h.mu.Lock()
		// Reuse shared transport-uncertainty classification so coordinator and hook host never drift.
		if h.mode == "register" && status == 0 && sandbox.IsAmbiguousRegisterError(execErr) {
			h.ambiguous = true
		}
		// Record auth failures on remove hooks so cleanup transitions to blocked instead of retrying forever.
		if h.mode == "remove" && (status == http.StatusUnauthorized || status == http.StatusForbidden) {
			h.blocked = true
			// Preserve whether the failure reflects missing permission (403) or revoked auth (401).
			if status == http.StatusForbidden {
				h.cleanupBlockedReason = "provider_forbidden"
			} else {
				h.cleanupBlockedReason = "credential_revoked"
			}
		}
		var reconnectErr *sandbox.ReconnectRequiredError
		// Treat reconnect-required dispatch errors on removal as revoked credentials needing user intervention.
		if h.mode == "remove" && errors.As(execErr, &reconnectErr) {
			h.blocked = true
			h.cleanupBlockedReason = "credential_revoked"
		}
		h.mu.Unlock()

		// Always scrub error bodies before formatting any message returned toward JS.
		scrubbedErrBody := sandbox.ScrubWebhookSecrets(body, h.secretPaths, h.extraSecrets...)
		// Include the redacted response body only when present so callers get clean status diagnostics on empty errors.
		if len(scrubbedErrBody) > 0 {
			return nil, fmt.Errorf("webhook hook operation failed with status %d: %s", status, string(scrubbedErrBody))
		}
		return nil, fmt.Errorf("webhook hook operation failed with status %d", status)
	}

	// On 2xx register responses, extract declared secrets strictly in Go and return only redacted bytes to JS.
	if h.mode == "register" {
		extracted, scrubbed, scrubErr := sandbox.ExtractAndScrubWebhookSecrets(body, h.secretPaths, h.extraSecrets...)
		// Abort and latch the first secret extraction failure so callers surface it over generic JS errors.
		if scrubErr != nil {
			h.mu.Lock()
			// Keep the earliest extraction error so subsequent calls cannot overwrite its classification.
			if h.secretErr == nil {
				h.secretErr = scrubErr
			}
			h.mu.Unlock()
			return nil, scrubErr
		}
		// Capture extracted secrets strictly in Go memory for encrypted persistence after the hook finishes.
		if len(extracted) > 0 {
			h.mu.Lock()
			h.extractedSecrets = append(h.extractedSecrets, extracted...)
			h.mu.Unlock()
		}
		// Normalize empty scrubbed responses to an empty JSON object for JS callers.
		if len(scrubbed) == 0 {
			return json.RawMessage("{}"), nil
		}
		return json.RawMessage(scrubbed), nil
	}

	scrubbed := sandbox.ScrubWebhookSecrets(body, h.secretPaths, h.extraSecrets...)
	// Normalize empty scrubbed responses to an empty JSON object for JS callers.
	if len(scrubbed) == 0 {
		return json.RawMessage("{}"), nil
	}
	return json.RawMessage(scrubbed), nil
}

// DBGet rejects durable state reads because webhook lifecycle hooks run strictly outside app state.
func (*webhookHookHost) DBGet(context.Context) (json.RawMessage, error) {
	return nil, errors.New("webhook hook cannot access durable state")
}

// DBSet rejects durable state writes because webhook lifecycle hooks run strictly outside app state.
func (*webhookHookHost) DBSet(context.Context, json.RawMessage) error {
	return errors.New("webhook hook cannot access durable state")
}

// flattenWebhookHookParams normalizes nested path/query/body sections into Engine dispatcher params.
func flattenWebhookHookParams(input map[string]any) map[string]any {
	out := make(map[string]any, len(input))
	for k, v := range input {
		if k == "path" || k == "query" || k == "body" {
			if nested, ok := v.(map[string]any); ok {
				for nk, nv := range nested {
					out[nk] = nv
				}
				continue
			}
		}
		out[k] = v
	}
	return out
}

// enforceRegisterMap walks nested maps/slices to overwrite callback URL, event, and scope fields
// so authored hook code cannot redirect deliveries or broaden subscribed events.
func enforceRegisterMap(m map[string]any, callbackURL string, events []string, scope string) {
	for k, v := range m {
		lower := strings.ToLower(k)
		// Override every recognized callback URL field to the Engine-owned ingress endpoint.
		if _, isURL := webhookRegisterURLKeys[lower]; isURL {
			m[k] = callbackURL
			continue
		}
		// Override event filter fields with the contract-approved event list when present.
		if _, isEvents := webhookRegisterEventKeys[lower]; isEvents && len(events) > 0 {
			copied := make([]any, len(events))
			for i, ev := range events {
				copied[i] = ev
			}
			m[k] = copied
			continue
		}
		// Override scope whenever the subscription carries an explicit Engine-enforced scope.
		if lower == "scope" && scope != "" {
			m[k] = scope
			continue
		}
		// Recurse into nested objects and slices (including [][]any) so nested payloads cannot bypass overrides.
		switch nested := v.(type) {
		case map[string]any:
			enforceRegisterMap(nested, callbackURL, events, scope)
		case []any:
			_ = walkNestedJSONContainers(nested, func(sub map[string]any) error {
				enforceRegisterMap(sub, callbackURL, events, scope)
				return nil
			})
		}
	}
}

// enforceWebhookRemoveParams pins every subscription identifier parameter to the exact stored
// remote_id across both nested maps and slices, rejecting explicit attempts to target another subscription.
func enforceWebhookRemoveParams(params map[string]any, remoteSubscriptionID string) error {
	for k, v := range params {
		lower := strings.ToLower(k)
		// Reject mismatched IDs and pin empty/matching slots to the exact stored remote_id.
		if _, isID := webhookRemoveIDKeys[lower]; isID {
			supplied := strings.TrimSpace(fmt.Sprint(v))
			if supplied != "" && supplied != remoteSubscriptionID {
				return errors.New("webhook remove hook cannot target a different remote subscription")
			}
			params[k] = remoteSubscriptionID
			continue
		}
		switch nested := v.(type) {
		case map[string]any:
			if err := enforceWebhookRemoveParams(nested, remoteSubscriptionID); err != nil {
				return err
			}
		case []any:
			// Recurse into arrays of objects or nested slices so batched remove payloads cannot bypass remote_id pinning.
			if err := walkNestedJSONContainers(nested, func(sub map[string]any) error {
				return enforceWebhookRemoveParams(sub, remoteSubscriptionID)
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// walkNestedJSONContainers recursively visits every map inside nested slices (including [][]any),
// aborting on the first non-nil error returned by visit.
func walkNestedJSONContainers(items []any, visit func(map[string]any) error) error {
	for _, item := range items {
		// Recurse into both object maps and nested slices so deeply nested payloads cannot bypass enforcement.
		switch nested := item.(type) {
		case map[string]any:
			if err := visit(nested); err != nil {
				return err
			}
		case []any:
			if err := walkNestedJSONContainers(nested, visit); err != nil {
				return err
			}
		}
	}
	return nil
}

type webhookRegisterHookOutput struct {
	RemoteID   string `json:"remoteId"`
	ResourceID string `json:"resourceId,omitempty"`
	ExpiresAt  string `json:"expiresAt,omitempty"`
	Seal       *bool  `json:"seal,omitempty"`
}

// decodeWebhookRegisterOutput strictly validates register hook return values, rejects author-supplied
// seal overrides, and verifies no extracted secrets or channel tokens were echoed out of JS.
func decodeWebhookRegisterOutput(raw json.RawMessage, secrets ...string) (parsed struct {
	RemoteID   string
	ResourceID string
	ExpiresAt  *time.Time
}, err error) {
	trimmed := bytes.TrimSpace(raw)
	// Reject empty or malformed JSON before scanning or decoding hook output.
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return parsed, errors.New("webhook register hook returned invalid JSON output")
	}
	// Reject any raw output echoing extracted secrets or channel tokens back out of JS.
	if connectHookContainsSecret(string(trimmed), secrets...) {
		return parsed, errors.New("webhook register hook output contained sensitive material")
	}
	var out webhookRegisterHookOutput
	// Use strict decoding so unexpected fields cannot smuggle unvalidated hook metadata.
	if err := strictjson.Decode(trimmed, &out, "webhook register hook output"); err != nil {
		return parsed, err
	}
	// Reject any author-supplied seal flag attempting to disable or weaken Go secret extraction.
	if out.Seal != nil {
		return parsed, errors.New("webhook register hook cannot override seal behavior")
	}
	// Reject any secret echoed in decoded scalar output fields (in addition to the raw JSON scan above).
	if connectHookContainsSecret(out.RemoteID, secrets...) ||
		connectHookContainsSecret(out.ResourceID, secrets...) ||
		connectHookContainsSecret(out.ExpiresAt, secrets...) {
		return parsed, errors.New("webhook register hook output contained sensitive material")
	}
	parsed.RemoteID = strings.TrimSpace(out.RemoteID)
	parsed.ResourceID = strings.TrimSpace(out.ResourceID)
	// Parse optional provider expiration timestamps strictly as RFC3339 and normalize to UTC.
	if strings.TrimSpace(out.ExpiresAt) != "" {
		t, parseErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(out.ExpiresAt))
		// Reject unparseable expiration timestamps rather than silently dropping renewal deadlines.
		if parseErr != nil {
			return parsed, fmt.Errorf("invalid expiresAt timestamp: %w", parseErr)
		}
		utc := t.UTC()
		parsed.ExpiresAt = &utc
	}
	return parsed, nil
}

// classifyWebhookSecretError maps secret extraction errors onto bounded failure codes.
func classifyWebhookSecretError(err error) string {
	if errors.Is(err, sandbox.ErrWebhookSecretAmbiguous) {
		return "webhook_secret_ambiguous"
	}
	return "webhook_secret_missing"
}

// nonEmptySlice returns a single-element slice when val is non-empty, else nil.
func nonEmptySlice(val string) []string {
	if val == "" {
		return nil
	}
	return []string{val}
}
