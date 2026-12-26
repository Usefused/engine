package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var errSDKPackageStreamInterrupted = errors.New("SDK package stream interrupted")

type SDKPackageClient interface {
	DownloadSDKPackage(context.Context, uuid.UUID) (*http.Response, error)
}

// AppSDKArtifactDownloadClient downloads one per-language v2 app SDK archive from Registry.
type AppSDKArtifactDownloadClient interface {
	DownloadAppSDKArtifact(context.Context, uuid.UUID, string) (*http.Response, error)
}

// SDKPackageDownloadHandler serves generated SDK archives and v2 Unified App per-language artifacts.
// The optional defaultEngineURLs entry propagates the configured public Engine URL into cache-miss regeneration.
func SDKPackageDownloadHandler(s store.Store, proxy Forwarder, packages SDKPackageClient, defaultEngineURLs ...string) http.HandlerFunc {
	defaultEngineURL := ""
	// Read the optional public Engine URL supplied by router wiring without breaking minimal callers.
	if len(defaultEngineURLs) > 0 {
		defaultEngineURL = strings.TrimSpace(defaultEngineURLs[0])
	}
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.sdk_package.download")
		defer span.End()
		actor, ok := accesscontrol.ActorFromContext(ctx)
		if !ok {
			writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusUnauthorized, message: "invalid API key or workspace not found"}, ctx)
			return
		}
		appID, err := uuid.Parse(chi.URLParam(r, "app_id"))
		if err != nil {
			writeSDKConfigError(w, workspaceConfigHTTPError{status: http.StatusBadRequest, message: "invalid app_id"}, ctx)
			return
		}
		span.SetAttributes(
			attribute.String("user_action", "sdk.download"),
			attribute.String("actor.type", string(actor.Kind)),
			attribute.String("account_id", actor.AccountID.String()),
			attribute.String("app.id", appID.String()),
		)
		if err := serveSDKPackage(ctx, w, r.Header.Get("X-API-Key"), actor, appID, r.URL.Query().Get("language"), defaultEngineURL, s, proxy, packages); err != nil {
			recordSDKPackageDownloadFailure(span, err)
			if errors.Is(err, errSDKPackageStreamInterrupted) {
				return
			}
			writeSDKConfigError(w, err, ctx)
			return
		}
		span.SetStatus(codes.Ok, "SDK package downloaded")
	}
}

// recordSDKPackageDownloadFailure records only a stable code so Registry,
// storage, URL, and stream errors cannot leak into OTEL exception fields.
func recordSDKPackageDownloadFailure(span trace.Span, err error) {
	code := "sdk_package_download_failed"
	// Stream interruption is operationally distinct after response headers commit.
	if errors.Is(err, errSDKPackageStreamInterrupted) {
		code = "sdk_package_stream_interrupted"
	} else {
		var httpErr workspaceConfigHTTPError
		// Reviewed typed codes retain actionable cache-regeneration classification.
		if errors.As(err, &httpErr) && strings.TrimSpace(httpErr.code) != "" {
			code = httpErr.code
		}
	}
	span.SetAttributes(attribute.String("outcome", "failed"), attribute.String("error.code", code))
	span.SetStatus(codes.Error, code)
}

