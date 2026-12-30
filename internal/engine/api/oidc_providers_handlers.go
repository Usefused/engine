package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/oidcverify"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

const maxOIDCProviderBodyBytes = 512 << 10

// OIDCProviderInvalidationPublisher broadcasts cross-replica JWKS cache evictions when an OIDC provider changes or is deleted.
type OIDCProviderInvalidationPublisher interface {
	Publish(ctx context.Context, providerID uuid.UUID) error
}

// OIDCProviderControlDeps bundles dependencies for OIDC provider control-plane CRUD and discovery dry-run endpoints.
type OIDCProviderControlDeps struct {
	Store     store.Store
	JWKSCache *oidcverify.JWKSCache
	Publisher OIDCProviderInvalidationPublisher
	PublicURL string
}

// OIDCProviderWriteRequest is the control-plane JSON payload for creating or updating an OIDC provider.
type OIDCProviderWriteRequest struct {
	Name               string                  `json:"name"`
	Issuer             string                  `json:"issuer"`
	JWKSURI            string                  `json:"jwks_uri,omitempty"`
	DiscoveryURI       string                  `json:"discovery_uri,omitempty"`
	Usage              store.OIDCProviderUsage `json:"usage,omitempty"`
	ExpectedAudience   string                  `json:"expected_audience,omitempty"`
	AllowedAlgs        []string                `json:"allowed_algs,omitempty"`
	NetworkPolicy      string                  `json:"network_policy,omitempty"`
	CABundlePEM        string                  `json:"ca_bundle_pem,omitempty"`
	StaticJWKS         json.RawMessage         `json:"static_jwks,omitempty"`
	MaxClockSkewSec    *int                    `json:"max_clock_skew_sec,omitempty"`
	JWKSCacheTTLSec    *int                    `json:"jwks_cache_ttl_sec,omitempty"`
	MaxAssertionTTLSec *int                    `json:"max_assertion_ttl_sec,omitempty"`
	Enabled            *bool                   `json:"enabled,omitempty"`
}

// AllowLoopbackOIDC reports whether plain HTTP loopback OIDC issuers/JWKS are permitted (development or explicit E2E opt-in ONLY).
func AllowLoopbackOIDC() bool {
	// Never permit loopback HTTP OIDC in default production mode; require explicit dev or test opt-in.
	return strings.EqualFold(strings.TrimSpace(os.Getenv("FUSED_ENV")), "development") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("FUSED_ALLOW_LOOPBACK_OIDC")), "true")
}

// CanonicalEngineIssuer resolves Engine's configured canonical public origin (never derived from untrusted Host headers).
func CanonicalEngineIssuer(ctx context.Context, configuredPublicURL string) string {
	// Prefer the middleware-injected Engine public URL configuration first.
	if resolved := strings.TrimRight(strings.TrimSpace(enginePublicURL(ctx)), "/"); resolved != "" {
		return resolved
	}
	return strings.TrimRight(strings.TrimSpace(configuredPublicURL), "/")
}

// OIDCProviderToVerifyConfig translates a persisted store.OIDCProvider into an oidcverify.ProviderConfig.
func OIDCProviderToVerifyConfig(p store.OIDCProvider) oidcverify.ProviderConfig {
	return oidcverify.ProviderConfig{
		ID:                 p.ID.String(),
		Issuer:             p.Issuer,
		JWKSURI:            p.JWKSURI,
		DiscoveryURI:       p.DiscoveryURI,
		ExpectedAudience:   p.ExpectedAudience,
		AllowedAlgs:        append([]string(nil), p.AllowedAlgs...),
		NetworkPolicy:      p.NetworkPolicy,
		CABundlePEM:        p.CABundlePEM,
		StaticJWKS:         append([]byte(nil), p.StaticJWKS...),
		MaxClockSkewSec:    p.MaxClockSkewSec,
		JWKSCacheTTLSec:    p.JWKSCacheTTLSec,
		MaxAssertionTTLSec: p.MaxAssertionTTLSec,
		AllowLoopbackHTTP:  AllowLoopbackOIDC(),
	}
}

