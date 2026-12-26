package api

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/executionevent"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/messaging"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

// unifiedWebhookSubjects reuses provider subject construction and never implicitly subscribes to auth lifecycle events.
func unifiedWebhookSubjects(target store.UnifiedAppWebhookTarget) ([]string, error) {
	selections, err := models.DecodeAppSelections(target.ScopeSchemaVersion, target.Selections)
	// Invalid persisted scope cannot produce a wildcard subscription.
	if err != nil {
		return nil, err
	}
	var events []string
	// Each immutable service contributes only its explicitly selected provider-event scope.
	for _, selection := range selections {
		// Explicit all-events selection stays confined to one service and one registration label.
		if selection.WebhookSelectAll {
			events = append(events, selection.ServiceID.String()+".>")
			continue
		}
		// Finite selections preserve exact event names instead of widening to a service wildcard.
		for _, name := range selection.WebhookNames {
			// Reserved lifecycle subjects use a separate SDK-only authorization contract.
			if strings.HasPrefix(name, "fused.auth.") {
				continue
			}
			events = append(events, selection.ServiceID.String()+"."+name)
		}
	}
	subjects := buildFilterSubjects(target.AccountID, target.Attachment, events)
	sort.Strings(subjects)
	return subjects, nil
}

// unifiedWebhookMatches repeats exact attachment and immutable event authorization after every traffic change.
func unifiedWebhookMatches(target store.UnifiedAppWebhookTarget, message *nats.Msg) bool {
	parsed, valid := messaging.ParseWebhookSubject(message.Subject)
	// Provider triggers cannot consume Fused auth events or subjects from another workspace or registration.
	if !valid || parsed.FusedAuth {
		return false
	}
	prefix := "webhooks." + target.AccountID.String() + "." + parsed.ServiceID.String() + "." + subjectSafeLabel(target.Attachment) + "."
	// Comparing the full prefix prevents attachment names from broadening tenant scope.
	if !strings.HasPrefix(message.Subject, prefix) {
		return false
	}
	selections, err := models.DecodeAppSelections(target.ScopeSchemaVersion, target.Selections)
	// Malformed immutable state never authorizes a delivery.
	if err != nil {
		return false
	}
	return selectedWebhookEvent(selectedWebhookEvents(selections), parsed.ServiceID, parsed.EventName)
}

// reserveWebhookCapabilityRun reuses durable result admission without issuing a caller read capability to NATS.
func reserveWebhookCapabilityRun(ctx context.Context, results store.ExecutionResultStore, record store.ExecutionResult) (uuid.UUID, string, bool, error) {
	repository, ok := results.(store.UnifiedAppWebhookStore)
	// A store without atomic event ownership cannot safely start automatic effects.
	if !ok {
		return uuid.Nil, "", false, errors.New("unified app webhook store unavailable")
	}
	id, created, err := repository.ReserveUnifiedAppWebhookExecution(ctx, record)
	return id, "", created, err
}

// reserveTriggerCapabilityRun reserves atomic per-trigger delivery ownership in fused_unified_app_trigger_deliveries.
func reserveTriggerCapabilityRun(ctx context.Context, results store.ExecutionResultStore, triggerID string, sourceRegistrationID uuid.UUID, record store.ExecutionResult) (uuid.UUID, string, bool, error) {
	repository, ok := results.(store.UnifiedAppTriggerStore)
	// Fail closed when the store cannot guarantee per-trigger deduplication across promotions.
	if !ok {
		return uuid.Nil, "", false, errors.New("unified app trigger store unavailable")
	}
	id, created, err := repository.ReserveUnifiedAppTriggerExecution(ctx, triggerID, sourceRegistrationID, record)
	return id, "", created, err
}

// validateWebhookEventMessage verifies the Engine-supplied event ID and bounded JSON payload
// before reserving durable execution ownership for either v2 triggers or legacy webhooks.
func validateWebhookEventMessage(message *nats.Msg) (string, error) {
	eventID := message.Header.Get("X-Webhook-Msg-ID")
	// Engine publishers supply a stable event ID; fabricating one or accepting invalid bytes breaks redelivery ownership.
	if eventID == "" || len(eventID) > 256 || len(message.Data) > store.MaxExecutionDataBytes || !json.Valid(message.Data) {
		return "", store.ErrExecutionResultInvalid
	}
	return eventID, nil
}