// serveSDKPackage checks Engine-owned delivery authority before any Registry cache or recovery request.
func serveSDKPackage(ctx context.Context, w http.ResponseWriter, apiKey string, actor accesscontrol.Actor, appID uuid.UUID, requestedLanguage, defaultEngineURL string, s store.Store, proxy Forwarder, packages SDKPackageClient) error {
	// Route kind: unified_app downloads through per-language v2 artifact storage only when the store supports it,
	// keeping kind: sdk and minimal SDKPackageBuildStore-only callers untouched.
	if _, hasArtifacts := s.(store.AppSDKArtifactStore); hasArtifacts {
		if app, err := s.GetApp(ctx, appID); err == nil && app != nil && app.AccountID == actor.AccountID {
			if app.ExpectedFamilyKind == store.AppKindUnifiedApp {
				return serveUnifiedAppSDKArtifact(ctx, w, apiKey, actor, app, requestedLanguage, defaultEngineURL, s, proxy, packages)
			}
			if family, famErr := s.GetAppFamily(ctx, app.AppFamilyID); famErr == nil && family != nil && family.Kind == store.AppKindUnifiedApp {
				return serveUnifiedAppSDKArtifact(ctx, w, apiKey, actor, app, requestedLanguage, defaultEngineURL, s, proxy, packages)
			}
		}
	}
	request, err := admittedSDKPackageRequest(ctx, s, actor.AccountID, appID)
	// Delivery eligibility is authoritative before any dependency lookup.
	if err != nil {
		return err
	}
	return serveAdmittedSDKPackage(ctx, w, apiKey, actor, appID, request, proxy, packages)
}

// serveUnifiedAppSDKArtifact resolves the target language for a unified_app version,
// streams from Registry, and performs one bounded cache-miss regen with checksum verification on 404.
func serveUnifiedAppSDKArtifact(
	ctx context.Context,
	w http.ResponseWriter,
	apiKey string,
	actor accesscontrol.Actor,
	app *store.App,
	requestedLanguage string,
	defaultEngineURL string,
	s store.Store,
	proxy Forwarder,
	packages SDKPackageClient,
) error {
	artStore, ok := s.(store.AppSDKArtifactStore)
	// Fail cleanly if the configured store cannot read per-language artifact metadata.
	if !ok {
		return sdkPackageDependencyError("App SDK artifact storage is unavailable")
	}
	artifacts, err := artStore.ListAppSDKArtifacts(ctx, app.AppID)
	if err != nil {
		return workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to load app SDK artifacts"}
	}
	// Reject unified apps that have no generated SDK artifacts.
	if len(artifacts) == 0 {
		return workspaceConfigHTTPError{status: http.StatusNotFound, code: "app_sdk_artifact_not_found", message: "No generated SDK artifacts exist for this app version."}
	}
	selected, err := selectAppSDKArtifactLanguage(artifacts, requestedLanguage)
	if err != nil {
		return err
	}
	// Refuse downloads and regeneration for staged, pending, or failed artifact rows.
	if selected.Status != store.AppSDKArtifactRowStatusReady {
		return workspaceConfigHTTPError{
			status:      http.StatusConflict,
			code:        "app_sdk_artifact_not_ready",
			category:    "conflict",
			message:     fmt.Sprintf("The %s SDK artifact is not ready for download (status: %s).", selected.TargetLanguage, selected.Status),
			remediation: "Wait for artifact staging to finish or re-run apply before downloading.",
		}
	}
	// Download via typed Registry client when available, otherwise via the shared proxy forwarder.
	resp, err := fetchAppSDKArtifactResponse(ctx, apiKey, app.AppID, selected.TargetLanguage, proxy, packages)
	if err != nil {
		return sdkPackageDependencyError("The Registry could not load this app SDK artifact")
	}
	// Only an authoritative 404 miss triggers one bounded exact-version regeneration.
	if resp.StatusCode != http.StatusNotFound {
		return streamSDKPackageResponse(w, resp)
	}
	_ = resp.Body.Close()
	if err := regenerateUnifiedAppSDKArtifact(ctx, apiKey, actor, app, selected, defaultEngineURL, s, proxy); err != nil {
		return err
	}
	retry, err := fetchAppSDKArtifactResponse(ctx, apiKey, app.AppID, selected.TargetLanguage, proxy, packages)
	if err != nil {
		return sdkPackageDependencyError("The regenerated app SDK artifact could not be loaded")
	}
	// One regeneration attempt is the upper bound; missing bytes fail closed instead of looping.
	if retry.StatusCode == http.StatusNotFound {
		_ = retry.Body.Close()
		return sdkPackageDependencyError("App SDK artifact regeneration completed without a downloadable package")
	}
	return streamSDKPackageResponse(w, retry)
}

