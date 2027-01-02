package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/tidwall/gjson"

	"github.com/Usefused/engine/internal/engine/entitlement"
	"github.com/Usefused/engine/internal/engine/executionevent"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/engine/webhookverify"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/Usefused/engine/internal/shared/observability"
	"github.com/Usefused/engine/internal/shared/signaturepolicy"
	"github.com/Usefused/engine/internal/shared/webhooklifecycle"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// webhookConfigStore is the minimal slice of store.Store the ingress path
// needs — delegating directly to fused_bucket_webhooks without caching so slug
// rotation or registration deletion takes effect immediately.
type webhookConfigStore interface {
	BucketWebhooks() store.BucketWebhookRepository
}

// webhookPredictableServiceResolver resolves the workspace default bucket and
// service slug needed by the predictable /webhook/svc/{service} route.
type webhookPredictableServiceResolver interface {
	LoadDefaultBucketID(ctx context.Context) (uuid.UUID, error)
	ResolveWorkspaceServiceIDsByKeys(ctx context.Context, keys []string) (map[string]uuid.UUID, error)
}

var globalWebhookConfigStore webhookConfigStore

// SetWebhookConfigStore wires the store used to resolve inbound bucket webhook
// registrations. Called once at boot (see cmd/engine/cmd/start.go). Until this
// is called, every inbound webhook 404s.
func SetWebhookConfigStore(s webhookConfigStore) {
	globalWebhookConfigStore = s
}

// SetNATSClient replaces the process-wide NATS client used by webhook ingress publishing,
// returning the previous client so tests can restore global state deterministically.
func SetNATSClient(nc *messaging.NATSClient) *messaging.NATSClient {
	previous := globalNATSClient
	globalNATSClient = nc
	return previous
}

// webhookConfig holds the resolved configuration for a bucket-owned webhook
// registration, denormalized from fused_bucket_webhooks so ingress resolves
// verification and 6-segment NATS routing from one indexed row.
type webhookConfig struct {
	RegistrationID      uuid.UUID
	BucketID            uuid.UUID
	AccountID           string
	ServiceID           string
	ServiceVersionID    uuid.UUID
	EventExtractionPath string
	AuthType            string
	AuthLocation        string
	AuthKeyName         string
	SignatureHeader     string
	VerificationHeaders []string
	SignaturePolicy     *signaturepolicy.Config
	LifecyclePolicy     *webhooklifecycle.Config
	ManagedConfig       *store.WebhookManagedConfig
	CallbackURL         string
	// SecretBucketID equals BucketID when SecretRef is configured so runtime secret
	// lookup stays pinned to the owning bucket; uuid.Nil when SecretRef is empty.
	SecretBucketID uuid.UUID
	SecretRef      string
	// Name is the bucket-scoped webhook name (store.BucketWebhook.Name, defaulting
	// to "default") placed in segment 5 of the 6-segment NATS subject:
	// webhooks.<account_id>.<bucket_id>.<service_id>.<webhook_name>.<event_name>.
	Name string
}

// webhookIngressHandler processes inbound requests routed by an opaque
// random-token slug (the isolated registration form).
//
// An OTEL thread is opened for every inbound request because each webhook
// represents an externally-triggered execution (provider → Fused → customer).
// Internal infrastructure calls (the config store read) are not traced here
// — only the user/agent-visible execution boundary gets a thread.
func webhookIngressHandler(w http.ResponseWriter, r *http.Request) {
	if !entitlement.LiveEntitlement.Load().WebhookIngestionEnabled {
		writeError(w, http.StatusPaymentRequired, "webhook ingestion not enabled on current plan")
		return
	}

	urlSlug := strings.TrimSpace(chi.URLParam(r, "urlSlug"))
	// URL slug must be provided to identify the bucket webhook registration.
	if urlSlug == "" {
		writeError(w, http.StatusBadRequest, "urlSlug required")
		return
	}

	ctx, span := startWebhookIngestSpan(r, "token")
	defer span.End()

	rawBody, body, ok := captureWebhookRequest(w, span, r)
	if !ok {
		return
	}

	config, err := fetchWebhookConfig(ctx, urlSlug)
	if err != nil {
		writeWebhookConfigFetchError(w, span, err)
		return
	}

	ingestResolvedWebhook(w, r, span, ctx, config, urlSlug, rawBody, body)
}

