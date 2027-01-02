package messaging

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestBucketWebhookSubjectRoundTrips verifies concrete build/parse round-trips across
// single-segment, multi-dot, slash-delimited, and named-webhook subjects.
func TestBucketWebhookSubjectRoundTrips(t *testing.T) {
	accountID := uuid.New()
	bucketID := uuid.New()
	serviceID := uuid.New()

	cases := []struct {
		name        string
		webhookName string
		eventName   string
	}{
		{name: "default simple event", webhookName: "default", eventName: "push"},
		{name: "two-segment stripe event", webhookName: "default", eventName: "invoice.paid"},
		{name: "three-segment stripe event", webhookName: "billing_prod", eventName: "charge.dispute.created"},
		{name: "named repo webhook", webhookName: "repo-a", eventName: "pull_request.opened"},
		{name: "shopify slash event", webhookName: "store-eu", eventName: "orders/create"},
		{name: "mixed case linear event", webhookName: "linear-1", eventName: "Issue.create"},
		{name: "max segments event", webhookName: "default", eventName: strings.Repeat("a.", MaxBucketWebhookEventSegments-1) + "z"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			subject, err := BuildBucketWebhookSubject(accountID, bucketID, serviceID, tc.webhookName, tc.eventName)
			// Valid inputs must construct an exact 6+-segment bucket-isolated subject.
			if err != nil {
				t.Fatalf("BuildBucketWebhookSubject() error = %v", err)
			}
			want := "webhooks." + accountID.String() + "." + bucketID.String() + "." + serviceID.String() + "." + tc.webhookName + "." + tc.eventName
			// Verify exact canonical segment ordering.
			if subject != want {
				t.Fatalf("subject = %q, want %q", subject, want)
			}

			parsed, err := ParseBucketWebhookSubject(subject)
			// Round-trip parsing must recover every field verbatim.
			if err != nil {
				t.Fatalf("ParseBucketWebhookSubject(%q) error = %v", subject, err)
			}
			if parsed.AccountID != accountID || parsed.BucketID != bucketID || parsed.ServiceID != serviceID ||
				parsed.WebhookName != tc.webhookName || parsed.EventName != tc.eventName {
				t.Fatalf("parsed = %#v, want exact round-trip", parsed)
			}
		})
	}
}

// TestBuildBucketWebhookFilterSubjectHandlesExactAndWildcardEvents verifies exact event filters
// and trailing ">" expansion for explicit "*" grants while keeping webhook_name non-wildcard.
func TestBuildBucketWebhookFilterSubjectHandlesExactAndWildcardEvents(t *testing.T) {
	accountID := uuid.New()
	bucketID := uuid.New()
	serviceID := uuid.New()

	exact, err := BuildBucketWebhookFilterSubject(accountID, bucketID, serviceID, "repo-a", "charge.dispute.created")
	// Exact multi-segment event filter must preserve all dot-separated tokens.
	if err != nil {
		t.Fatalf("exact filter error = %v", err)
	}
	wantExact := "webhooks." + accountID.String() + "." + bucketID.String() + "." + serviceID.String() + ".repo-a.charge.dispute.created"
	if exact != wantExact {
		t.Fatalf("exact filter = %q, want %q", exact, wantExact)
	}

	wild, err := BuildBucketWebhookFilterSubject(accountID, bucketID, serviceID, "default", "*")
	// Explicit "*" token event wildcard expands to trailing ">" so multi-segment events match within the exact webhook.
	if err != nil {
		t.Fatalf("wildcard filter error = %v", err)
	}
	wantWild := "webhooks." + accountID.String() + "." + bucketID.String() + "." + serviceID.String() + ".default.>"
	if wild != wantWild {
		t.Fatalf("wildcard filter = %q, want %q", wild, wantWild)
	}

	// BuildBucketWebhookSubject (publish) must still reject "*" because concrete deliveries cannot publish to wildcards.
	if _, err := BuildBucketWebhookSubject(accountID, bucketID, serviceID, "default", "*"); !errors.Is(err, ErrInvalidBucketWebhookSubject) {
		t.Fatalf("publish with wildcard event = %v, want ErrInvalidBucketWebhookSubject", err)
	}
}