// selectAppSDKArtifactLanguage picks the requested artifact language, defaulting only when exactly one exists.
func selectAppSDKArtifactLanguage(artifacts []store.AppSDKArtifact, rawRequested string) (store.AppSDKArtifact, error) {
	trimmed := strings.TrimSpace(rawRequested)
	available := make([]string, 0, len(artifacts))
	for _, a := range artifacts {
		available = append(available, a.TargetLanguage)
	}
	if trimmed == "" {
		// Default silently only when there is a single unambiguous artifact for this version.
		if len(artifacts) == 1 {
			return artifacts[0], nil
		}
		return store.AppSDKArtifact{}, workspaceConfigHTTPError{
			status:  http.StatusBadRequest,
			code:    "app_sdk_artifact_language_required",
			message: fmt.Sprintf("Multiple SDK languages exist; specify ?language= with one of: %s.", strings.Join(available, ", ")),
		}
	}
	lang, ok := models.NormalizeAppSDKArtifactLanguage(trimmed)
	if !ok {
		return store.AppSDKArtifact{}, workspaceConfigHTTPError{
			status:  http.StatusBadRequest,
			code:    "invalid_app_sdk_artifact_language",
			message: fmt.Sprintf("Unsupported SDK language %q; available languages: %s.", trimmed, strings.Join(available, ", ")),
		}
	}
	for _, a := range artifacts {
		if a.TargetLanguage == lang {
			return a, nil
		}
	}
	return store.AppSDKArtifact{}, workspaceConfigHTTPError{
		status:  http.StatusNotFound,
		code:    "app_sdk_artifact_not_found",
		message: fmt.Sprintf("No %s SDK artifact exists for this app version; available languages: %s.", lang, strings.Join(available, ", ")),
	}
}

// fetchAppSDKArtifactResponse retrieves a per-language zip via the typed client or shared proxy forwarder.
func fetchAppSDKArtifactResponse(ctx context.Context, apiKey string, appID uuid.UUID, language string, proxy Forwarder, packages SDKPackageClient) (*http.Response, error) {
	// Prefer the typed Registry client so Hybrid mode applies its Local-first fallback semantics.
	if client, ok := packages.(AppSDKArtifactDownloadClient); ok && client != nil {
		return client.DownloadAppSDKArtifact(ctx, appID, language)
	}
	return forwardAppSDKArtifactDownload(ctx, proxy, apiKey, appID, language)
}