// predictableWebhookIngressHandler processes inbound requests routed by the
// guessable default URL (/webhook/svc/{service}). Because the path is derivable
// from a service slug, it must always resolve a signed registration; an
// unsigned predictable URL would be a forgery hole.
func predictableWebhookIngressHandler(w http.ResponseWriter, r *http.Request) {
	if !entitlement.LiveEntitlement.Load().WebhookIngestionEnabled {
		writeError(w, http.StatusPaymentRequired, "webhook ingestion not enabled on current plan")
		return
	}

	serviceSlug := chi.URLParam(r, "service")
	if serviceSlug == "" {
		writeError(w, http.StatusBadRequest, "service required")
		return
	}

	ctx, span := startWebhookIngestSpan(r, "default")
	defer span.End()

	rawBody, body, ok := captureWebhookRequest(w, span, r)
	if !ok {
		return
	}

	config, err := fetchWebhookConfigByServiceDefaultBucket(ctx, serviceSlug)
	if err != nil {
		writeWebhookConfigFetchError(w, span, err)
		return
	}

	// Predictable URLs are guessable, so they may never accept unsigned payloads.
	if !webhookConfigVerifiesSignature(config) {
		span.SetStatus(codes.Error, "unsigned default webhook rejected")
		writeError(w, http.StatusForbidden, "default webhook URLs require a signing secret")
		return
	}

	ingestResolvedWebhook(w, r, span, ctx, config, serviceSlug, rawBody, body)
}

// startWebhookIngestSpan opens the lifecycle span shared by both ingress forms.
func startWebhookIngestSpan(r *http.Request, route string) (context.Context, trace.Span) {
	return otel.Tracer("engine").Start(r.Context(), "engine.webhook.ingest", trace.WithAttributes(
		attribute.Bool("webhook.registration.present", true),
		attribute.String("webhook.route", route),
	))
}

// captureWebhookRequest reads and normalises the inbound payload, reporting a
// capture/parse failure as a 400 without continuing into verification.
func captureWebhookRequest(w http.ResponseWriter, span trace.Span, r *http.Request) ([]byte, []byte, bool) {
	rawBody, err := captureWebhookBody(r)
	if err != nil {
		span.SetStatus(codes.Error, "payload_capture_failed")
		writeError(w, http.StatusBadRequest, "invalid request payload")
		return nil, nil, false
	}
	body, err := parseWebhookPayload(r, rawBody)
	if err != nil {
		span.SetStatus(codes.Error, "payload_parse_failed")
		writeError(w, http.StatusBadRequest, "invalid request payload")
		return nil, nil, false
	}
	return rawBody, body, true
}

// writeWebhookConfigFetchError maps a config-resolution failure to its HTTP
// response while keeping database error detail out of ingress output.
func writeWebhookConfigFetchError(w http.ResponseWriter, span trace.Span, err error) {
	// Missing or cross-bucket webhook registrations collapse uniformly to HTTP 404.
	if errors.Is(err, store.ErrBucketWebhookNotFound) || errors.Is(err, store.ErrBucketNotFound) {
		span.SetStatus(codes.Error, "webhook not found")
		writeError(w, http.StatusNotFound, "webhook not found")
		return
	}
	// Database errors can include statement values, so keep ingress telemetry
	// useful without copying the underlying error into stdout or span data.
	span.SetStatus(codes.Error, "config fetch failed")
	writeError(w, http.StatusInternalServerError, "internal server error")
}

// webhookConfigVerifiesSignature reports whether the resolved registration has
// any signature or per-channel token verification configured.
func webhookConfigVerifiesSignature(config *webhookConfig) bool {
	// Structured signature policies always enforce explicit verification rules.
	if config.SignaturePolicy != nil {
		return true
	}
	// Per-subscription channel_token verification authenticates inbound deliveries in constant time.
	if hasChannelTokenVerification(config) {
		return true
	}
	return strings.TrimSpace(config.AuthType) != "" && config.AuthType != "none"
}

