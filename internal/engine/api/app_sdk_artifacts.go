package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

const (
	// maxAppSDKArtifactDownloadBytes caps buffered artifact downloads verified in-process during apply.
	maxAppSDKArtifactDownloadBytes = 64 << 20
)

// normalizeSDKLanguages canonicalizes, deduplicates, and sorts target SDK languages.
func normalizeSDKLanguages(raw []string) ([]string, error) {
	// Skip deduplication work when no SDK languages were declared.
	if len(raw) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		lang, ok := models.NormalizeAppSDKArtifactLanguage(entry)
		// Reject unsupported language targets before planning or Registry staging.
		if !ok {
			return nil, fmt.Errorf("invalid delivery.sdk language %q", entry)
		}
		// Deduplicate equivalent spellings (for example case or alias variations).
		if _, dup := seen[lang]; dup {
			continue
		}
		seen[lang] = struct{}{}
		out = append(out, lang)
	}
	sort.Strings(out)
	return out, nil
}

// buildPublicAppSDKArtifactOperations builds the public-only v2 generator operation list
// exclusively from manifest.Exports, stripping private operations, EntryID, grants, and code.
func buildPublicAppSDKArtifactOperations(manifest *UnifiedAppManifestV2) ([]models.AppSDKArtifactOperation, error) {
	// Require a valid manifest before projecting public operations toward Registry.
	if manifest == nil {
		return nil, errors.New("manifest is required for public SDK artifact projection")
	}
	entriesByID := indexEntriesByID(manifest.Entries)
	paths := sortedMapKeys(manifest.Exports)
	ops := make([]models.AppSDKArtifactOperation, 0, len(paths))
	for _, exportPath := range paths {
		entryID := manifest.Exports[exportPath]
		entry, ok := entriesByID[entryID]
		// Fail closed if an export references a missing entry instead of emitting a partial contract.
		if !ok {
			return nil, fmt.Errorf("export %q references unknown entry %q", exportPath, entryID)
		}
		inSchema, err := marshalArtifactJSONObject(entry.InputSchema)
		if err != nil {
			return nil, fmt.Errorf("export %q invalid input schema: %w", exportPath, err)
		}
		outSchema, err := marshalArtifactJSONObject(entry.OutputSchema)
		if err != nil {
			return nil, fmt.Errorf("export %q invalid output schema: %w", exportPath, err)
		}
		// Deliberately leave EntryID empty so internal Engine identifiers never cross into Registry artifacts.
		ops = append(ops, models.AppSDKArtifactOperation{
			ExportPath:   exportPath,
			Summary:      entry.Description,
			Description:  entry.Description,
			Idempotency:  entry.Idempotency,
			InputSchema:  inSchema,
			OutputSchema: outSchema,
		})
	}
	return ops, nil
}

