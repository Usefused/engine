package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/apptokeninvalidation"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

const maxSigningKeyBodyBytes = 16 << 10

// SigningKeyCacheInvalidator evicts cached minted JWTs verified under a compromised signing key kid.
type SigningKeyCacheInvalidator interface {
	InvalidateSigningKey(kid string) int
}

// SigningKeyControlDeps bundles dependencies for Engine signing key rotation and emergency revocation endpoints.
type SigningKeyControlDeps struct {
	Store       store.Store
	KeyRing     *auth.SigningKeyRing
	Invalidator SigningKeyCacheInvalidator
	Publisher   *apptokeninvalidation.SigningKeyPublisher
}

// MountPublicDiscoveryJWKSRoutes mounts the public RFC 7517 Ed25519 JWKS endpoint at GET /.well-known/jwks.json.
func MountPublicDiscoveryJWKSRoutes(r chi.Router, keyRing *auth.SigningKeyRing) {
	// Skip mounting only if router itself is nil.
	if r == nil {
		return
	}
	r.Get("/.well-known/jwks.json", PublicJWKSHandler(keyRing))
}

// PublicJWKSHandler serves Engine's active and retiring Ed25519 public verification keys in RFC 7517 JWKS format.
func PublicJWKSHandler(keyRing *auth.SigningKeyRing) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		payload, err := keyRing.PublicJWKSJSON()
		// Fail closed without exposing internal details if JSON marshaling unexpectedly fails.
		if err != nil {
			writeRuntimeTokenError(w, http.StatusServiceUnavailable, "jwks_unavailable", "Signing key JWKS is temporarily unavailable.")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}
}

// MountSigningKeyControlRoutes registers control-plane mutation routes for rotating and revoking Engine signing keys.
// Signing key listing lives on Engine GraphQL (/engine/graphql).
func MountSigningKeyControlRoutes(r chi.Router, deps SigningKeyControlDeps) {
	r.Post("/v1/signing-keys/rotate", RotateSigningKeyHandler(deps))
	r.Delete("/v1/signing-keys/{kid}", RevokeSigningKeyHandler(deps))
}

// signingKeyStoreFrom unwraps the additive SigningKeyStore interface from store.Store fail-closed.
func signingKeyStoreFrom(s store.Store) store.SigningKeyStore {
	repo, ok := s.(store.SigningKeyStore)
	// Return nil fail-closed when a minimal test store does not implement SigningKeyStore.
	if !ok {
		return nil
	}
	return repo
}

// RotateSigningKeyHandler rotates Engine's active Ed25519 signing key cleanly with zero downtime.
func RotateSigningKeyHandler(deps SigningKeyControlDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.signing_keys.rotate")
		defer span.End()
		ctx = contextWithControlMutationTelemetryRecorded(ctx)

		// Rotating signing keys requires an authenticated control-plane actor.
		if _, err := controlActorAccount(ctx); err != nil {
			span.SetStatus(codes.Error, "unauthorized")
			writeControlAPIMutationError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to rotate signing keys.", "Log in or provide a valid Fused credential.", "signing_key_rotate", "", "not_committed", "")
			return
		}
		repo := signingKeyStoreFrom(deps.Store)
		// Fail closed when signing-key storage is unavailable.
		if repo == nil {
			span.SetStatus(codes.Error, "unavailable")
			writeControlAPIMutationError(w, ctx, http.StatusServiceUnavailable, "signing_key_store_unavailable", "Signing key storage is unavailable.", "Retry after Engine storage recovers.", "signing_key_rotate", "", "not_committed", "")
			return
		}

		retireDuration := 2 * time.Hour
		var body struct {
			RetireAfterSec *int `json:"retire_after_sec,omitempty"`
		}
		// Allow an empty body (default 2h overlap) or a strict bounded JSON object with retire_after_sec.
		if r.Body != nil {
			raw, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSigningKeyBodyBytes))
			if readErr != nil {
				writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_signing_key_rotate_request", "The rotation request body could not be read.", "Provide an empty body or JSON with positive retire_after_sec.", "signing_key_rotate", "", "not_committed", "")
				return
			}
			if len(strings.TrimSpace(string(raw))) > 0 {
				if err := decodeOneStrictJSON(strings.NewReader(string(raw)), &body); err != nil {
					writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_signing_key_rotate_request", "The rotation request JSON is invalid.", "Provide optional retire_after_sec between 60 and 86400.", "signing_key_rotate", "", "not_committed", "")
					return
				}
				// Enforce safe retire window bounds [60s, 86400s] when explicitly supplied.
				if body.RetireAfterSec != nil {
					if *body.RetireAfterSec < 60 || *body.RetireAfterSec > 86400 {
						writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_signing_key_rotate_request", "retire_after_sec must be between 60 and 86400 seconds.", "Use a retire window within [60, 86400].", "signing_key_rotate", "", "not_committed", "")
						return
					}
					retireDuration = time.Duration(*body.RetireAfterSec) * time.Second
				}
			}
		}

		created, err := repo.RotateSigningKey(ctx, retireDuration)
		if err != nil {
			span.SetStatus(codes.Error, "failed")
			slog.ErrorContext(ctx, "failed to rotate signing key", slog.String("error_code", "signing_key_rotate_failed"))
			writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "signing_key_rotate_failed", "The Engine could not rotate the signing key.", "Verify FUSED_ENCRYPTION_KEY and retry.", "signing_key_rotate", "", "unknown", "")
			return
		}

		// Reload this replica's in-memory signing ring synchronously before returning HTTP 200.
		if deps.KeyRing != nil {
			if reloadErr := deps.KeyRing.Reload(ctx); reloadErr != nil {
				slog.WarnContext(ctx, "Signing key rotated in Postgres but local ring reload failed", slog.String("error_code", "signing_key_reload_failed"))
			}
		}
		// Notify peer Engine replicas over JetStream so new tokens verify immediately cluster-wide.
		if deps.Publisher != nil {
			_ = deps.Publisher.Publish(ctx, created.KID, false)
		}
		span.SetAttributes(attribute.String("outcome", "rotated"), attribute.String("signing_key.kid", created.KID))
		writeJSONStatus(w, http.StatusOK, map[string]any{"signing_key": created})
	}
}