// MountOIDCProviderControlRoutes registers control-plane mutation and SSRF-safe dry-run test routes for trusted OIDC providers.
// Control-plane OIDC provider reads live on Engine GraphQL (/engine/graphql).
func MountOIDCProviderControlRoutes(r chi.Router, deps OIDCProviderControlDeps) {
	r.Post("/v1/oidc-providers", CreateOIDCProviderHandler(deps))
	r.Put("/v1/oidc-providers/{provider_id}", UpdateOIDCProviderHandler(deps))
	r.Delete("/v1/oidc-providers/{provider_id}", DeleteOIDCProviderHandler(deps))
	r.Post("/v1/oidc-providers/{provider_id}/test", TestOIDCProviderHandler(deps))
}

// oidcProviderStoreFrom unwraps OIDCProviderStore from store.Store fail-closed.
func oidcProviderStoreFrom(s store.Store) store.OIDCProviderStore {
	repo, ok := s.(store.OIDCProviderStore)
	// Return nil fail-closed when a minimal test double does not implement OIDCProviderStore.
	if !ok {
		return nil
	}
	return repo
}

// CreateOIDCProviderHandler validates, optionally auto-discovers jwks_uri via SSRF-hardened transport, and persists an OIDC provider.
func CreateOIDCProviderHandler(deps OIDCProviderControlDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.oidc_providers.create")
		defer span.End()
		ctx = contextWithControlMutationTelemetryRecorded(ctx)

		actor, ok := accesscontrol.ActorFromContext(ctx)
		// Creating an OIDC provider requires an authenticated control-plane actor.
		if !ok {
			span.SetStatus(codes.Error, "unauthorized")
			writeControlAPIMutationError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to create an OIDC provider.", "Log in or provide a valid Fused credential.", "oidc_provider_create", "", "not_committed", "")
			return
		}
		repo := oidcProviderStoreFrom(deps.Store)
		// Fail closed when OIDC provider storage is unavailable.
		if repo == nil {
			span.SetStatus(codes.Error, "unavailable")
			writeControlAPIMutationError(w, ctx, http.StatusServiceUnavailable, "oidc_provider_store_unavailable", "OIDC provider storage is unavailable.", "Retry after Engine storage recovers.", "oidc_provider_create", "", "not_committed", "")
			return
		}

		var payload OIDCProviderWriteRequest
		// Decode strictly with unknown-field rejection and bounded 512 KiB cap (accommodating static JWKS + CA PEM).
		if err := decodeOneStrictJSON(http.MaxBytesReader(w, r.Body, maxOIDCProviderBodyBytes), &payload); err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_oidc_provider", "The OIDC provider request body is invalid.", "Provide valid JSON matching the OIDC provider schema.", "oidc_provider_create", "", "not_committed", "")
			return
		}

		provider, err := buildOIDCProviderModel(ctx, payload, nil, deps.PublicURL, optionalActorID(actor.SubjectID), deps.JWKSCache)
		if err != nil {
			writeOIDCProviderWriteError(w, ctx, span, "oidc_provider_create", err)
			return
		}

		created, err := repo.CreateOIDCProvider(ctx, provider)
		if err != nil {
			writeOIDCProviderWriteError(w, ctx, span, "oidc_provider_create", err)
			return
		}
		span.SetAttributes(attribute.String("outcome", "created"), attribute.String("oidc_provider.id", created.ID.String()))
		writeJSONStatus(w, http.StatusCreated, map[string]any{"provider": created})
	}
}

