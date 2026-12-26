package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/signaturepolicy"
	"github.com/Usefused/engine/internal/shared/webhooklifecycle"
	"github.com/google/uuid"
)

// webhookConfigManagedAuth identifies the pinned service auth scheme used by Engine
// to call remote lifecycle hooks for a managed webhook service.
type webhookConfigManagedAuth struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
}

// webhookConfigManagedDoc is the kind: webhook services.<slug>.managed wire block.
type webhookConfigManagedDoc struct {
	Bucket string                    `json:"bucket"`
	Auth   *webhookConfigManagedAuth `json:"auth,omitempty"`
	Events []string                  `json:"events,omitempty"`
	Params map[string]any            `json:"params,omitempty"`
}

var (
	webhookLifecycleWakeMu sync.RWMutex
	webhookLifecycleWakeFn func()
)

// SetWebhookLifecycleWake registers an optional callback invoked after webhook apply
// reconciles managed subscriptions so background lifecycle workers wake immediately.
func SetWebhookLifecycleWake(fn func()) {
	webhookLifecycleWakeMu.Lock()
	defer webhookLifecycleWakeMu.Unlock()
	webhookLifecycleWakeFn = fn
}

// notifyWebhookLifecycleWake invokes the registered lifecycle worker wake callback if present.
func notifyWebhookLifecycleWake() {
	webhookLifecycleWakeMu.RLock()
	fn := webhookLifecycleWakeFn
	webhookLifecycleWakeMu.RUnlock()
	// Skip notification cleanly when no background worker is attached (for example in unit tests).
	if fn != nil {
		fn()
	}
}

// hasManagedWebhookService reports whether any resolved service in the webhook config opts into managed lifecycle.
func hasManagedWebhookService(resolved map[string]webhookResolvedService) bool {
	// Managed validation only fetches service metadata at plan time when at least one service uses managed:.
	for _, svc := range resolved {
		if svc.Managed != nil {
			return true
		}
	}
	return false
}

// validateWebhookManagedDocument checks structural invariants on services.<slug>.managed before any store reads.
func validateWebhookManagedDocument(docName, svcName string, svcDoc webhookConfigServiceDoc) error {
	// Services without managed: keep the existing manual or relay validation behavior.
	if svcDoc.Managed == nil {
		return nil
	}
	// A relay broker already owns remote provider registration, so managed and relay are mutually exclusive.
	if svcDoc.Relay != nil {
		return fmt.Errorf("webhook config %q service %q cannot set both managed and relay", docName, svcName)
	}
	// Managed lifecycle hooks always need an explicit bucket to source credentials or connected OAuth grants.
	if strings.TrimSpace(svcDoc.Managed.Bucket) == "" {
		return fmt.Errorf("webhook config %q service %q managed.bucket is required", docName, svcName)
	}
	// When an explicit auth block is provided, its type must be non-empty.
	if svcDoc.Managed.Auth != nil && strings.TrimSpace(svcDoc.Managed.Auth.Type) == "" {
		return fmt.Errorf("webhook config %q service %q managed.auth.type is required", docName, svcName)
	}
	// Reject blank entries in managed.events so provider registration never sends empty event filters.
	for _, event := range svcDoc.Managed.Events {
		if strings.TrimSpace(event) == "" {
			return fmt.Errorf("webhook config %q service %q managed.events cannot contain empty values", docName, svcName)
		}
	}
	// Reject blank parameter keys before schema validation runs against the service lifecycle contract.
	for key := range svcDoc.Managed.Params {
		if strings.TrimSpace(key) == "" {
			return fmt.Errorf("webhook config %q service %q managed.params cannot contain an empty key", docName, svcName)
		}
	}
	return nil
}

