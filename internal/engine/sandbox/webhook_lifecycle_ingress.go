package sandbox

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/tidwall/gjson"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/Usefused/engine/internal/engine/executionevent"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/engine/webhookverify"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/Usefused/engine/internal/shared/observability"
	"github.com/Usefused/engine/internal/shared/signaturepolicy"
	"github.com/Usefused/engine/internal/shared/webhooklifecycle"
)

const (
	// webhookLifecycleSecretPrefix versions AES-GCM ciphertexts persisted on fused_webhook_lifecycle_subscriptions.
	webhookLifecycleSecretPrefix = "v1:"
	// webhookLifecycleMasterKeyBytes enforces AES-256 master key length before decrypting subscription secrets.
	webhookLifecycleMasterKeyBytes = 32
	// maxLifecycleHeaderBytes bounds structured header parsing work during channel-token extraction.
	maxLifecycleHeaderBytes = 4096
	// maxLifecycleHeaderMembers caps delimiter-separated header members parsed per request.
	maxLifecycleHeaderMembers = 32
	// codeChannelTokenMissing classifies requests lacking required channel_id or channel_token credentials.
	codeChannelTokenMissing = "channel_token_missing"
	// codeChannelTokenInvalid classifies failed channel lookups, decryption failures, and token mismatches uniformly.
	codeChannelTokenInvalid = "channel_token_invalid"
	// codeChannelResourceMismatch classifies requests whose resource identifier disagrees with the active channel.
	codeChannelResourceMismatch = "channel_resource_mismatch"
)

var (
	webhookLifecycleStateMu   sync.RWMutex
	globalWebhookSubStore     store.WebhookSubscriptionStore
	globalWebhookLifecycleKey []byte
	globalWebhookHydrateWake  func()
	webhookLifecycleNowFunc   = time.Now
)

// SetWebhookSubscriptionStore wires the subscription store used by managed webhook
// ingress verification and async hydration enqueueing.
func SetWebhookSubscriptionStore(s store.WebhookSubscriptionStore) {
	webhookLifecycleStateMu.Lock()
	defer webhookLifecycleStateMu.Unlock()
	globalWebhookSubStore = s
}

// SetWebhookLifecycleMasterKey wires a defensive copy of the 32-byte Engine master key
// used to decrypt per-subscription channel tokens and provider-returned signing secrets.
func SetWebhookLifecycleMasterKey(key []byte) {
	webhookLifecycleStateMu.Lock()
	defer webhookLifecycleStateMu.Unlock()
	// Copy caller bytes so later mutations outside this package cannot corrupt the live key.
	if len(key) == 0 {
		globalWebhookLifecycleKey = nil
		return
	}
	globalWebhookLifecycleKey = append([]byte(nil), key...)
}

// SetWebhookHydrateWake wires the non-blocking wake callback invoked after ingress flags
// a subscription for asynchronous post-ping delta hydration.
func SetWebhookHydrateWake(fn func()) {
	webhookLifecycleStateMu.Lock()
	defer webhookLifecycleStateMu.Unlock()
	globalWebhookHydrateWake = fn
}

// getWebhookSubscriptionStore returns the currently wired subscription store under read lock.
func getWebhookSubscriptionStore() store.WebhookSubscriptionStore {
	webhookLifecycleStateMu.RLock()
	defer webhookLifecycleStateMu.RUnlock()
	return globalWebhookSubStore
}

// getWebhookLifecycleMasterKey returns the currently wired Engine master key under read lock.
func getWebhookLifecycleMasterKey() []byte {
	webhookLifecycleStateMu.RLock()
	defer webhookLifecycleStateMu.RUnlock()
	return globalWebhookLifecycleKey
}

// triggerWebhookHydrateWake invokes the registered hydration worker wake callback when configured.
func triggerWebhookHydrateWake() {
	webhookLifecycleStateMu.RLock()
	wake := globalWebhookHydrateWake
	webhookLifecycleStateMu.RUnlock()
	// Skip waking when hydration worker wiring is omitted in minimal test harnesses.
	if wake != nil {
		wake()
	}
}