// TestBucketWebhookSubjectsRejectInjectionAttempts verifies fail-closed rejection of NATS
// wildcards, dot smuggling, whitespace, nil UUIDs, and oversized or legacy subjects.
func TestBucketWebhookSubjectsRejectInjectionAttempts(t *testing.T) {
	accountID := uuid.New()
	bucketID := uuid.New()
	serviceID := uuid.New()

	// Reject nil UUIDs on both publish and filter builders.
	if _, err := BuildBucketWebhookSubject(uuid.Nil, bucketID, serviceID, "default", "push"); !errors.Is(err, ErrInvalidBucketWebhookSubject) {
		t.Fatalf("nil account_id error = %v, want ErrInvalidBucketWebhookSubject", err)
	}
	if _, err := BuildBucketWebhookSubject(accountID, uuid.Nil, serviceID, "default", "push"); !errors.Is(err, ErrInvalidBucketWebhookSubject) {
		t.Fatalf("nil bucket_id error = %v, want ErrInvalidBucketWebhookSubject", err)
	}
	if _, err := BuildBucketWebhookSubject(accountID, bucketID, uuid.Nil, "default", "push"); !errors.Is(err, ErrInvalidBucketWebhookSubject) {
		t.Fatalf("nil service_id error = %v, want ErrInvalidBucketWebhookSubject", err)
	}

	// Malicious webhook_name values must fail on both concrete and filter builders.
	badWebhookNames := []string{
		"",
		"*",
		">",
		"repo-*",
		"repo.a",
		"repo..a",
		"repo a",
		"repo\ta",
		"repo\na",
		" default",
		"default ",
		"Default",
		"-leading",
		"repo/a",
		"repo:a",
		strings.Repeat("a", MaxBucketWebhookNameLength+1),
	}
	for _, badName := range badWebhookNames {
		// Concrete subject builder must reject every non-slug webhook_name.
		if _, err := BuildBucketWebhookSubject(accountID, bucketID, serviceID, badName, "push"); !errors.Is(err, ErrInvalidBucketWebhookSubject) {
			t.Fatalf("BuildBucketWebhookSubject(webhookName=%q) = %v, want ErrInvalidBucketWebhookSubject", badName, err)
		}
		// Filter subject builder must also forbid wildcards and smuggling in webhook_name.
		if _, err := BuildBucketWebhookFilterSubject(accountID, bucketID, serviceID, badName, "push"); !errors.Is(err, ErrInvalidBucketWebhookSubject) {
			t.Fatalf("BuildBucketWebhookFilterSubject(webhookName=%q) = %v, want ErrInvalidBucketWebhookSubject", badName, err)
		}
	}

	// Malicious event_name values must fail on both concrete and filter builders.
	badEventNames := []string{
		"",
		">",
		"invoice.*",
		"invoice.>",
		"*.paid",
		"invoice..paid",
		".invoice.paid",
		"invoice.paid.",
		"invoice paid",
		"push\n",
		"push\r",
		"push\t",
		"invoice:paid",
		strings.Repeat("a.", MaxBucketWebhookEventSegments) + "z",
		strings.Repeat("a", MaxBucketWebhookEventLength+1),
	}
	for _, badEvent := range badEventNames {
		// Concrete publish builder must reject malformed or wildcard event names.
		if _, err := BuildBucketWebhookSubject(accountID, bucketID, serviceID, "default", badEvent); !errors.Is(err, ErrInvalidBucketWebhookSubject) {
			t.Fatalf("BuildBucketWebhookSubject(eventName=%q) = %v, want ErrInvalidBucketWebhookSubject", badEvent, err)
		}
		// Filter builder must reject partial wildcards, raw ">", double dots, and whitespace.
		if _, err := BuildBucketWebhookFilterSubject(accountID, bucketID, serviceID, "default", badEvent); !errors.Is(err, ErrInvalidBucketWebhookSubject) {
			t.Fatalf("BuildBucketWebhookFilterSubject(eventName=%q) = %v, want ErrInvalidBucketWebhookSubject", badEvent, err)
		}
	}

	// Raw subject parser must reject legacy layouts, reserved system markers, wildcards, and non-canonical UUIDs.
	badRawSubjects := []string{
		"",
		"other." + accountID.String() + "." + bucketID.String() + "." + serviceID.String() + ".default.push",
		"webhooks." + accountID.String() + "." + serviceID.String() + ".default.push",
		"webhooks." + accountID.String() + ".fused-auth." + bucketID.String() + "." + serviceID.String() + ".fused.auth.connected",
		"webhooks." + accountID.String() + ".fused-bridge." + bucketID.String() + "." + serviceID.String() + ".event",
		"webhooks." + accountID.String() + ".*." + serviceID.String() + ".default.push",
		"webhooks." + accountID.String() + "." + bucketID.String() + ".>.default.push",
		"webhooks." + accountID.String() + "." + bucketID.String() + "." + serviceID.String() + ".*.push",
		"webhooks." + accountID.String() + "." + bucketID.String() + "." + serviceID.String() + ".default.>",
		"webhooks." + accountID.String() + "." + bucketID.String() + "." + serviceID.String() + ".default.invoice..paid",
		"webhooks." + accountID.String() + "." + bucketID.String() + "." + serviceID.String() + ".default.push ",
		"webhooks." + strings.ToUpper(accountID.String()) + "." + bucketID.String() + "." + serviceID.String() + ".default.push",
		"webhooks." + uuid.Nil.String() + "." + bucketID.String() + "." + serviceID.String() + ".default.push",
	}
	for _, raw := range badRawSubjects {
		// Every malformed or non-bucket-isolated wire subject must fail closed.
		if _, err := ParseBucketWebhookSubject(raw); !errors.Is(err, ErrInvalidBucketWebhookSubject) {
			t.Fatalf("ParseBucketWebhookSubject(%q) = %v, want ErrInvalidBucketWebhookSubject", raw, err)
		}
	}
}

// TestNormalizeBucketWebhookNameDefaultsAndValidates ensures omitted names default cleanly
// while whitespace or wildcard inputs still fail closed.
func TestNormalizeBucketWebhookNameDefaultsAndValidates(t *testing.T) {
	got, err := NormalizeBucketWebhookName("")
	// Empty input resolves to the canonical default webhook slot.
	if err != nil || got != DefaultBucketWebhookName {
		t.Fatalf("NormalizeBucketWebhookName(\"\") = (%q, %v), want (%q, nil)", got, err, DefaultBucketWebhookName)
	}
	got, err = NormalizeBucketWebhookName("Repo-A_1")
	// Mixed-case valid slugs normalize cleanly to lowercase.
	if err != nil || got != "repo-a_1" {
		t.Fatalf("NormalizeBucketWebhookName(\"Repo-A_1\") = (%q, %v), want (\"repo-a_1\", nil)", got, err)
	}
	// Whitespace-padded or dotted names must be rejected rather than silently rewritten.
	for _, invalid := range []string{" ", " repo-a ", "repo.a", "*", ">"} {
		if _, err := NormalizeBucketWebhookName(invalid); !errors.Is(err, ErrInvalidBucketWebhookSubject) {
			t.Fatalf("NormalizeBucketWebhookName(%q) = %v, want ErrInvalidBucketWebhookSubject", invalid, err)
		}
	}
}
