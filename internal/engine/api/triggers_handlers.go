package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/robfig/cron/v3"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	maxTriggerBodyBytes      = 1 << 20
	maxTriggerEncryptedBytes = 512 * 1024
	maxTriggerNameBytes      = 128
	maxTriggerCronBytes      = 128
	maxTriggerTargetBytes    = 128
)

// apiTriggerCronParser validates standard 5-field cron expressions before reaching persistence.
var apiTriggerCronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// TriggerCreateRequest is the strict control-plane request payload for creating a decoupled
// webhook or scheduled trigger bound to an App capability and explicit Execution Token ID.
type TriggerCreateRequest struct {
	Name             string            `json:"name"`
	Kind             store.TriggerKind `json:"kind"`
	BucketWebhookID  *uuid.UUID        `json:"bucket_webhook_id,omitempty"`
	EventName        string            `json:"event_name,omitempty"`
	CronExpr         string            `json:"cron_expr,omitempty"`
	EncryptedInput   string            `json:"encrypted_input,omitempty"`
	AppSlug          string            `json:"app_slug"`
	EntryName        string            `json:"entry_name"`
	ExecutionTokenID uuid.UUID         `json:"execution_token_id"`
	Enabled          *bool             `json:"enabled,omitempty"`
}

// TriggerResponse is the secret-free wire projection for a decoupled trigger.
// EncryptedInput and execution token material are deliberately omitted from all read/write responses.
type TriggerResponse struct {
	ID                uuid.UUID         `json:"id"`
	Name              string            `json:"name"`
	Kind              store.TriggerKind `json:"kind"`
	BucketWebhookID   *uuid.UUID        `json:"bucket_webhook_id,omitempty"`
	EventName         string            `json:"event_name,omitempty"`
	CronExpr          string            `json:"cron_expr,omitempty"`
	HasEncryptedInput bool              `json:"has_encrypted_input"`
	AppSlug           string            `json:"app_slug"`
	EntryName         string            `json:"entry_name"`
	ExecutionTokenID  uuid.UUID         `json:"execution_token_id"`
	Enabled           bool              `json:"enabled"`
	CreatedAt         time.Time         `json:"created_at"`
	UpdatedAt         time.Time         `json:"updated_at"`
}

// MountTriggerControlRoutes registers control-plane CRUD routes for decoupled triggers.
func MountTriggerControlRoutes(r chi.Router, s store.Store) {
	r.Post("/v1/triggers", CreateTriggerHandler(s))
	r.Get("/v1/triggers", ListTriggersHandler(s))
	r.Get("/v1/triggers/{trigger_id}", GetTriggerHandler(s))
	r.Delete("/v1/triggers/{trigger_id}", DeleteTriggerHandler(s))
}

// triggerRepo unwraps the segregated TriggerStore capability from s fail-closed.
func triggerRepo(s store.Store) store.TriggerRepository {
	provider, ok := s.(store.TriggerStore)
	// Refuse operations when the configured store does not support decoupled triggers.
	if !ok {
		return nil
	}
	return provider.Triggers()
}

// CreateTriggerHandler validates and persists one decoupled webhook or scheduled trigger
// after proving the target Execution Token is active and grants app_slug:entry_name.
func CreateTriggerHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.triggers.create")
		defer span.End()
		ctx = contextWithControlMutationTelemetryRecorded(ctx)

		// Creating triggers requires an authenticated control-plane actor.
		if _, err := controlActorAccount(ctx); err != nil {
			recordTriggerSpanOutcome(span, "unauthorized")
			writeControlAPIMutationError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to create a trigger.", "Log in or provide a valid Fused credential.", "trigger_create", "", "not_committed", "")
			return
		}
		repo := triggerRepo(s)
		// Fail closed when trigger storage is unavailable.
		if repo == nil {
			recordTriggerSpanOutcome(span, "unavailable")
			writeControlAPIMutationError(w, ctx, http.StatusServiceUnavailable, "trigger_store_unavailable", "Trigger storage is unavailable.", "Retry after Engine storage recovers.", "trigger_create", "", "not_committed", "")
			return
		}

		var payload TriggerCreateRequest
		// Strictly decode one bounded JSON payload so unknown fields such as raw bearer tokens are rejected.
		if err := decodeOneStrictJSON(http.MaxBytesReader(w, r.Body, maxTriggerBodyBytes), &payload); err != nil {
			recordTriggerSpanOutcome(span, "invalid")
			writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_trigger_request", "The trigger request body is invalid.", "Check trigger kind, webhook/cron fields, app target, and execution_token_id.", "trigger_create", "", "not_committed", "")
			return
		}

		model, err := buildTriggerModel(payload)
		// Reject structurally invalid triggers fail-closed before touching PostgreSQL.
		if err != nil {
			recordTriggerSpanOutcome(span, "invalid")
			writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_trigger", "One or more trigger fields failed validation.", "Webhook triggers require bucket_webhook_id and event_name; schedule triggers require a 5-field cron_expr.", "trigger_create", "", "not_committed", "")
			return
		}

		stored, err := repo.CreateTrigger(ctx, model)
		// Map token authorization failures, duplicate names, and missing webhooks cleanly without leaking allowlists.
		if err != nil {
			writeTriggerCreateError(w, ctx, span, err)
			return
		}

		span.SetAttributes(
			attribute.String("outcome", "created"),
			attribute.String("trigger.kind", string(stored.Kind)),
			attribute.Bool("trigger.enabled", stored.Enabled),
		)
		writeJSONStatus(w, http.StatusCreated, projectTriggerResponse(*stored))
	}
}