// marshalArtifactJSONObject serializes a schema map as a non-null JSON object matching Registry validation.
func marshalArtifactJSONObject(schema map[string]any) (json.RawMessage, error) {
	// Treat nil or empty schemas as a generic object so Registry's strict object check always receives a concrete schema.
	if len(schema) == 0 {
		return json.RawMessage(`{"type":"object"}`), nil
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// exportedNativeOperationBindings returns only the contract bindings referenced by exported native entries.
// Private service calls made inside handler bodies never require Registry generation archive pins.
func exportedNativeOperationBindings(manifest *UnifiedAppManifestV2, bindings []sdkContractBinding) []sdkContractBinding {
	// Return nil immediately when there are no exports or candidate bindings to match.
	if manifest == nil || len(manifest.Exports) == 0 || len(bindings) == 0 {
		return nil
	}
	entriesByID := indexEntriesByID(manifest.Entries)
	opsByID := make(map[string]ManifestV2OperationPin, len(manifest.Operations))
	for _, op := range manifest.Operations {
		opsByID[op.ID] = op
	}
	neededVersions := make(map[uuid.UUID]struct{})
	for _, entryID := range manifest.Exports {
		entry, ok := entriesByID[entryID]
		// Only exported native passthrough entries consume Registry generation contracts.
		if !ok || entry.Kind != "native" || strings.TrimSpace(entry.NativeOperationID) == "" {
			continue
		}
		op, ok := opsByID[entry.NativeOperationID]
		// Ignore dangling native references here; earlier manifest validation rejects them.
		if !ok {
			continue
		}
		// Record only valid non-nil service version IDs for binding lookup.
		if versionID, err := uuid.Parse(op.ServiceVersionID); err == nil && versionID != uuid.Nil {
			neededVersions[versionID] = struct{}{}
		}
	}
	// Avoid scanning bindings when no exported native entry maps to a version ID.
	if len(neededVersions) == 0 {
		return nil
	}
	out := make([]sdkContractBinding, 0, len(neededVersions))
	for _, b := range bindings {
		// Retain only bindings needed by exported native passthrough operations.
		if _, ok := neededVersions[b.ServiceVersionID]; ok {
			out = append(out, b)
		}
	}
	return out
}

// stageAppSDKArtifactsForApply generates and checksum-verifies every requested target language
// outside any Postgres transaction. Any single failure triggers best-effort cleanup of appID.
func stageAppSDKArtifactsForApply(
	ctx context.Context,
	proxy Forwarder,
	apiKey string,
	planID, familyID, appID uuid.UUID,
	payload appResolvedPayload,
	executionBundle *store.UnifiedAppBundle,
) ([]store.AppSDKArtifact, error) {
	languages, err := normalizeSDKLanguages(payload.SDKLanguages)
	// Reject invalid language targets before touching Registry.
	if err != nil {
		return nil, workspaceConfigHTTPError{status: http.StatusBadRequest, message: err.Error()}
	}
	// Versions with no declared SDK delivery languages perform no Registry artifact staging.
	if len(languages) == 0 {
		return nil, nil
	}
	// Fail closed when no Registry proxy is wired for artifact staging.
	if proxy == nil {
		return nil, workspaceConfigHTTPError{status: http.StatusBadGateway, code: "app_sdk_artifact_unavailable", message: "Registry proxy is unavailable for SDK artifact generation."}
	}
	// Artifact staging derives public operations strictly from the immutable compiled manifest.
	if executionBundle == nil || len(executionBundle.Manifest) == 0 {
		return nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "unified app manifest is required for SDK artifact generation"}
	}
	manifest, err := ParseUnifiedAppManifestV2(executionBundle.Manifest)
	// Reject malformed manifests before sending any contract payload to Registry.
	if err != nil {
		return nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "invalid unified app manifest for SDK artifact generation"}
	}
	publicDigest := strings.TrimSpace(payload.PublicContractDigest)
	// Fall back to the sealed manifest digest when older resolved payloads omit the top-level copy.
	if publicDigest == "" {
		publicDigest = strings.TrimSpace(manifest.Delivery.PublicContractDigest)
	}
	// Require a canonical digest so staged artifacts remain pinned to exact public contracts.
	if !store.IsCanonicalUnifiedAppBundleDigest(publicDigest) {
		return nil, workspaceConfigHTTPError{status: http.StatusConflict, message: "public_contract_digest is required for SDK artifact generation"}
	}
	ops, err := buildPublicAppSDKArtifactOperations(manifest)
	if err != nil {
		return nil, workspaceConfigHTTPError{status: http.StatusConflict, message: err.Error()}
	}

	ctx, span := otel.Tracer("engine").Start(ctx, "engine.app_sdk_artifacts.stage")
	defer span.End()
	span.SetAttributes(
		attribute.String("app.id", appID.String()),
		attribute.String("app.family_id", familyID.String()),
		attribute.StringSlice("target_languages", languages),
	)

	artifacts := make([]store.AppSDKArtifact, 0, len(languages))
	for _, lang := range languages {
		req := models.AppSDKArtifactGenerationRequest{
			Name:                 payload.Name,
			Description:          payload.Description,
			Version:              payload.Version,
			AppFamilyID:          familyID,
			AppID:                appID,
			PublicContractDigest: publicDigest,
			GeneratorVersion:     models.AppSDKArtifactGeneratorVersion,
			TargetLanguage:       lang,
			DefaultEngineURL:     strings.TrimSpace(payload.DefaultEngineURL),
			IdempotencyKey:       planID.String() + ":" + lang,
			WebhooksEnabled:      len(manifest.Triggers) > 0,
			Operations:           ops,
		}
		artifact, stageErr := stageOneAppSDKArtifact(ctx, proxy, apiKey, req)
		// Abort apply before promoting traffic if any language fails and clean up staged siblings best-effort.
		if stageErr != nil {
			span.SetStatus(codes.Error, "app_sdk_artifact_stage_failed")
			compensateAppSDKArtifacts(ctx, proxy, appID)
			return nil, stageErr
		}
		artifacts = append(artifacts, artifact)
	}
	span.SetAttributes(attribute.String("outcome", "ready"))
	return artifacts, nil
}