// UpdateOIDCProviderHandler updates an existing OIDC provider and evicts its cached JWKS immediately.
func UpdateOIDCProviderHandler(deps OIDCProviderControlDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.oidc_providers.update")
		defer span.End()
		ctx = contextWithControlMutationTelemetryRecorded(ctx)

		actor, ok := accesscontrol.ActorFromContext(ctx)
		if !ok {
			span.SetStatus(codes.Error, "unauthorized")
			writeControlAPIMutationError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to update an OIDC provider.", "Log in or provide a valid Fused credential.", "oidc_provider_update", "", "not_committed", "")
			return
		}
		repo := oidcProviderStoreFrom(deps.Store)
		if repo == nil {
			writeControlAPIMutationError(w, ctx, http.StatusServiceUnavailable, "oidc_provider_store_unavailable", "OIDC provider storage is unavailable.", "Retry after Engine storage recovers.", "oidc_provider_update", "", "not_committed", "")
			return
		}
		ref := strings.TrimSpace(chi.URLParam(r, "provider_id"))
		existing, err := repo.GetOIDCProvider(ctx, ref)
		if errors.Is(err, store.ErrOIDCProviderNotFound) {
			writeControlAPIMutationError(w, ctx, http.StatusNotFound, "oidc_provider_not_found", "The requested OIDC provider was not found.", "Inspect GET /v1/oidc-providers for valid provider IDs or names.", "oidc_provider_update", "", "not_committed", "")
			return
		}
		if err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "oidc_provider_update_failed", "The Engine could not load the OIDC provider.", "Retry and inspect Engine logs if the issue persists.", "oidc_provider_update", "", "not_committed", "")
			return
		}

		var payload OIDCProviderWriteRequest
		if err := decodeOneStrictJSON(http.MaxBytesReader(w, r.Body, maxOIDCProviderBodyBytes), &payload); err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_oidc_provider", "The OIDC provider update body is invalid.", "Provide valid JSON matching the OIDC provider schema.", "oidc_provider_update", "", "not_committed", "")
			return
		}

		updatedModel, err := buildOIDCProviderModel(ctx, payload, existing, deps.PublicURL, optionalActorID(actor.SubjectID), deps.JWKSCache)
		if err != nil {
			writeOIDCProviderWriteError(w, ctx, span, "oidc_provider_update", err)
			return
		}
		updatedModel.ID = existing.ID

		// Block trust-root field mutations whenever any active Grant referencing this provider touches a team-locked service
		// (including services locked after the Grant was initially created), forcing a new provider + staged OIDC binding approval.
		if store.OIDCProviderTrustRootChanged(*existing, updatedModel) {
			locked, checkErr := hasLockedGrantReferencingOIDCProvider(ctx, deps.Store, actor.AccountID, existing.ID)
			if checkErr != nil {
				writeOIDCProviderWriteError(w, ctx, span, "oidc_provider_update", checkErr)
				return
			}
			if locked {
				writeOIDCProviderWriteError(w, ctx, span, "oidc_provider_update", store.ErrOIDCProviderLockedByGrant)
				return
			}
		}

		stored, err := repo.UpdateOIDCProvider(ctx, updatedModel)
		if err != nil {
			writeOIDCProviderWriteError(w, ctx, span, "oidc_provider_update", err)
			return
		}
		// Evict cached JWKS immediately on this replica and broadcast to peer replicas so trust-root changes take effect everywhere.
		if deps.JWKSCache != nil {
			deps.JWKSCache.Invalidate(stored.ID.String())
		}
		if deps.Publisher != nil {
			if pubErr := deps.Publisher.Publish(ctx, stored.ID); pubErr != nil {
				slog.WarnContext(ctx, "OIDC provider update committed locally but peer JWKS invalidation publish failed",
					slog.String("error_code", "oidc_provider_invalidation_publish_failed"))
			}
		}
		span.SetAttributes(attribute.String("outcome", "updated"), attribute.String("oidc_provider.id", stored.ID.String()))
		writeJSONStatus(w, http.StatusOK, map[string]any{"provider": stored})
	}
}

