package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
)

// DownloadAppSDKArtifact retrieves a per-language v2 app SDK archive, checking Local Registry first in Hybrid mode.
func (c *HTTPRegistryClient) DownloadAppSDKArtifact(ctx context.Context, appID uuid.UUID, language string) (*http.Response, error) {
	// Reject invalid UUIDs or unsupported languages before building the download path.
	normalized, ok := models.NormalizeAppSDKArtifactLanguage(language)
	if appID == uuid.Nil || !ok {
		return nil, errors.New("app SDK artifact app ID and valid language are required")
	}
	// Prefer Hybrid Local-first routing when a Local Registry is configured.
	if c.HasLocalRegistry() {
		return c.downloadHybridAppSDKArtifact(ctx, appID, normalized)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.registryBaseURL()+"/app-sdk-artifacts/"+appID.String()+"/"+normalized+"/download", nil)
	if err != nil {
		return nil, fmt.Errorf("app SDK artifact download: create request: %w", err)
	}
	response, err := c.do(request)
	if err != nil {
		return nil, fmt.Errorf("app SDK artifact download: request failed: %w", err)
	}
	return response, nil
}

// downloadHybridAppSDKArtifact tries Local Registry first and falls back to Cloud Registry only on 404.
func (c *HTTPRegistryClient) downloadHybridAppSDKArtifact(ctx context.Context, appID uuid.UUID, language string) (*http.Response, error) {
	// Ensure Hybrid mode has live Enterprise entitlement before dispatching to Local Registry.
	if err := c.checkLocalRegistryEntitled(); err != nil {
		return nil, err
	}
	res, err := c.local.DownloadAppSDKArtifact(ctx, appID, language)
	// Return any transport error or non-404 response directly from Local Registry.
	if err != nil || res.StatusCode != http.StatusNotFound {
		return res, err
	}
	_ = res.Body.Close()
	return c.cloudClone().DownloadAppSDKArtifact(ctx, appID, language)
}

// RenewAppSDKArtifactLeases renews per-language v2 app SDK artifact retention leases with Registry.
func (c *HTTPRegistryClient) RenewAppSDKArtifactLeases(ctx context.Context, apps []models.AppSDKArtifactLeaseRenewal) (int64, error) {
	// Skip network calls for empty lease batches.
	if len(apps) == 0 {
		return 0, nil
	}
	// Route renewal through both Local and Cloud Registries when operating in Hybrid mode.
	if c.HasLocalRegistry() {
		return c.renewHybridAppSDKArtifactLeases(ctx, apps)
	}
	var response models.AppSDKArtifactLeaseResponse
	err := c.postSignedEngineJSON(ctx, "/app-sdk-artifacts/leases/renew", models.AppSDKArtifactLeaseRequest{Apps: apps}, &response)
	if err != nil {
		return 0, err
	}
	return response.Renewed, nil
}

// renewHybridAppSDKArtifactLeases renews v2 artifact leases across both Local and Cloud Registries in Hybrid mode.
func (c *HTTPRegistryClient) renewHybridAppSDKArtifactLeases(ctx context.Context, apps []models.AppSDKArtifactLeaseRenewal) (int64, error) {
	// Ensure Hybrid mode has live Enterprise entitlement before contacting Local Registry.
	if err := c.checkLocalRegistryEntitled(); err != nil {
		return 0, err
	}
	localRenewed, localErr := c.local.RenewAppSDKArtifactLeases(ctx, apps)
	cloudRenewed, cloudErr := c.cloudClone().RenewAppSDKArtifactLeases(ctx, apps)
	// Propagate failures from either Registry so callers do not silently lose Cloud lease renewals.
	return localRenewed + cloudRenewed, errors.Join(localErr, cloudErr)
}