// currentWebhookLifecycleTime returns the current UTC instant using the injectable test clock.
func currentWebhookLifecycleTime() time.Time {
	webhookLifecycleStateMu.RLock()
	nowFn := webhookLifecycleNowFunc
	webhookLifecycleStateMu.RUnlock()
	// Fall back to real wall time if a test cleared the clock hook.
	if nowFn == nil {
		return time.Now().UTC()
	}
	return nowFn().UTC()
}

// cloneAndValidateLifecyclePolicy deep-copies, normalizes, and validates a persisted
// lifecycle contract so malformed policies fail closed before reaching ingress auth.
func cloneAndValidateLifecyclePolicy(policy *webhooklifecycle.Config) (*webhooklifecycle.Config, error) {
	// Manual webhooks without lifecycle policy require no lifecycle validation.
	if policy == nil {
		return nil, nil
	}
	raw, err := json.Marshal(policy)
	// Reject unserializable contracts rather than running with partial runtime state.
	if err != nil {
		return nil, fmt.Errorf("encode webhook lifecycle policy: %w", err)
	}
	var cloned webhooklifecycle.Config
	// Strict JSON unmarshal ensures closed schema invariants hold on every ingress read.
	if err := json.Unmarshal(raw, &cloned); err != nil {
		return nil, fmt.Errorf("decode webhook lifecycle policy: %w", err)
	}
	// Canonicalize defaults and verify all structural bounds before accepting traffic.
	if err := webhooklifecycle.NormalizeAndValidate(&cloned); err != nil {
		return nil, fmt.Errorf("validate webhook lifecycle policy: %w", err)
	}
	return &cloned, nil
}

// hasChannelTokenVerification reports whether a webhook authenticates inbound deliveries
// with per-subscription generated channel tokens.
func hasChannelTokenVerification(config *webhookConfig) bool {
	// Require an explicit channel_token mode on the lifecycle verify block.
	if config == nil || config.LifecyclePolicy == nil || config.LifecyclePolicy.Verify == nil {
		return false
	}
	return config.LifecyclePolicy.Verify.Mode == webhooklifecycle.VerifyChannelToken
}

// usesManagedInheritedSigningSecret reports whether inherited signature verification should
// decrypt a provider-returned signing secret from the primary workspace subscription.
func usesManagedInheritedSigningSecret(config *webhookConfig) bool {
	// Manual bucket SecretRef always retains precedence when explicitly configured.
	if config == nil || config.LifecyclePolicy == nil || config.SecretRef != "" {
		return false
	}
	// Channel-token verification owns its own per-channel authentication branch.
	if hasChannelTokenVerification(config) {
		return false
	}
	// Only contracts declaring register.extract.signing_secret_path persist a managed signing secret.
	return config.LifecyclePolicy.Register.Extract != nil &&
		strings.TrimSpace(config.LifecyclePolicy.Register.Extract.SigningSecretPath) != ""
}

// decryptWebhookLifecycleSecret decrypts a versioned AES-GCM subscription secret using
// the Engine master key while failing closed without disclosing secret bytes.
func decryptWebhookLifecycleSecret(masterKey, ciphertext []byte) (string, error) {
	// Enforce exact AES-256 key size so unwired or truncated keys never decrypt anything.
	if len(masterKey) != webhookLifecycleMasterKeyBytes {
		return "", errors.New("webhook lifecycle master key is unavailable")
	}
	// Reject empty ciphertexts before attempting version parsing or decryption.
	if len(ciphertext) == 0 {
		return "", errors.New("webhook subscription secret is missing")
	}
	encoded := string(ciphertext)
	// Require the shared version prefix agreed with the lifecycle coordinator.
	if !strings.HasPrefix(encoded, webhookLifecycleSecretPrefix) {
		return "", errors.New("webhook subscription secret version is unsupported")
	}
	plaintext, err := store.DecryptWithDEK(masterKey, strings.TrimPrefix(encoded, webhookLifecycleSecretPrefix))
	// Reject decryption errors and empty plaintexts without echoing key or token material.
	if err != nil || plaintext == "" {
		return "", errors.New("webhook subscription secret decryption failed")
	}
	return plaintext, nil
}

