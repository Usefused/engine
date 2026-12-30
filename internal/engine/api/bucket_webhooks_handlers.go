package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/Usefused/engine/internal/shared/secretref"
	"github.com/Usefused/engine/internal/shared/signaturepolicy"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	maxBucketWebhookBodyBytes = 1 << 20
	maxBucketWebhookSlugBytes = 128
)

// BucketWebhookUpsertRequest is the strict control-plane payload for registering or updating
// one bucket-owned named webhook without ever accepting literal signing secret values.
type BucketWebhookUpsertRequest struct {
	ServiceID           uuid.UUID               `json:"service_id"`
	ServiceVersionID    uuid.UUID               `json:"service_version_id"`
	Name                string                  `json:"name,omitempty"`
	Slug                string                  `json:"slug,omitempty"`
	AuthType            string                  `json:"auth_type,omitempty"`
	AuthLocation        string                  `json:"auth_location,omitempty"`
	AuthKeyName         string                  `json:"auth_key_name,omitempty"`
	SignatureHeader     string                  `json:"signature_header,omitempty"`
	VerificationHeaders []string                `json:"verification_headers,omitempty"`
	EventExtractionPath string                  `json:"event_extraction_path,omitempty"`
	SignaturePolicy     *signaturepolicy.Config `json:"signature_policy,omitempty"`
	CallbackURL         string                  `json:"callback_url,omitempty"`
	SecretRef           string                  `json:"secret_ref,omitempty"`
	OwningConfigKey     string                  `json:"owning_config_key,omitempty"`
}

// BucketWebhookResponse is the secret-free wire projection for a bucket-owned webhook registration.
// SecretRef is always a symbolic ${bucket...secret...} pointer validated on write, never secret material.
type BucketWebhookResponse struct {
	ID                  uuid.UUID               `json:"id"`
	BucketID            uuid.UUID               `json:"bucket_id"`
	ServiceID           uuid.UUID               `json:"service_id"`
	ServiceVersionID    uuid.UUID               `json:"service_version_id"`
	Name                string                  `json:"name"`
	Slug                string                  `json:"slug"`
	AuthType            string                  `json:"auth_type"`
	AuthLocation        string                  `json:"auth_location"`
	AuthKeyName         string                  `json:"auth_key_name"`
	SignatureHeader     string                  `json:"signature_header"`
	VerificationHeaders []string                `json:"verification_headers"`
	EventExtractionPath string                  `json:"event_extraction_path"`
	SignaturePolicy     *signaturepolicy.Config `json:"signature_policy,omitempty"`
	CallbackURL         string                  `json:"callback_url"`
	SecretRef           string                  `json:"secret_ref"`
	OwningConfigKey     string                  `json:"owning_config_key"`
	CreatedAt           time.Time               `json:"created_at"`
	UpdatedAt           time.Time               `json:"updated_at"`
}

// MountBucketWebhookControlRoutes registers control-plane CRUD routes for bucket-owned webhooks.
func MountBucketWebhookControlRoutes(r chi.Router, s store.Store) {
	r.Post("/v1/buckets/{bucket_id}/webhooks", UpsertBucketWebhookHandler(s))
	r.Get("/v1/buckets/{bucket_id}/webhooks", ListBucketWebhooksHandler(s))
	r.Delete("/v1/buckets/{bucket_id}/webhooks/{webhook_id}", DeleteBucketWebhookHandler(s))
}

// bucketWebhookRepo unwraps the segregated BucketWebhookStore capability fail-closed.
func bucketWebhookRepo(s store.Store) store.BucketWebhookRepository {
	provider, ok := s.(store.BucketWebhookStore)
	// Refuse operations when the configured store does not support bucket-owned webhooks.
	if !ok {
		return nil
	}
	return provider.BucketWebhooks()
}

