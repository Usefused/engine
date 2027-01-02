package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/config"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var (
	globalNATSClient     *messaging.NATSClient
	cfg                  *config.Config
	globalObjectCache    ObjectCache
	globalDispatcher     *engine.Dispatcher
	globalSecretResolver SecretResolver
)

// SetSecretResolver replaces the process-wide resolver used by webhook verification and diagnostics,
// returning the previous resolver so tests can restore global state deterministically.
func SetSecretResolver(resolver SecretResolver) SecretResolver {
	previous := globalSecretResolver
	globalSecretResolver = resolver
	return previous
}

// InitSandboxRuntime initializes shared sandbox dependencies (NATS, object cache, dispatcher, secret resolver)
// for v1 webhook ingress and runtime execution without registering retired legacy MCP routes.
func InitSandboxRuntime(
	nc *messaging.NATSClient,
	appCfg *config.Config,
	cache ObjectCache,
	resolver SecretResolver,
	rateLimits store.ProviderRateLimitStore,
) *engine.Dispatcher {
	cfg = appCfg
	globalNATSClient = nc
	globalObjectCache = cache
	dispatcher := engine.NewDispatcher()
	// Wire distributed provider rate limits onto the single canonical dispatcher when configured.
	if rateLimits != nil {
		dispatcher = engine.NewDispatcherWithProviderRateLimits(rateLimits)
	}
	globalDispatcher = dispatcher
	SetSecretResolver(resolver)
	return dispatcher
}

// InitWebhookRoutes mounts v1 inbound provider webhook ingress routes backed by fused_bucket_webhooks.
func InitWebhookRoutes(r chi.Router) {
	r.Get("/webhook/{urlSlug}", webhookIngressHandler)
	r.Get("/webhook/{urlSlug}/{eventName}", webhookIngressHandler)
	r.Post("/webhook/{urlSlug}", webhookIngressHandler)
	r.Post("/webhook/{urlSlug}/{eventName}", webhookIngressHandler)

	// Predictable default registration: the "svc" literal segment takes routing
	// precedence over the two-segment {urlSlug}/{eventName} route and always requires signature verification.
	r.Get("/webhook/svc/{service}", predictableWebhookIngressHandler)
	r.Get("/webhook/svc/{service}/{eventName}", predictableWebhookIngressHandler)
	r.Post("/webhook/svc/{service}", predictableWebhookIngressHandler)
	r.Post("/webhook/svc/{service}/{eventName}", predictableWebhookIngressHandler)
}