// validateChannelTokenAuth authenticates an inbound webhook request against an active or
// grace-window draining subscription using constant-time channel token comparison.
func validateChannelTokenAuth(
	ctx context.Context,
	span trace.Span,
	w http.ResponseWriter,
	r *http.Request,
	rawBody, parsedBody []byte,
	config *webhookConfig,
) (webhookAuthOutcome, *store.WebhookSubscription) {
	verify := config.LifecyclePolicy.Verify
	subStore := getWebhookSubscriptionStore()
	masterKey := getWebhookLifecycleMasterKey()
	// Fail closed with 401 when subscription persistence or master-key wiring is absent.
	if subStore == nil || len(masterKey) != webhookLifecycleMasterKeyBytes {
		return rejectChannelTokenAuth(ctx, span, w, r, rawBody, parsedBody, config, codeChannelTokenInvalid)
	}
	channelID, hasChannel := extractLifecycleValueSource(r, rawBody, verify.ChannelID)
	token, hasToken := extractLifecycleValueSource(r, rawBody, verify.ChannelToken)
	// Both channel_id and channel_token are mandatory to identify and verify the subscription.
	if !hasChannel || !hasToken {
		return rejectChannelTokenAuth(ctx, span, w, r, rawBody, parsedBody, config, codeChannelTokenMissing)
	}
	sub, err := subStore.GetWebhookSubscriptionByChannel(ctx, config.RegistrationID, channelID, currentWebhookLifecycleTime())
	// Do not distinguish unknown channels from token mismatches in caller-visible responses.
	if err != nil || sub == nil {
		return rejectChannelTokenAuth(ctx, span, w, r, rawBody, parsedBody, config, codeChannelTokenInvalid)
	}
	expectedToken, err := decryptWebhookLifecycleSecret(masterKey, sub.SecretCiphertext)
	// Fail closed when stored secret material cannot be decrypted under the live master key.
	if err != nil {
		return rejectChannelTokenAuth(ctx, span, w, r, rawBody, parsedBody, config, codeChannelTokenInvalid)
	}
	// Constant-time comparison prevents timing side channels against per-channel tokens.
	if subtle.ConstantTimeCompare([]byte(expectedToken), []byte(token)) != 1 {
		return rejectChannelTokenAuth(ctx, span, w, r, rawBody, parsedBody, config, codeChannelTokenInvalid)
	}
	// Optional resource_id matching adds defense-in-depth binding to the watched remote resource.
	if !matchesExpectedChannelResourceID(r, rawBody, verify.ResourceID, sub.ResourceID) {
		return rejectChannelTokenAuth(ctx, span, w, r, rawBody, parsedBody, config, codeChannelResourceMismatch)
	}
	observability.WebhookVerify.Add(ctx, 1)
	span.SetAttributes(attribute.String("webhook.verification.result", "verified"))
	span.SetStatus(codes.Ok, "verified")
	return webhookAuthAccepted, sub
}

// rejectChannelTokenAuth records bounded verification telemetry and writes an opaque 401 response.
func rejectChannelTokenAuth(
	ctx context.Context,
	span trace.Span,
	w http.ResponseWriter,
	r *http.Request,
	rawBody, parsedBody []byte,
	config *webhookConfig,
	code string,
) (webhookAuthOutcome, *store.WebhookSubscription) {
	observability.WebhookVerify.Add(ctx, 1)
	span.SetAttributes(attribute.String("webhook.verification.result", code))
	span.SetStatus(codes.Error, "verification rejected")
	publishRejection(ctx, config, extractRejectedEventName(ctx, r, parsedBody, config), code, len(rawBody))
	writeError(w, http.StatusUnauthorized, "unauthorized")
	return webhookAuthRejected, nil
}