// UpsertBucketWebhookHandler registers or updates one named webhook inside {bucket_id}
// while enforcing per-row owning_config_key isolation and symbolic secret references.
func UpsertBucketWebhookHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.bucket_webhooks.upsert")
		defer span.End()
		ctx = contextWithControlMutationTelemetryRecorded(ctx)

		// Managing bucket webhooks requires an authenticated control-plane actor.
		if _, err := controlActorAccount(ctx); err != nil {
			recordBucketWebhookSpanOutcome(span, "unauthorized")
			writeControlAPIMutationError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to manage bucket webhooks.", "Log in or provide a valid Fused credential.", "bucket_webhook_upsert", "", "not_committed", "")
			return
		}
		repo := bucketWebhookRepo(s)
		// Fail closed when bucket webhook storage is unavailable.
		if repo == nil {
			recordBucketWebhookSpanOutcome(span, "unavailable")
			writeControlAPIMutationError(w, ctx, http.StatusServiceUnavailable, "bucket_webhook_store_unavailable", "Bucket webhook storage is unavailable.", "Retry after Engine storage recovers.", "bucket_webhook_upsert", "", "not_committed", "")
			return
		}
		bucketID, err := uuid.Parse(chi.URLParam(r, "bucket_id"))
		// Require an exact non-nil bucket UUID in the route path.
		if err != nil || bucketID == uuid.Nil {
			recordBucketWebhookSpanOutcome(span, "invalid")
			writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_bucket_id", "The bucket ID is not a valid UUID.", "Use a bucket ID returned by GET /v1/buckets.", "bucket_webhook_upsert", "", "not_committed", "")
			return
		}

		var payload BucketWebhookUpsertRequest
		// Strictly decode one bounded JSON payload so unknown fields such as literal secrets are rejected.
		if err := decodeOneStrictJSON(http.MaxBytesReader(w, r.Body, maxBucketWebhookBodyBytes), &payload); err != nil {
			recordBucketWebhookSpanOutcome(span, "invalid")
			writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_bucket_webhook_request", "The bucket webhook request body is invalid.", "Check the webhook fields, secret_ref syntax, and signature_policy, then retry.", "bucket_webhook_upsert", "", "not_committed", "")
			return
		}

		model, err := buildBucketWebhookModel(bucketID, payload)
		// Reject invalid names, slugs, secret references, or policies before touching persistence.
		if err != nil {
			recordBucketWebhookSpanOutcome(span, "invalid")
			writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_bucket_webhook", "One or more bucket webhook fields failed validation.", "Use a lowercase slug name, symbolic ${bucket...secret...} reference, and valid HTTP(S) callback_url.", "bucket_webhook_upsert", "", "not_committed", "")
			return
		}

		stored, err := repo.UpsertBucketWebhook(ctx, model)
		// Translate ownership conflicts, missing buckets, and slug collisions without leaking secrets or SQL.
		if err != nil {
			writeBucketWebhookUpsertError(w, ctx, span, err)
			return
		}

		span.SetAttributes(attribute.String("outcome", "upserted"))
		writeJSONStatus(w, http.StatusOK, projectBucketWebhookResponse(*stored))
	}
}

// ListBucketWebhooksHandler returns all secret-free named webhooks owned by {bucket_id}.
func ListBucketWebhooksHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		// Listing bucket webhooks requires an authenticated control-plane actor.
		if _, err := controlActorAccount(ctx); err != nil {
			writeControlAPIError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to list bucket webhooks.", "Log in or provide a valid Fused credential.")
			return
		}
		repo := bucketWebhookRepo(s)
		// Fail closed when bucket webhook storage is unavailable.
		if repo == nil {
			writeControlAPIError(w, ctx, http.StatusServiceUnavailable, "bucket_webhook_store_unavailable", "Bucket webhook storage is unavailable.", "Retry after Engine storage recovers.")
			return
		}
		bucketID, err := uuid.Parse(chi.URLParam(r, "bucket_id"))
		// Reject malformed or nil bucket UUID path parameters.
		if err != nil || bucketID == uuid.Nil {
			writeControlAPIError(w, ctx, http.StatusBadRequest, "invalid_bucket_id", "The bucket ID is not a valid UUID.", "Use a bucket ID returned by GET /v1/buckets.")
			return
		}

		webhooks, err := repo.ListBucketWebhooks(ctx, bucketID)
		// Return 404 if the bucket does not exist and opaque 500 on unexpected storage errors.
		if errors.Is(err, store.ErrBucketNotFound) {
			writeControlAPIError(w, ctx, http.StatusNotFound, "bucket_not_found", "The requested bucket was not found.", "Verify the bucket ID and retry.")
			return
		}
		// Log only a static error code on unexpected list failures to avoid leaking database details.
		if err != nil {
			slog.ErrorContext(ctx, "failed to list bucket webhooks", slog.String("error_code", "bucket_webhook_list_failed"))
			writeControlAPIError(w, ctx, http.StatusInternalServerError, "bucket_webhook_list_failed", "The Engine could not list bucket webhooks.", "Retry and inspect Engine logs if the issue persists.")
			return
		}
		out := make([]BucketWebhookResponse, len(webhooks))
		for i, hook := range webhooks {
			out[i] = projectBucketWebhookResponse(hook)
		}
		writeJSON(w, map[string]any{"webhooks": out})
	}
}