// RevokeSigningKeyHandler immediately revokes a compromised signing key, evicts cached JWTs, reloads the ring, and notifies peer replicas.
func RevokeSigningKeyHandler(deps SigningKeyControlDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.signing_keys.revoke")
		defer span.End()
		ctx = contextWithControlMutationTelemetryRecorded(ctx)

		// Emergency signing key revocation requires an authenticated control-plane actor.
		if _, err := controlActorAccount(ctx); err != nil {
			span.SetStatus(codes.Error, "unauthorized")
			writeControlAPIMutationError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to revoke a signing key.", "Log in or provide a valid Fused credential.", "signing_key_revoke", "", "not_committed", "")
			return
		}
		repo := signingKeyStoreFrom(deps.Store)
		// Fail closed when signing-key storage is unavailable.
		if repo == nil {
			span.SetStatus(codes.Error, "unavailable")
			writeControlAPIMutationError(w, ctx, http.StatusServiceUnavailable, "signing_key_store_unavailable", "Signing key storage is unavailable.", "Retry after Engine storage recovers.", "signing_key_revoke", "", "not_committed", "")
			return
		}
		kid := strings.TrimSpace(chi.URLParam(r, "kid"))
		// Require a non-empty kid path parameter.
		if kid == "" {
			writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_signing_key_id", "A signing key ID (kid) is required.", "Use a kid returned by GET /v1/signing-keys.", "signing_key_revoke", "", "not_committed", "")
			return
		}

		revoked, err := repo.RevokeSigningKey(ctx, kid)
		if errors.Is(err, store.ErrSigningKeyNotFound) {
			writeControlAPIMutationError(w, ctx, http.StatusNotFound, "signing_key_not_found", "The requested signing key was not found.", "Inspect GET /v1/signing-keys for valid key IDs.", "signing_key_revoke", "", "not_committed", "")
			return
		}
		if err != nil {
			span.SetStatus(codes.Error, "failed")
			slog.ErrorContext(ctx, "failed to revoke signing key", slog.String("error_code", "signing_key_revoke_failed"))
			writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "signing_key_revoke_failed", "The Engine could not revoke the signing key.", "Retry and inspect Engine logs if the issue persists.", "signing_key_revoke", "", "unknown", "")
			return
		}

		// Synchronously drop the revoked key from this replica's memory, evict cached JWTs, and load the replacement active key.
		if deps.KeyRing != nil {
			deps.KeyRing.RevokeLocalKey(revoked.KID)
			_ = deps.KeyRing.Reload(ctx)
		}
		if deps.Invalidator != nil {
			deps.Invalidator.InvalidateSigningKey(revoked.KID)
		}
		// Broadcast emergency compromise revocation to peer Engine replicas immediately.
		if deps.Publisher != nil {
			_ = deps.Publisher.Publish(ctx, revoked.KID, true)
		}

		span.SetAttributes(attribute.String("outcome", "revoked"), attribute.String("signing_key.kid", revoked.KID))
		writeJSONStatus(w, http.StatusOK, map[string]any{"signing_key": revoked})
	}
}

// decodeStrictEmptyOrJSON decodes optional JSON bodies safely without allowing unknown fields.
func decodeStrictEmptyOrJSON(r io.Reader, dst any) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("trailing JSON data")
	}
	return nil
}

// HandleSigningKeyPeerUpdate processes a JetStream SigningKeyUpdatedEvent on peer Engine replicas.
func HandleSigningKeyPeerUpdate(ctx context.Context, keyRing *auth.SigningKeyRing, inv SigningKeyCacheInvalidator, event apptokeninvalidation.SigningKeyUpdatedEvent) {
	// On emergency compromise revocation, immediately remove the key from local memory and evict cached JWTs before reloading.
	if event.Revoked {
		if keyRing != nil {
			keyRing.RevokeLocalKey(event.KID)
		}
		if inv != nil {
			inv.InvalidateSigningKey(event.KID)
		}
	}
	// Reload the updated active/retiring verification key set from PostgreSQL.
	if keyRing != nil {
		if err := keyRing.Reload(ctx); err != nil {
			slog.WarnContext(ctx, "Failed to reload signing key ring after peer notification",
				slog.String("error_code", "signing_key_peer_reload_failed"))
		}
	}
}