// DeleteOIDCProviderHandler deletes an OIDC provider unless still referenced by a Grant trust binding (409 Conflict).
func DeleteOIDCProviderHandler(deps OIDCProviderControlDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.oidc_providers.delete")
		defer span.End()
		ctx = contextWithControlMutationTelemetryRecorded(ctx)

		if _, err := controlActorAccount(ctx); err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to delete an OIDC provider.", "Log in or provide a valid Fused credential.", "oidc_provider_delete", "", "not_committed", "")
			return
		}
		repo := oidcProviderStoreFrom(deps.Store)
		if repo == nil {
			writeControlAPIMutationError(w, ctx, http.StatusServiceUnavailable, "oidc_provider_store_unavailable", "OIDC provider storage is unavailable.", "Retry after Engine storage recovers.", "oidc_provider_delete", "", "not_committed", "")
			return
		}
		ref := strings.TrimSpace(chi.URLParam(r, "provider_id"))
		existing, err := repo.GetOIDCProvider(ctx, ref)
		if errors.Is(err, store.ErrOIDCProviderNotFound) {
			writeControlAPIMutationError(w, ctx, http.StatusNotFound, "oidc_provider_not_found", "The requested OIDC provider was not found.", "Refresh the OIDC provider list before retrying.", "oidc_provider_delete", "", "not_committed", "")
			return
		}
		if err != nil {
			writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "oidc_provider_delete_failed", "The Engine could not resolve the OIDC provider.", "Retry and inspect Engine logs if the issue persists.", "oidc_provider_delete", "", "not_committed", "")
			return
		}

		if err := repo.DeleteOIDCProvider(ctx, existing.ID); err != nil {
			if errors.Is(err, store.ErrOIDCProviderInUse) {
				writeControlAPIMutationError(w, ctx, http.StatusConflict, "oidc_provider_in_use", "The OIDC provider is still referenced by one or more Execution Grant bindings.", "Remove all Grant OIDC bindings referencing this provider before deleting it.", "oidc_provider_delete", "", "not_committed", "")
				return
			}
			if errors.Is(err, store.ErrOIDCProviderNotFound) {
				writeControlAPIMutationError(w, ctx, http.StatusNotFound, "oidc_provider_not_found", "The requested OIDC provider was not found.", "Refresh the OIDC provider list before retrying.", "oidc_provider_delete", "", "not_committed", "")
				return
			}
			writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "oidc_provider_delete_failed", "The Engine could not delete the OIDC provider.", "Retry and inspect Engine logs if the issue persists.", "oidc_provider_delete", "", "unknown", "")
			return
		}
		if deps.JWKSCache != nil {
			deps.JWKSCache.Invalidate(existing.ID.String())
		}
		// Broadcast peer JWKS cache eviction so replicas do not retain stale JWKS for a deleted provider.
		if deps.Publisher != nil {
			if pubErr := deps.Publisher.Publish(ctx, existing.ID); pubErr != nil {
				slog.WarnContext(ctx, "OIDC provider delete committed locally but peer JWKS invalidation publish failed",
					slog.String("error_code", "oidc_provider_invalidation_publish_failed"))
			}
		}
		span.SetAttributes(attribute.String("outcome", "deleted"))
		w.WriteHeader(http.StatusNoContent)
	}
}