// regenerateUnifiedAppSDKArtifact performs one bounded cache-miss regen from the stored v2 manifest and verifies checksum.
func regenerateUnifiedAppSDKArtifact(ctx context.Context, apiKey string, actor accesscontrol.Actor, app *store.App, existing store.AppSDKArtifact, defaultEngineURL string, s store.Store, proxy Forwarder) error {
	bundleStore, ok := s.(store.UnifiedAppBundleStore)
	// Require both the stored compiled bundle and a Registry proxy before attempting regeneration.
	if !ok || proxy == nil {
		return sdkPackageDependencyError("App SDK artifact regeneration is unavailable")
	}
	bundle, err := bundleStore.GetUnifiedAppBundle(ctx, app.AppID)
	// Missing or unreadable bundles cannot reproduce the sealed public contract.
	if err != nil || bundle == nil {
		return sdkPackageDependencyError("App bundle is unavailable for SDK artifact regeneration")
	}
	manifest, err := ParseUnifiedAppManifestV2(bundle.Manifest)
	// Reject corrupted manifests instead of forwarding an incomplete contract.
	if err != nil {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "invalid manifest for SDK artifact regeneration"}
	}
	ops, err := buildPublicAppSDKArtifactOperations(manifest)
	// Reject manifests whose exports cannot be projected into public SDK operations.
	if err != nil {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: err.Error()}
	}
	// ManifestV2AppMetadata carries no top-level description (and persistProjectPlan leaves it empty for v2 apps);
	// pass DefaultEngineURL from Engine wiring so cache-miss builds match the configured runtime endpoint.
	genReq := models.AppSDKArtifactGenerationRequest{
		Name:                 manifest.App.Name,
		Version:              manifest.App.Version,
		AppFamilyID:          app.AppFamilyID,
		AppID:                app.AppID,
		PublicContractDigest: existing.PublicContractDigest,
		GeneratorVersion:     existing.GeneratorVersion,
		TargetLanguage:       existing.TargetLanguage,
		DefaultEngineURL:     strings.TrimSpace(defaultEngineURL),
		IdempotencyKey:       fmt.Sprintf("regen:%s:%s", app.AppID, existing.TargetLanguage),
		WebhooksEnabled:      len(manifest.Triggers) > 0,
		Operations:           ops,
	}
	regenerated, err := stageOneAppSDKArtifact(ctx, proxy, apiKey, genReq)
	if err != nil {
		return err
	}
	// Fail closed when the regenerated archive does not match the recorded immutable build checksum.
	if existing.ChecksumSHA256 != nil && (regenerated.ChecksumSHA256 == nil || *existing.ChecksumSHA256 != *regenerated.ChecksumSHA256) {
		slog.ErrorContext(ctx, "regenerated app SDK artifact checksum differed from prior cached build",
			slog.String("app_id", app.AppID.String()), slog.String("language", existing.TargetLanguage),
			slog.String("account_id", actor.AccountID.String()))
		return workspaceConfigHTTPError{
			status:  http.StatusBadGateway,
			code:    "app_sdk_artifact_checksum_mismatch",
			message: fmt.Sprintf("Regenerated %s SDK artifact checksum does not match the recorded build.", existing.TargetLanguage),
		}
	}
	return nil
}

// admittedSDKPackageRequest keeps store identity and delivery-mode failures separate from Registry recovery.
func admittedSDKPackageRequest(ctx context.Context, s store.Store, accountID, appID uuid.UUID) (*models.SDKGenerationRequest, error) {
	buildStore, ok := s.(store.SDKPackageBuildStore)
	// A missing store capability cannot prove package eligibility.
	if !ok {
		return nil, sdkPackageDependencyError("SDK package recovery is unavailable")
	}
	request, err := buildStore.GetSDKPackageBuildRequest(ctx, accountID, appID)
	// Direct API delivery is a permanent user-facing boundary, not a dependency outage.
	if errors.Is(err, store.ErrSDKPackageNotGenerated) {
		return nil, workspaceConfigHTTPError{status: http.StatusConflict, code: "sdk_package_not_generated", category: "conflict", message: "This direct API app has no generated SDK package.", remediation: "Invoke the API directly, or initialize a new app with --sdk to generate a package."}
	}
	// Keep missing and unauthorized identities opaque.
	if errors.Is(err, store.ErrAppNotFound) {
		return nil, workspaceConfigHTTPError{status: http.StatusNotFound, message: "SDK app version not found"}
	}
	// Storage failure must not trigger cache recovery.
	if err != nil {
		return nil, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to load SDK package definition"}
	}
	return request, nil
}

// serveAdmittedSDKPackage performs one bounded cache recovery only after Engine proves generated delivery.
func serveAdmittedSDKPackage(ctx context.Context, w http.ResponseWriter, apiKey string, actor accesscontrol.Actor, appID uuid.UUID, request *models.SDKGenerationRequest, proxy Forwarder, packages SDKPackageClient) error {
	// Registry availability matters only after generated-package eligibility is established.
	if packages == nil {
		return sdkPackageDependencyError("SDK package recovery is unavailable")
	}
	response, err := packages.DownloadSDKPackage(ctx, appID)
	// A transport failure is not an authoritative cache miss.
	if err != nil {
		return sdkPackageDependencyError("The Registry could not load this SDK package")
	}
	// Only a definite miss may enter exact-version recovery.
	if response.StatusCode != http.StatusNotFound {
		return streamSDKPackageResponse(w, response)
	}
	response.Body.Close()
	// Recovery retains the pinned generator and must fail closed on rejection.
	if err := regenerateSDKPackage(ctx, proxy, apiKey, actor, request); err != nil {
		return err
	}
	retry, err := packages.DownloadSDKPackage(ctx, appID)
	// Do not reinterpret a failed second read as another regeneration opportunity.
	if err != nil {
		return sdkPackageDependencyError("The regenerated SDK package could not be loaded")
	}
	// One recovery attempt is the bound; missing output cannot loop indefinitely.
	if retry.StatusCode == http.StatusNotFound {
		retry.Body.Close()
		return sdkPackageDependencyError("SDK generation completed without a downloadable package")
	}
	return streamSDKPackageResponse(w, retry)
}