// recordUnifiedWebhookSuccess publishes delivery analytics and records durable consumption
// once execution ownership settles on a subject eligible for provider webhook analytics.
func recordUnifiedWebhookSuccess(ctx context.Context, s store.Store, accountID, familyID, appID uuid.UUID, version, eventID string, message *nats.Msg) {
	// Skip non-analytic subjects (such as internal/auth channels) so only provider deliveries are counted.
	if !shouldPublishWebhookAnalytics(message.Subject) {
		return
	}
	publishSuccessAnalytics(ctx, accountID, eventID, message)
	familyIDCopy, appIDCopy := familyID, appID
	recordWebhookConsumption(ctx, s, models.WebhookConsumption{
		EventID:      executionevent.WebhookEventID(eventID),
		AccountID:    accountID,
		ConsumerKind: "unified_app",
		ConsumerKey:  familyID.String(),
		AppFamilyID:  &familyIDCopy,
		AppID:        &appIDCopy,
		AppVersion:   version,
		ConsumedAt:   time.Now().UTC(),
	})
}

// unifiedTriggerSubjects builds NATS filter subjects for materialized Manifest v2 event triggers,
// supporting both legacy attachment-scoped apps and v2 apps with no webhook_attachment.
func unifiedTriggerSubjects(target store.UnifiedAppTriggerTarget) []string {
	seen := make(map[string]struct{}, len(target.Triggers))
	var subjects []string
	for _, trg := range target.Triggers {
		// Skip non-event triggers or rows missing a pinned service ID because they have no routable webhook subject.
		if trg.Kind != "event" || trg.ServiceID == nil || *trg.ServiceID == uuid.Nil {
			continue
		}
		// Never subscribe provider event triggers to Fused-owned auth lifecycle subjects.
		if strings.HasPrefix(trg.EventName, "fused.auth.") {
			continue
		}
		regSegment := "*"
		// Scope to the explicit attachment label when configured; otherwise match any registration for the service.
		if target.Attachment != "" {
			regSegment = subjectSafeLabel(target.Attachment)
		}
		eventSegment := ">"
		// Narrow to the exact event name when specified; otherwise subscribe to all events for the service.
		if trg.EventName != "" {
			eventSegment = trg.EventName
		}
		subject := "webhooks." + target.AccountID.String() + "." + trg.ServiceID.String() + "." + regSegment + "." + eventSegment
		// Deduplicate identical subjects across sibling triggers so JetStream keeps a minimal filter list.
		if _, dup := seen[subject]; dup {
			continue
		}
		seen[subject] = struct{}{}
		subjects = append(subjects, subject)
	}
	sort.Strings(subjects)
	return subjects
}

// matchingUnifiedTriggers returns every materialized event trigger matching the incoming NATS message,
// supporting multiple independent handlers and private non-exported useEvent entries.
func matchingUnifiedTriggers(target store.UnifiedAppTriggerTarget, message *nats.Msg) ([]store.UnifiedAppTrigger, uuid.UUID) {
	parsed, valid := messaging.ParseWebhookSubject(message.Subject)
	parts := strings.Split(message.Subject, ".")
	// Reject malformed subjects, auth lifecycle subjects, or cross-workspace deliveries.
	if !valid || parsed.FusedAuth || len(parts) < 5 {
		return nil, uuid.Nil
	}
	// Enforce workspace isolation so events belonging to another account never dispatch.
	if !strings.EqualFold(parts[1], target.AccountID.String()) {
		return nil, uuid.Nil
	}
	regLabel := parts[3]
	// When an explicit attachment is configured, keep routing strictly inside that registration label.
	if target.Attachment != "" && regLabel != subjectSafeLabel(target.Attachment) {
		return nil, uuid.Nil
	}
	var matched []store.UnifiedAppTrigger
	for _, trg := range target.Triggers {
		// Only match event triggers pinned to the incoming delivery's exact service identity.
		if trg.Kind != "event" || trg.ServiceID == nil || *trg.ServiceID != parsed.ServiceID {
			continue
		}
		// Respect exact event filtering while allowing empty-eventName triggers to receive all service events.
		if trg.EventName != "" && trg.EventName != parsed.EventName {
			continue
		}
		matched = append(matched, trg)
	}
	// Resolve source registration identity from header when provided, else derive deterministically
	// from the verified (accountID, serviceID, registrationLabel) subject tuple.
	var regID uuid.UUID
	// Prefer the explicit registration UUID when published by ingress so deduplication tracks exact registrations.
	if raw := strings.TrimSpace(message.Header.Get("X-Webhook-Registration-ID")); raw != "" {
		// Accept only valid non-nil UUIDs; malformed headers fall through to deterministic derivation.
		if parsedID, err := uuid.Parse(raw); err == nil && parsedID != uuid.Nil {
			regID = parsedID
		}
	}
	// Fall back to a deterministic UUID from the verified subject tuple when the header is absent or invalid.
	if regID == uuid.Nil {
		regID = uuid.NewSHA1(uuid.NameSpaceOID, []byte("fused:webhook-reg:"+target.AccountID.String()+":"+parsed.ServiceID.String()+":"+regLabel))
	}
	return matched, regID
}