// TestOIDCProviderHandler runs an SSRF-hardened JWKS/discovery verification dry-run against a configured OIDC provider.
func TestOIDCProviderHandler(deps OIDCProviderControlDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.oidc_providers.test")
		defer span.End()

		if _, err := controlActorAccount(ctx); err != nil {
			writeControlAPIError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to test an OIDC provider.", "Log in or provide a valid Fused credential.")
			return
		}
		repo := oidcProviderStoreFrom(deps.Store)
		if repo == nil {
			writeControlAPIError(w, ctx, http.StatusServiceUnavailable, "oidc_provider_store_unavailable", "OIDC provider storage is unavailable.", "Retry after Engine storage recovers.")
			return
		}
		ref := strings.TrimSpace(chi.URLParam(r, "provider_id"))
		provider, err := repo.GetOIDCProvider(ctx, ref)
		if errors.Is(err, store.ErrOIDCProviderNotFound) {
			writeControlAPIError(w, ctx, http.StatusNotFound, "oidc_provider_not_found", "The requested OIDC provider was not found.", "Inspect GET /v1/oidc-providers for valid provider IDs or names.")
			return
		}
		if err != nil {
			writeControlAPIError(w, ctx, http.StatusInternalServerError, "oidc_provider_test_failed", "The Engine could not load the OIDC provider.", "Retry and inspect Engine logs if the issue persists.")
			return
		}

		cfg := OIDCProviderToVerifyConfig(*provider)
		fetcher := oidcverify.NewJWKSFetcher()
		// Re-run OIDC discovery when a non-static provider has no jwks_uri or an explicit discovery_uri.
		if cfg.NetworkPolicy != oidcverify.NetworkPolicyStaticJWKS && cfg.JWKSURI == "" {
			discovered, discErr := fetcher.DiscoverJWKSURI(ctx, cfg)
			if discErr != nil {
				span.SetStatus(codes.Error, "discovery_failed")
				writeJSONStatus(w, http.StatusBadGateway, map[string]any{
					"ok":    false,
					"error": classifyOIDCTestError(discErr),
				})
				return
			}
			cfg.JWKSURI = discovered
		}

		res, err := fetcher.FetchJWKS(ctx, cfg)
		// Classify SSRF/redirect/size/parse errors safely without echoing internal network details.
		if err != nil {
			span.SetStatus(codes.Error, "fetch_failed")
			writeJSONStatus(w, http.StatusBadGateway, map[string]any{
				"ok":    false,
				"error": classifyOIDCTestError(err),
			})
			return
		}
		kids := make([]string, 0, len(res.KeySet.Keys))
		for _, k := range res.KeySet.Keys {
			kids = append(kids, k.KID)
		}
		span.SetAttributes(attribute.String("outcome", "ok"), attribute.Int("jwks.key_count", len(kids)))
		writeJSONStatus(w, http.StatusOK, map[string]any{
			"ok":        true,
			"issuer":    cfg.Issuer,
			"jwks_uri":  cfg.JWKSURI,
			"key_count": len(kids),
			"kids":      kids,
		})
	}
}