// ingestResolvedWebhook runs the shared post-resolution tail: attach identity
// attributes, privately snapshot the original body, verify auth, handle ignored
// handshake events or async hydration, and otherwise publish directly to NATS.
func ingestResolvedWebhook(w http.ResponseWriter, r *http.Request, span trace.Span, ctx context.Context, config *webhookConfig, urlSlug string, rawBody, body []byte) {
	// Delegated input is accepted only by the authenticated outbound pull adapter.
	if config.AuthType == "fused_remote" {
		writeError(w, http.StatusForbidden, "remote webhook registration has no public ingress")
		return
	}

	// Attach account/service identifiers once the config is resolved.
	span.SetAttributes(
		attribute.String("account_id", config.AccountID),
		attribute.String("service_id", config.ServiceID),
	)
	ctx = withWebhookDiagnosticCapture(ctx, r, rawBody)
	r = r.WithContext(ctx)

	authOutcome, verifiedSub := validateWebhookAuth(ctx, w, r, rawBody, body, config)
	// Rejections already publish their receipt; challenges must not create message evidence.
	if webhookAuthStopsIngress(span, authOutcome) {
		return
	}

	eventName := extractEventName(r, body, config)
	// A verified but unclassifiable message remains an inspectable rejection.
	if eventName == "" {
		publishRejection(ctx, config, "UNKNOWN", "failed to extract event name", len(body))
		span.SetStatus(codes.Error, "failed to extract event name")
		writeError(w, http.StatusBadRequest, "failed to extract event name using configured extraction path")
		return
	}

	// Configured handshake events (for example, watch sync pings) return 200 without publishing or hydrating.
	if shouldIgnoreLifecycleEvent(config, eventName) {
		handleIgnoredWebhookEvent(ctx, w, span, eventName, len(rawBody), config)
		return
	}

	// Thin-ping providers enqueue durable async hydration and ACK immediately without outbound provider I/O.
	if shouldHydrateLifecycleWebhook(config) {
		enqueueWebhookHydration(ctx, w, span, config, verifiedSub)
		return
	}

	_, pubSpan := otel.Tracer("engine").Start(ctx, "engine.webhook.publish")
	publishWebhookEventWithSubscription(w, r, body, urlSlug, eventName, config, verifiedSub)
	pubSpan.SetStatus(codes.Ok, "published")
	pubSpan.End()

	span.SetStatus(codes.Ok, "webhook ingested")
}

func webhookAuthStopsIngress(span trace.Span, outcome webhookAuthOutcome) bool {
	if outcome == webhookAuthAccepted {
		return false
	}
	if outcome == webhookAuthRejected {
		span.SetStatus(codes.Error, "auth rejected")
	} else {
		span.SetStatus(codes.Ok, "challenge responded")
	}
	return true
}

// parseWebhookPayload reads the request payload, adapting for form data or JSON.
const maxWebhookBodyBytes = 2 << 20

func captureWebhookBody(r *http.Request) ([]byte, error) {
	if r.Method == http.MethodGet || r.Body == nil {
		return nil, nil
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBodyBytes+1))
	if err != nil || len(body) > maxWebhookBodyBytes {
		return nil, errors.New("webhook body is invalid")
	}
	// Downstream parsing reads only this immutable capture, so verification and
	// event extraction cannot observe different bytes.
	r.Body = io.NopCloser(bytes.NewReader(body))
	return body, nil
}

func parseWebhookPayload(r *http.Request, rawBody []byte) ([]byte, error) {
	contentType := r.Header.Get("Content-Type")

	// If it's a GET request, encode the URL query parameters as JSON.
	if r.Method == http.MethodGet {
		return queryOrFormToJSON(r.URL.Query())
	}

	// If it's URL encoded form data, parse the form and convert to JSON.
	if strings.HasPrefix(contentType, "application/x-www-form-urlencoded") {
		form, err := url.ParseQuery(string(rawBody))
		if err != nil {
			return nil, fmt.Errorf("failed to parse form data")
		}
		return queryOrFormToJSON(form)
	}

	// Fallback to reading the raw body (typically for application/json).
	// If body is empty but query parameters exist on POST/PUT, use the query params.
	if len(rawBody) == 0 && len(r.URL.Query()) > 0 {
		return queryOrFormToJSON(r.URL.Query())
	}
	// Normalize bodyless POST/PUT pings (such as header-only push notifications) to an empty JSON object
	// while keeping rawBody untouched for exact-byte signature verification.
	if len(rawBody) == 0 {
		return []byte("{}"), nil
	}

	return rawBody, nil
}

// fetchWebhookConfig resolves an inbound webhook slug against fused_bucket_webhooks
// using a single uncached indexed read so slug rotation or deletion takes effect immediately.
func fetchWebhookConfig(ctx context.Context, urlSlug string) (*webhookConfig, error) {
	// Fail closed with 404 when ingress storage has not been initialized.
	if globalWebhookConfigStore == nil {
		return nil, store.ErrBucketWebhookNotFound
	}
	repo := globalWebhookConfigStore.BucketWebhooks()
	// Missing bucket webhook repository fails closed identically to an absent registration.
	if repo == nil {
		return nil, store.ErrBucketWebhookNotFound
	}
	bw, err := repo.GetBucketWebhookBySlug(ctx, urlSlug)
	// Propagate not-found and database lookup errors to the ingress caller without fallback.
	if err != nil {
		return nil, err
	}
	return webhookConfigFromRow(bw)
}