// ListTriggersHandler returns bounded secret-free metadata for all workspace triggers.
func ListTriggersHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		// Listing triggers requires an authenticated control-plane actor.
		if _, err := controlActorAccount(ctx); err != nil {
			writeControlAPIError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to list triggers.", "Log in or provide a valid Fused credential.")
			return
		}
		repo := triggerRepo(s)
		// Fail closed when trigger storage is unavailable.
		if repo == nil {
			writeControlAPIError(w, ctx, http.StatusServiceUnavailable, "trigger_store_unavailable", "Trigger storage is unavailable.", "Retry after Engine storage recovers.")
			return
		}
		triggers, err := repo.ListTriggers(ctx)
		// Surface storage failures as opaque 500 errors rather than an empty list.
		if err != nil {
			slog.ErrorContext(ctx, "failed to list triggers", slog.String("error_code", "trigger_list_failed"))
			writeControlAPIError(w, ctx, http.StatusInternalServerError, "trigger_list_failed", "The Engine could not list triggers.", "Retry and inspect Engine logs if the issue persists.")
			return
		}
		out := make([]TriggerResponse, len(triggers))
		for i, tr := range triggers {
			out[i] = projectTriggerResponse(tr)
		}
		writeJSON(w, map[string]any{"triggers": out})
	}
}

// GetTriggerHandler loads one decoupled trigger by UUID without exposing encrypted_input or tokens.
func GetTriggerHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		// Inspecting a trigger requires an authenticated control-plane actor.
		if _, err := controlActorAccount(ctx); err != nil {
			writeControlAPIError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to inspect a trigger.", "Log in or provide a valid Fused credential.")
			return
		}
		repo := triggerRepo(s)
		// Fail closed when trigger storage is unavailable.
		if repo == nil {
			writeControlAPIError(w, ctx, http.StatusServiceUnavailable, "trigger_store_unavailable", "Trigger storage is unavailable.", "Retry after Engine storage recovers.")
			return
		}
		triggerID, err := uuid.Parse(chi.URLParam(r, "trigger_id"))
		// Require a valid non-nil UUID path parameter.
		if err != nil || triggerID == uuid.Nil {
			writeControlAPIError(w, ctx, http.StatusBadRequest, "invalid_trigger_id", "The trigger ID is not a valid UUID.", "Use a trigger ID returned by GET /v1/triggers.")
			return
		}
		tr, err := repo.GetTrigger(ctx, triggerID)
		// Distinguish absent triggers (404) from storage errors (500).
		if errors.Is(err, store.ErrTriggerNotFound) {
			writeControlAPIError(w, ctx, http.StatusNotFound, "trigger_not_found", "The requested trigger was not found.", "Refresh GET /v1/triggers and verify the trigger ID.")
			return
		}
		// Surface unexpected database read errors as opaque 500 responses.
		if err != nil {
			slog.ErrorContext(ctx, "failed to read trigger", slog.String("error_code", "trigger_get_failed"))
			writeControlAPIError(w, ctx, http.StatusInternalServerError, "trigger_get_failed", "The Engine could not read the trigger.", "Retry and inspect Engine logs if the issue persists.")
			return
		}
		writeJSON(w, projectTriggerResponse(*tr))
	}
}