// resolveWebhookManagedBuckets resolves every managed.bucket name in one batched bucket query.
func resolveWebhookManagedBuckets(ctx context.Context, s store.Store, label string, resolved map[string]webhookResolvedService, names []string) (map[string]store.Bucket, []store.Bucket, error) {
	bucketSet := make(map[string]struct{}, len(names))
	for _, name := range names {
		svc := resolved[name]
		// Only services declaring managed: require a managed bucket lookup.
		if svc.Managed == nil {
			continue
		}
		bucketName := strings.TrimSpace(svc.Managed.Bucket)
		// Guard against direct callers bypassing document validation.
		if bucketName == "" {
			return nil, nil, fmt.Errorf("webhook %q: %w", label, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "managed.bucket is required"})
		}
		bucketSet[bucketName] = struct{}{}
	}
	// Non-managed webhook configs incur zero extra bucket queries.
	if len(bucketSet) == 0 {
		return map[string]store.Bucket{}, nil, nil
	}
	bucketNames := make([]string, 0, len(bucketSet))
	for bucketName := range bucketSet {
		bucketNames = append(bucketNames, bucketName)
	}
	sort.Strings(bucketNames)
	buckets, err := s.GetBucketsByNames(ctx, bucketNames)
	// Classify storage failures as internal without leaking bucket or DB details.
	if err != nil {
		return nil, nil, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to resolve managed webhook buckets"}
	}
	available := make(map[string]store.Bucket, len(buckets))
	for _, bucket := range buckets {
		available[bucket.Name] = bucket
	}
	byService := make(map[string]store.Bucket, len(names))
	for _, name := range names {
		svc := resolved[name]
		// Skip non-managed services while building the per-service bucket map.
		if svc.Managed == nil {
			continue
		}
		bucketName := strings.TrimSpace(svc.Managed.Bucket)
		bucket, ok := available[bucketName]
		// Missing buckets fail admission with 400 before planning or applying.
		if !ok || bucket.ID == uuid.Nil {
			return nil, nil, webhookSecretBucketError(label, bucketName)
		}
		byService[name] = bucket
	}
	return byService, buckets, nil
}

// mergeUniqueWebhookBuckets combines secret, relay-source, and managed buckets without duplicates.
func mergeUniqueWebhookBuckets(groups ...[]store.Bucket) []store.Bucket {
	seen := make(map[uuid.UUID]struct{})
	merged := make([]store.Bucket, 0)
	// Deduplicate by immutable bucket ID so permission snapshots never emit duplicate requirements.
	for _, group := range groups {
		for _, bucket := range group {
			if bucket.ID == uuid.Nil {
				continue
			}
			if _, exists := seen[bucket.ID]; exists {
				continue
			}
			seen[bucket.ID] = struct{}{}
			merged = append(merged, bucket)
		}
	}
	return merged
}

// validateWebhookBucketBindingPermissions verifies that the apply-time union of secret, relay-source,
// and managed bucket IDs still matches the plan's frozen required_permissions bucket.use set.
func validateWebhookBucketBindingPermissions(raw json.RawMessage, secretBindings map[string]webhookSecretBinding, managedBuckets map[string]store.Bucket) error {
	requirements, err := accesscontrol.UnmarshalRequiredPermissions(raw)
	// Reject corrupted permission snapshots rather than bypassing bucket authorization checks.
	if err != nil {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "webhook plan permission snapshot is invalid"}
	}
	expected := webhookRequiredBucketIDs(requirements)
	actual := make(map[uuid.UUID]struct{}, len(secretBindings)+len(managedBuckets))
	for _, binding := range secretBindings {
		// Include every signing-secret and relay-source bucket bound at apply time.
		if binding.BucketID != uuid.Nil {
			actual[binding.BucketID] = struct{}{}
		}
	}
	for _, bucket := range managedBuckets {
		// Include every managed lifecycle bucket bound at apply time.
		if bucket.ID != uuid.Nil {
			actual[bucket.ID] = struct{}{}
		}
	}
	// Any drift in referenced buckets requires a fresh reviewed plan.
	if !sameWebhookBucketIDs(expected, actual) {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "webhook secret bucket binding changed; create a new plan"}
	}
	return nil
}