// buildOIDCProviderModel normalizes defaults, auto-discovers jwks_uri when omitted, and runs strict oidcverify validation.
func buildOIDCProviderModel(
	ctx context.Context,
	req OIDCProviderWriteRequest,
	existing *store.OIDCProvider,
	configuredPublicURL string,
	actorSubjectID *uuid.UUID,
	jwksCache *oidcverify.JWKSCache,
) (store.OIDCProvider, error) {
	p := store.OIDCProvider{
		Name:               strings.TrimSpace(req.Name),
		Issuer:             strings.TrimSpace(req.Issuer),
		JWKSURI:            strings.TrimSpace(req.JWKSURI),
		DiscoveryURI:       strings.TrimSpace(req.DiscoveryURI),
		Usage:              req.Usage,
		ExpectedAudience:   strings.TrimSpace(req.ExpectedAudience),
		AllowedAlgs:        req.AllowedAlgs,
		NetworkPolicy:      strings.TrimSpace(req.NetworkPolicy),
		CABundlePEM:        strings.TrimSpace(req.CABundlePEM),
		StaticJWKS:         req.StaticJWKS,
		MaxClockSkewSec:    oidcverify.DefaultMaxClockSkewSec,
		JWKSCacheTTLSec:    900,
		MaxAssertionTTLSec: oidcverify.DefaultMaxAssertionTTLSec,
		Enabled:            true,
		CreatedBySubject:   actorSubjectID,
	}

	// Preserve existing metadata for omitted optional fields during PUT updates.
	if existing != nil {
		if p.Name == "" {
			p.Name = existing.Name
		}
		if p.Issuer == "" {
			p.Issuer = existing.Issuer
		}
		if p.JWKSURI == "" && p.NetworkPolicy != oidcverify.NetworkPolicyStaticJWKS {
			p.JWKSURI = existing.JWKSURI
		}
		if p.DiscoveryURI == "" {
			p.DiscoveryURI = existing.DiscoveryURI
		}
		if p.Usage == "" {
			p.Usage = existing.Usage
		}
		if p.ExpectedAudience == "" {
			p.ExpectedAudience = existing.ExpectedAudience
		}
		if len(p.AllowedAlgs) == 0 {
			p.AllowedAlgs = existing.AllowedAlgs
		}
		if p.NetworkPolicy == "" {
			p.NetworkPolicy = existing.NetworkPolicy
		}
		if p.CABundlePEM == "" && p.NetworkPolicy == oidcverify.NetworkPolicyPinnedCAPrivate {
			p.CABundlePEM = existing.CABundlePEM
		}
		if len(p.StaticJWKS) == 0 && p.NetworkPolicy == oidcverify.NetworkPolicyStaticJWKS {
			p.StaticJWKS = existing.StaticJWKS
		}
		p.MaxClockSkewSec = existing.MaxClockSkewSec
		p.JWKSCacheTTLSec = existing.JWKSCacheTTLSec
		p.MaxAssertionTTLSec = existing.MaxAssertionTTLSec
		p.Enabled = existing.Enabled
	}

	if req.MaxClockSkewSec != nil {
		p.MaxClockSkewSec = *req.MaxClockSkewSec
	}
	if req.JWKSCacheTTLSec != nil {
		p.JWKSCacheTTLSec = *req.JWKSCacheTTLSec
	}
	if req.MaxAssertionTTLSec != nil {
		p.MaxAssertionTTLSec = *req.MaxAssertionTTLSec
	}
	if req.Enabled != nil {
		p.Enabled = *req.Enabled
	}
	if p.Usage == "" {
		p.Usage = store.OIDCProviderUsageWorkload
	}
	if p.NetworkPolicy == "" {
		p.NetworkPolicy = oidcverify.NetworkPolicyPublicOnly
	}
	if len(p.AllowedAlgs) == 0 {
		p.AllowedAlgs = oidcverify.DefaultAllowedAlgs()
	}
	// Default omitted expected_audience to Engine's canonical configured public URL (never untrusted Host headers).
	if p.ExpectedAudience == "" {
		p.ExpectedAudience = CanonicalEngineIssuer(ctx, configuredPublicURL)
	}
	if p.Name == "" || p.Issuer == "" || p.ExpectedAudience == "" {
		return store.OIDCProvider{}, fmt.Errorf("%w: name, issuer, and expected_audience (or FUSED_ENGINE_PUBLIC_URL) are required", store.ErrOIDCProviderInvalid)
	}
	// Reject multi-tenant Microsoft Entra ID issuers (/common, /organizations, /consumers) at provider creation too.
	if err := rejectMultiTenantEntraIssuer(p.Issuer); err != nil {
		return store.OIDCProvider{}, err
	}

	// Auto-discover jwks_uri via SSRF-hardened OIDC Discovery when omitted on network-backed providers.
	if p.NetworkPolicy != oidcverify.NetworkPolicyStaticJWKS && p.JWKSURI == "" {
		cfg := OIDCProviderToVerifyConfig(p)
		var discovered string
		var discErr error
		if jwksCache != nil {
			discovered, discErr = jwksCache.DiscoverJWKSURI(ctx, cfg)
		} else {
			discovered, discErr = oidcverify.DiscoverJWKSURI(ctx, cfg)
		}
		if discErr != nil {
			return store.OIDCProvider{}, fmt.Errorf("%w: OIDC discovery failed: %s", store.ErrOIDCProviderInvalid, classifyOIDCTestError(discErr))
		}
		p.JWKSURI = discovered
	}

	// Enforce full oidcverify security validation (URL rules, SSRF literal IP rules, asymmetric-only algs, CA PEM, static JWKS).
	if err := oidcverify.ValidateProviderConfig(OIDCProviderToVerifyConfig(p)); err != nil {
		return store.OIDCProvider{}, fmt.Errorf("%w: %v", store.ErrOIDCProviderInvalid, err)
	}
	return p, nil
}