// stageOneAppSDKArtifact submits one per-language generation job, waits for completion,
// validates returned identity, and downloads the zip bytes to verify SHA-256 and byte length.
func stageOneAppSDKArtifact(
	ctx context.Context,
	proxy Forwarder,
	apiKey string,
	req models.AppSDKArtifactGenerationRequest,
) (store.AppSDKArtifact, error) {
	result, err := callGenerateAppSDKArtifact(ctx, proxy, apiKey, req)
	if err != nil {
		return store.AppSDKArtifact{}, err
	}
	if err := validateAppSDKArtifactResultIdentity(req.AppID, req.PublicContractDigest, req.GeneratorVersion, req.TargetLanguage, result); err != nil {
		return store.AppSDKArtifact{}, err
	}
	// Await completion over the shared Registry job stream when the build was scheduled asynchronously.
	if result.Status == models.SDKGenerationStatusPending {
		if strings.TrimSpace(result.JobID) == "" {
			return store.AppSDKArtifact{}, workspaceConfigHTTPError{status: http.StatusBadGateway, code: "app_sdk_artifact_job_missing", message: "Registry returned a pending artifact build without a job ID."}
		}
		if err := waitForSDKGenerationEvent(ctx, proxy, apiKey, result.JobID); err != nil {
			return store.AppSDKArtifact{}, err
		}
		result.Status = models.SDKGenerationStatusComplete
	}
	// Reject any non-complete terminal state before attempting artifact download.
	if result.Status != models.SDKGenerationStatusComplete {
		return store.AppSDKArtifact{}, workspaceConfigHTTPError{status: http.StatusConflict, code: "app_sdk_artifact_generation_failed", message: fmt.Sprintf("SDK artifact generation failed for %s.", req.TargetLanguage)}
	}
	checksum, size, err := verifyDownloadedAppSDKArtifact(ctx, proxy, apiKey, req.AppID, req.TargetLanguage)
	if err != nil {
		return store.AppSDKArtifact{}, err
	}
	now := time.Now().UTC()
	return store.AppSDKArtifact{
		AppID:                req.AppID,
		AppFamilyID:          req.AppFamilyID,
		TargetLanguage:       req.TargetLanguage,
		PublicContractDigest: req.PublicContractDigest,
		GeneratorVersion:     req.GeneratorVersion,
		JobID:                result.JobID,
		Status:               store.AppSDKArtifactRowStatusReady,
		ChecksumSHA256:       &checksum,
		SizeBytes:            &size,
		StagedAt:             now,
		ReadyAt:              &now,
		UpdatedAt:            now,
	}, nil
}