// matchesExpectedChannelResourceID validates the optional resource_id selector when both contract and subscription define it.
func matchesExpectedChannelResourceID(r *http.Request, rawBody []byte, source *signaturepolicy.ValueSource, expected string) bool {
	// Skip extra resource matching when either the contract or registered channel omitted resource_id.
	if source == nil || expected == "" {
		return true
	}
	provided, ok := extractLifecycleValueSource(r, rawBody, source)
	// Require an exact constant-time match when resource_id verification is active.
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(provided)) == 1
}

// resolveManagedWorkspaceSigningSecret loads and decrypts the workspace-scoped subscription's
// signing secret for VerifyInherited registrations backed by register.extract.signing_secret_path.
func resolveManagedWorkspaceSigningSecret(ctx context.Context, config *webhookConfig) (string, *store.WebhookSubscription, error) {
	subStore := getWebhookSubscriptionStore()
	masterKey := getWebhookLifecycleMasterKey()
	// Fail closed when subscription store or master key has not been wired at startup.
	if subStore == nil || len(masterKey) != webhookLifecycleMasterKeyBytes {
		return "", nil, errors.New("managed webhook signing secret store is unavailable")
	}
	sub, err := subStore.GetPrimaryWebhookSubscription(ctx, config.RegistrationID, nil)
	// Fail closed until the primary workspace registration has completed and stored its secret.
	if err != nil || sub == nil {
		return "", nil, errors.New("managed webhook subscription not found")
	}
	secret, err := decryptWebhookLifecycleSecret(masterKey, sub.SecretCiphertext)
	// Never return a partial subscription or fallback secret when decryption fails.
	if err != nil {
		return "", nil, err
	}
	return secret, sub, nil
}

// extractLifecycleValueSource extracts one unambiguous credential value from a header, query, or JSON body source.
func extractLifecycleValueSource(r *http.Request, rawBody []byte, source *signaturepolicy.ValueSource) (string, bool) {
	// Nil selectors or missing requests cannot supply verified credential values.
	if r == nil || source == nil {
		return "", false
	}
	// Structured header fields require single-header parsing before scalar extraction.
	if source.Field != nil {
		return extractLifecycleHeaderField(r, *source)
	}
	// Enforce singular non-empty extraction semantics per declared source location.
	switch source.Location {
	case signaturepolicy.LocationHeader:
		return singularNonEmptyValue(r.Header.Values(source.Name))
	case signaturepolicy.LocationQuery:
		return singularNonEmptyValue(r.URL.Query()[source.Name])
	case signaturepolicy.LocationBody:
		res := gjson.GetBytes(rawBody, strings.TrimPrefix(source.Path, "$."))
		value := res.String()
		// Require the declared body path to exist and contain a non-empty scalar value.
		if !res.Exists() || value == "" {
			return "", false
		}
		return value, true
	default:
		return "", false
	}
}

// extractLifecycleHeaderField parses one unquoted delimiter-separated key/value header member without ambiguity.
func extractLifecycleHeaderField(r *http.Request, source signaturepolicy.ValueSource) (string, bool) {
	// Field extraction is restricted to HTTP headers with explicit delimiters.
	if source.Location != signaturepolicy.LocationHeader || source.Field == nil {
		return "", false
	}
	raw, ok := singularNonEmptyValue(r.Header.Values(source.Name))
	// Bound header parsing independently of request body limits.
	if !ok || len(raw) > maxLifecycleHeaderBytes {
		return "", false
	}
	members := strings.Split(raw, source.Field.Separator)
	// Cap member count to protect ingress against oversized header fan-out.
	if len(members) > maxLifecycleHeaderMembers {
		return "", false
	}
	matches := make([]string, 0, 1)
	for _, member := range members {
		key, value, found := strings.Cut(strings.Trim(member, " \t"), source.Field.Assignment)
		// Reject malformed header members rather than silently skipping invalid syntax.
		if !found || key == "" || value == "" {
			return "", false
		}
		// Collect exact key matches so duplicate keys fail closed below.
		if key == source.Field.Key {
			matches = append(matches, value)
		}
	}
	return singularNonEmptyValue(matches)
}