// rejectMultiTenantEntraIssuer blocks login.microsoftonline.com multi-tenant issuer paths fail-closed.
func rejectMultiTenantEntraIssuer(issuer string) error {
	parsed, err := url.Parse(strings.TrimSpace(issuer))
	if err != nil {
		return nil
	}
	if !strings.EqualFold(parsed.Hostname(), "login.microsoftonline.com") {
		return nil
	}
	trimmedPath := strings.Trim(parsed.Path, "/")
	if trimmedPath == "" {
		return fmt.Errorf("%w: Microsoft Entra ID issuer must be tenant-pinned", store.ErrOIDCProviderInvalid)
	}
	first := strings.ToLower(strings.Split(trimmedPath, "/")[0])
	// Cross-tenant Entra paths would admit assertions from arbitrary Azure tenants.
	if first == "common" || first == "organizations" || first == "consumers" {
		return fmt.Errorf("%w: Microsoft Entra ID issuer must not use /%s", store.ErrOIDCProviderInvalid, first)
	}
	return nil
}

// classifyOIDCTestError maps oidcverify sentinel errors into safe secret-free operator messages.
func classifyOIDCTestError(err error) string {
	switch {
	case errors.Is(err, oidcverify.ErrBlockedAddress):
		return "target address is blocked by OIDC provider network policy"
	case errors.Is(err, oidcverify.ErrRedirectBlocked):
		return "OIDC discovery or JWKS endpoint attempted a forbidden HTTP redirect"
	case errors.Is(err, oidcverify.ErrResponseTooLarge):
		return "OIDC discovery or JWKS response exceeded the 256 KiB limit"
	case errors.Is(err, oidcverify.ErrDiscoveryMismatch):
		return "discovered OIDC issuer does not match configured issuer"
	case errors.Is(err, oidcverify.ErrInvalidProviderURL):
		return "invalid OIDC provider URL"
	case errors.Is(err, oidcverify.ErrForbiddenKeyType), errors.Is(err, oidcverify.ErrForbiddenAlgorithm):
		return "JWKS contains a forbidden symmetric key or disallowed algorithm"
	case errors.Is(err, oidcverify.ErrInvalidJWKS), errors.Is(err, oidcverify.ErrInvalidJWK):
		return "JWKS document is malformed or contains weak keys"
	case errors.Is(err, oidcverify.ErrInvalidCABundle):
		return "CA bundle PEM is invalid"
	default:
		return "OIDC metadata or JWKS fetch failed"
	}
}

