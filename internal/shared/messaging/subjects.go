package messaging

import (
	"fmt"
	"strings"

	"github.com/google/uuid"
)

const (
	FusedEngineStream = "FUSED_ENGINE_EVENTS"
	// ProviderRateLimitBucket is a separate compacted JetStream stream. Its
	// latest value is the live quota authority; PostgreSQL consumes revisions
	// only as an eventual projection.
	ProviderRateLimitBucket = "FUSED_PROVIDER_RATE_LIMITS"
	// TokenQuotaBucket is a compacted JetStream KV stream coordinating execution token,
	// parent token, and Grant RPM + concurrency limits across Engine replicas.
	TokenQuotaBucket = "FUSED_TOKEN_QUOTAS"

	FusedEngineSessionWildcard       = "fused_engine.session.>"
	EngineExecutionEventsSubject     = "engine.execution.events.v1"
	EngineAuthEventsSubject          = "engine.auth.events.v1"
	ExecutionTokenInvalidatedSubject = "engine.execution_token.invalidated.v1"
	ExecutionGrantInvalidatedSubject = "engine.execution_grant.invalidated.v1"
	SigningKeyUpdatedSubject         = "engine.signing_key.updated.v1"
	OIDCProviderInvalidatedSubject   = "engine.oidc_provider.invalidated.v1"
	// AuthWebhookSubjectMarker reserves a non-UUID service segment for
	// Engine-owned events so user-created provider webhook labels cannot collide.
	AuthWebhookSubjectMarker = "fused-auth"
)

// WebhookSubject describes the public routing fields shared by provider and Engine-owned deliveries.
type WebhookSubject struct {
	ServiceID   uuid.UUID
	EventName   string
	FusedAuth   bool
	FusedBridge bool
}

func ProviderRateLimitKVStream() string {
	return "KV_" + ProviderRateLimitBucket
}

func ProviderRateLimitKVSubject() string {
	return "$KV." + ProviderRateLimitBucket + ".>"
}

// TokenQuotaKVStream returns the underlying JetStream stream name backing TokenQuotaBucket.
func TokenQuotaKVStream() string {
	return "KV_" + TokenQuotaBucket
}

// FusedEngineStreamSubjects returns every subject retained by the shared internal Engine stream.
func FusedEngineStreamSubjects() []string {
	return []string{
		FusedEngineSessionWildcard,
		EngineExecutionEventsSubject,
		EngineAuthEventsSubject,
		ExecutionTokenInvalidatedSubject,
		ExecutionGrantInvalidatedSubject,
		SigningKeyUpdatedSubject,
		OIDCProviderInvalidatedSubject,
	}
}

func FusedEngineSessionSubject(appID string) string {
	return fmt.Sprintf("fused_engine.session.%s", appID)
}

// FusedAuthWebhookSubject scopes one projected auth transition to its workspace, app family, and service.
func FusedAuthWebhookSubject(accountID, appFamilyID, serviceID uuid.UUID, eventName string) string {
	return fmt.Sprintf("webhooks.%s.%s.%s.%s.%s", accountID, AuthWebhookSubjectMarker, appFamilyID, serviceID, eventName)
}

// ParseWebhookSubject recovers the service and public event name without exposing internal family routing to SDKs.
func ParseWebhookSubject(subject string) (WebhookSubject, bool) {
	parts := strings.Split(subject, ".")
	// Every retained webhook subject begins with its stream namespace and workspace identity.
	if len(parts) < 5 || parts[0] != "webhooks" {
		return WebhookSubject{}, false
	}
	accountID, accountErr := uuid.Parse(parts[1])
	// Provider and system subjects both require a real workspace UUID before any narrower routing is trusted.
	if accountErr != nil || accountID == uuid.Nil {
		return WebhookSubject{}, false
	}
	// Local ingress reserves a non-service segment so provider labels cannot impersonate it.
	if parts[2] == "fused-bridge" {
		return parseBridgeWebhookSubject(parts)
	}
	// Engine-owned auth subjects reserve the third segment and carry family identity before service identity.
	if parts[2] == AuthWebhookSubjectMarker {
		return parseFusedAuthWebhookSubject(parts)
	}
	serviceID, err := uuid.Parse(parts[2])
	// Provider webhook subjects require an exact service UUID before the registration label.
	if err != nil {
		return WebhookSubject{}, false
	}
	return WebhookSubject{ServiceID: serviceID, EventName: strings.Join(parts[4:], ".")}, true
}

// parseFusedAuthWebhookSubject validates every family-scoped system segment before exposing its event name.
func parseFusedAuthWebhookSubject(parts []string) (WebhookSubject, bool) {
	// The fixed prefix, account, marker, family, service, and event require at least six segments.
	if len(parts) < 6 {
		return WebhookSubject{}, false
	}
	appFamilyID, familyErr := uuid.Parse(parts[3])
	serviceID, serviceErr := uuid.Parse(parts[4])
	// Family and service remain mandatory after the shared parser has already admitted workspace identity.
	if familyErr != nil || serviceErr != nil || appFamilyID == uuid.Nil || serviceID == uuid.Nil {
		return WebhookSubject{}, false
	}
	eventName := strings.Join(parts[5:], ".")
	// An empty trailing event would create a receiver message that no generated handler can acknowledge safely.
	if strings.TrimSpace(eventName) == "" {
		return WebhookSubject{}, false
	}
	return WebhookSubject{ServiceID: serviceID, EventName: eventName, FusedAuth: true}, true
}

// parseBridgeWebhookSubject projects an installation and exact event digest into the existing receiver envelope.
func parseBridgeWebhookSubject(parts []string) (WebhookSubject, bool) {
	// Only one digest segment is admitted; broker wildcards and arbitrary event names are excluded.
	if len(parts) != 5 || len(parts[4]) != 64 {
		return WebhookSubject{}, false
	}
	pairing, err := uuid.Parse(parts[3])
	// Device identity is distinct from Registry service identity even though the public receiver key uses UUIDs.
	if err != nil || pairing == uuid.Nil {
		return WebhookSubject{}, false
	}
	return WebhookSubject{ServiceID: pairing, EventName: "bridge." + parts[4], FusedBridge: true}, true
}
