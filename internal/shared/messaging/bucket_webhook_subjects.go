package messaging

import (
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

const (
	// BucketWebhookSubjectPrefix namespaces all bucket-isolated inbound webhook NATS subjects.
	BucketWebhookSubjectPrefix = "webhooks"
	// DefaultBucketWebhookName is the canonical webhook name when a bucket owns one default registration per service.
	DefaultBucketWebhookName = "default"
	// MaxBucketWebhookNameLength caps webhook_name length to keep NATS subject tokens bounded.
	MaxBucketWebhookNameLength = 128
	// MaxBucketWebhookEventLength caps event_name length to prevent oversized broker subjects.
	MaxBucketWebhookEventLength = 256
	// MaxBucketWebhookEventSegments bounds dot-separated segments in multi-segment provider events.
	MaxBucketWebhookEventSegments = 16
)

var (
	// ErrInvalidBucketWebhookSubject indicates a bucket webhook subject or segment violated NATS isolation rules.
	ErrInvalidBucketWebhookSubject = errors.New("invalid bucket webhook subject")
)

// BucketWebhookSubject holds the parsed, validated routing segments of one concrete
// bucket-isolated inbound webhook subject:
// webhooks.<account_id>.<bucket_id>.<service_id>.<webhook_name>.<event_name>.
type BucketWebhookSubject struct {
	AccountID   uuid.UUID
	BucketID    uuid.UUID
	ServiceID   uuid.UUID
	WebhookName string
	EventName   string
}

// BuildBucketWebhookSubject constructs one concrete publish subject isolated by account,
// bucket, service, named webhook, and concrete multi-segment event name.
// No NATS wildcards (* or >), spaces, or dot smuggling are permitted in any segment.
func BuildBucketWebhookSubject(accountID, bucketID, serviceID uuid.UUID, webhookName, eventName string) (string, error) {
	// Require concrete non-nil UUIDs so published messages can never cross tenant, bucket, or service boundaries.
	if err := validateBucketWebhookUUIDs(accountID, bucketID, serviceID); err != nil {
		return "", err
	}
	// Enforce strict single-token slug rules on webhook_name to block wildcard and delimiter smuggling.
	if err := ValidateBucketWebhookName(webhookName); err != nil {
		return "", err
	}
	// Concrete deliveries require a valid bounded event name with zero NATS wildcards.
	if err := ValidateBucketWebhookEventName(eventName); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s.%s.%s.%s.%s.%s", BucketWebhookSubjectPrefix, accountID, bucketID, serviceID, webhookName, eventName), nil
}

// BuildBucketWebhookFilterSubject constructs one NATS subscription filter subject pinned to
// exact (account_id, bucket_id, service_id, webhook_name) boundaries.
// eventName must be either a valid concrete event name or exact "*" (which expands to trailing ">"
// so multi-segment events such as invoice.paid and charge.dispute.created match within that exact webhook).
func BuildBucketWebhookFilterSubject(accountID, bucketID, serviceID uuid.UUID, webhookName, eventName string) (string, error) {
	// Pin subscription filters to exact tenant, bucket, and service UUIDs unconditionally.
	if err := validateBucketWebhookUUIDs(accountID, bucketID, serviceID); err != nil {
		return "", err
	}
	// Never admit wildcards, dots, or whitespace in webhook_name so shared-bucket teams stay strictly isolated.
	if err := ValidateBucketWebhookName(webhookName); err != nil {
		return "", err
	}
	// Translate explicit token-level "*" event wildcards into trailing NATS ">" strictly after all 5 fixed segments.
	if eventName == "*" {
		return fmt.Sprintf("%s.%s.%s.%s.%s.>", BucketWebhookSubjectPrefix, accountID, bucketID, serviceID, webhookName), nil
	}
	// Any non-wildcard filter must satisfy concrete multi-segment event validation (blocking partial wildcards and ">").
	if err := ValidateBucketWebhookEventName(eventName); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s.%s.%s.%s.%s.%s", BucketWebhookSubjectPrefix, accountID, bucketID, serviceID, webhookName, eventName), nil
}

// ParseBucketWebhookSubject parses and strictly validates a concrete bucket-isolated NATS webhook subject.
// Legacy 5-segment subjects, system markers (fused-auth / fused-bridge), wildcards, and smuggled segments fail closed.
func ParseBucketWebhookSubject(subject string) (BucketWebhookSubject, error) {
	// Reject empty subjects or any whitespace/control characters before tokenizing.
	if subject == "" || hasForbiddenSubjectChars(subject) {
		return BucketWebhookSubject{}, fmt.Errorf("%w: subject contains forbidden characters", ErrInvalidBucketWebhookSubject)
	}
	parts := strings.Split(subject, ".")
	// Require prefix + account + bucket + service + webhook_name + at least one event segment.
	if len(parts) < 6 || parts[0] != BucketWebhookSubjectPrefix {
		return BucketWebhookSubject{}, fmt.Errorf("%w: unexpected subject layout", ErrInvalidBucketWebhookSubject)
	}
	accountID, err := ValidateBucketWebhookUUIDSegment(parts[1])
	// Account identity must be a canonical non-nil UUID segment.
	if err != nil {
		return BucketWebhookSubject{}, fmt.Errorf("%w: invalid account_id segment", ErrInvalidBucketWebhookSubject)
	}
	bucketID, err := ValidateBucketWebhookUUIDSegment(parts[2])
	// Bucket identity must be a canonical non-nil UUID segment (rejecting fused-auth/fused-bridge markers).
	if err != nil {
		return BucketWebhookSubject{}, fmt.Errorf("%w: invalid bucket_id segment", ErrInvalidBucketWebhookSubject)
	}
	serviceID, err := ValidateBucketWebhookUUIDSegment(parts[3])
	// Service identity must be a canonical non-nil UUID segment.
	if err != nil {
		return BucketWebhookSubject{}, fmt.Errorf("%w: invalid service_id segment", ErrInvalidBucketWebhookSubject)
	}
	webhookName := parts[4]
	// Validate the single webhook_name segment against NATS wildcard and delimiter smuggling.
	if err := ValidateBucketWebhookName(webhookName); err != nil {
		return BucketWebhookSubject{}, err
	}
	eventName := strings.Join(parts[5:], ".")
	// Re-validate the joined multi-segment event name against segment-count, length, and wildcard bounds.
	if err := ValidateBucketWebhookEventName(eventName); err != nil {
		return BucketWebhookSubject{}, err
	}
	return BucketWebhookSubject{
		AccountID:   accountID,
		BucketID:    bucketID,
		ServiceID:   serviceID,
		WebhookName: webhookName,
		EventName:   eventName,
	}, nil
}

// NormalizeBucketWebhookName maps an empty name to "default", lowercases ASCII letters,
// and verifies the result satisfies strict NATS-safe webhook_name rules.
func NormalizeBucketWebhookName(name string) (string, error) {
	// Omitted webhook names resolve to the canonical per-service "default" slot.
	if name == "" {
		return DefaultBucketWebhookName, nil
	}
	normalized := strings.ToLower(name)
	// Reject leading/trailing whitespace, dots, wildcards, or non-slug characters after lowercasing.
	if err := ValidateBucketWebhookName(normalized); err != nil {
		return "", err
	}
	return normalized, nil
}

// ValidateBucketWebhookName enforces strict single-token lowercase slug rules for webhook_name:
// non-empty, <= 128 chars, starting with [a-z0-9], remaining chars strictly [a-z0-9_-].
func ValidateBucketWebhookName(name string) error {
	// Bound length and reject empty names before inspecting characters.
	if len(name) == 0 || len(name) > MaxBucketWebhookNameLength {
		return fmt.Errorf("%w: invalid webhook_name length", ErrInvalidBucketWebhookSubject)
	}
	// Require an alphanumeric leading character so leading hyphens, dots, or wildcards are impossible.
	if !isLowerAlnum(name[0]) {
		return fmt.Errorf("%w: invalid webhook_name leading character", ErrInvalidBucketWebhookSubject)
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		// Restrict remaining bytes to lowercase ASCII slug characters (forbidding '.', '*', '>', spaces, slashes).
		if !isLowerAlnum(c) && c != '-' && c != '_' {
			return fmt.Errorf("%w: invalid webhook_name character", ErrInvalidBucketWebhookSubject)
		}
	}
	return nil
}

// ValidateBucketWebhookEventName validates a bounded concrete multi-segment provider event name
// such as "push", "invoice.paid", "charge.dispute.created", or "orders/create".
func ValidateBucketWebhookEventName(eventName string) error {
	// Reject empty or oversized event names before splitting segments.
	if len(eventName) == 0 || len(eventName) > MaxBucketWebhookEventLength {
		return fmt.Errorf("%w: invalid event_name length", ErrInvalidBucketWebhookSubject)
	}
	// Reject any whitespace, wildcards, or control characters across the full event string.
	if hasForbiddenSubjectChars(eventName) {
		return fmt.Errorf("%w: event_name contains forbidden characters", ErrInvalidBucketWebhookSubject)
	}
	segments := strings.Split(eventName, ".")
	// Bound segment count to keep NATS subject matching predictable and prevent dot-flooding.
	if len(segments) == 0 || len(segments) > MaxBucketWebhookEventSegments {
		return fmt.Errorf("%w: event_name exceeds maximum segment count", ErrInvalidBucketWebhookSubject)
	}
	for _, seg := range segments {
		// Reject empty segments (leading '.', trailing '.', or '..') and malformed segment tokens.
		if !isValidEventSegment(seg) {
			return fmt.Errorf("%w: invalid event_name segment", ErrInvalidBucketWebhookSubject)
		}
	}
	return nil
}

// ValidateBucketWebhookUUIDSegment parses a strict canonical lowercase 36-character non-nil UUID token.
func ValidateBucketWebhookUUIDSegment(raw string) (uuid.UUID, error) {
	// Reject non-canonical UUID encodings (e.g. braces, urn:uuid:, 32-char hex, uppercase, or wildcards).
	if len(raw) != 36 || hasForbiddenSubjectChars(raw) {
		return uuid.Nil, fmt.Errorf("%w: invalid UUID segment", ErrInvalidBucketWebhookSubject)
	}
	parsed, err := uuid.Parse(raw)
	// Fail closed on unparseable values, nil UUIDs, or non-canonical casing.
	if err != nil || parsed == uuid.Nil || parsed.String() != raw {
		return uuid.Nil, fmt.Errorf("%w: invalid UUID segment", ErrInvalidBucketWebhookSubject)
	}
	return parsed, nil
}

// validateBucketWebhookUUIDs ensures all three relational routing UUIDs are non-nil.
func validateBucketWebhookUUIDs(accountID, bucketID, serviceID uuid.UUID) error {
	// Reject nil account, bucket, or service UUIDs before formatting any broker subject.
	if accountID == uuid.Nil || bucketID == uuid.Nil || serviceID == uuid.Nil {
		return fmt.Errorf("%w: account_id, bucket_id, and service_id must be non-nil UUIDs", ErrInvalidBucketWebhookSubject)
	}
	return nil
}

// hasForbiddenSubjectChars detects NATS wildcards, whitespace, and non-printable ASCII control bytes.
func hasForbiddenSubjectChars(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		// Reject NATS wildcard tokens, ASCII whitespace, control characters, and non-ASCII bytes.
		if c <= 0x20 || c >= 0x7f || c == '*' || c == '>' {
			return true
		}
	}
	return false
}

// isValidEventSegment validates one dot-delimited event segment: non-empty, starting with ASCII alphanumeric,
// followed only by alphanumeric, '-', '_', or '/'.
func isValidEventSegment(seg string) bool {
	// Empty segments catch leading/trailing dots and consecutive ".." smuggling.
	if len(seg) == 0 {
		return false
	}
	// Every segment must begin with an alphanumeric character so wildcards or punctuation cannot lead.
	if !isASCIIAlnum(seg[0]) {
		return false
	}
	for i := 1; i < len(seg); i++ {
		c := seg[i]
		// Allow provider event delimiters ('-', '_', '/') while blocking colons, spaces, and wildcards.
		if !isASCIIAlnum(c) && c != '-' && c != '_' && c != '/' {
			return false
		}
	}
	return true
}

// isLowerAlnum reports whether b is an ASCII lowercase letter or digit.
func isLowerAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

// isASCIIAlnum reports whether b is an ASCII letter or digit.
func isASCIIAlnum(b byte) bool {
	return isLowerAlnum(b) || (b >= 'A' && b <= 'Z')
}
