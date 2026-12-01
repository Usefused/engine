package api

import (
	"testing"

	"github.com/Usefused/engine/internal/shared/signaturepolicy"
)

// TestSignaturePolicyWebhookSecretPlaceholderAllowsMultipleRegistrations verifies that a single service policy
// using ${webhook.secret} admits distinct per-registration bucket secrets while still failing closed when absent.
func TestSignaturePolicyWebhookSecretPlaceholderAllowsMultipleRegistrations(t *testing.T) {
	policy := &signaturepolicy.Config{
		Version: 3,
		Rules: []signaturepolicy.Rule{
			{
				Name: "stripe_signed_event",
				Kind: signaturepolicy.RuleEvent,
				Verification: signaturepolicy.Verification{
					Kind: signaturepolicy.VerificationSignature,
					Signature: &signaturepolicy.SignatureVerification{
						SecretRef: signaturepolicy.WebhookSecretPlaceholder,
						Signature: signaturepolicy.ValueSource{
							Location: signaturepolicy.LocationHeader,
							Name:     "Stripe-Signature",
							Field:    &signaturepolicy.HeaderFieldExtraction{Key: "v1", Separator: ",", Assignment: "="},
						},
						Components: []signaturepolicy.InputComponent{
							{
								Kind: signaturepolicy.ComponentSource,
								Source: &signaturepolicy.ValueSource{
									Location: signaturepolicy.LocationHeader,
									Name:     "Stripe-Signature",
									Field:    &signaturepolicy.HeaderFieldExtraction{Key: "t", Separator: ",", Assignment: "="},
								},
							},
							{Kind: signaturepolicy.ComponentRawBody},
						},
						Algorithm:          signaturepolicy.AlgorithmHMACSHA256,
						Encoding:           signaturepolicy.EncodingHex,
						Comparison:         signaturepolicy.ComparisonConstantTime,
						ComponentSeparator: ".",
					},
				},
			},
		},
	}

	// Policy validation must accept ${webhook.secret} without embedding any literal secret.
	if err := signaturepolicy.Validate(policy); err != nil {
		t.Fatalf("signaturepolicy.Validate rejected ${webhook.secret}: %v", err)
	}
	// Multiple registrations on the same service may bind to distinct bucket secrets.
	for _, ref := range []string{"${bucket.margin.secret.margin_stripe_webhook}", "${bucket.default.secret.stripe_billing_signing}"} {
		if err := validateSignaturePolicyBinding(policy, ref, "https://eng.usefused.com"); err != nil {
			t.Fatalf("expected registration secret %q to bind cleanly: %v", ref, err)
		}
	}
	// A registration omitting its secret must fail closed when the policy uses ${webhook.secret}.
	if err := validateSignaturePolicyBinding(policy, "", "https://eng.usefused.com"); err == nil {
		t.Fatal("expected empty registration secret to be rejected")
	}
}