// fetchWebhookConfigByServiceDefaultBucket resolves the predictable default registration
// for serviceSlug strictly on the workspace's default bucket using GetBucketWebhookByKey.
func fetchWebhookConfigByServiceDefaultBucket(ctx context.Context, serviceSlug string) (*webhookConfig, error) {
	// Fail closed with 404 when ingress storage has not been initialized.
	if globalWebhookConfigStore == nil {
		return nil, store.ErrBucketWebhookNotFound
	}
	repo := globalWebhookConfigStore.BucketWebhooks()
	resolver, ok := globalWebhookConfigStore.(webhookPredictableServiceResolver)
	// Predictable default routing requires both the bucket webhook repository and default-bucket/service resolution.
	if repo == nil || !ok {
		return nil, store.ErrBucketWebhookNotFound
	}
	defaultBucketID, err := resolver.LoadDefaultBucketID(ctx)
	// Missing default buckets map cleanly to not found while database failures propagate as 500.
	if err != nil {
		// Normalize absent workspace default buckets into the standard webhook not-found sentinel.
		if errors.Is(err, store.ErrBucketNotFound) {
			return nil, store.ErrBucketWebhookNotFound
		}
		return nil, err
	}
	// Reject nil default bucket identities fail-closed.
	if defaultBucketID == uuid.Nil {
		return nil, store.ErrBucketWebhookNotFound
	}
	serviceID, err := resolvePredictableWebhookServiceID(ctx, resolver, serviceSlug)
	// Abort routing when the service parameter cannot be mapped to a workspace service.
	if err != nil {
		return nil, err
	}
	bw, err := repo.GetBucketWebhookByKey(ctx, defaultBucketID, serviceID, messaging.DefaultBucketWebhookName)
	// Propagate missing default registrations and storage failures fail-closed.
	if err != nil {
		return nil, err
	}
	return webhookConfigFromRow(bw)
}

// resolvePredictableWebhookServiceID maps a predictable route's {service} path parameter (UUID or slug)
// to its workspace service UUID, returning store.ErrBucketWebhookNotFound when absent.
func resolvePredictableWebhookServiceID(ctx context.Context, resolver webhookPredictableServiceResolver, serviceRef string) (uuid.UUID, error) {
	trimmed := strings.TrimSpace(serviceRef)
	// Reject empty service references fail-closed.
	if trimmed == "" {
		return uuid.Nil, store.ErrBucketWebhookNotFound
	}
	// Allow direct non-nil service UUIDs without an extra slug lookup.
	if parsed, err := uuid.Parse(trimmed); err == nil {
		// Reject the all-zero UUID so it cannot route to an unintended placeholder key.
		if parsed == uuid.Nil {
			return uuid.Nil, store.ErrBucketWebhookNotFound
		}
		return parsed, nil
	}
	key := strings.ToLower(trimmed)
	resolved, err := resolver.ResolveWorkspaceServiceIDsByKeys(ctx, []string{key})
	// Propagate database failures so transient storage errors are not masked as 404.
	if err != nil {
		return uuid.Nil, err
	}
	serviceID, exists := resolved[key]
	// Unknown workspace services fail closed with 404 rather than leaking workspace membership.
	if !exists || serviceID == uuid.Nil {
		return uuid.Nil, store.ErrBucketWebhookNotFound
	}
	return serviceID, nil
}

// webhookConfigFromRow denormalizes one persisted fused_bucket_webhooks row into the
// runtime config used by verification and 6-segment NATS publish, failing closed if its
// persisted lifecycle policy or webhook name violates the closed contract.
func webhookConfigFromRow(bw *store.BucketWebhook) (*webhookConfig, error) {
	// Reject nil repository rows fail-closed.
	if bw == nil {
		return nil, store.ErrBucketWebhookNotFound
	}
	lifecyclePolicy, err := cloneAndValidateLifecyclePolicy(bw.LifecyclePolicy)
	// Reject malformed persisted lifecycle contracts rather than bypassing verification rules.
	if err != nil {
		return nil, err
	}
	normalizedName, err := messaging.NormalizeBucketWebhookName(bw.Name)
	// Reject malformed webhook names before they can affect NATS subject segment positions.
	if err != nil {
		return nil, err
	}
	var secretBucketID uuid.UUID
	// Bind runtime secret lookup to the webhook's owning bucket only when a symbolic secret_ref is configured.
	if strings.TrimSpace(bw.SecretRef) != "" {
		secretBucketID = bw.BucketID
	}
	return &webhookConfig{
		RegistrationID:      bw.ID,
		BucketID:            bw.BucketID,
		AccountID:           bw.AccountID.String(),
		ServiceID:           bw.ServiceID.String(),
		ServiceVersionID:    bw.ServiceVersionID,
		EventExtractionPath: bw.EventExtractionPath,
		AuthType:            bw.AuthType,
		AuthLocation:        bw.AuthLocation,
		AuthKeyName:         bw.AuthKeyName,
		SignatureHeader:     bw.SignatureHeader,
		VerificationHeaders: bw.VerificationHeaders,
		SignaturePolicy:     bw.SignaturePolicy,
		LifecyclePolicy:     lifecyclePolicy,
		ManagedConfig:       bw.ManagedConfig,
		CallbackURL:         bw.CallbackURL,
		SecretBucketID:      secretBucketID,
		SecretRef:           bw.SecretRef,
		Name:                normalizedName,
	}, nil
}