// DeleteBucketWebhookHandler removes one bucket webhook strictly when its owning_config_key matches
// and no decoupled triggers reference it.
func DeleteBucketWebhookHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.bucket_webhooks.delete")
		defer span.End()
		ctx = contextWithControlMutationTelemetryRecorded(ctx)

		// Deleting a bucket webhook requires an authenticated control-plane actor.
		if _, err := controlActorAccount(ctx); err != nil {
			recordBucketWebhookSpanOutcome(span, "unauthorized")
			writeControlAPIMutationError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to delete a bucket webhook.", "Log in or provide a valid Fused credential.", "bucket_webhook_delete", "", "not_committed", "")
			return
		}
		repo := bucketWebhookRepo(s)
		// Fail closed when bucket webhook storage is unavailable.
		if repo == nil {
			recordBucketWebhookSpanOutcome(span, "unavailable")
			writeControlAPIMutationError(w, ctx, http.StatusServiceUnavailable, "bucket_webhook_store_unavailable", "Bucket webhook storage is unavailable.", "Retry after Engine storage recovers.", "bucket_webhook_delete", "", "not_committed", "")
			return
		}
		bucketID, err := uuid.Parse(chi.URLParam(r, "bucket_id"))
		// Require a valid non-nil bucket UUID.
		if err != nil || bucketID == uuid.Nil {
			recordBucketWebhookSpanOutcome(span, "invalid")
			writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_bucket_id", "The bucket ID is not a valid UUID.", "Use a bucket ID returned by GET /v1/buckets.", "bucket_webhook_delete", "", "not_committed", "")
			return
		}
		webhookID, err := uuid.Parse(chi.URLParam(r, "webhook_id"))
		// Require a valid non-nil webhook UUID.
		if err != nil || webhookID == uuid.Nil {
			recordBucketWebhookSpanOutcome(span, "invalid")
			writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_webhook_id", "The bucket webhook ID is not a valid UUID.", "Use a webhook ID returned by GET /v1/buckets/{bucket_id}/webhooks.", "bucket_webhook_delete", "", "not_committed", "")
			return
		}
		owningConfigKey := strings.TrimSpace(r.URL.Query().Get("owning_config_key"))
		// Reject control characters in the optional ownership selector.
		if hasASCIIControlBytes(owningConfigKey) {
			recordBucketWebhookSpanOutcome(span, "invalid")
			writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_owning_config_key", "The owning_config_key query parameter is invalid.", "Provide a plain config key without control characters.", "bucket_webhook_delete", "", "not_committed", "")
			return
		}

		// Delegate deletion errors to the safe status/commit-state mapper.
		if err := repo.DeleteBucketWebhook(ctx, bucketID, webhookID, owningConfigKey); err != nil {
			writeBucketWebhookDeleteError(w, ctx, span, err)
			return
		}
		span.SetAttributes(attribute.String("outcome", "deleted"))
		w.WriteHeader(http.StatusNoContent)
	}
}

// buildBucketWebhookModel validates every request field fail-closed before calling the store.
func buildBucketWebhookModel(bucketID uuid.UUID, payload BucketWebhookUpsertRequest) (store.BucketWebhook, error) {
	// Require concrete non-nil service and service version UUIDs.
	if payload.ServiceID == uuid.Nil || payload.ServiceVersionID == uuid.Nil {
		return store.BucketWebhook{}, store.ErrBucketWebhookInvalid
	}
	name, err := messaging.NormalizeBucketWebhookName(payload.Name)
	// Reject webhook names containing dots, wildcards, or spaces that break NATS isolation.
	if err != nil {
		return store.BucketWebhook{}, store.ErrBucketWebhookInvalid
	}
	// Validate optional caller-supplied ingress slug strictly as URL-path-safe ASCII.
	if payload.Slug != "" && !isValidWebhookSlugInput(payload.Slug) {
		return store.BucketWebhook{}, store.ErrBucketWebhookInvalid
	}
	// Reject control characters across protocol snapshot strings, secret_ref, and verification header names before trimming.
	if err := validateBucketWebhookTextFields(payload); err != nil {
		return store.BucketWebhook{}, err
	}
	// Reject literal secret values in secret_ref; only symbolic ${bucket...secret...} pointers are allowed.
	secretRef := strings.TrimSpace(payload.SecretRef)
	if secretRef != "" {
		parsedRef, parseErr := secretref.Parse(secretRef)
		// Reject raw signing secrets and non-secret env references without echoing input back.
		if parseErr != nil || parsedRef.Kind != secretref.KindSecret {
			return store.BucketWebhook{}, store.ErrBucketWebhookInvalid
		}
	}
	// Validate optional structured signature policy completely before persistence.
	if payload.SignaturePolicy != nil {
		// Enforce bounded signature policy schema rules before touching persistence.
		if err := signaturepolicy.Validate(payload.SignaturePolicy); err != nil {
			return store.BucketWebhook{}, store.ErrBucketWebhookInvalid
		}
	}
	return store.BucketWebhook{
		BucketID:            bucketID,
		ServiceID:           payload.ServiceID,
		ServiceVersionID:    payload.ServiceVersionID,
		Name:                name,
		Slug:                payload.Slug,
		AuthType:            strings.TrimSpace(payload.AuthType),
		AuthLocation:        strings.TrimSpace(payload.AuthLocation),
		AuthKeyName:         strings.TrimSpace(payload.AuthKeyName),
		SignatureHeader:     strings.TrimSpace(payload.SignatureHeader),
		VerificationHeaders: nonNilSlice(payload.VerificationHeaders),
		EventExtractionPath: strings.TrimSpace(payload.EventExtractionPath),
		SignaturePolicy:     payload.SignaturePolicy,
		CallbackURL:         strings.TrimSpace(payload.CallbackURL),
		SecretRef:           secretRef,
		OwningConfigKey:     strings.TrimSpace(payload.OwningConfigKey),
	}, nil
}