// validateManagedWebhookPlanShapes validates all managed services in a config against their resolved
// service metadata, lifecycle contracts, auth schemes, inputs, and public callback URL requirement.
func validateManagedWebhookPlanShapes(ctx context.Context, doc webhookConfigDocument, resolved map[string]webhookResolvedService, shapes map[string]webhookAuthShape) error {
	for _, name := range sortedWebhookServiceNames(resolved) {
		svc := resolved[name]
		// Only services opting into managed: are validated against lifecycle contracts.
		if svc.Managed == nil {
			continue
		}
		if _, _, err := validateManagedWebhookServiceShape(ctx, doc, name, svc, shapes[name]); err != nil {
			return err
		}
	}
	return nil
}

// validateManagedWebhookServiceShape validates one managed service against its resolved lifecycle contract
// and returns a normalized copy of the lifecycle policy plus default-applied parameters.
func validateManagedWebhookServiceShape(ctx context.Context, doc webhookConfigDocument, svcName string, svc webhookResolvedService, shape webhookAuthShape) (*webhooklifecycle.Config, map[string]any, error) {
	// Target service version must explicitly declare a provider-neutral webhook lifecycle contract.
	if shape.Auth.Lifecycle == nil {
		return nil, nil, workspaceConfigHTTPError{
			status:  http.StatusBadRequest,
			message: fmt.Sprintf("webhook config %q service %q does not support managed webhook lifecycle", doc.Name, svcName),
		}
	}
	lifecycle, err := cloneAndNormalizeLifecycle(shape.Auth.Lifecycle)
	// Reject invalid or unrecognized lifecycle contracts before persisting anything.
	if err != nil {
		return nil, nil, workspaceConfigHTTPError{
			status:  http.StatusBadRequest,
			message: fmt.Sprintf("webhook config %q service %q has an invalid webhook lifecycle contract: %v", doc.Name, svcName, err),
		}
	}
	// Managed verification credentials (generated channel tokens or register-returned signing secrets)
	// are mutually exclusive with a manual bucket secret reference.
	if strings.TrimSpace(svc.Secret) != "" && lifecycleManagesVerificationSecret(lifecycle) {
		return nil, nil, workspaceConfigHTTPError{
			status:  http.StatusBadRequest,
			message: fmt.Sprintf("webhook config %q service %q cannot set secret when lifecycle manages verification credentials", doc.Name, svcName),
		}
	}
	// Remote provider registration requires an explicit trusted public callback URL.
	callbackBaseURL := resolveWebhookCallbackBaseURL(ctx, doc)
	if strings.TrimSpace(callbackBaseURL) == "" {
		return nil, nil, workspaceConfigHTTPError{
			status:  http.StatusBadRequest,
			message: fmt.Sprintf("configure engine.public_url (FUSED_ENGINE_PUBLIC_URL) or callback_base_url for managed webhook %q", doc.Name),
		}
	}
	// Validate callback URL scheme/host early at plan time so apply never fails on malformed origins.
	if _, err := registeredCallbackURL(callbackBaseURL, "probe"); err != nil {
		return nil, nil, err
	}
	// Verify any explicitly chosen managed.auth matches the pinned service version's auth contract.
	if err := validateManagedWebhookAuth(svc.Managed.Auth, shape.AuthConfigs, doc.Name, svcName); err != nil {
		return nil, nil, err
	}
	// Validate managed.params against declared lifecycle inputs and materialize default values.
	params, err := resolveManagedWebhookParams(lifecycle.Inputs, svc.Managed.Params, doc.Name, svcName)
	if err != nil {
		return nil, nil, err
	}
	return lifecycle, params, nil
}