func regenerateSDKPackage(ctx context.Context, proxy Forwarder, apiKey string, actor accesscontrol.Actor, request *models.SDKGenerationRequest) error {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.sdk_package.cache_regenerate")
	defer span.End()
	span.SetAttributes(
		attribute.String("user_action", "sdk.download.cache_regenerate"),
		attribute.String("actor.type", string(actor.Kind)),
		attribute.String("account_id", actor.AccountID.String()),
		attribute.String("app.id", request.AppID.String()),
		attribute.String("app.family_id", request.AppFamilyID.String()),
		attribute.String("sdk.generator_version", request.GeneratorVersion),
	)
	payload, err := json.Marshal(request)
	if err != nil {
		return workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to prepare SDK package regeneration"}
	}
	result, err := runTrackedSDKGeneration(ctx, proxy, apiKey, payload)
	if err != nil {
		return safeSDKPackageGenerationError(err)
	}
	if err := validateRegistryAppIdentity(payload, result.AppID); err != nil {
		return err
	}
	result, err = awaitSDKGenerationCompletion(ctx, proxy, apiKey, result)
	if err != nil {
		return safeSDKPackageGenerationError(err)
	}
	if result.Status != models.SDKGenerationStatusComplete {
		return workspaceConfigHTTPError{status: http.StatusConflict, message: "sdk_generation_failed"}
	}
	span.SetAttributes(attribute.String("outcome", "regenerated"))
	return nil
}

// safeSDKPackageGenerationError promotes only the reviewed pinned-generator
// conflict while leaving every unrecognized Registry response opaque.
func safeSDKPackageGenerationError(err error) error {
	var proxyErr sdkProxyError
	// Only the conflict returned by SDK generation can carry the reviewed code.
	if !errors.As(err, &proxyErr) || proxyErr.status != http.StatusConflict {
		return err
	}
	code := sandbox.RegistrySDKGenerationErrorCode(proxyErr.body)
	// Exact allowlisting prevents arbitrary Registry prose or codes from reaching callers.
	if code == "sdk_generator_version_unavailable" {
		return workspaceConfigHTTPError{
			status: http.StatusConflict, code: code,
			message:  "This SDK version uses a generator that is no longer available.",
			category: "dependency", retryable: false,
		}
	}
	return err
}

func streamSDKPackageResponse(w http.ResponseWriter, response *http.Response) error {
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return sdkPackageDependencyError("The Registry could not download this SDK package")
	}
	copySDKPackageHeader(w.Header(), response.Header, "Content-Type")
	copySDKPackageHeader(w.Header(), response.Header, "Content-Disposition")
	copySDKPackageHeader(w.Header(), response.Header, "Content-Length")
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, response.Body); err != nil {
		slog.Warn("SDK package stream interrupted", slog.Any("error", err))
		return fmt.Errorf("%w: %v", errSDKPackageStreamInterrupted, err)
	}
	return nil
}

func copySDKPackageHeader(target, source http.Header, key string) {
	if value := strings.TrimSpace(source.Get(key)); value != "" {
		target.Set(key, value)
	}
}

func sdkPackageDependencyError(message string) error {
	return workspaceConfigHTTPError{
		status: http.StatusBadGateway, code: "sdk_package_unavailable", message: message,
		category: "dependency", retryable: true,
	}
}