// callGenerateAppSDKArtifact invokes POST /app-sdk-artifacts/generate with bounded retries on transient 5xx/proxy failures.
func callGenerateAppSDKArtifact(
	ctx context.Context,
	proxy Forwarder,
	apiKey string,
	req models.AppSDKArtifactGenerationRequest,
) (models.AppSDKArtifactGenerationResult, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return models.AppSDKArtifactGenerationResult{}, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to encode app SDK artifact request"}
	}
	for attempt := 0; ; attempt++ {
		proxyReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "/app-sdk-artifacts/generate", bytes.NewReader(body))
		if err != nil {
			return models.AppSDKArtifactGenerationResult{}, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to create app SDK artifact request"}
		}
		proxyReq.Header.Set("Content-Type", "application/json")
		// Forward the caller API key only when present so worker-context calls rely on internal auth.
		if apiKey != "" {
			proxyReq.Header.Set("X-API-Key", apiKey)
		}
		rec := httptest.NewRecorder()
		proxy.Forward(rec, proxyReq, "")
		// Accept both synchronous 200 and asynchronous 202 generation acknowledgements.
		if rec.Code == http.StatusOK || rec.Code == http.StatusAccepted {
			var result models.AppSDKArtifactGenerationResult
			if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
				return models.AppSDKArtifactGenerationResult{}, workspaceConfigHTTPError{status: http.StatusBadGateway, code: "app_sdk_artifact_invalid_response", message: "Registry returned an invalid app SDK artifact response."}
			}
			return result, nil
		}
		// Never retry deterministic 4xx rejections from Registry validation or conflict checks.
		if rec.Code >= http.StatusBadRequest && rec.Code < http.StatusInternalServerError {
			return models.AppSDKArtifactGenerationResult{}, sdkProxyError{status: rec.Code, body: rec.Body.Bytes()}
		}
		// Stop retrying once the bounded delay budget is exhausted or the caller cancels.
		if attempt >= len(sdkGenerationRequestRetryDelays) || !waitForSDKGenerationRetry(ctx, sdkGenerationRequestRetryDelays[attempt]) {
			return models.AppSDKArtifactGenerationResult{}, sdkProxyError{status: rec.Code, body: rec.Body.Bytes()}
		}
	}
}

// validateAppSDKArtifactResultIdentity verifies Registry preserved every immutable identity dimension.
func validateAppSDKArtifactResultIdentity(
	expectedAppID uuid.UUID,
	expectedDigest, expectedVersion, expectedLang string,
	result models.AppSDKArtifactGenerationResult,
) error {
	// Reject any mismatch in app identity, contract digest, generator version, or language.
	if result.AppID != expectedAppID ||
		result.PublicContractDigest != expectedDigest ||
		result.GeneratorVersion != expectedVersion ||
		result.TargetLanguage != expectedLang {
		return workspaceConfigHTTPError{
			status:  http.StatusConflict,
			code:    "app_sdk_artifact_identity_mismatch",
			message: fmt.Sprintf("Registry returned mismatched artifact identity for %s.", expectedLang),
		}
	}
	return nil
}

// forwardAppSDKArtifactDownload forwards GET /app-sdk-artifacts/{appID}/{language}/download through proxy with optional API key auth.
func forwardAppSDKArtifactDownload(ctx context.Context, proxy Forwarder, apiKey string, appID uuid.UUID, language string) (*http.Response, error) {
	// Fail cleanly when no Registry proxy is configured for artifact retrieval.
	if proxy == nil {
		return nil, errors.New("app SDK artifact client unavailable")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("/app-sdk-artifacts/%s/%s/download", appID, language), nil)
	if err != nil {
		return nil, err
	}
	// Preserve caller API key when present; background/internal callers omit it.
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	rec := newBufferedResponseWriter()
	proxy.Forward(rec, req, "")
	return &http.Response{
		StatusCode: rec.status,
		Header:     rec.Header().Clone(),
		Body:       io.NopCloser(strings.NewReader(rec.body.String())),
	}, nil
}