// cloneAndNormalizeLifecycle deep-copies a lifecycle contract via JSON round-trip and normalizes/validates it
// so callers never mutate shared cached ServiceMetadata pointers.
func cloneAndNormalizeLifecycle(src *webhooklifecycle.Config) (*webhooklifecycle.Config, error) {
	raw, err := json.Marshal(src)
	if err != nil {
		return nil, err
	}
	var cloned webhooklifecycle.Config
	if err := json.Unmarshal(raw, &cloned); err != nil {
		return nil, err
	}
	// Normalize defaults and validate every closed schema invariant on the isolated copy.
	if err := webhooklifecycle.NormalizeAndValidate(&cloned); err != nil {
		return nil, err
	}
	return &cloned, nil
}

// lifecycleManagesVerificationSecret reports whether Engine owns the inbound verification secret
// for this lifecycle contract (either via per-channel generated tokens or register-returned signing secrets).
func lifecycleManagesVerificationSecret(lifecycle *webhooklifecycle.Config) bool {
	if lifecycle == nil {
		return false
	}
	// Per-subscription channel tokens are always generated and encrypted by Engine.
	if lifecycle.Verify != nil && lifecycle.Verify.Mode == webhooklifecycle.VerifyChannelToken {
		return true
	}
	// Register responses returning a signing secret populate ${webhook.signing_secret} automatically.
	return lifecycle.Register.Extract != nil && strings.TrimSpace(lifecycle.Register.Extract.SigningSecretPath) != ""
}

// validateManagedWebhookAuth confirms an explicitly configured managed.auth selector matches
// one of the service version's pinned AuthConfigs when the contract declares auth schemes.
func validateManagedWebhookAuth(auth *webhookConfigManagedAuth, configs fusedobject.AuthConfigs, docName, svcName string) error {
	// Omitted auth or contracts without declared auth metadata skip scheme matching.
	if auth == nil || len(configs) == 0 {
		return nil
	}
	wantFamily := normalizeManagedAuthType(auth.Type)
	wantName := strings.TrimSpace(auth.Name)
	for _, cfg := range configs {
		// Compare normalized auth family so aliases like oauth/oauth2 match seamlessly.
		if normalizeManagedAuthType(cfg.Type) != wantFamily {
			continue
		}
		// Match exact scheme name when the config pins one explicitly.
		if wantName != "" && !strings.EqualFold(strings.TrimSpace(cfg.Name), wantName) {
			continue
		}
		return nil
	}
	return workspaceConfigHTTPError{
		status:  http.StatusBadRequest,
		message: fmt.Sprintf("webhook config %q service %q managed.auth does not match a pinned service auth scheme", docName, svcName),
	}
}

// normalizeManagedAuthType canonicalizes common OAuth/OIDC/API-key auth type aliases for matching.
func normalizeManagedAuthType(value string) string {
	normalized := strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(strings.TrimSpace(value)))
	// Fold equivalent OAuth and OIDC spellings onto canonical family keys.
	switch normalized {
	case "oauth", "oauth2", "oauth2authorizationcode":
		return "oauth"
	case "oidc", "openidconnect":
		return "oidc"
	case "apikey":
		return "apikey"
	default:
		return normalized
	}
}

// resolveManagedWebhookParams validates caller-supplied managed.params against declared lifecycle inputs,
// rejects undeclared keys, enforces types and enums, and fills in defaults for omitted fields.
func resolveManagedWebhookParams(inputs []webhooklifecycle.InputField, provided map[string]any, docName, svcName string) (map[string]any, error) {
	declared := make(map[string]webhooklifecycle.InputField, len(inputs))
	for _, field := range inputs {
		declared[field.Name] = field
	}
	// Reject undeclared parameter keys so typos never silently vanish at registration time.
	for key := range provided {
		if _, ok := declared[key]; !ok {
			return nil, workspaceConfigHTTPError{
				status:  http.StatusBadRequest,
				message: fmt.Sprintf("webhook config %q service %q managed.params.%s is not declared by the service lifecycle contract", docName, svcName, key),
			}
		}
	}
	resolved := make(map[string]any, len(inputs))
	for _, field := range inputs {
		value, exists := provided[field.Name]
		// Fall back to the contract's declared default when the user omitted an input.
		if !exists || value == nil {
			if field.Default != nil {
				value = field.Default
				exists = true
			} else if field.Required {
				return nil, workspaceConfigHTTPError{
					status:  http.StatusBadRequest,
					message: fmt.Sprintf("webhook config %q service %q managed.params.%s is required", docName, svcName, field.Name),
				}
			} else {
				continue
			}
		}
		normalized, err := validateManagedParamValue(field, value)
		// Surface type and enum violations with clear 400 diagnostics.
		if err != nil {
			return nil, workspaceConfigHTTPError{
				status:  http.StatusBadRequest,
				message: fmt.Sprintf("webhook config %q service %q managed.params.%s: %v", docName, svcName, field.Name, err),
			}
		}
		resolved[field.Name] = normalized
	}
	// Preserve nil when no parameters were declared or populated to keep persisted JSON compact.
	if len(resolved) == 0 {
		return nil, nil
	}
	return resolved, nil
}