// validateWebhookAuth delegates signature verification to the webhookverify
// package — a standalone, zero-dependency trust component (S6.1). The handler
// retains HTTP response writing so the verifier stays pure and testable.
//
// Complexity: 1 (verify call) + 1 (result check) = 2
type webhookAuthOutcome string

const (
	webhookAuthAccepted webhookAuthOutcome = "accepted"
	webhookAuthHandled  webhookAuthOutcome = "handled"
	webhookAuthRejected webhookAuthOutcome = "rejected"
)

// validateWebhookAuth verifies per-channel tokens, structured policies, or legacy auth
// against rawBody and returns any resolved managed subscription for downstream attribution.
func validateWebhookAuth(ctx context.Context, w http.ResponseWriter, r *http.Request, rawBody, parsedBody []byte, config *webhookConfig) (webhookAuthOutcome, *store.WebhookSubscription) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.webhook.verify")
	defer span.End()
	// Per-subscription channel-token verification authenticates active and draining channels directly.
	if hasChannelTokenVerification(config) {
		return validateChannelTokenAuth(ctx, span, w, r, rawBody, parsedBody, config)
	}
	// Structured signature policies handle their own verification, challenge responses, and rejection codes.
	if config.SignaturePolicy != nil {
		return validateSignaturePolicy(ctx, span, w, r, rawBody, parsedBody, config)
	}

	var signingSecret string
	var verifiedSub *store.WebhookSubscription
	// Resolve the bound secret only when this registration enforces authentication.
	if config.AuthType != "" && config.AuthType != "none" {
		secret, sub, errStatus, errCode, err := resolveLegacyAuthSecret(ctx, config)
		// Fail closed if the signing secret cannot be loaded; never accept an unverified payload.
		if err != nil {
			span.SetStatus(codes.Error, "failed to resolve webhook secret")
			publishRejection(ctx, config, extractRejectedEventName(ctx, r, parsedBody, config), errCode, len(rawBody))
			if errStatus == http.StatusUnauthorized {
				writeError(w, http.StatusUnauthorized, "unauthorized")
			} else {
				writeError(w, http.StatusInternalServerError, "internal server error")
			}
			return webhookAuthRejected, nil
		}
		signingSecret = secret
		verifiedSub = sub
	}

	result := webhookverify.Verify(r, rawBody, webhookverify.Config{
		AuthType:            config.AuthType,
		AuthLocation:        config.AuthLocation,
		AuthKeyName:         config.AuthKeyName,
		SignatureHeader:     config.SignatureHeader,
		SigningSecret:       signingSecret,
		VerificationHeaders: config.VerificationHeaders,
	})

	observability.WebhookVerify.Add(ctx, 1)
	span.SetAttributes(attribute.String("webhook.verification.result", result.Code))

	// Verified requests proceed to normal event extraction and broker publication.
	if result.OK {
		span.SetStatus(codes.Ok, "verified")
		return webhookAuthAccepted, verifiedSub
	}

	// Keep telemetry dimensions bounded; the human-readable reason can include
	// configured header names and belongs only in the scoped rejection response.
	span.SetStatus(codes.Error, "verification rejected")
	// Durable analytics accepts only the bounded verifier code and allowlisted catalog event names.
	publishRejection(ctx, config, extractRejectedEventName(ctx, r, parsedBody, config), result.Code, len(rawBody))
	writeError(w, http.StatusUnauthorized, result.Reason)
	return webhookAuthRejected, nil
}