// hasLockedGrantReferencingOIDCProvider reports whether any non-revoked Execution Grant referencing providerID
// currently touches a team-locked workspace service (either via recorded service approvals or live transitive dependencies).
func hasLockedGrantReferencingOIDCProvider(ctx context.Context, s store.Store, accountID, providerID uuid.UUID) (bool, error) {
	grantStore := executionGrantStoreFrom(s)
	// Skip cross-grant inspection only on minimal test doubles that omit ExecutionGrantStore.
	if grantStore == nil {
		return false, nil
	}
	grants, err := grantStore.ListExecutionGrants(ctx, store.ExecutionGrantListFilter{IncludeAll: true, Limit: 1000})
	if err != nil {
		return false, err
	}
	ownerStore := workspaceServiceOwnerRepo(s)
	resolver := sandbox.NewFlatCatalogResolver(s, accountID)
	for _, grant := range grants {
		// Ignore terminally revoked Grants because they can no longer mint tokens.
		if grant.ApprovalStatus == store.ExecutionGrantRevoked || grant.RevokedAt != nil {
			continue
		}
		referenced := false
		for _, b := range grant.OIDCBindings {
			if b.OIDCProviderID == providerID || (b.ActorProviderID != nil && *b.ActorProviderID == providerID) {
				referenced = true
				break
			}
		}
		if !referenced {
			continue
		}
		// Pending approval or any recorded non-revoked service approval proves locked-service governance applies.
		if grant.ApprovalStatus == store.ExecutionGrantPendingApproval {
			return true, nil
		}
		for _, a := range grant.Approvals {
			if a.Status != store.GrantServiceApprovalRevoked {
				return true, nil
			}
		}
		// Also resolve live direct + transitive dependencies so services locked AFTER Grant creation are still protected.
		if ownerStore == nil {
			continue
		}
		depRes, depErr := resolver.ResolveTokenServiceDependencies(ctx, sandbox.TokenServiceDependencyInput{
			AllowedOperations: grant.AllowedOperations,
			AllowedEvents:     grant.AllowedEvents,
			VersionPins:       grant.VersionPins,
		})
		if depErr != nil {
			// Fail closed if dependency resolution errors while evaluating a trust-root mutation on a referenced Grant.
			return true, nil
		}
		// Team-owned Capability Apps also govern the Grant and must block trust-root mutation on the referenced provider.
		for _, appDep := range depRes.Apps {
			if appDep.OwnerTeamID != nil && *appDep.OwnerTeamID != uuid.Nil {
				return true, nil
			}
		}
		if len(depRes.Services) == 0 {
			continue
		}
		serviceIDs := make([]uuid.UUID, 0, len(depRes.Services))
		for _, svc := range depRes.Services {
			serviceIDs = append(serviceIDs, svc.ServiceID)
		}
		owners, ownerErr := ownerStore.GetWorkspaceServiceOwners(ctx, serviceIDs)
		if ownerErr != nil {
			return false, ownerErr
		}
		for _, owner := range owners {
			if owner.OwnerTeamID != nil && *owner.OwnerTeamID != uuid.Nil {
				return true, nil
			}
		}
	}
	return false, nil
}

// writeOIDCProviderWriteError maps domain validation and conflict errors to safe HTTP status responses.
func writeOIDCProviderWriteError(w http.ResponseWriter, ctx context.Context, span interface{ SetStatus(codes.Code, string) }, op string, err error) {
	if errors.Is(err, store.ErrOIDCProviderLockedByGrant) {
		span.SetStatus(codes.Error, "locked_by_grant")
		writeControlAPIMutationError(w, ctx, http.StatusConflict, "oidc_provider_locked_by_grant", "Cannot modify trust-root fields on an OIDC provider referenced by an Execution Grant that touches a team-locked service.", "Create a new OIDC provider and attach it via POST /v1/grants/{id}/oidc-bindings so owning teams review the new trust root.", op, "", "not_committed", "")
		return
	}
	if errors.Is(err, store.ErrOIDCProviderConflict) {
		span.SetStatus(codes.Error, "conflict")
		writeControlAPIMutationError(w, ctx, http.StatusConflict, "oidc_provider_conflict", "An OIDC provider with that name or issuer already exists.", "Use a unique provider name and issuer URL.", op, "", "not_committed", "")
		return
	}
	if errors.Is(err, store.ErrOIDCProviderInvalid) {
		span.SetStatus(codes.Error, "invalid")
		writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_oidc_provider", err.Error(), "Verify issuer, expected_audience, asymmetric allowed_algs, and network_policy settings.", op, "", "not_committed", "")
		return
	}
	span.SetStatus(codes.Error, "failed")
	slog.ErrorContext(ctx, "failed to write OIDC provider", slog.String("error_code", op+"_failed"))
	writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, op+"_failed", "The Engine could not save the OIDC provider.", "Retry and inspect Engine logs if the issue persists.", op, "", "unknown", "")
}