// verifyDownloadedAppSDKArtifact fetches the staged zip through the proxy and computes its SHA-256 and byte length.
func verifyDownloadedAppSDKArtifact(ctx context.Context, proxy Forwarder, apiKey string, appID uuid.UUID, language string) (string, int64, error) {
	resp, err := forwardAppSDKArtifactDownload(ctx, proxy, apiKey, appID, language)
	if err != nil {
		return "", 0, workspaceConfigHTTPError{status: http.StatusInternalServerError, message: "failed to create artifact verification request"}
	}
	defer func() { _ = resp.Body.Close() }()
	// Reject non-200 artifact responses so incomplete builds are never marked ready.
	if resp.StatusCode != http.StatusOK {
		return "", 0, workspaceConfigHTTPError{
			status:  http.StatusBadGateway,
			code:    "app_sdk_artifact_verification_failed",
			message: fmt.Sprintf("Registry could not return staged %s SDK artifact (HTTP %d).", language, resp.StatusCode),
		}
	}
	return hashBoundedArtifactBody(resp.Body, maxAppSDKArtifactDownloadBytes)
}

// hashBoundedArtifactBody computes lowercase hex SHA-256 and size while rejecting empty or oversized archives.
func hashBoundedArtifactBody(reader io.Reader, maxBytes int64) (string, int64, error) {
	hasher := sha256.New()
	size, err := io.Copy(hasher, io.LimitReader(reader, maxBytes+1))
	if err != nil {
		return "", 0, workspaceConfigHTTPError{status: http.StatusBadGateway, code: "app_sdk_artifact_read_failed", message: "Failed to read staged SDK artifact bytes."}
	}
	// Reject oversized payloads so corrupted or runaway archives never consume unbounded memory.
	if size > maxBytes {
		return "", 0, workspaceConfigHTTPError{status: http.StatusBadGateway, code: "app_sdk_artifact_too_large", message: "Staged SDK artifact exceeds the maximum allowed size."}
	}
	// Reject empty zip bodies before marking any artifact row ready.
	if size == 0 {
		return "", 0, workspaceConfigHTTPError{status: http.StatusBadGateway, code: "app_sdk_artifact_empty", message: "Staged SDK artifact archive is empty."}
	}
	return hex.EncodeToString(hasher.Sum(nil)), size, nil
}

// compensateAppSDKArtifacts issues best-effort DELETE /app-sdk-artifacts/{app_id} after a partial staging failure.
func compensateAppSDKArtifacts(ctx context.Context, proxy Forwarder, appID uuid.UUID) {
	// Skip cleanup when there is no proxy or no assigned app identity.
	if proxy == nil || appID == uuid.Nil {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := deleteRegistryResource(cleanupCtx, proxy, "/app-sdk-artifacts/", appID); err != nil {
		slog.WarnContext(cleanupCtx, "failed to compensate staged app SDK artifacts", slog.String("app_id", appID.String()), slog.Any("error", err))
	}
}

// deleteRegistryResource calls DELETE {prefix}{appID} through the Registry proxy and treats 404/2xx as converged.
func deleteRegistryResource(ctx context.Context, proxy Forwarder, prefix string, appID uuid.UUID) error {
	// Refuse cleanup dispatch when no proxy forwarder is available.
	if proxy == nil {
		return fmt.Errorf("registry cleanup unavailable for %s", prefix)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, prefix+appID.String(), nil)
	if err != nil {
		return err
	}
	rec := httptest.NewRecorder()
	proxy.Forward(rec, req, "")
	// Treat 404 and 2xx as converged so retries remain idempotent when Registry already evicted staged bytes.
	if rec.Code == http.StatusNotFound || (rec.Code >= http.StatusOK && rec.Code < http.StatusMultipleChoices) {
		return nil
	}
	return sdkProxyError{status: rec.Code, body: rec.Body.Bytes()}
}