// singularNonEmptyValue accepts exactly one non-empty value so duplicate headers or parameters cannot spoof verification.
func singularNonEmptyValue(values []string) (string, bool) {
	// Reject missing, empty, or repeated credential values to prevent parser-discrepancy smuggling.
	if len(values) != 1 || values[0] == "" {
		return "", false
	}
	return values[0], true
}

// shouldIgnoreLifecycleEvent reports whether an extracted event matches verify.ignore_events.
func shouldIgnoreLifecycleEvent(config *webhookConfig, eventName string) bool {
	// Only lifecycle contracts declaring verify.ignore_events suppress handshake pings.
	if config == nil || config.LifecyclePolicy == nil || config.LifecyclePolicy.Verify == nil {
		return false
	}
	candidate := strings.TrimSpace(eventName)
	// Empty event names cannot match a configured ignore list entry.
	if candidate == "" {
		return false
	}
	// Case-insensitive trimmed matching tolerates header casing variance without skipping unrelated events.
	for _, ignored := range config.LifecyclePolicy.Verify.IgnoreEvents {
		if strings.EqualFold(strings.TrimSpace(ignored), candidate) {
			return true
		}
	}
	return false
}

// handleIgnoredWebhookEvent records an informational receipt and returns 200 without publishing or hydrating.
func handleIgnoredWebhookEvent(ctx context.Context, w http.ResponseWriter, span trace.Span, eventName string, payloadSize int, config *webhookConfig) {
	publishIgnoredWebhookReceipt(ctx, eventName, payloadSize, config)
	span.SetAttributes(attribute.String("webhook.lifecycle.outcome", "ignored"))
	span.SetStatus(codes.Ok, "webhook ignored")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ignored"}`))
}

// publishIgnoredWebhookReceipt emits a non-error execution receipt and diagnostic snapshot for ignored handshake pings.
func publishIgnoredWebhookReceipt(ctx context.Context, eventName string, payloadSize int, config *webhookConfig) {
	accountID, serviceID := webhookExecutionIDs(config)
	// Skip analytics emission when tenant or service identifiers are absent.
	if accountID == uuid.Nil || serviceID == uuid.Nil {
		return
	}
	msgID := uuid.New().String()
	event := executionevent.NewWebhookEvent(executionevent.WebhookEventInput{
		MessageID:          msgID,
		AccountID:          accountID,
		ServiceID:          serviceID,
		ServiceVersionID:   config.ServiceVersionID,
		RegistrationID:     config.RegistrationID,
		EventName:          eventName,
		DeliveryStatus:     "ignored",
		VerificationStatus: "verified",
		PayloadSize:        int64(payloadSize),
		OccurredAt:         currentWebhookLifecycleTime(),
	})
	saveWebhookDiagnosticCapture(ctx, event)
	// Analytics publication errors never block returning 200 for a verified handshake ping.
	if err := executionevent.Publish(ctx, event); err != nil {
		slog.ErrorContext(ctx, "Failed to publish ignored webhook execution event", slog.Any("error", err), slog.String("event_id", event.ID.String()))
	}
}

// shouldHydrateLifecycleWebhook reports whether verified pings must enqueue async delta hydration
// instead of publishing raw thin pings directly to NATS.
func shouldHydrateLifecycleWebhook(config *webhookConfig) bool {
	return config != nil && config.LifecyclePolicy != nil && config.LifecyclePolicy.Hydrate != nil
}