// validateManagedParamValue checks one parameter value against its lifecycle InputField type and enum.
func validateManagedParamValue(field webhooklifecycle.InputField, value any) (any, error) {
	// Dispatch by declared input type so JSON float64 integers and []any string arrays normalize cleanly.
	switch field.Type {
	case webhooklifecycle.InputFieldTypeString, "":
		str, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("must be a string")
		}
		// Enforce optional enum allowlist for string inputs.
		if len(field.Enum) > 0 && !containsExactString(field.Enum, str) {
			return nil, fmt.Errorf("value %q is not in allowed options", str)
		}
		return str, nil
	case webhooklifecycle.InputFieldTypeBoolean:
		b, ok := value.(bool)
		if !ok {
			return nil, fmt.Errorf("must be a boolean")
		}
		return b, nil
	case webhooklifecycle.InputFieldTypeInteger:
		intVal, ok := coerceManagedInt64(value)
		if !ok {
			return nil, fmt.Errorf("must be an integer")
		}
		return intVal, nil
	case webhooklifecycle.InputFieldTypeStringArray:
		items, ok := coerceManagedStringSlice(value)
		if !ok {
			return nil, fmt.Errorf("must be an array of strings")
		}
		// Enforce optional enum allowlist on every element of a string_array input.
		if len(field.Enum) > 0 {
			for _, item := range items {
				if !containsExactString(field.Enum, item) {
					return nil, fmt.Errorf("value %q is not in allowed options", item)
				}
			}
		}
		return items, nil
	default:
		return nil, fmt.Errorf("unsupported input type %q", field.Type)
	}
}

// coerceManagedInt64 converts Go/JSON integer representations without accepting fractional floats.
func coerceManagedInt64(value any) (int64, bool) {
	switch v := value.(type) {
	case int:
		return int64(v), true
	case int64:
		return v, true
	case int32:
		return int64(v), true
	case float64:
		// JSON unmarshaling decodes numbers into float64; reject NaN, Inf, or non-integer decimals.
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, false
		}
		return int64(v), true
	case json.Number:
		parsed, err := v.Int64()
		return parsed, err == nil
	default:
		return 0, false
	}
}

// coerceManagedStringSlice converts []string or JSON-decoded []any of strings into a clean []string.
func coerceManagedStringSlice(value any) ([]string, bool) {
	switch v := value.(type) {
	case []string:
		out := make([]string, len(v))
		copy(out, v)
		return out, true
	case []any:
		out := make([]string, 0, len(v))
		for _, elem := range v {
			str, ok := elem.(string)
			if !ok {
				return nil, false
			}
			out = append(out, str)
		}
		return out, true
	default:
		return nil, false
	}
}

// containsExactString checks membership in a bounded enum slice.
func containsExactString(allowed []string, candidate string) bool {
	for _, option := range allowed {
		if option == candidate {
			return true
		}
	}
	return false
}