// validateSignaturePolicy runs structured signature verification against rawBody while resolving
// either managed workspace signing secrets or immutable bucket secrets and returning any matched subscription.
func validateSignaturePolicy(ctx context.Context, span trace.Span, w http.ResponseWriter, r *http.Request, rawBody, parsedBody []byte, config *webhookConfig) (webhookAuthOutcome, *store.WebhookSubscription) {
	var verifiedSub *store.WebhookSubscription
	result := webhookverify.VerifyPolicy(ctx, config.SignaturePolicy, webhookverify.PolicyInput{
		Request: r, RawBody: rawBody, CallbackURL: config.CallbackURL,
		Resolve: func(resolveCtx context.Context, ref string) (string, error) {
			return resolveManagedSignatureSecret(resolveCtx, config, ref, &verifiedSub)
		},
	})
	observability.WebhookVerify.Add(ctx, 1)
	span.SetAttributes(attribute.String("webhook.verification.result", result.Code))
	// Rejected requests record an allowlist-matched event name (or UNKNOWN) and never reach the broker.
	if !result.OK {
		span.SetStatus(codes.Error, "verification rejected")
		publishRejection(ctx, config, extractRejectedEventName(ctx, r, parsedBody, config), result.Code, len(rawBody))
		writeError(w, http.StatusUnauthorized, result.Reason)
		return webhookAuthRejected, nil
	}
	// Ordinary verified payloads continue through ingress; challenge probes return directly to the provider.
	if result.Code != webhookverify.CodeChallengeResponded {
		span.SetStatus(codes.Ok, "verified")
		return webhookAuthAccepted, verifiedSub
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(result.StatusCode)
	_, _ = w.Write(result.ChallengeBody)
	span.SetStatus(codes.Ok, "challenge responded")
	return webhookAuthHandled, verifiedSub
}

const maxRejectedEventNameBytes = 256

// extractRejectedEventName extracts a candidate event name from an unverified request and keeps it only if it matches the service version's contract catalog.
func extractRejectedEventName(ctx context.Context, r *http.Request, body []byte, config *webhookConfig) string {
	// Missing registration metadata or store wiring must fail closed to UNKNOWN.
	if config == nil || globalWebhookConfigStore == nil {
		return "UNKNOWN"
	}
	checker, ok := globalWebhookConfigStore.(store.WebhookEventCatalogChecker)
	// Stores without catalog allowlist lookup cannot validate untrusted event names.
	if !ok {
		return "UNKNOWN"
	}
	serviceID, err := uuid.Parse(config.ServiceID)
	// Catalog lookups require exact service and service-version identity.
	if err != nil || serviceID == uuid.Nil || config.ServiceVersionID == uuid.Nil {
		return "UNKNOWN"
	}
	candidate := extractEventName(r, body, config)
	// Skip blank, sentinel, or oversized unverified strings before hitting PostgreSQL.
	if candidate == "" || candidate == "UNKNOWN" || len(candidate) > maxRejectedEventNameBytes {
		return "UNKNOWN"
	}
	lookupCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	allowed, err := checker.HasServiceContractWebhookEvent(lookupCtx, serviceID, config.ServiceVersionID, candidate)
	// Only pre-declared catalog event names may enter canonical receipts; lookup failures fail closed.
	if err != nil || !allowed {
		return "UNKNOWN"
	}
	return candidate
}

// extractEventName resolves ordered fallback groups while preserving strict `+` composite semantics inside each group.
func extractEventName(r *http.Request, body []byte, config *webhookConfig) string {
	// A configured expression owns routing before the legacy URL/RAW fallback.
	if config.EventExtractionPath != "" {
		for _, group := range strings.Split(config.EventExtractionPath, "|") {
			// The first fully resolved group wins, allowing a specific nested event path to fall back to its envelope type.
			if eventName := extractEventGroup(r, body, group); eventName != "" {
				return eventName
			}
		}
	}

	// Fallback to the URL parameter 'eventName' if no path matches.
	eventName := chi.URLParam(r, "eventName")
	if eventName == "" {
		eventName = "RAW"
	}
	return eventName
}

// extractEventGroup resolves every `+` segment atomically so partial composites can never route to the wrong subject.
func extractEventGroup(r *http.Request, body []byte, group string) string {
	segments := strings.Split(group, "+")
	parts := make([]string, 0, len(segments))
	for _, segment := range segments {
		value := extractSegmentValue(r, body, segment)
		// Every composite component is required; a missing value advances the caller to the next fallback group.
		if value == "" {
			return ""
		}
		parts = append(parts, value)
	}
	return strings.Join(parts, ".")
}

// extractSegmentValue resolves one header, body, or query segment from the inbound request.
func extractSegmentValue(r *http.Request, body []byte, seg string) string {
	seg = strings.TrimSpace(seg)
	// Support both dot and colon header prefixes so overlays using either spelling resolve identically.
	switch {
	case strings.HasPrefix(seg, "header."):
		return r.Header.Get(seg[7:])
	case strings.HasPrefix(seg, "header:"):
		return r.Header.Get(seg[7:])
	case strings.HasPrefix(seg, "body."):
		return gjson.GetBytes(body, seg[5:]).String()
	case strings.HasPrefix(seg, "query."):
		return r.URL.Query().Get(seg[6:])
	default:
		slog.WarnContext(r.Context(), "unrecognized event extraction prefix", slog.String("segment", seg))
		return ""
	}
}

// webhookPublishFunc is the NATS publish hook for webhook events. It is a
// package-level var so tests can substitute a no-op without a real NATS server.
// Production wires in the real JetStream publish via Init.
var webhookPublishFunc = func(msg *nats.Msg) error {
	// Fail closed rather than panicking when the event broker has not been initialized.
	if globalNATSClient == nil {
		return errors.New("webhook event broker unavailable")
	}
	_, err := globalNATSClient.PublishMsgJS(msg)
	return err
}

// publishWebhookEvent builds the NATS payload and publishes it synchronously without subscription metadata.
func publishWebhookEvent(w http.ResponseWriter, r *http.Request, body []byte, urlSlug, eventName string, config *webhookConfig) {
	publishWebhookEventWithSubscription(w, r, body, urlSlug, eventName, config, nil)
}

// publishWebhookEventWithSubscription builds the NATS payload, attaches optional managed subscription
// attribution headers and metadata, and publishes synchronously to JetStream on the canonical
// 6-segment bucket-isolated subject: webhooks.<account_id>.<bucket_id>.<service_id>.<webhook_name>.<event_name>.
func publishWebhookEventWithSubscription(w http.ResponseWriter, r *http.Request, body []byte, urlSlug, eventName string, config *webhookConfig, verifiedSub *store.WebhookSubscription) {
	accountID, serviceID := webhookExecutionIDs(config)
	webhookName, nameErr := messaging.NormalizeBucketWebhookName(config.Name)
	// Validate account, bucket, service, webhook_name, and event_name before constructing the NATS subject.
	if nameErr != nil {
		publishRejection(r.Context(), config, "UNKNOWN", "invalid webhook name", len(body))
		writeError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	subject, subjectErr := messaging.BuildBucketWebhookSubject(accountID, config.BucketID, serviceID, webhookName, eventName)
	// Reject unsafe event names (wildcards, whitespace, empty segments) or missing routing UUIDs fail-closed.
	if subjectErr != nil {
		publishRejection(r.Context(), config, "UNKNOWN", "invalid webhook event name", len(body))
		writeError(w, http.StatusBadRequest, "invalid webhook event routing identity")
		return
	}

	downstreamPayload := buildDownstreamPayload(r, body, urlSlug, eventName)
	// Embed non-secret fused_connection metadata whenever a managed subscription authenticated this delivery.
	if fusedConn := buildFusedConnectionMetadata(verifiedSub); fusedConn != nil {
		downstreamPayload["fused_connection"] = fusedConn
	}
	eventData, _ := json.Marshal(downstreamPayload)

	msgID := uuid.New().String()
	natsMsg := nats.NewMsg(subject)
	natsMsg.Data = eventData
	natsMsg.Header.Set(nats.MsgIdHdr, msgID)
	natsMsg.Header.Set("X-Webhook-Msg-ID", msgID)
	natsMsg.Header.Set("X-Webhook-Start-Time", time.Now().Format(time.RFC3339Nano))
	natsMsg.Header.Set("X-Fused-Bucket-ID", config.BucketID.String())
	natsMsg.Header.Set("X-Fused-Webhook-Name", webhookName)
	natsMsg.Header.Set("X-Fused-Service-Version-ID", config.ServiceVersionID.String())
	natsMsg.Header.Set("X-Fused-Webhook-ID", config.RegistrationID.String())
	applySubscriptionNATSHeaders(natsMsg, verifiedSub)

	// Synchronous wait for NATS JetStream ACK to ensure delivery before acknowledging the sender.
	if err := webhookPublishFunc(natsMsg); err != nil {
		slog.ErrorContext(r.Context(), "Failed to publish webhook to NATS JetStream", slog.String("error_type", fmt.Sprintf("%T", err)), slog.String("subject", subject))
		// Return an opaque 500 so internal broker diagnostics never leak to external webhook senders.
		writeError(w, http.StatusInternalServerError, "internal server error")
		return
	}

	publishAnalyticsIngestion(r.Context(), msgID, eventName, len(eventData), config)

	if shouldObserveWebhookSchema() {
		publishSchemaObservation(body, eventName, config)
	}

	slog.InfoContext(r.Context(), "Webhook received, validated, and published to NATS", slog.String("service_id", config.ServiceID), slog.String("event", eventName))
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"status":"ok"}`))
}

func shouldObserveWebhookSchema() bool {
	return os.Getenv("FUSED_ENV") != "development"
}

// buildDownstreamPayload constructs the payload struct representing the normalized webhook request.
func buildDownstreamPayload(r *http.Request, body []byte, urlSlug, eventName string) map[string]any {
	headers := make(map[string]string)
	for k, v := range r.Header {
		if len(v) > 0 {
			headers[k] = strings.Join(v, ", ")
		}
	}

	queryParams := make(map[string]any)
	for k, v := range r.URL.Query() {
		if len(v) == 1 {
			queryParams[k] = v[0]
		} else if len(v) > 1 {
			queryParams[k] = v
		}
	}

	var jsonBody any
	// If we can parse the body as JSON, do so. Otherwise stringify it.
	if r.Method != http.MethodGet && len(body) > 0 {
		if err := json.Unmarshal(body, &jsonBody); err != nil {
			jsonBody = string(body)
		}
	}

	return map[string]any{
		"body":    jsonBody,
		"headers": headers,
		"query":   queryParams,
		"path": map[string]string{
			"urlSlug":   urlSlug,
			"eventName": eventName,
		},
	}
}

// publishAnalyticsIngestion records a successful ingress receipt and retains its separate private capture.
func publishAnalyticsIngestion(ctx context.Context, msgID, eventName string, payloadSize int, config *webhookConfig) {
	accountID, serviceID := webhookExecutionIDs(config)
	// Invalid tenant identities cannot create either a receipt or loosely scoped private evidence.
	if accountID == uuid.Nil || serviceID == uuid.Nil {
		return
	}
	event := executionevent.NewWebhookEvent(executionevent.WebhookEventInput{
		MessageID: msgID, AccountID: accountID, ServiceID: serviceID,
		ServiceVersionID: config.ServiceVersionID, RegistrationID: config.RegistrationID, EventName: eventName,
		DeliveryStatus: "ingested", VerificationStatus: "verified", PayloadSize: int64(payloadSize), OccurredAt: time.Now(),
	})
	saveWebhookDiagnosticCapture(ctx, event)
	// Receipt publication failure cannot expose body bytes or undo an accepted provider message.
	if err := executionevent.Publish(ctx, event); err != nil {
		slog.ErrorContext(ctx, "Failed to publish webhook execution event", slog.Any("error", err), slog.String("event_id", event.ID.String()))
	}
}

// publishRejection records a rejected receipt with private evidence correlated to that exact attempt.
func publishRejection(ctx context.Context, config *webhookConfig, eventName, errorReason string, payloadSize int) {
	// Unknown registrations cannot acquire private retained evidence.
	if config == nil || config.AccountID == "" || config.ServiceID == "" {
		return
	}
	accountID, serviceID := webhookExecutionIDs(config)
	// Invalid tenant/service scope must fail closed before either storage path.
	if accountID == uuid.Nil || serviceID == uuid.Nil {
		return
	}
	// Unverified input must not be trusted to classify the provider's event name.
	if eventName == "" {
		eventName = "UNKNOWN"
	}
	msgID := uuid.New().String()
	event := executionevent.NewWebhookEvent(executionevent.WebhookEventInput{
		MessageID: msgID, AccountID: accountID, ServiceID: serviceID,
		ServiceVersionID: config.ServiceVersionID, RegistrationID: config.RegistrationID, EventName: eventName,
		DeliveryStatus: "rejected", VerificationStatus: "rejected", FailureReason: errorReason,
		PayloadSize: int64(payloadSize), OccurredAt: time.Now(),
	})
	saveWebhookDiagnosticCapture(ctx, event)
	// Receipt transport errors never include private evidence.
	if err := executionevent.Publish(ctx, event); err != nil {
		slog.ErrorContext(ctx, "Failed to publish rejected webhook execution event", slog.Any("error", err), slog.String("event_id", event.ID.String()))
	}
}

func webhookExecutionIDs(config *webhookConfig) (uuid.UUID, uuid.UUID) {
	if config == nil {
		return uuid.Nil, uuid.Nil
	}
	accountID, _ := uuid.Parse(config.AccountID)
	serviceID, _ := uuid.Parse(config.ServiceID)
	return accountID, serviceID
}

// queryOrFormToJSON converts URL query params or URL-encoded forms into JSON data.
func queryOrFormToJSON(values map[string][]string) ([]byte, error) {
	data := make(map[string]any)
	for k, v := range values {
		if len(v) == 1 {
			data[k] = v[0]
		} else if len(v) > 1 {
			data[k] = v
		}
	}
	return json.Marshal(data)
}
