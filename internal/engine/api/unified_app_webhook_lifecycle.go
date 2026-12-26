package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/strictjson"
	"github.com/Usefused/engine/internal/shared/webhooklifecycle"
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
	// Missing, tampered, or unsealed bundles fail closed before executing any authored hook code.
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
	cacheMeta := buildManifestOperationCacheMeta(manifest)
	host := &webhookHookHost{
		mode:         "register",
		appID:        appID,
		cacheMeta:    cacheMeta,
		masterKey:    s.masterKey,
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
	// Never reinterpret an old subscription using a newer promoted deployment if its original sealed bundle is unavailable.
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
	cacheMeta := buildManifestOperationCacheMeta(manifest)
	host := &webhookHookHost{
		mode:                 "remove",
		appID:                req.RegisteringAppID,
		cacheMeta:            cacheMeta,
		masterKey:            s.masterKey,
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
	appID                uuid.UUID
	cacheMeta            map[string]operationCacheMeta
	masterKey            []byte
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

	callCtx := attachManifestPinExecutionMeta(ctx, h.appID, h.cacheMeta, pin, h.masterKey)
	status, body, execErr := h.dispatch(callCtx, h.webhook, h.subscription, pin.Operation, params)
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
		// Unwrap standard OpenAPI parameter envelopes so Engine's flat parameter map sees inner keys directly.
		if k == "path" || k == "query" || k == "body" {
			// Only flatten map-valued sections; scalar values named path/query/body pass through intact.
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
	// Distinguish multi-match JSONPath ambiguity from missing/empty signing secrets for operator diagnostics.
	if errors.Is(err, sandbox.ErrWebhookSecretAmbiguous) {
		return "webhook_secret_ambiguous"
	}
	return "webhook_secret_missing"
}

// nonEmptySlice returns a single-element slice when val is non-empty, else nil.
func nonEmptySlice(val string) []string {
	// Avoid passing empty secret strings that could match every substring check.
	if val == "" {
		return nil
	}
	return []string{val}
}

// appWebhookContractStore narrows local service contract metadata reads used to materialize
// managed fused_workspace_webhooks rows for app-owned useWebhook declarations.
type appWebhookContractStore interface {
	GetServiceContractMetadata(ctx context.Context, serviceID, serviceVersionID uuid.UUID) (*fusedobject.ServiceMetadata, error)
}

// appWebhookSubscriptionKey uniquely identifies one app-owned useWebhook subscription target
// within a Unified App family so incompatible service, serviceVersion, scope, or bucket changes transition to draining.
type appWebhookSubscriptionKey struct {
	serviceID        uuid.UUID
	serviceVersionID uuid.UUID
	scope            webhooklifecycle.Scope
	bucketID         uuid.UUID
}

// appWebhookDeclaration describes one resolved useWebhook lifecycle pair declared on a promoted Manifest v2.
type appWebhookDeclaration struct {
	ServiceID        uuid.UUID
	ServiceVersionID uuid.UUID
	BucketID         uuid.UUID
	Scope            webhooklifecycle.Scope
	ExplicitScope    bool
	RegisterEntryID  string
	RemoveEntryID    *string
	Webhook          store.WorkspaceWebhook
}

// reconcileUnifiedAppWebhookSubscriptionsAfterPromotion provisions managed fused_workspace_webhooks
// and fused_webhook_lifecycle_subscriptions rows for useWebhook declarations on the promoted version,
// transitions removed or incompatibly changed hooks from earlier versions to draining (preserving
// their original registering_app_id and remove_hook_entry_id), and wakes the lifecycle worker.
func reconcileUnifiedAppWebhookSubscriptionsAfterPromotion(ctx context.Context, s store.Store, familyID, appID uuid.UUID) {
	provStore, ok := s.(store.UnifiedAppWebhookProvisionStore)
	// Skip cleanly when minimal unit-test store doubles do not implement webhook subscription persistence.
	if !ok || familyID == uuid.Nil || appID == uuid.Nil {
		return
	}
	app, _, manifest, _, err := loadAndVerifyUnifiedAppBundle(ctx, s, appID)
	// Log a bounded warning and abort webhook reconciliation if the promoted bundle fails verification.
	if err != nil || app == nil || manifest == nil {
		slog.WarnContext(ctx, "Skipping post-promotion useWebhook reconciliation: verified bundle unavailable",
			slog.String("app_family_id", familyID.String()),
			slog.String("app_id", appID.String()))
		return
	}
	now := time.Now().UTC()
	callbackBaseURL := strings.TrimSpace(enginePublicURL(ctx))
	decls := extractAppWebhookDeclarations(ctx, s, app, manifest, callbackBaseURL, nil)
	desired := make(map[appWebhookSubscriptionKey]struct{}, len(decls))
	for _, decl := range decls {
		desired[appWebhookSubscriptionKey{
			serviceID:        decl.ServiceID,
			serviceVersionID: decl.ServiceVersionID,
			scope:            decl.Scope,
			bucketID:         decl.BucketID,
		}] = struct{}{}
	}

	shouldWake := false
	existing, listErr := provStore.ListPrimaryAppWebhookSubscriptionsByFamily(ctx, familyID)
	// Log a sanitized warning if primary subscription discovery fails; otherwise drain removed hooks first.
	if listErr != nil {
		slog.WarnContext(ctx, "Failed to list primary app webhook subscriptions after promotion",
			slog.String("app_family_id", familyID.String()),
			slog.String("app_id", appID.String()))
	} else {
		for _, sub := range existing {
			key := appWebhookSubscriptionKey{
				serviceID:        sub.ServiceID,
				serviceVersionID: sub.ServiceVersionID,
				scope:            sub.Scope,
				bucketID:         sub.BucketID,
			}
			// Keep compatible active/pending subscriptions intact across version promotions.
			if _, keep := desired[key]; keep {
				continue
			}
			drained, drainErr := provStore.DrainWebhookSubscriptionByID(ctx, sub.ID, now)
			// Log bounded diagnostics without aborting sibling subscription reconciliation.
			if drainErr != nil {
				slog.WarnContext(ctx, "Failed to drain removed useWebhook subscription after promotion",
					slog.String("app_family_id", familyID.String()),
					slog.String("subscription_id", sub.ID.String()))
				continue
			}
			// Wake the worker whenever at least one superseded subscription entered draining.
			if drained {
				shouldWake = true
			}
		}
	}

	for _, decl := range decls {
		savedWebhook, whErr := provStore.UpsertUnifiedAppManagedWebhook(ctx, decl.Webhook)
		// Skip subscription enrollment for this service if its parent workspace webhook row failed to persist.
		if whErr != nil || savedWebhook == nil {
			slog.WarnContext(ctx, "Failed to upsert managed workspace webhook for Unified App promotion",
				slog.String("app_family_id", familyID.String()),
				slog.String("app_id", appID.String()),
				slog.String("service_id", decl.ServiceID.String()))
			continue
		}
		famCopy := familyID
		appCopy := appID
		regCopy := decl.RegisterEntryID
		// Dispatch enrollment according to the resolved workspace vs connection lifecycle scope.
		switch decl.Scope {
		case webhooklifecycle.ScopeWorkspace:
			_, subErr := provStore.UpsertAppWebhookSubscription(ctx, store.WebhookSubscription{
				WebhookID:              savedWebhook.ID,
				ServiceID:              decl.ServiceID,
				ServiceVersionID:       decl.ServiceVersionID,
				BucketID:               decl.BucketID,
				Scope:                  webhooklifecycle.ScopeWorkspace,
				Status:                 store.WebhookSubscriptionStatusPending,
				ChannelID:              uuid.NewString(),
				State:                  json.RawMessage("{}"),
				NextActionAt:           now,
				RegisteringAppFamilyID: &famCopy,
				RegisteringAppID:       &appCopy,
				RegisterHookEntryID:    &regCopy,
				RemoveHookEntryID:      decl.RemoveEntryID,
			})
			// Log a sanitized warning and continue reconciling remaining services on error.
			if subErr != nil {
				slog.WarnContext(ctx, "Failed to enqueue workspace useWebhook subscription after promotion",
					slog.String("app_family_id", familyID.String()),
					slog.String("webhook_id", savedWebhook.ID.String()))
				continue
			}
			shouldWake = true
		case webhooklifecycle.ScopeConnection:
			affected, subErr := provStore.BackfillAppConnectionWebhookSubscriptions(ctx, store.WebhookSubscription{
				WebhookID:              savedWebhook.ID,
				ServiceID:              decl.ServiceID,
				ServiceVersionID:       decl.ServiceVersionID,
				BucketID:               decl.BucketID,
				Scope:                  webhooklifecycle.ScopeConnection,
				NextActionAt:           now,
				RegisteringAppFamilyID: &famCopy,
				RegisteringAppID:       &appCopy,
				RegisterHookEntryID:    &regCopy,
				RemoveHookEntryID:      decl.RemoveEntryID,
			})
			// Log a sanitized warning and continue reconciling remaining services on error.
			if subErr != nil {
				slog.WarnContext(ctx, "Failed to backfill connection useWebhook subscriptions after promotion",
					slog.String("app_family_id", familyID.String()),
					slog.String("webhook_id", savedWebhook.ID.String()))
				continue
			}
			// Wake workers immediately whenever existing OAuth connections were newly enrolled or updated.
			if affected > 0 {
				shouldWake = true
			}
		}
	}

	// Trigger immediate background lifecycle processing whenever work was queued or drained.
	if shouldWake {
		notifyWebhookLifecycleWake()
	}
}

// reconcileAppConnectionWebhooksOnOAuthConnect discovers active promoted Unified Apps bound to
// (conn.BucketID, conn.ServiceID) declaring connection-scoped useWebhook hooks and materializes
// their attributed fused_workspace_webhooks and fused_webhook_lifecycle_subscriptions rows.
func reconcileAppConnectionWebhooksOnOAuthConnect(
	ctx context.Context,
	s store.Store,
	conn *store.AuthConnection,
	callbackOriginFallback string,
	now time.Time,
) int {
	provStore, ok := s.(store.UnifiedAppWebhookProvisionStore)
	// Skip cleanly when the store adapter does not implement Unified App webhook provisioning.
	if !ok || conn == nil || conn.ID == uuid.Nil {
		return 0
	}
	promoted, err := provStore.ListActivePromotedUnifiedAppsForBucketService(ctx, conn.BucketID, conn.ServiceID)
	// Log a sanitized warning without failing the OAuth browser redirect if discovery errors.
	if err != nil {
		slog.WarnContext(ctx, "Failed to discover promoted Unified Apps after OAuth connect",
			slog.String("bucket_id", conn.BucketID.String()),
			slog.String("service_id", conn.ServiceID.String()))
		return 0
	}
	// Avoid further lookups when no active Unified App uses this (bucket, service) pair.
	if len(promoted) == 0 {
		return 0
	}
	callbackBaseURL := strings.TrimSpace(enginePublicURL(ctx))
	// Fall back to the operator-configured OAuth callback origin when enginePublicURL is unset in context/env.
	if callbackBaseURL == "" {
		callbackBaseURL = strings.TrimSpace(callbackOriginFallback)
	}
	hintConnScope := webhooklifecycle.ScopeConnection
	enqueued := 0
	for _, ref := range promoted {
		app, _, manifest, _, loadErr := loadAndVerifyUnifiedAppBundle(ctx, s, ref.ActiveAppID)
		// Skip unverified or tampered bundles fail-closed so unapproved hooks never enroll.
		if loadErr != nil || app == nil || manifest == nil {
			slog.WarnContext(ctx, "Skipping OAuth connect useWebhook enrollment for unverified bundle",
				slog.String("app_family_id", ref.AppFamilyID.String()),
				slog.String("app_id", ref.ActiveAppID.String()))
			continue
		}
		decls := extractAppWebhookDeclarations(ctx, s, app, manifest, callbackBaseURL, &hintConnScope)
		// Drain any unregistered pending workspace placeholder row if OAuth connect revealed connection scope.
		existing, listErr := provStore.ListPrimaryAppWebhookSubscriptionsByFamily(ctx, ref.AppFamilyID)
		for _, decl := range decls {
			// Only enroll declarations matching this OAuth connection's service, bucket, and connection scope.
			if decl.ServiceID != conn.ServiceID || decl.BucketID != conn.BucketID || decl.Scope != webhooklifecycle.ScopeConnection {
				continue
			}
			// Clean up any never-registered pending workspace placeholder superseded by connection-scoped OAuth usage.
			if listErr == nil {
				for _, sub := range existing {
					// Drain only unregistered pending workspace rows belonging to this exact (service, bucket) pair.
					if sub.ServiceID == conn.ServiceID && sub.BucketID == conn.BucketID && sub.Scope == webhooklifecycle.ScopeWorkspace &&
						sub.Status == store.WebhookSubscriptionStatusPending && strings.TrimSpace(sub.RemoteID) == "" {
						_, _ = provStore.DrainWebhookSubscriptionByID(ctx, sub.ID, now)
					}
				}
			}
			savedWebhook, whErr := provStore.UpsertUnifiedAppManagedWebhook(ctx, decl.Webhook)
			// Log bounded diagnostics and continue to sibling apps if webhook registration fails.
			if whErr != nil || savedWebhook == nil {
				slog.WarnContext(ctx, "Failed to upsert Unified App workspace webhook on OAuth connect",
					slog.String("app_family_id", ref.AppFamilyID.String()),
					slog.String("service_id", conn.ServiceID.String()))
				continue
			}
			connID := conn.ID
			famCopy := ref.AppFamilyID
			appCopy := ref.ActiveAppID
			regCopy := decl.RegisterEntryID
			_, subErr := provStore.UpsertAppWebhookSubscription(ctx, store.WebhookSubscription{
				WebhookID:              savedWebhook.ID,
				ServiceID:              decl.ServiceID,
				ServiceVersionID:       decl.ServiceVersionID,
				BucketID:               conn.BucketID,
				AuthConnectionID:       &connID,
				UserRef:                conn.EndUserRef,
				Scope:                  webhooklifecycle.ScopeConnection,
				Status:                 store.WebhookSubscriptionStatusPending,
				ChannelID:              uuid.NewString(),
				State:                  json.RawMessage("{}"),
				NextActionAt:           now,
				RegisteringAppFamilyID: &famCopy,
				RegisteringAppID:       &appCopy,
				RegisterHookEntryID:    &regCopy,
				RemoveHookEntryID:      decl.RemoveEntryID,
			})
			// Keep each Unified App enrollment independent so one failure never blocks sibling apps.
			if subErr != nil {
				slog.WarnContext(ctx, "Failed to enqueue Unified App connection webhook subscription on OAuth connect",
					slog.String("app_family_id", ref.AppFamilyID.String()),
					slog.String("connection_id", conn.ID.String()))
				continue
			}
			enqueued++
		}
	}
	return enqueued
}

// callbackOriginFromRedirectURI extracts the trusted scheme://host origin from an operator-configured
// OAuth callback URI so connection-scoped useWebhook provisioning has a valid callback base URL.
func callbackOriginFromRedirectURI(redirectURI string) string {
	trimmed := strings.TrimSpace(redirectURI)
	// Return empty when no redirect URI was supplied so callers fall back cleanly.
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	// Ignore malformed or relative URIs that cannot form an absolute callback origin.
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return ""
	}
	return parsed.Scheme + "://" + parsed.Host
}

// extractAppWebhookDeclarations resolves every app-owned useWebhook lifecycle declaration from a
// verified Manifest v2 into ready-to-persist WorkspaceWebhook and subscription attribution specs.
func extractAppWebhookDeclarations(
	ctx context.Context,
	s store.Store,
	app *store.App,
	manifest *UnifiedAppManifestV2,
	callbackBaseURL string,
	defaultScopeHint *webhooklifecycle.Scope,
) []appWebhookDeclaration {
	// Return early when manifest carries no lifecycle bindings at all.
	if app == nil || manifest == nil || len(manifest.Lifecycle) == 0 {
		return nil
	}
	servicesByLocal := make(map[string]ManifestV2ServiceBinding, len(manifest.Services))
	for _, svc := range manifest.Services {
		servicesByLocal[svc.LocalID] = svc
	}
	type hookPair struct {
		reg        *ManifestV2LifecycleBinding
		rem        *ManifestV2LifecycleBinding
		hasConnect bool
	}
	pairs := make(map[string]*hookPair)
	var orderedLocals []string
	for i := range manifest.Lifecycle {
		lc := &manifest.Lifecycle[i]
		p, exists := pairs[lc.ServiceLocalID]
		// Preserve deterministic declaration order across service aliases.
		if !exists {
			p = &hookPair{}
			pairs[lc.ServiceLocalID] = p
			orderedLocals = append(orderedLocals, lc.ServiceLocalID)
		}
		// Group connect, webhook_register, and webhook_remove bindings per local service alias.
		switch lc.Phase {
		case "webhook_register":
			p.reg = lc
		case "webhook_remove":
			p.rem = lc
		case "connect":
			p.hasConnect = true
		}
	}

	selectionAuthByService := make(map[uuid.UUID]struct{ authType, authName string })
	// Decode immutable app selections when present to inspect resolved OAuth/static auth schemes.
	if selections, selErr := models.DecodeAppSelections(app.ScopeSchemaVersion, app.Selections); selErr == nil {
		for _, sel := range selections {
			selectionAuthByService[sel.ServiceID] = struct{ authType, authName string }{
				authType: strings.TrimSpace(sel.AuthType),
				authName: strings.TrimSpace(sel.AuthName),
			}
		}
	}

	var out []appWebhookDeclaration
	for _, localID := range orderedLocals {
		pair := pairs[localID]
		// Only services declaring a webhook_register hook materialize managed remote subscriptions.
		if pair.reg == nil || strings.TrimSpace(pair.reg.HandlerEntryID) == "" {
			continue
		}
		svc, hasSvc := servicesByLocal[localID]
		// Guard against dangling local IDs even after strict Manifest v2 validation.
		if !hasSvc {
			continue
		}
		serviceID, err1 := uuid.Parse(svc.ServiceID)
		serviceVersionID, err2 := uuid.Parse(svc.ServiceVersionID)
		// Require valid UUIDs for pinned service and service-version bindings.
		if err1 != nil || err2 != nil || serviceID == uuid.Nil || serviceVersionID == uuid.Nil {
			continue
		}
		bucketID := resolveAppWebhookBucketID(ctx, s, app.AccountID, app.AppFamilyID, app.AppID, serviceID, svc.BucketRef)
		// Managed webhook subscriptions require a concrete runtime bucket binding.
		if bucketID == uuid.Nil {
			slog.WarnContext(ctx, "Skipping useWebhook provisioning: no runtime bucket bound for service",
				slog.String("app_family_id", app.AppFamilyID.String()),
				slog.String("service_id", serviceID.String()))
			continue
		}

		shape := loadAppWebhookServiceShape(ctx, s, serviceID, serviceVersionID)
		selAuth := selectionAuthByService[serviceID]
		scope, explicitScope := resolveAppWebhookScope(
			ctx, s, manifest, svc, serviceID, bucketID,
			shape.Auth, shape.AuthConfigs, selAuth.authType, pair.hasConnect, defaultScopeHint,
		)
		events := collectAppWebhookTriggerEvents(manifest, svc)
		lifecyclePolicy, lcErr := buildAppWebhookLifecyclePolicy(manifest, shape.Auth.Lifecycle, scope, pair.reg, pair.rem)
		// Skip declarations whose lifecycle policy fails closed normalization or validation.
		if lcErr != nil || lifecyclePolicy == nil {
			slog.WarnContext(ctx, "Skipping useWebhook provisioning: invalid lifecycle policy",
				slog.String("app_family_id", app.AppFamilyID.String()),
				slog.String("service_id", serviceID.String()))
			continue
		}

		label := "app-" + app.AppFamilyID.String()
		owningKey := store.UnifiedAppWebhookOwningKeyPrefix + app.AppFamilyID.String()
		safeCallbackBase := callbackBaseURL
		// Validate callbackBaseURL before passing to prepareWorkspaceWebhookRegistration so invalid origins degrade safely.
		if safeCallbackBase != "" {
			if _, cbErr := registeredCallbackURL(safeCallbackBase, "probe"); cbErr != nil {
				safeCallbackBase = ""
			}
		}
		whRow, prepErr := prepareWorkspaceWebhookRegistration(
			serviceID, serviceVersionID, label, "", nil,
			shape.Auth, shape.EventExtractionPath, owningKey, safeCallbackBase,
		)
		// Abort this declaration if slug generation or registration construction fails.
		if prepErr != nil {
			slog.WarnContext(ctx, "Skipping useWebhook provisioning: failed to prepare workspace webhook",
				slog.String("app_family_id", app.AppFamilyID.String()),
				slog.String("service_id", serviceID.String()))
			continue
		}
		authType, authName := resolveAppWebhookManagedAuth(svc, selAuth.authType, selAuth.authName, shape.AuthConfigs, scope)
		bucketCopy := bucketID
		whRow.LifecyclePolicy = lifecyclePolicy
		whRow.ManagedConfig = &store.WebhookManagedConfig{
			AuthType: authType,
			AuthName: authName,
			Events:   events,
		}
		whRow.ManagedBucketID = &bucketCopy

		var remEntryPtr *string
		// Attach the pinned remove hook entry ID whenever the manifest declares webhook_remove.
		if pair.rem != nil && strings.TrimSpace(pair.rem.HandlerEntryID) != "" {
			remID := strings.TrimSpace(pair.rem.HandlerEntryID)
			remEntryPtr = &remID
		}
		out = append(out, appWebhookDeclaration{
			ServiceID:        serviceID,
			ServiceVersionID: serviceVersionID,
			BucketID:         bucketID,
			Scope:            scope,
			ExplicitScope:    explicitScope,
			RegisterEntryID:  strings.TrimSpace(pair.reg.HandlerEntryID),
			RemoveEntryID:    remEntryPtr,
			Webhook:          whRow,
		})
	}
	return out
}

// resolveAppWebhookBucketID resolves the effective runtime bucket for (familyID, serviceID),
// checking explicit Manifest v2 svc.BucketRef (UUID or name, with live owner bucket.use check)
// first before falling back to family/service runtime bucket bindings.
func resolveAppWebhookBucketID(
	ctx context.Context,
	s store.Store,
	accountID, familyID, appID, serviceID uuid.UUID,
	bucketRef string,
) uuid.UUID {
	trimmedRef := strings.TrimSpace(bucketRef)
	// Explicit Manifest v2 per-service BucketRef takes highest precedence and fails closed if missing or unauthorized.
	if trimmedRef != "" {
		resolvedID, err := sandbox.ResolveAndAuthorizeManifestBucketRef(ctx, s, accountID, familyID, appID, uuid.Nil, trimmedRef, false)
		// Never fall back to the family default bucket if an authored per-service BucketRef fails resolution or RBAC.
		if err != nil {
			return uuid.Nil
		}
		return resolvedID
	}
	// Fall back to fused_app_family_buckets per-service overrides and family default bucket routing.
	if fb, err := s.ResolveAppFamilyServiceBucket(ctx, familyID, serviceID); err == nil && fb != nil && fb.BucketID != uuid.Nil {
		return fb.BucketID
	}
	return uuid.Nil
}

// loadAppWebhookServiceShape reads local pinned service metadata and applies any workspace execution policy override.
func loadAppWebhookServiceShape(
	ctx context.Context,
	s store.Store,
	serviceID, serviceVersionID uuid.UUID,
) webhookAuthShape {
	var shape webhookAuthShape
	// Read pinned contract metadata locally without making any external Registry network calls.
	if contractStore, ok := s.(appWebhookContractStore); ok {
		// Populate base extraction path, auth configs, and incoming webhook metadata when pinned contract exists.
		if meta, err := contractStore.GetServiceContractMetadata(ctx, serviceID, serviceVersionID); err == nil && meta != nil {
			shape.EventExtractionPath = meta.EventExtractionPath
			shape.AuthConfigs = meta.AuthConfigs
			// Copy provider incoming webhook verification/lifecycle metadata when declared on the contract.
			if meta.IncomingWebhookConfig != nil {
				shape.Auth = *meta.IncomingWebhookConfig
			}
		}
	}
	// Apply workspace-level IncomingWebhookConfig / EventExtractionPath overrides when configured.
	if batchStore, ok := s.(store.WorkspaceExecutionPolicyBatchStore); ok {
		ref := store.WorkspaceExecutionPolicyRef{ServiceID: serviceID, ServiceVersionID: serviceVersionID}
		// Overlay active workspace overrides onto the pinned base contract metadata using the shared webhook policy helper.
		if overrides, err := batchStore.GetEffectiveWorkspaceExecutionPolicyOverrides(ctx, []store.WorkspaceExecutionPolicyRef{ref}); err == nil {
			applyWebhookPolicyOverride(&shape, overrides[ref])
		}
	}
	return shape
}

// resolveAppWebhookScope determines whether an app-owned useWebhook declaration operates at
// workspace scope or per-user OAuth connection scope, returning whether the scope was explicit.
func resolveAppWebhookScope(
	ctx context.Context,
	s store.Store,
	manifest *UnifiedAppManifestV2,
	svc ManifestV2ServiceBinding,
	serviceID, bucketID uuid.UUID,
	incoming fusedobject.IncomingWebhookConfig,
	authConfigs fusedobject.AuthConfigs,
	selectionAuthType string,
	hasConnectHook bool,
	defaultScopeHint *webhooklifecycle.Scope,
) (webhooklifecycle.Scope, bool) {
	// 1. Honor an explicit provider lifecycle contract scope when present.
	if incoming.Lifecycle != nil {
		// Map normalized contract scope values onto closed workspace or connection scopes.
		switch webhooklifecycle.Scope(strings.ToLower(strings.TrimSpace(string(incoming.Lifecycle.Scope)))) {
		case webhooklifecycle.ScopeConnection:
			return webhooklifecycle.ScopeConnection, true
		case webhooklifecycle.ScopeWorkspace:
			return webhooklifecycle.ScopeWorkspace, true
		}
	}
	// 2. Honor explicit trigger scope annotations on event triggers targeting this service.
	for _, trg := range manifest.Triggers {
		// Ignore non-event triggers and triggers bound to other services.
		if trg.Kind != "event" || !triggerMatchesService(trg, svc) {
			continue
		}
		// Map authored trigger scope strings onto closed lifecycle scopes.
		switch strings.ToLower(strings.TrimSpace(trg.Scope)) {
		case "connection", "user":
			return webhooklifecycle.ScopeConnection, true
		case "workspace":
			return webhooklifecycle.ScopeWorkspace, true
		}
	}
	// 3. Check explicit Manifest v2 per-service authPolicy (supporting both direct and lowered `{ authConfigs: [...] }` shapes).
	if polType, _, hasPol, polOK := resolveManifestServiceAuthSelector(svc, authConfigs); hasPol && polOK && polType != "" {
		norm := normalizeManagedAuthType(polType)
		// OAuth and OIDC policies operate per connected user rather than workspace-wide.
		if norm == "oauth" || norm == "oidc" {
			return webhooklifecycle.ScopeConnection, true
		}
		return webhooklifecycle.ScopeWorkspace, true
	}
	// 4. Check immutable app selection auth type for OAuth/OIDC.
	if norm := normalizeManagedAuthType(selectionAuthType); norm == "oauth" || norm == "oidc" {
		return webhooklifecycle.ScopeConnection, true
	}
	// 5. Presence of a companion useConnect hook on the same service implies per-connection OAuth routing.
	if hasConnectHook {
		return webhooklifecycle.ScopeConnection, true
	}
	// 6. Inspect pinned service AuthConfigs when all declared schemes are OAuth/OIDC.
	if len(authConfigs) > 0 {
		hasOAuth := false
		hasStatic := false
		for _, cfg := range authConfigs {
			norm := normalizeManagedAuthType(cfg.Type)
			// Partition declared auth schemes into user-connected OAuth/OIDC vs workspace-static credentials.
			if norm == "oauth" || norm == "oidc" {
				hasOAuth = true
			} else if norm != "" {
				hasStatic = true
			}
		}
		// Pure OAuth/OIDC services unambiguously require per-connection webhook subscriptions.
		if hasOAuth && !hasStatic {
			return webhooklifecycle.ScopeConnection, true
		}
	}
	// 7. Check existing OAuth connections or OAuth application credentials stored in bucketID for serviceID.
	if conns, err := s.ListAuthConnections(ctx, bucketID, &serviceID, ""); err == nil && len(conns) > 0 {
		return webhooklifecycle.ScopeConnection, false
	}
	// Inspect stored secret metadata when no active user connection exists yet in the runtime bucket.
	if metas, err := s.ListSecretMeta(ctx, bucketID); err == nil {
		hasOAuthSecret := false
		hasStaticSecret := false
		for _, meta := range metas {
			// Ignore bucket credentials belonging to other services.
			if meta.ServiceID != serviceID {
				continue
			}
			norm := normalizeManagedAuthType(meta.CredentialType)
			// Classify stored service credentials into OAuth client pairs vs workspace-static secrets.
			if norm == "oauth" || norm == "oidc" {
				hasOAuthSecret = true
			} else if norm != "" {
				hasStaticSecret = true
			}
		}
		// Infer connection scope when the runtime bucket holds only OAuth application credentials for this service.
		if hasOAuthSecret && !hasStaticSecret {
			return webhooklifecycle.ScopeConnection, false
		}
	}
	// 8. Apply caller-supplied context hint (such as active OAuth connect completion) before defaulting to workspace.
	if defaultScopeHint != nil {
		return *defaultScopeHint, false
	}
	return webhooklifecycle.ScopeWorkspace, false
}

// resolveAppWebhookManagedAuth extracts optional auth_type and auth_name hints for ManagedConfig,
// supporting both direct `{ type, name }` and lowered `{ authConfigs: [...] }` Manifest v2 policies.
func resolveAppWebhookManagedAuth(
	svc ManifestV2ServiceBinding,
	selectionAuthType, selectionAuthName string,
	authConfigs fusedobject.AuthConfigs,
	scope webhooklifecycle.Scope,
) (string, string) {
	// Prefer explicit Manifest v2 service authPolicy selectors when declared and valid.
	if polType, polName, hasPol, polOK := resolveManifestServiceAuthSelector(svc, authConfigs); hasPol && polOK && (polType != "" || polName != "") {
		return polType, polName
	}
	// Fall back to immutable app selection auth selectors when present.
	if strings.TrimSpace(selectionAuthType) != "" {
		return strings.TrimSpace(selectionAuthType), strings.TrimSpace(selectionAuthName)
	}
	// For connection-scoped hooks, pick the sole OAuth/OIDC scheme from pinned AuthConfigs when unambiguous.
	if scope == webhooklifecycle.ScopeConnection {
		var matchedType, matchedName string
		count := 0
		for _, cfg := range authConfigs {
			norm := normalizeManagedAuthType(cfg.Type)
			// Count candidate OAuth/OIDC schemes so ambiguous multi-scheme services are left unselected.
			if norm == "oauth" || norm == "oidc" {
				matchedType = strings.TrimSpace(cfg.Type)
				matchedName = strings.TrimSpace(cfg.Name)
				count++
			}
		}
		// Emit the scheme selector only when exactly one OAuth/OIDC scheme is defined on the contract.
		if count == 1 {
			return matchedType, matchedName
		}
	}
	return "", ""
}

// resolveManifestServiceAuthSelector extracts a resolved `(authType, authName)` pair from `svc.AuthPolicy`
// using `extractManifestAuthPolicy` and matching compiler-synthesized names against `authConfigs` when available.
func resolveManifestServiceAuthSelector(
	svc ManifestV2ServiceBinding,
	authConfigs fusedobject.AuthConfigs,
) (authType, authName string, hasPolicy bool, ok bool) {
	// Report absence cleanly when the service binding declared no AuthPolicy.
	if len(svc.AuthPolicy) == 0 {
		return "", "", false, true
	}
	cands, invalidReason := extractManifestAuthPolicy(svc.AuthPolicy)
	// Report malformed policies explicitly so callers do not treat them as valid selectors.
	if invalidReason != "" {
		return "", "", true, false
	}
	// Explicit no-auth shorthand (`mode: "none"`) leaves webhook auth selection unconstrained.
	if len(cands) == 0 {
		return "", "", false, true
	}
	// Resolve candidates against the pinned service contract AuthConfigs whenever available.
	if len(authConfigs) > 0 {
		matched, err := sandbox.ResolveManifestAuthPolicyConfigs(authConfigs, nil, &sandbox.ManifestOperationExecutionPolicy{
			AuthPolicyCandidates: cands,
		})
		// Use matched contract schemes whenever resolution succeeds against the pinned service metadata.
		if err == nil && len(matched) > 0 {
			// Single matched contract scheme yields both exact contract type and real contract scheme name.
			if len(matched) == 1 {
				t := strings.TrimSpace(matched[0].Type)
				// Prefer concrete HTTP scheme ("bearer"/"basic") over generic OpenAPI "http" for ManagedConfig.
				if strings.EqualFold(t, "http") && strings.TrimSpace(matched[0].Scheme) != "" {
					t = strings.TrimSpace(matched[0].Scheme)
				}
				return t, strings.TrimSpace(matched[0].Name), true, true
			}
			sharedNorm := normalizeManagedAuthType(matched[0].Type)
			for i := 1; i < len(matched); i++ {
				// Clear shared auth family when permitted schemes span multiple distinct auth types.
				if normalizeManagedAuthType(matched[i].Type) != sharedNorm {
					sharedNorm = ""
					break
				}
			}
			// When multiple allowed contract schemes share one auth family, return that family without pinning a single name.
			if sharedNorm != "" {
				return sharedNorm, "", true, true
			}
			return "", "", true, true
		}
	}
	// Fall back to direct candidate metadata when contract AuthConfigs were not loaded in narrow unit tests.
	if len(cands) == 1 {
		t := strings.TrimSpace(cands[0].AuthType)
		// Prefer concrete HTTP scheme ("bearer"/"basic") over generic OpenAPI "http" for ManagedConfig.
		if strings.EqualFold(t, "http") && strings.TrimSpace(cands[0].AuthScheme) != "" {
			t = strings.TrimSpace(cands[0].AuthScheme)
		}
		n := strings.TrimSpace(cands[0].AuthName)
		// Omit compiler-synthesized placeholder names (`oauth2_0`) when no contract AuthConfigs exist to map them.
		if cands[0].NameIsSynthetic {
			n = ""
		}
		return t, n, true, true
	}
	sharedNorm := normalizeManagedAuthType(cands[0].AuthType)
	for i := 1; i < len(cands); i++ {
		// Leave authType unconstrained when fallback candidates span multiple distinct auth families.
		if normalizeManagedAuthType(cands[i].AuthType) != sharedNorm {
			return "", "", true, true
		}
	}
	return sharedNorm, "", true, true
}

// triggerMatchesService reports whether an event trigger references the given Manifest v2 service binding.
func triggerMatchesService(trg ManifestV2TriggerBinding, svc ManifestV2ServiceBinding) bool {
	ref := strings.TrimSpace(trg.SourceRef)
	return ref == svc.LocalID || strings.EqualFold(ref, svc.ServiceKey) || strings.EqualFold(ref, svc.ServiceID)
}

// collectAppWebhookTriggerEvents returns sorted, deduplicated non-reserved event names subscribed for svc.
func collectAppWebhookTriggerEvents(manifest *UnifiedAppManifestV2, svc ManifestV2ServiceBinding) []string {
	seen := make(map[string]struct{})
	var events []string
	for _, trg := range manifest.Triggers {
		// Ignore non-event triggers and triggers targeting other services.
		if trg.Kind != "event" || !triggerMatchesService(trg, svc) {
			continue
		}
		ev := strings.TrimSpace(trg.EventName)
		// Skip blank event filters and Fused-owned connected-auth lifecycle events not sent to providers.
		if ev == "" || strings.HasPrefix(ev, "fused.auth.") {
			continue
		}
		// Deduplicate repeated event names declared across multiple handlers on the same service.
		if _, dup := seen[ev]; !dup {
			seen[ev] = struct{}{}
			events = append(events, ev)
		}
	}
	sort.Strings(events)
	return events
}

// buildAppWebhookLifecyclePolicy clones an existing provider lifecycle contract or synthesizes a
// closed schema-valid webhooklifecycle.Config for TypeScript-authored useWebhook hooks.
func buildAppWebhookLifecyclePolicy(
	manifest *UnifiedAppManifestV2,
	base *webhooklifecycle.Config,
	scope webhooklifecycle.Scope,
	regBinding, remBinding *ManifestV2LifecycleBinding,
) (*webhooklifecycle.Config, error) {
	// Clone and normalize an existing provider lifecycle contract when present so renewal/extract rules stay intact.
	if base != nil {
		cloned, err := cloneAndNormalizeLifecycle(base)
		// Propagate malformed base lifecycle contracts so callers skip enrollment fail-closed.
		if err != nil {
			return nil, err
		}
		cloned.Scope = scope
		// Re-validate after applying the resolved scope override.
		if err := webhooklifecycle.NormalizeAndValidate(cloned); err != nil {
			return nil, err
		}
		return cloned, nil
	}
	regOp := firstLifecycleOperationName(manifest, regBinding)
	synthesized := &webhooklifecycle.Config{
		Version: webhooklifecycle.Version,
		Scope:   scope,
		Verify:  &webhooklifecycle.VerifyConfig{Mode: webhooklifecycle.VerifyInherited},
		Register: webhooklifecycle.OperationStep{
			OperationID: regOp,
		},
	}
	// Populate Unregister whenever the app also declared a webhook_remove handler.
	if remBinding != nil && strings.TrimSpace(remBinding.HandlerEntryID) != "" {
		remOp := firstLifecycleOperationName(manifest, remBinding)
		synthesized.Unregister = &webhooklifecycle.OperationStep{
			OperationID: remOp,
		}
	}
	// Ensure the synthesized lifecycle contract satisfies closed schema invariants before persistence.
	if err := webhooklifecycle.NormalizeAndValidate(synthesized); err != nil {
		return nil, err
	}
	return synthesized, nil
}

// firstLifecycleOperationName resolves the first pinned provider operation name referenced by a
// lifecycle binding, falling back to the handler entry ID when the hook invokes zero pinned operations.
func firstLifecycleOperationName(manifest *UnifiedAppManifestV2, binding *ManifestV2LifecycleBinding) string {
	// Resolve against pinned Manifest v2 operations whenever both manifest and binding are present.
	if manifest != nil && binding != nil {
		opsByID := indexOperationsByID(manifest.Operations)
		for _, opID := range binding.OperationIDs {
			// Return the first non-empty pinned provider operation identifier approved for this hook.
			if pin, ok := opsByID[opID]; ok && strings.TrimSpace(pin.Operation) != "" {
				return strings.TrimSpace(pin.Operation)
			}
		}
		// Fall back to the pinned handler entry ID when a hook declares no outbound provider operations.
		if strings.TrimSpace(binding.HandlerEntryID) != "" {
			return strings.TrimSpace(binding.HandlerEntryID)
		}
	}
	return "useWebhook"
}