// prepareManagedWebhookRegistration builds one managed WorkspaceWebhook row with its validated
// lifecycle policy, resolved non-secret managed config, and immutable managed bucket binding.
func prepareManagedWebhookRegistration(ctx context.Context, svcName string, r webhookResolvedService, doc webhookConfigDocument, binding webhookSecretBinding, managedBucket store.Bucket, shape webhookAuthShape, configKey string) (store.WorkspaceWebhook, error) {
	lifecycle, resolvedParams, err := validateManagedWebhookServiceShape(ctx, doc, svcName, r, shape)
	// Abort registration preparation if the lifecycle contract or inputs drifted before apply.
	if err != nil {
		return store.WorkspaceWebhook{}, err
	}
	callbackBaseURL := resolveWebhookCallbackBaseURL(ctx, doc)
	// When register returns a provider signing secret, ${webhook.signing_secret} is fulfilled at registration time
	// rather than requiring a manual bucket secret reference.
	if err := validateManagedSignaturePolicyBinding(shape.Auth.SignaturePolicy, lifecycle, binding.Reference, callbackBaseURL); err != nil {
		return store.WorkspaceWebhook{}, err
	}
	var secretBucketID *uuid.UUID
	// Retain optional manual secret bucket identity for inherited-mode contracts without register-returned secrets.
	if binding.BucketID != uuid.Nil {
		id := binding.BucketID
		secretBucketID = &id
	}
	row, err := prepareWorkspaceWebhookRegistration(r.ServiceID, r.ServiceVersionID, doc.Name, binding.Reference, secretBucketID, shape.Auth, shape.EventExtractionPath, configKey, callbackBaseURL)
	if err != nil {
		return store.WorkspaceWebhook{}, err
	}
	var authType, authName string
	// Preserve explicit auth selection so lifecycle workers dispatch with the exact reviewed scheme.
	if r.Managed.Auth != nil {
		authType = strings.TrimSpace(r.Managed.Auth.Type)
		authName = strings.TrimSpace(r.Managed.Auth.Name)
	}
	var cleanEvents []string
	// Normalize event filter values so provider payloads receive trimmed strings.
	if len(r.Managed.Events) > 0 {
		cleanEvents = make([]string, 0, len(r.Managed.Events))
		for _, event := range r.Managed.Events {
			cleanEvents = append(cleanEvents, strings.TrimSpace(event))
		}
	}
	managedBucketID := managedBucket.ID
	row.LifecyclePolicy = lifecycle
	row.ManagedConfig = &store.WebhookManagedConfig{
		AuthType: authType,
		AuthName: authName,
		Events:   cleanEvents,
		Params:   resolvedParams,
	}
	row.ManagedBucketID = &managedBucketID
	return row, nil
}

// validateManagedSignaturePolicyBinding enforces signature policy rules while recognizing that
// lifecycle.register.extract.signing_secret_path fulfills ${webhook.signing_secret} automatically.
func validateManagedSignaturePolicyBinding(policy *signaturepolicy.Config, lifecycle *webhooklifecycle.Config, secretRef, callbackBaseURL string) error {
	// Skip manual secret checks for ${webhook.signing_secret} only when the provider returns one on register.
	if policy == nil {
		return nil
	}
	registerReturnsSecret := lifecycle != nil && lifecycle.Register.Extract != nil && strings.TrimSpace(lifecycle.Register.Extract.SigningSecretPath) != ""
	if !registerReturnsSecret {
		return validateSignaturePolicyBinding(policy, secretRef, callbackBaseURL)
	}
	for _, rule := range policy.Rules {
		ref := verificationSecretRef(rule.Verification)
		// Non-placeholder pinned secrets must still match the registration secret reference.
		if ref != "" && ref != signaturepolicy.WebhookSecretPlaceholder && ref != secretRef {
			return workspaceConfigHTTPError{status: http.StatusBadRequest, message: "webhook signature policy secret_ref must match the registration secret"}
		}
		// Exact-callback-URL recipes always require a non-empty public callback origin.
		if recipeUsesCallbackURL(rule.Verification.Signature) && strings.TrimSpace(callbackBaseURL) == "" {
			return workspaceConfigHTTPError{status: http.StatusBadRequest, message: "configure engine.public_url (FUSED_ENGINE_PUBLIC_URL) or callback_base_url for this webhook signature policy"}
		}
	}
	return nil
}