// enqueueWebhookHydration durably flags the active subscription for post-ping hydration,
// wakes the hydration worker, and acknowledges the provider immediately with HTTP 200.
func enqueueWebhookHydration(ctx context.Context, w http.ResponseWriter, span trace.Span, config *webhookConfig, verifiedSub *store.WebhookSubscription) {
	subStore := getWebhookSubscriptionStore()
	// Fail closed if hydration is configured without a wired subscription store.
	if subStore == nil {
		span.SetStatus(codes.Error, "hydrate store unavailable")
		writeError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	channelID, err := resolveHydrationTargetChannelID(ctx, subStore, config, verifiedSub)
	// Fail closed if we cannot identify which subscription channel should be flagged.
	if err != nil {
		span.SetStatus(codes.Error, "hydrate channel lookup failed")
		writeError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	flagged, err := subStore.FlagWebhookSubscriptionHydratePending(ctx, config.RegistrationID, channelID, currentWebhookLifecycleTime())
	// Surface storage failures as 500 so the provider retries rather than dropping the delta ping.
	if err != nil || !flagged {
		span.SetStatus(codes.Error, "hydrate flag failed")
		writeError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	triggerWebhookHydrateWake()
	span.SetAttributes(attribute.String("webhook.lifecycle.outcome", "hydrate_enqueued"))
	span.SetStatus(codes.Ok, "webhook hydrate accepted")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"accepted"}`))
}

// resolveHydrationTargetChannelID determines the channel identifier to flag for hydration,
// preferring the verified channel_token subscription and falling back to the primary workspace subscription.
func resolveHydrationTargetChannelID(
	ctx context.Context,
	subStore store.WebhookSubscriptionStore,
	config *webhookConfig,
	verifiedSub *store.WebhookSubscription,
) (string, error) {
	// Channel-token and managed-inherited verification already resolved the exact subscription row.
	if verifiedSub != nil && verifiedSub.ChannelID != "" {
		return verifiedSub.ChannelID, nil
	}
	// Workspace-scoped webhooks authenticated by manual secrets still hydrate through their primary subscription.
	primary, err := subStore.GetPrimaryWebhookSubscription(ctx, config.RegistrationID, nil)
	if err != nil || primary == nil {
		return "", errors.New("primary webhook subscription not found")
	}
	return primary.ChannelID, nil
}

// buildFusedConnectionMetadata constructs the non-secret connection attribution object embedded
// into downstream NATS event payloads for managed webhook subscriptions.
func buildFusedConnectionMetadata(sub *store.WebhookSubscription) map[string]any {
	// Unmanaged webhooks without a subscription row carry no connection attribution metadata.
	if sub == nil {
		return nil
	}
	metadata := make(map[string]any, 3)
	// Include connection_id only when the subscription belongs to a connected OAuth/OIDC user.
	if sub.AuthConnectionID != nil && *sub.AuthConnectionID != uuid.Nil {
		metadata["connection_id"] = sub.AuthConnectionID.String()
	}
	// Include user_ref when populated so downstream SDK/MCP consumers can route per end-user.
	if sub.UserRef != "" {
		metadata["user_ref"] = sub.UserRef
	}
	// Include channel_id for correlation across recreate rotations without exposing secrets.
	if sub.ChannelID != "" {
		metadata["channel_id"] = sub.ChannelID
	}
	// Omit the field completely when no attribution attributes are present.
	if len(metadata) == 0 {
		return nil
	}
	return metadata
}

// applySubscriptionNATSHeaders attaches non-secret subscription attribution headers to an outbound NATS message.
func applySubscriptionNATSHeaders(msg *nats.Msg, sub *store.WebhookSubscription) {
	// Skip attribution headers when the message has no associated managed subscription.
	if msg == nil || sub == nil {
		return
	}
	// Attach connection_id header for connection-scoped deliveries.
	if sub.AuthConnectionID != nil && *sub.AuthConnectionID != uuid.Nil {
		msg.Header.Set("X-Fused-Connection-ID", sub.AuthConnectionID.String())
	}
	// Attach user_ref header when the subscription tracks an end-user reference.
	if sub.UserRef != "" {
		msg.Header.Set("X-Fused-User-Ref", sub.UserRef)
	}
	// Attach channel_id header for tracing and correlation across active/draining channels.
	if sub.ChannelID != "" {
		msg.Header.Set("X-Fused-Channel-ID", sub.ChannelID)
	}
}

// PublishHydratedWebhookEvent publishes one hydrated event payload onto the canonical
// 6-segment bucket-isolated NATS subject (webhooks.<account>.<bucket>.<service>.<name>.<event>)
// with subscription attribution headers and synchronous JetStream ACK semantics.
func PublishHydratedWebhookEvent(
	ctx context.Context,
	webhook store.BucketWebhook,
	sub store.WebhookSubscription,
	eventName string,
	payload json.RawMessage,
) error {
	trimmedEvent := strings.TrimSpace(eventName)
	webhookName, nameErr := messaging.NormalizeBucketWebhookName(webhook.Name)
	// Reject malformed webhook names before building the 6-segment NATS subject.
	if nameErr != nil {
		return errors.New("invalid hydrated webhook publish target")
	}
	bucketID := webhook.BucketID
	// Fall back to the subscription's bucket_id if the webhook struct omitted BucketID.
	if bucketID == uuid.Nil {
		bucketID = sub.BucketID
	}
	subject, subjectErr := messaging.BuildBucketWebhookSubject(webhook.AccountID, bucketID, webhook.ServiceID, webhookName, trimmedEvent)
	// Reject invalid tenant/bucket/service identities or unsafe NATS event tokens fail-closed.
	if subjectErr != nil {
		return errors.New("invalid hydrated webhook publish target")
	}
	eventData, err := buildHydratedDownstreamPayload(webhook, sub, trimmedEvent, payload)
	// Abort publication if the hydrated payload cannot serialize cleanly.
	if err != nil {
		return fmt.Errorf("marshal hydrated webhook payload: %w", err)
	}

	msgID := uuid.New().String()
	natsMsg := nats.NewMsg(subject)
	natsMsg.Data = eventData
	natsMsg.Header.Set(nats.MsgIdHdr, msgID)
	natsMsg.Header.Set("X-Webhook-Msg-ID", msgID)
	natsMsg.Header.Set("X-Webhook-Start-Time", currentWebhookLifecycleTime().Format(time.RFC3339Nano))
	natsMsg.Header.Set("X-Fused-Bucket-ID", bucketID.String())
	natsMsg.Header.Set("X-Fused-Webhook-Name", webhookName)
	natsMsg.Header.Set("X-Fused-Service-Version-ID", webhook.ServiceVersionID.String())
	natsMsg.Header.Set("X-Fused-Webhook-ID", webhook.ID.String())
	natsMsg.Header.Set("X-Fused-Webhook-Provenance", "hydrated")
	applySubscriptionNATSHeaders(natsMsg, &sub)

	// Synchronous JetStream ACK guarantees at-least-once delivery before the caller advances any cursor.
	if err := webhookPublishFunc(natsMsg); err != nil {
		return fmt.Errorf("publish hydrated webhook event: %w", err)
	}

	publishAnalyticsIngestion(ctx, msgID, trimmedEvent, len(eventData), &webhookConfig{
		RegistrationID:   webhook.ID,
		BucketID:         bucketID,
		AccountID:        webhook.AccountID.String(),
		ServiceID:        webhook.ServiceID.String(),
		ServiceVersionID: webhook.ServiceVersionID,
		Name:             webhookName,
	})
	return nil
}

// buildHydratedDownstreamPayload wraps a hydrated item or batch JSON payload in the canonical
// webhook delivery envelope including non-secret fused_connection attribution metadata.
func buildHydratedDownstreamPayload(webhook store.BucketWebhook, sub store.WebhookSubscription, eventName string, payload json.RawMessage) ([]byte, error) {
	var bodyValue any
	// Parse valid JSON payloads into structured values so downstream consumers receive native JSON objects.
	if len(payload) > 0 {
		if err := json.Unmarshal(payload, &bodyValue); err != nil {
			bodyValue = string(payload)
		}
	}
	headers := map[string]string{
		"X-Fused-Webhook-Provenance": "hydrated",
	}
	// Mirror attribution metadata into envelope headers for consumers reading only the JSON body.
	if sub.AuthConnectionID != nil && *sub.AuthConnectionID != uuid.Nil {
		headers["X-Fused-Connection-ID"] = sub.AuthConnectionID.String()
	}
	if sub.UserRef != "" {
		headers["X-Fused-User-Ref"] = sub.UserRef
	}
	if sub.ChannelID != "" {
		headers["X-Fused-Channel-ID"] = sub.ChannelID
	}
	envelope := map[string]any{
		"body":    bodyValue,
		"headers": headers,
		"query":   map[string]any{},
		"path": map[string]string{
			"urlSlug":   webhook.Slug,
			"eventName": eventName,
		},
	}
	// Attach fused_connection whenever subscription attribution attributes are present.
	if fusedConn := buildFusedConnectionMetadata(&sub); fusedConn != nil {
		envelope["fused_connection"] = fusedConn
	}
	return json.Marshal(envelope)
}

// resolveManagedSignatureSecret resolves signature_policy secret references against either
// a managed workspace subscription's decrypted signing secret or the immutable bucket secret binding.
func resolveManagedSignatureSecret(
	ctx context.Context,
	config *webhookConfig,
	ref string,
	resolvedSub **store.WebhookSubscription,
) (string, error) {
	// Managed inherited signing secrets serve both ${webhook.secret} and ${webhook.signing_secret} references.
	if usesManagedInheritedSigningSecret(config) && (ref == signaturepolicy.WebhookSecretPlaceholder || webhooklifecycle.IsWebhookSigningSecretRef(ref)) {
		secret, sub, err := resolveManagedWorkspaceSigningSecret(ctx, config)
		if err != nil {
			return "", err
		}
		*resolvedSub = sub
		return secret, nil
	}
	resolvedRef := ref
	// Resolve per-registration placeholder against the registration's own immutable bucket secret binding.
	if ref == signaturepolicy.WebhookSecretPlaceholder {
		resolvedRef = config.SecretRef
	} else if ref != config.SecretRef {
		// Pinned recipes may never read a different bucket binding than the immutable registration resolved at apply time.
		return "", errors.New("signature secret reference does not match registration")
	}
	// Reject missing secret bindings rather than running HMAC with an empty key.
	if resolvedRef == "" {
		return "", errors.New("webhook registration has no signing secret")
	}
	// Fail closed instead of panicking when process-wide secret resolution has not been initialized.
	if globalSecretResolver == nil {
		return "", errors.New("webhook secret resolver unavailable")
	}
	accountID, err := uuid.Parse(strings.TrimSpace(config.AccountID))
	// Reject malformed or nil account IDs fail-closed rather than panicking with uuid.MustParse.
	if err != nil || accountID == uuid.Nil {
		return "", errors.New("invalid webhook account identity")
	}
	return globalSecretResolver.GetWebhookSecret(ctx, accountID, config.SecretBucketID, resolvedRef)
}

// resolveLegacyAuthSecret resolves the signing secret for legacy AuthType verification,
// preferring managed workspace subscription secrets when SecretRef is omitted.
func resolveLegacyAuthSecret(ctx context.Context, config *webhookConfig) (string, *store.WebhookSubscription, int, string, error) {
	// Managed inherited signing secrets decrypt from the primary workspace subscription.
	if usesManagedInheritedSigningSecret(config) {
		secret, sub, err := resolveManagedWorkspaceSigningSecret(ctx, config)
		// Map unavailable managed subscription secrets to an authentication failure.
		if err != nil {
			return "", nil, http.StatusUnauthorized, webhookverify.CodeSecretUnavailable, err
		}
		return secret, sub, http.StatusOK, "", nil
	}
	// Fail closed instead of panicking when process-wide secret resolution has not been initialized.
	if globalSecretResolver == nil {
		return "", nil, http.StatusInternalServerError, "internal config error", errors.New("webhook secret resolver unavailable")
	}
	accountID, err := uuid.Parse(strings.TrimSpace(config.AccountID))
	// Reject malformed or nil account IDs fail-closed rather than panicking with uuid.MustParse.
	if err != nil || accountID == uuid.Nil {
		return "", nil, http.StatusInternalServerError, "internal config error", errors.New("invalid webhook account identity")
	}
	secret, err := globalSecretResolver.GetWebhookSecret(ctx, accountID, config.SecretBucketID, config.SecretRef)
	// Preserve existing bucket-secret lookup failure behavior for manual registrations.
	if err != nil {
		return "", nil, http.StatusInternalServerError, "internal config error", err
	}
	return secret, nil, http.StatusOK, "", nil
}