// DeleteTriggerHandler removes one decoupled trigger by UUID.
func DeleteTriggerHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.triggers.delete")
		defer span.End()
		ctx = contextWithControlMutationTelemetryRecorded(ctx)

		// Deleting a trigger requires an authenticated control-plane actor.
		if _, err := controlActorAccount(ctx); err != nil {
			recordTriggerSpanOutcome(span, "unauthorized")
			writeControlAPIMutationError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to delete a trigger.", "Log in or provide a valid Fused credential.", "trigger_delete", "", "not_committed", "")
			return
		}
		repo := triggerRepo(s)
		// Fail closed when trigger storage is unavailable.
		if repo == nil {
			recordTriggerSpanOutcome(span, "unavailable")
			writeControlAPIMutationError(w, ctx, http.StatusServiceUnavailable, "trigger_store_unavailable", "Trigger storage is unavailable.", "Retry after Engine storage recovers.", "trigger_delete", "", "not_committed", "")
			return
		}
		triggerID, err := uuid.Parse(chi.URLParam(r, "trigger_id"))
		// Require a valid non-nil UUID selector before issuing a delete.
		if err != nil || triggerID == uuid.Nil {
			recordTriggerSpanOutcome(span, "invalid")
			writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_trigger_id", "The trigger ID is not a valid UUID.", "Use a trigger ID returned by GET /v1/triggers.", "trigger_delete", "", "not_committed", "")
			return
		}
		// Map absent triggers (404) and storage failures (500) with accurate commit state.
		if err := repo.DeleteTrigger(ctx, triggerID); err != nil {
			// Absent triggers prove deletion did not commit.
			if errors.Is(err, store.ErrTriggerNotFound) {
				recordTriggerSpanOutcome(span, "not_found")
				writeControlAPIMutationError(w, ctx, http.StatusNotFound, "trigger_not_found", "The requested trigger was not found.", "Refresh GET /v1/triggers before retrying.", "trigger_delete", "", "not_committed", "")
				return
			}
			recordTriggerSpanOutcome(span, "failed")
			slog.ErrorContext(ctx, "failed to delete trigger", slog.String("error_code", "trigger_delete_failed"))
			writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "trigger_delete_failed", "The Engine could not delete the trigger.", "Inspect GET /v1/triggers before retrying.", "trigger_delete", "", "unknown", "")
			return
		}
		span.SetAttributes(attribute.String("outcome", "deleted"))
		w.WriteHeader(http.StatusNoContent)
	}
}

// buildTriggerModel validates all trigger fields fail-closed before persistence.
func buildTriggerModel(payload TriggerCreateRequest) (store.Trigger, error) {
	name := strings.TrimSpace(payload.Name)
	// Require a bounded non-empty name free of ASCII control bytes.
	if name == "" || len(name) > maxTriggerNameBytes || hasASCIIControlBytes(name) {
		return store.Trigger{}, store.ErrTriggerInvalid
	}
	// Admit only the two schema-defined trigger kinds.
	if !payload.Kind.Valid() {
		return store.Trigger{}, store.ErrTriggerInvalid
	}
	// Require an explicit execution token UUID to govern downstream execution scope.
	if payload.ExecutionTokenID == uuid.Nil {
		return store.Trigger{}, store.ErrTriggerInvalid
	}
	// Bound encrypted_input payload size to match execution input ceilings.
	if len(payload.EncryptedInput) > maxTriggerEncryptedBytes || hasASCIIControlBytes(payload.EncryptedInput) {
		return store.Trigger{}, store.ErrTriggerInvalid
	}
	appSlug := strings.ToLower(strings.TrimSpace(payload.AppSlug))
	entryName := strings.TrimSpace(payload.EntryName)
	// Require concrete non-wildcard flat-catalog app and entry identifiers.
	if !isValidTriggerTargetSlug(appSlug) || !isValidTriggerTargetEntry(entryName) {
		return store.Trigger{}, store.ErrTriggerInvalid
	}

	enabled := true
	// Respect explicit enabled=false for creating paused triggers; default omitted to true.
	if payload.Enabled != nil {
		enabled = *payload.Enabled
	}

	model := store.Trigger{
		Name:             name,
		Kind:             payload.Kind,
		EncryptedInput:   payload.EncryptedInput,
		AppSlug:          appSlug,
		EntryName:        entryName,
		ExecutionTokenID: payload.ExecutionTokenID,
		Enabled:          enabled,
	}

	// Enforce mutually exclusive webhook vs schedule fields fail-closed.
	switch payload.Kind {
	case store.TriggerKindWebhook:
		// Webhook triggers require bucket_webhook_id and reject cron_expr.
		if payload.BucketWebhookID == nil || *payload.BucketWebhookID == uuid.Nil || strings.TrimSpace(payload.CronExpr) != "" {
			return store.Trigger{}, store.ErrTriggerInvalid
		}
		// Require a concrete validated multi-segment event name without wildcards.
		if err := messaging.ValidateBucketWebhookEventName(payload.EventName); err != nil {
			return store.Trigger{}, store.ErrTriggerInvalid
		}
		hookID := *payload.BucketWebhookID
		model.BucketWebhookID = &hookID
		model.EventName = payload.EventName
	case store.TriggerKindSchedule:
		// Scheduled triggers reject bucket_webhook_id and event_name.
		if payload.BucketWebhookID != nil || strings.TrimSpace(payload.EventName) != "" {
			return store.Trigger{}, store.ErrTriggerInvalid
		}
		cronExpr := strings.TrimSpace(payload.CronExpr)
		// Require a bounded, non-empty cron expression free of control bytes.
		if cronExpr == "" || len(cronExpr) > maxTriggerCronBytes || hasASCIIControlBytes(cronExpr) {
			return store.Trigger{}, store.ErrTriggerInvalid
		}
		// Reject malformed or non-5-field cron syntax fail-closed.
		if _, err := apiTriggerCronParser.Parse(cronExpr); err != nil {
			return store.Trigger{}, store.ErrTriggerInvalid
		}
		model.CronExpr = cronExpr
	}
	return model, nil
}