// executeUnifiedTriggers dispatches one incoming event to every matching materialized v2 trigger
// with independent atomic deduplication in fused_unified_app_trigger_deliveries.
func (s *EngineGRPCServer) executeUnifiedTriggers(ctx context.Context, target store.UnifiedAppTriggerTarget, message *nats.Msg) error {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.unified_app.triggers")
	defer span.End()
	span.SetAttributes(attribute.String("app.family_id", target.FamilyID.String()), attribute.String("execution.trigger", "webhook"))

	matched, sourceRegID := matchingUnifiedTriggers(target, message)
	// Acknowledge events matching no trigger without loading bundles or reserving deliveries.
	if len(matched) == 0 {
		return nil
	}
	eventID, err := validateWebhookEventMessage(message)
	// Reject malformed envelopes before loading bundles or reserving per-trigger delivery fences.
	if err != nil {
		return err
	}
	bundle, manifest, found, requestErr := s.findUnifiedAppBundle(ctx, target.AppID)
	// Surface bundle lookup errors so JetStream retries transient infrastructure failures.
	if requestErr != nil {
		return errors.New(requestErr.code)
	}
	// Fail closed when the promoted app version lacks a verified Manifest v2 bundle.
	if !found || manifest == nil {
		return store.ErrUnifiedAppBundleNotFound
	}
	bridgeOps := s.syntheticTriggerBridgeOperations(ctx, target.AccountID, target.AppID)
	var firstErr error
	succeededAny := false
	for _, trg := range matched {
		// Isolate each trigger in its own child span so a later success never overwrites an earlier error status.
		trgCtx, trgSpan := otel.Tracer("engine").Start(ctx, "engine.unified_app.trigger")
		trgSpan.SetAttributes(
			attribute.String("app.family_id", target.FamilyID.String()),
			attribute.String("trigger.id", trg.TriggerID),
		)
		entry := findManifestV2Entry(manifest, trg.HandlerEntryID)
		// Missing handler entries fail this trigger while allowing independent sibling triggers to run.
		if entry == nil {
			trgSpan.SetStatus(codes.Error, "entry_missing")
			trgSpan.End()
			// Preserve the first failure so JetStream retries after sibling triggers finish.
			if firstErr == nil {
				firstErr = store.ErrUnifiedAppBundleNotFound
			}
			continue
		}
		pins, err := entryBindingsForID(manifest, entry.ID)
		// Invalid pin mappings fail this trigger while allowing independent sibling triggers to run.
		if err != nil {
			trgSpan.SetStatus(codes.Error, "bindings_invalid")
			trgSpan.End()
			// Preserve the first failure so JetStream retries after sibling triggers finish.
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		spec := buildSyntheticTriggerRunSpec(target.AccountID, target.FamilyID, target.AppID, target.Version, bundle, manifest, entry, pins, message.Data, "webhook", bridgeOps...)
		spec.webhookEventID = eventID
		spec.triggerID = trg.TriggerID
		spec.sourceRegistrationID = sourceRegID

		admitted, admitErr := s.admitCapabilityRun(trgCtx, spec)
		// Record admission failures per trigger so independent sibling triggers still execute.
		if admitErr != nil {
			trgSpan.SetStatus(codes.Error, "admission_failed")
			trgSpan.End()
			// Preserve the first failure so JetStream retries after sibling triggers finish.
			if firstErr == nil {
				firstErr = errors.New(admitErr.code)
			}
			continue
		}
		// Skip triggers that already executed this event (including across v1 -> v2 promotions).
		if !admitted.created {
			trgSpan.SetAttributes(attribute.Bool("execution.redelivered", true))
			trgSpan.End()
			continue
		}
		result, runErr := s.runAdmittedCapability(trgCtx, spec, admitted)
		finishUnifiedAppSpan(trgSpan, result, runErr)
		trgSpan.End()
		// Record execution failures per trigger while keeping sibling results independent.
		if runErr != nil {
			// Preserve the first failure so JetStream retries after sibling triggers finish.
			if firstErr == nil {
				firstErr = errors.New(runErr.code)
			}
			continue
		}
		// Track that at least one trigger succeeded so partial retries still publish delivery outcome cleanly.
		succeededAny = true
	}
	// Publish success analytics and consumption whenever at least one trigger succeeded, even if a sibling failed and triggers a retry.
	if succeededAny {
		recordUnifiedWebhookSuccess(ctx, s.store, target.AccountID, target.FamilyID, target.AppID, target.Version, eventID, message)
	}
	// Surface any trigger failure so JetStream retries failed siblings without re-running already-reserved ones.
	if firstErr != nil {
		span.SetStatus(codes.Error, "trigger_execution_failed")
		return firstErr
	}
	span.SetStatus(codes.Ok, "succeeded")
	return nil
}

// executeUnifiedWebhook pins new deliveries to current traffic and retains the existing run on broker redelivery.
func (s *EngineGRPCServer) executeUnifiedWebhook(ctx context.Context, repository store.UnifiedAppWebhookStore, familyID uuid.UUID, message *nats.Msg) error {
	// Prefer materialized v2 triggers when present so multi-handler routing works without webhook_attachment.
	if triggerStore, ok := repository.(store.UnifiedAppTriggerStore); ok {
		triggerTarget, err := triggerStore.GetUnifiedAppTriggerTarget(ctx, familyID)
		// Delegate directly to materialized v2 trigger routing when active triggers exist for this family.
		if err == nil && triggerTarget != nil {
			return s.executeUnifiedTriggers(ctx, *triggerTarget, message)
		}
		// Propagate trigger lookup errors instead of falling back to legacy single-handler routing.
		if err != nil && !errors.Is(err, store.ErrAppRuntimeNotFound) {
			return err
		}
	}
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.unified_app.webhook")
	defer span.End()
	span.SetAttributes(attribute.String("app.family_id", familyID.String()), attribute.String("execution.trigger", "webhook"))
	target, err := repository.GetUnifiedAppWebhookTarget(ctx, familyID)
	// Deactivated apps and removed attachments stop accepting new work immediately, before reconciliation catches up.
	if errors.Is(err, store.ErrAppRuntimeNotFound) {
		return nil
	}
	// Database uncertainty retains the broker delivery for retry.
	if err != nil {
		return err
	}
	// Changed selections may leave old filtered messages pending; they must never invoke the new version.
	if !unifiedWebhookMatches(*target, message) {
		return nil
	}
	spec, err := s.unifiedWebhookRunSpec(ctx, *target, message)
	// Missing bundles or invalid inputs cannot reserve provider-capable work.
	if err != nil {
		return err
	}
	admitted, requestErr := s.admitCapabilityRun(ctx, spec)
	// A failed atomic reservation leaves the event owned by JetStream.
	if requestErr != nil {
		span.SetStatus(codes.Error, "admission_failed")
		return errors.New(requestErr.code)
	}
	// An existing reservation already owns execution, even if its result body has expired or a version was promoted.
	if !admitted.created {
		span.SetAttributes(attribute.Bool("execution.redelivered", true))
		return nil
	}
	result, requestErr := s.runAdmittedCapability(ctx, spec, admitted)
	finishUnifiedAppSpan(span, result, requestErr)
	// A persistence failure can retry delivery; the durable reservation prevents repeating provider effects.
	if requestErr != nil {
		return errors.New(requestErr.code)
	}
	// Record Unified App consumption and update provider delivery outcome once execution ownership settles.
	recordUnifiedWebhookSuccess(ctx, s.store, target.AccountID, target.FamilyID, target.AppID, target.Version, spec.webhookEventID, message)
	return nil
}

// unifiedWebhookRunSpec preserves the existing envelope and lets authored input validation own payload mapping.
func (s *EngineGRPCServer) unifiedWebhookRunSpec(ctx context.Context, target store.UnifiedAppWebhookTarget, message *nats.Msg) (capabilityRunSpec, error) {
	eventID, err := validateWebhookEventMessage(message)
	// Reject malformed envelopes before loading bundles or reserving delivery ownership.
	if err != nil {
		return capabilityRunSpec{}, err
	}
	bundle, manifest, found, requestErr := s.findUnifiedAppBundle(ctx, target.AppID)
	// A target must have the same source-verified bundle used by ordinary REST execution.
	if requestErr != nil {
		return capabilityRunSpec{}, errors.New(requestErr.code)
	}
	// Missing bundles cannot execute automatic deliveries.
	if !found {
		return capabilityRunSpec{}, store.ErrUnifiedAppBundleNotFound
	}
	parsed, _ := messaging.ParseWebhookSubject(message.Subject)
	entry := resolveWebhookTriggerEntry(manifest, parsed.EventName)
	// Reject deliveries that match no trigger binding or unambiguous sole export.
	if entry == nil {
		return capabilityRunSpec{}, store.ErrUnifiedAppBundleNotFound
	}
	pins, err := entryBindingsForID(manifest, entry.ID)
	// Abort webhook dispatch if the matched entry's exact pin allowlist cannot be materialized.
	if err != nil {
		return capabilityRunSpec{}, err
	}
	// Verified Engine webhook delivery scopes synthetic identity strictly to the matched trigger entry
	// plus exact pinned bridge:<alias> capabilities (never bridge:* or AllowAll).
	bridgeOps := s.syntheticTriggerBridgeOperations(ctx, target.AccountID, target.AppID)
	spec := buildSyntheticTriggerRunSpec(target.AccountID, target.FamilyID, target.AppID, target.Version, bundle, manifest, entry, pins, message.Data, "webhook", bridgeOps...)
	spec.webhookEventID = eventID
	return spec, nil
}

// resolveWebhookTriggerEntry routes an incoming webhook event through manifest.Triggers to its exact handler entry.
func resolveWebhookTriggerEntry(manifest *UnifiedAppManifestV2, eventName string) *ManifestV2EntryDefinition {
	// Match declared event trigger bindings strictly by eventName first.
	for _, trigger := range manifest.Triggers {
		if trigger.EventName != "" && trigger.EventName == eventName {
			return findManifestV2Entry(manifest, trigger.HandlerEntryID)
		}
	}
	// Fall back to a single trigger with no eventName filter when declared unambiguously.
	if len(manifest.Triggers) == 1 && manifest.Triggers[0].EventName == "" {
		return findManifestV2Entry(manifest, manifest.Triggers[0].HandlerEntryID)
	}
	// Fall back to a sole exported entry only when the manifest defines no triggers at all.
	if len(manifest.Triggers) == 0 {
		if exportPath, ok := soleManifestV2Export(manifest); ok {
			return findManifestV2Entry(manifest, manifest.Exports[exportPath])
		}
	}
	return nil
}

// handleUnifiedWebhook uses existing broker retry limits while terminal authored failures remain inspectable results.
func (s *EngineGRPCServer) handleUnifiedWebhook(parent context.Context, repository store.UnifiedAppWebhookStore, familyID uuid.UUID, message *nats.Msg) {
	ctx, cancel := context.WithTimeout(parent, time.Minute)
	defer cancel()
	metadata, err := message.Metadata()
	// Invalid broker metadata cannot authorize an automatic invocation.
	if err != nil {
		_ = message.Term()
		return
	}
	// The existing final interception records exhausted infrastructure delivery without another app invocation.
	if webhookDeliveryExhausted(metadata.NumDelivered) {
		_ = message.Term()
		recordUnifiedWebhookExhaustion(ctx, message)
		return
	}
	err = s.executeUnifiedWebhook(ctx, repository, familyID, message)
	// Malformed envelopes are permanent failures; retrying identical bytes cannot fix them.
	if errors.Is(err, store.ErrExecutionResultInvalid) || errors.Is(err, store.ErrExecutionResultDataTooLarge) {
		_ = message.Term()
		return
	}
	// Admission and storage failures retain the existing five-second broker retry behavior.
	if err != nil {
		_ = message.NakWithDelay(5 * time.Second)
		return
	}
	// Durable execution ownership precedes acknowledgement, including a failed or indeterminate terminal result.
	_ = message.AckSync()
}

// recordUnifiedWebhookExhaustion feeds delivery failures into the existing provider webhook accounting path.
func recordUnifiedWebhookExhaustion(ctx context.Context, message *nats.Msg) {
	parsed, valid := messaging.ParseWebhookSubject(message.Subject)
	parts := strings.Split(message.Subject, ".")
	// Only validated provider subjects have the workspace and service identity required by canonical analytics.
	if !valid || parsed.FusedAuth {
		return
	}
	accountID, err := uuid.Parse(parts[1])
	// Invalid tenants cannot become durable execution receipts.
	if err != nil {
		return
	}
	publishFailedAnalytics(ctx, accountID, parsed.ServiceID, parsed.EventName, message.Header.Get("X-Webhook-Msg-ID"), message)
}