// validateBucketWebhookTextFields rejects control bytes, blank headers, and unsafe callback URLs.
func validateBucketWebhookTextFields(payload BucketWebhookUpsertRequest) error {
	for _, field := range []string{
		payload.AuthType, payload.AuthLocation, payload.AuthKeyName,
		payload.SignatureHeader, payload.EventExtractionPath, payload.SecretRef, payload.OwningConfigKey,
	} {
		// Control characters could inject HTTP/SSE headers, corrupt secret lookups, or break audit logs.
		if hasASCIIControlBytes(field) {
			return store.ErrBucketWebhookInvalid
		}
	}
	for _, header := range payload.VerificationHeaders {
		// Verification header names must be non-blank and free of CR/LF/NUL bytes.
		if strings.TrimSpace(header) == "" || hasASCIIControlBytes(header) {
			return store.ErrBucketWebhookInvalid
		}
	}
	// Validate optional callback_url strictly as HTTP(S) without embedded credentials.
	if rawURL := strings.TrimSpace(payload.CallbackURL); rawURL != "" {
		parsedURL, err := url.Parse(rawURL)
		if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" || parsedURL.User != nil {
			return store.ErrBucketWebhookInvalid
		}
	}
	return nil
}

// isValidWebhookSlugInput checks that an optional explicit ingress slug is bounded and URL-path-safe.
func isValidWebhookSlugInput(slug string) bool {
	// Reject oversized slugs or slugs containing non-URL-safe bytes.
	if len(slug) == 0 || len(slug) > maxBucketWebhookSlugBytes {
		return false
	}
	for i := 0; i < len(slug); i++ {
		c := slug[i]
		// Allow only ASCII alphanumerics, '-', and '_' so ingress paths stay unambiguous.
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// hasASCIIControlBytes reports whether s contains ASCII control characters (< 0x20 or 0x7f).
func hasASCIIControlBytes(s string) bool {
	for i := 0; i < len(s); i++ {
		// Reject CR, LF, NUL, and any other ASCII control byte.
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// projectBucketWebhookResponse builds a clean secret-free response DTO for one bucket webhook.
func projectBucketWebhookResponse(hook store.BucketWebhook) BucketWebhookResponse {
	return BucketWebhookResponse{
		ID:                  hook.ID,
		BucketID:            hook.BucketID,
		ServiceID:           hook.ServiceID,
		ServiceVersionID:    hook.ServiceVersionID,
		Name:                hook.Name,
		Slug:                hook.Slug,
		AuthType:            hook.AuthType,
		AuthLocation:        hook.AuthLocation,
		AuthKeyName:         hook.AuthKeyName,
		SignatureHeader:     hook.SignatureHeader,
		VerificationHeaders: nonNilSlice(hook.VerificationHeaders),
		EventExtractionPath: hook.EventExtractionPath,
		SignaturePolicy:     hook.SignaturePolicy,
		CallbackURL:         hook.CallbackURL,
		SecretRef:           hook.SecretRef,
		OwningConfigKey:     hook.OwningConfigKey,
		CreatedAt:           hook.CreatedAt,
		UpdatedAt:           hook.UpdatedAt,
	}
}

// writeBucketWebhookUpsertError maps store upsert errors onto safe control-plane responses.
func writeBucketWebhookUpsertError(w http.ResponseWriter, ctx context.Context, span trace.Span, err error) {
	// Classify domain conflicts and missing references without reflecting request secrets or SQL internals.
	switch {
	case errors.Is(err, store.ErrBucketNotFound):
		recordBucketWebhookSpanOutcome(span, "not_found")
		writeControlAPIMutationError(w, ctx, http.StatusNotFound, "bucket_not_found", "The target bucket was not found.", "Verify bucket_id against GET /v1/buckets and retry.", "bucket_webhook_upsert", "", "not_committed", "")
	case errors.Is(err, store.ErrBucketWebhookOwnerConflict):
		recordBucketWebhookSpanOutcome(span, "owner_conflict")
		writeControlAPIMutationError(w, ctx, http.StatusConflict, "bucket_webhook_owner_conflict", "Another configuration already owns this named webhook in the bucket.", "Use a distinct webhook name or reconcile through the owning configuration.", "bucket_webhook_upsert", "", "not_committed", "")
	case errors.Is(err, store.ErrBucketWebhookSlugConflict):
		recordBucketWebhookSpanOutcome(span, "slug_conflict")
		writeControlAPIMutationError(w, ctx, http.StatusConflict, "bucket_webhook_slug_conflict", "The requested webhook ingress slug is already in use.", "Omit slug to auto-generate one or provide a unique slug.", "bucket_webhook_upsert", "", "not_committed", "")
	case errors.Is(err, store.ErrBucketWebhookInvalid):
		recordBucketWebhookSpanOutcome(span, "invalid")
		writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_bucket_webhook", "The bucket webhook definition is invalid.", "Check webhook name, secret_ref, and verification settings, then retry.", "bucket_webhook_upsert", "", "not_committed", "")
	default:
		recordBucketWebhookSpanOutcome(span, "failed")
		slog.ErrorContext(ctx, "failed to upsert bucket webhook", slog.String("error_code", "bucket_webhook_upsert_failed"))
		writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "bucket_webhook_upsert_failed", "The Engine could not save the bucket webhook.", "Inspect GET /v1/buckets/{bucket_id}/webhooks before retrying.", "bucket_webhook_upsert", "", "unknown", "")
	}
}

// writeBucketWebhookDeleteError maps store delete errors onto safe control-plane responses.
func writeBucketWebhookDeleteError(w http.ResponseWriter, ctx context.Context, span trace.Span, err error) {
	// Separate absent webhooks (404), ownership or trigger-reference conflicts (409), and storage errors (500).
	switch {
	case errors.Is(err, store.ErrBucketWebhookNotFound):
		recordBucketWebhookSpanOutcome(span, "not_found")
		writeControlAPIMutationError(w, ctx, http.StatusNotFound, "bucket_webhook_not_found", "The requested bucket webhook was not found.", "Refresh GET /v1/buckets/{bucket_id}/webhooks and verify the webhook ID.", "bucket_webhook_delete", "", "not_committed", "")
	case errors.Is(err, store.ErrBucketWebhookOwnerConflict):
		recordBucketWebhookSpanOutcome(span, "owner_conflict")
		writeControlAPIMutationError(w, ctx, http.StatusConflict, "bucket_webhook_owner_conflict", "This bucket webhook is owned by another configuration and cannot be deleted.", "Delete or prune the webhook through its owning configuration.", "bucket_webhook_delete", "", "not_committed", "")
	case errors.Is(err, store.ErrBucketWebhookInUse):
		recordBucketWebhookSpanOutcome(span, "in_use")
		writeControlAPIMutationError(w, ctx, http.StatusConflict, "bucket_webhook_in_use", "This bucket webhook is still referenced by one or more triggers.", "Delete dependent triggers before removing the bucket webhook.", "bucket_webhook_delete", "", "not_committed", "")
	default:
		recordBucketWebhookSpanOutcome(span, "failed")
		slog.ErrorContext(ctx, "failed to delete bucket webhook", slog.String("error_code", "bucket_webhook_delete_failed"))
		writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "bucket_webhook_delete_failed", "The Engine could not delete the bucket webhook.", "Inspect GET /v1/buckets/{bucket_id}/webhooks before retrying.", "bucket_webhook_delete", "", "unknown", "")
	}
}

// recordBucketWebhookSpanOutcome sets bounded error outcome attributes on bucket webhook spans.
func recordBucketWebhookSpanOutcome(span trace.Span, outcome string) {
	span.SetAttributes(attribute.String("outcome", outcome))
	span.SetStatus(codes.Error, outcome)
}