// writeError writes a bounded JSON error response, mapping missing SQL rows to 404 without leaking internals.
func writeError(w http.ResponseWriter, status int, msg string) {
	// Translate raw pgx no-rows messages into a clean HTTP 404.
	if msg == "no rows in result set" {
		status = http.StatusNotFound
		msg = "resource not found"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// finishExecutionDispatch exports collected timings and normalizes OTEL span status after provider dispatch.
func finishExecutionDispatch(ctx context.Context, span trace.Span, providerHTTPStatus, executionTimeoutMs int, dispatchErr error) error {
	// Export collected timing stages before returning on either success or failure.
	if timings, ok := engine.ExecutionTimingsFromContext(ctx); ok {
		span.SetAttributes(timings.Attributes()...)
	}
	// Normalize timeout errors and mark span status without leaking raw error text.
	if dispatchErr != nil {
		dispatchErr = normalizeExecutionTimeout(ctx, dispatchErr, executionTimeoutMs)
		span.SetStatus(codes.Error, executionFailureDescription(dispatchErr, providerHTTPStatus))
		return dispatchErr
	}
	// Provider HTTP 4xx/5xx responses mark span status as error even when HTTP transport succeeded.
	if providerHTTPStatus >= http.StatusBadRequest {
		span.SetStatus(codes.Error, providerStatusError(providerHTTPStatus))
		return nil
	}
	span.SetStatus(codes.Ok, "operation dispatched")
	return nil
}

// executionFailureDescription projects any execution error into its bounded OTEL failure code.
func executionFailureDescription(dispatchErr error, providerHTTPStatus int) string {
	_, code := classifyExecutionFailure(dispatchErr, providerHTTPStatus)
	// Default empty classifications to request_failed so span errors remain non-empty.
	if code == "" {
		return "request_failed"
	}
	return code
}

// contextWithProviderRateLimitIdentity attaches account, bucket, connection, and resource quota identity to ctx.
func contextWithProviderRateLimitIdentity(ctx context.Context, accountID uuid.UUID, credentials map[string]any) (context.Context, error) {
	bucketID, err := optionalResolvedCredentialUUID(credentials, "fused_bucket_id")
	if err != nil {
		return nil, err
	}
	connectionID, err := optionalResolvedCredentialUUID(credentials, "fused_connection_id")
	if err != nil {
		return nil, err
	}
	metadata, err := resourceMetadataValues(credentials["fused_resource_metadata"])
	if err != nil {
		return nil, err
	}
	bindings := make(map[string]string, len(metadata)+1)
	for key, value := range metadata {
		bindings["connection."+key] = value
	}
	// Attach provider resource ID for per-resource rate-limit buckets when present.
	if resourceID := credentialString(credentials, "fused_resource_provider_id"); resourceID != "" {
		bindings["resource.id"] = resourceID
	}
	ctx = engine.WithProviderRateLimitIdentity(ctx, accountID, bucketID, connectionID)
	return engine.WithProviderQuotaBindings(ctx, bindings), nil
}

// optionalResolvedCredentialUUID parses an optional internal credential UUID field fail-closed.
func optionalResolvedCredentialUUID(credentials map[string]any, key string) (uuid.UUID, error) {
	raw := credentialString(credentials, key)
	// Omit absent keys cleanly.
	if raw == "" {
		return uuid.Nil, nil
	}
	id, err := uuid.Parse(raw)
	// Reject malformed internal routing UUIDs rather than silently dropping scope.
	if err != nil {
		return uuid.Nil, fmt.Errorf("resolved %s is invalid", key)
	}
	return id, nil
}

// requirementsPermitAnonymous reports whether any declared security alternative requires zero auth schemes.
func requirementsPermitAnonymous(requirements authrouting.Requirements) bool {
	for _, alternative := range requirements {
		// An empty scheme list represents an explicitly anonymous security alternative.
		if len(alternative.Schemes) == 0 {
			return true
		}
	}
	return false
}

// withConnectedResourceRequirement strips internal routing fields and marks x-fused-connect services.
func withConnectedResourceRequirement(credentials map[string]any, config *fusedobject.ServiceConnectConfig) map[string]any {
	// Skip allocation when neither caller credentials nor connect config exist.
	if credentials == nil && config == nil {
		return nil
	}
	clean := make(map[string]any, len(credentials)+1)
	for key, value := range credentials {
		// Drop internal fields so caller input cannot spoof connection or bucket lookups.
		if !isInternalResourceCredential(key) {
			clean[key] = value
		}
	}
	// Require connected resource resolution when the service declares x-fused-connect.
	if config != nil {
		clean["fused_resource_required"] = "true"
	}
	return clean
}

// isInternalResourceCredential defines fields owned exclusively by Engine's credential resolver.
func isInternalResourceCredential(key string) bool {
	switch key {
	case "fused_resource_required", "fused_connection_id", "fused_bucket_id", "fused_resource_base_url", "fused_resource_type", "fused_resource_provider_id", "fused_resource_metadata":
		return true
	default:
		return false
	}
}

// providerStatusError returns a bounded description for provider HTTP failure statuses.
func providerStatusError(status int) string {
	return fmt.Sprintf("provider returned HTTP %d", status)
}

// providerHost extracts the hostname from a provider base URL for secret-free receipts.
func providerHost(baseURL string) string {
	parsed, err := url.Parse(baseURL)
	// Malformed URLs record an empty hostname rather than raw URL text.
	if err != nil {
		return ""
	}
	return parsed.Hostname()
}

// recordProviderAuthFailure writes bounded connection diagnostics on HTTP 401/403 responses.
func recordProviderAuthFailure(ctx context.Context, status int, credentials map[string]any, span trace.Span) {
	code := providerAuthFailureCode(status)
	// Skip diagnostic writes for non-auth HTTP statuses.
	if code == "" {
		return
	}
	recorder, ok := globalSecretResolver.(connectedAuthFailureRecorder)
	// Keep test/custom resolvers non-fatal when diagnostic persistence is absent.
	if !ok {
		span.SetAttributes(attribute.String("connection_diagnostic_status", "unavailable"))
		return
	}
	recorded, err := recorder.recordConnectedAuthFailure(ctx, credentials, code)
	// Diagnostic write errors are logged without failing provider response delivery.
	if err != nil {
		span.SetAttributes(attribute.String("connection_diagnostic_status", "failed"))
		slog.WarnContext(ctx, "failed to record connected auth diagnostic", slog.String("failure_code", code), slog.Any("error", err))
		return
	}
	// Static credentials intentionally skip connected-auth diagnostic updates.
	if !recorded {
		span.SetAttributes(attribute.String("connection_diagnostic_status", "not_connected"))
		return
	}
	span.SetAttributes(attribute.String("connection_diagnostic_status", "recorded"))
}

// providerAuthFailureCode maps 401/403 into closed diagnostic codes without inspecting provider bodies.
func providerAuthFailureCode(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "provider_unauthorized"
	case http.StatusForbidden:
		return "provider_forbidden"
	default:
		return ""
	}
}

// selectedConnectedResourceSource reports whether connected resource routing selected a base URL override.
func selectedConnectedResourceSource(credentials map[string]any) string {
	// Return empty when no connected resource was resolved for this call.
	if credentialString(credentials, "fused_resource_id") == "" {
		return ""
	}
	return "connection_resource"
}

// serviceForRuntimeEnvironment resolves the effective service base URL and environment metadata for dispatch,
// permitting an empty service-level BaseURL when operation-level servers supply the concrete target URL.
func serviceForRuntimeEnvironment(
	metadata *fusedobject.ServiceMetadata,
	environment string,
	credentials map[string]any,
	values []store.BucketValue,
	operationServers ...fusedobject.Servers,
) (*models.Service, RuntimeEnvironmentResolution, error) {
	// Defer origin resolution to applyOperationRuntimeServer when service-level BaseURL and Servers are empty
	// but the target endpoint declares operation-scoped servers (e.g. multi-surface or standalone MCP/A2A).
	if metadata != nil && strings.TrimSpace(metadata.BaseURL) == "" && len(runtimeServers(metadata)) == 0 &&
		len(operationServers) > 0 && len(operationRuntimeServers(operationServers[0])) > 0 {
		// Still honor forced connection-resource base_url bindings ahead of operation servers.
		if forcedRuntimeBaseURL(values) != "" {
			resolution, err := resolveRuntimeServerTemplate(metadata, RuntimeEnvironmentResolution{}, credentials, values)
			if err != nil {
				return nil, RuntimeEnvironmentResolution{}, err
			}
			srv := fusedToService(metadata)
			srv.BaseURL = resolution.BaseURL
			srv.ServiceBaseURL = resolution.BaseURL
			srv.ServerSource = "connection_resource"
			return srv, resolution, nil
		}
		opServers := operationRuntimeServers(operationServers[0])
		selected := strings.TrimSpace(environment)
		// Validate explicit caller environment selectors against named operation servers so unknown names still fail closed.
		if selected != "" {
			if _, err := namedRuntimeEnvironment(metadata, opServers, selected); err != nil {
				return nil, RuntimeEnvironmentResolution{}, err
			}
		}
		srv := fusedToService(metadata)
		srv.ServerSource = "service"
		return srv, RuntimeEnvironmentResolution{Environment: selected, Source: "operation"}, nil
	}

	resolution, err := resolveRuntimeEnvironment(metadata, environment)
	if err != nil {
		return nil, RuntimeEnvironmentResolution{}, err
	}
	resolution, err = resolveRuntimeServerTemplate(metadata, resolution, credentials, values)
	if err != nil {
		return nil, RuntimeEnvironmentResolution{}, err
	}
	srv := fusedToService(metadata)
	srv.BaseURL = resolution.BaseURL
	srv.ServiceBaseURL = resolution.BaseURL
	srv.ServerSource = "service"
	// Preserve connected resource source attribution when base URL originated from a resource binding.
	if resolution.Source == "connection_resource" {
		srv.ServerSource = "connection_resource"
	}
	return srv, resolution, nil
}

// sanitiseParams removes known credential keys from a params map before writing telemetry or analytics.
func sanitiseParams(params map[string]any, extraKeys ...string) map[string]any {
	const credentialKeys = "Authorization,authorization,username,password,apiKey,api_key,apikey,x-api-key,token,access_token,refresh_token,secret,client_secret,client_id,bearer,auth,credential,cert,certificate,key,private_key,client_cert,client_key"
	banned := make(map[string]struct{})
	for _, k := range strings.Split(credentialKeys, ",") {
		banned[strings.ToLower(k)] = struct{}{}
	}
	for _, k := range extraKeys {
		// Include service-specific credential parameter names in the redaction set.
		if k != "" {
			banned[strings.ToLower(k)] = struct{}{}
		}
	}

	out := make(map[string]any, len(params))
	for k, v := range params {
		// Exclude banned keys case-insensitively.
		if _, skip := banned[strings.ToLower(k)]; !skip {
			out[k] = v
		}
	}
	return out
}

// credentialKeysFromAuthConfigs extracts declared credential parameter names from service auth configs.
func credentialKeysFromAuthConfigs(auths models.AuthConfigs) []string {
	keys := make([]string, 0, len(auths))
	for _, auth := range auths {
		// Add explicit header/query/cookie credential key names.
		if auth.KeyName != "" {
			keys = append(keys, auth.KeyName)
		}
		// Include mTLS certificate/key pair names defensively.
		if canonicalModelAuthType(auth) == "mtls" && auth.Name != "" {
			keys = append(keys, auth.Name+"_cert", auth.Name+"_key")
		}
	}
	return keys
}