// reconcileAppliedWebhookSubscriptions schedules pending workspace/connection subscriptions for applied
// managed registrations, drains subscriptions for removed or un-managed registrations, and wakes the worker.
func reconcileAppliedWebhookSubscriptions(ctx context.Context, s store.Store, saved []store.WorkspaceWebhook, prunedWebhookIDs []uuid.UUID) {
	subStore, ok := s.(store.WebhookSubscriptionStore)
	// Test doubles or minimal stores without subscription persistence skip lifecycle reconciliation safely.
	if !ok {
		return
	}
	now := time.Now().UTC()
	shouldWake := false
	for _, webhook := range saved {
		// Managed registrations enqueue either one workspace subscription or backfill all healthy user connections.
		if webhook.LifecyclePolicy != nil && webhook.ManagedConfig != nil && webhook.ManagedBucketID != nil && *webhook.ManagedBucketID != uuid.Nil {
			switch webhook.LifecyclePolicy.Scope {
			case webhooklifecycle.ScopeWorkspace:
				_, err := subStore.UpsertPendingWebhookSubscription(ctx, store.WebhookSubscription{
					WebhookID:        webhook.ID,
					ServiceID:        webhook.ServiceID,
					ServiceVersionID: webhook.ServiceVersionID,
					BucketID:         *webhook.ManagedBucketID,
					Scope:            webhooklifecycle.ScopeWorkspace,
					Status:           store.WebhookSubscriptionStatusPending,
					ChannelID:        uuid.NewString(),
					State:            json.RawMessage("{}"),
					NextActionAt:     now,
				})
				if err != nil {
					slog.WarnContext(ctx, "failed to enqueue managed workspace webhook subscription", slog.Any("error", err), slog.String("webhook_id", webhook.ID.String()))
					continue
				}
				shouldWake = true
			case webhooklifecycle.ScopeConnection:
				_, err := subStore.BackfillConnectionWebhookSubscriptions(ctx, webhook.ID, webhook.ServiceID, webhook.ServiceVersionID, *webhook.ManagedBucketID)
				if err != nil {
					slog.WarnContext(ctx, "failed to backfill managed connection webhook subscriptions", slog.Any("error", err), slog.String("webhook_id", webhook.ID.String()))
					continue
				}
				shouldWake = true
			}
			continue
		}
		// Registrations switched off managed mode drain any existing subscriptions so remote hooks unregister cleanly.
		drained, err := subStore.DrainWebhookSubscriptionsByWebhookID(ctx, webhook.ID, now)
		if err != nil {
			slog.WarnContext(ctx, "failed to drain un-managed webhook subscriptions", slog.Any("error", err), slog.String("webhook_id", webhook.ID.String()))
			continue
		}
		if drained > 0 {
			shouldWake = true
		}
	}
	// Pruned webhook registrations already transitioned any active subscriptions to draining atomically
	// inside ApplyWebhookConfigPlan before ON DELETE SET NULL detached webhook_id, so always wake the worker.
	if len(prunedWebhookIDs) > 0 {
		shouldWake = true
	}
	// Keep explicit drain calls for custom store doubles that handle pruning post-commit.
	for _, prunedID := range prunedWebhookIDs {
		drained, err := subStore.DrainWebhookSubscriptionsByWebhookID(ctx, prunedID, now)
		if err != nil {
			slog.WarnContext(ctx, "failed to drain pruned webhook subscriptions", slog.Any("error", err), slog.String("webhook_id", prunedID.String()))
			continue
		}
		if drained > 0 {
			shouldWake = true
		}
	}
	// Wake the background lifecycle worker immediately whenever new or draining work was scheduled.
	if shouldWake {
		notifyWebhookLifecycleWake()
	}
}