// isValidTriggerTargetSlug validates a lowercase flat-catalog app target slug.
func isValidTriggerTargetSlug(s string) bool {
	// Reject empty or oversized app slugs.
	if len(s) == 0 || len(s) > maxTriggerTargetBytes {
		return false
	}
	// Require a lowercase ASCII alphanumeric leading byte so wildcards and punctuation cannot start a slug.
	if !((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= '0' && s[0] <= '9')) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		// Restrict remaining bytes to canonical catalog target characters (no colons, spaces, or wildcards).
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

// isValidTriggerTargetEntry validates a concrete non-wildcard App function entry name.
func isValidTriggerTargetEntry(s string) bool {
	// Reject empty, wildcard, or oversized entry names.
	if len(s) == 0 || len(s) > maxTriggerTargetBytes || s == "*" {
		return false
	}
	// Require an ASCII alphanumeric leading byte.
	if !((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= '0' && s[0] <= '9')) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		// Restrict remaining bytes to flat-catalog activity characters (no colons, spaces, or wildcards).
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '/') {
			return false
		}
	}
	return true
}

// projectTriggerResponse builds a clean secret-free response DTO omitting EncryptedInput.
func projectTriggerResponse(tr store.Trigger) TriggerResponse {
	return TriggerResponse{
		ID:                tr.ID,
		Name:              tr.Name,
		Kind:              tr.Kind,
		BucketWebhookID:   tr.BucketWebhookID,
		EventName:         tr.EventName,
		CronExpr:          tr.CronExpr,
		HasEncryptedInput: tr.EncryptedInput != "",
		AppSlug:           tr.AppSlug,
		EntryName:         tr.EntryName,
		ExecutionTokenID:  tr.ExecutionTokenID,
		Enabled:           tr.Enabled,
		CreatedAt:         tr.CreatedAt,
		UpdatedAt:         tr.UpdatedAt,
	}
}

// writeTriggerCreateError translates trigger persistence and token-authorization failures safely.
func writeTriggerCreateError(w http.ResponseWriter, ctx context.Context, span trace.Span, err error) {
	// Route each domain sentinel explicitly without exposing token allowlists or SQL error text.
	switch {
	case errors.Is(err, store.ErrTriggerTokenUnauthorized):
		recordTriggerSpanOutcome(span, "token_unauthorized")
		writeControlAPIMutationError(w, ctx, http.StatusForbidden, "trigger_token_unauthorized", "The referenced execution token is inactive or does not grant the target app capability.", "Attach an active Execution Token granting app_slug:entry_name and retry.", "trigger_create", "", "not_committed", "")
	case errors.Is(err, store.ErrTriggerNameConflict):
		recordTriggerSpanOutcome(span, "conflict")
		writeControlAPIMutationError(w, ctx, http.StatusConflict, "trigger_name_conflict", "A trigger with this name already exists.", "Choose a unique trigger name and retry.", "trigger_create", "", "not_committed", "")
	case errors.Is(err, store.ErrBucketWebhookNotFound):
		recordTriggerSpanOutcome(span, "webhook_not_found")
		writeControlAPIMutationError(w, ctx, http.StatusNotFound, "bucket_webhook_not_found", "The referenced bucket webhook was not found.", "Verify bucket_webhook_id against GET /v1/buckets/{bucket_id}/webhooks.", "trigger_create", "", "not_committed", "")
	case errors.Is(err, store.ErrTriggerInvalid):
		recordTriggerSpanOutcome(span, "invalid")
		writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_trigger", "The trigger definition is invalid.", "Check kind, event_name/cron_expr, and target fields, then retry.", "trigger_create", "", "not_committed", "")
	default:
		recordTriggerSpanOutcome(span, "failed")
		slog.ErrorContext(ctx, "failed to create trigger", slog.String("error_code", "trigger_create_failed"))
		writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "trigger_create_failed", "The Engine could not create the trigger.", "Inspect GET /v1/triggers before retrying.", "trigger_create", "", "unknown", "")
	}
}

// recordTriggerSpanOutcome records a bounded error outcome on trigger control-plane spans.
func recordTriggerSpanOutcome(span trace.Span, outcome string) {
	span.SetAttributes(attribute.String("outcome", outcome))
	span.SetStatus(codes.Error, outcome)
}
