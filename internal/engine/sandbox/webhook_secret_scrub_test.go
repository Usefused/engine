package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/signaturepolicy"
	"github.com/Usefused/engine/internal/shared/webhooklifecycle"
	"github.com/google/uuid"
)

// TestWebhookLifecycleSecretExtractionAndScrubbing verifies mandatory extraction,
// [REDACTED] replacement on both success and error bodies, and fail-closed rejection
// of missing or ambiguous secret declarations.
func TestWebhookLifecycleSecretExtractionAndScrubbing(t *testing.T) {
	// Success response extracts secret and scrubs both the path and echoed occurrences.
	raw := []byte(`{"id":"sub_1","signing_secret":"whsec_top_secret","note":"echo whsec_top_secret"}`)
	extracted, scrubbed, err := ExtractAndScrubWebhookSecrets(raw, []string{"$.signing_secret"})
	// Valid single-secret extraction must succeed without error.
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Extracted slice must contain the exact raw secret once.
	if len(extracted) != 1 || extracted[0] != "whsec_top_secret" {
		t.Fatalf("extracted = %v, want [whsec_top_secret]", extracted)
	}
	// Scrubbed payload must never retain the raw secret and must substitute [REDACTED].
	if strings.Contains(string(scrubbed), "whsec_top_secret") || !strings.Contains(string(scrubbed), RedactedWebhookSecret) {
		t.Fatalf("scrubbed body leaked secret or missed [REDACTED]: %s", string(scrubbed))
	}

	// Error body scrubbing redacts both declared path values and extra known secrets.
	errBody := []byte(`{"error":"bad request","signing_secret":"whsec_err","detail":"tok_chan_99"}`)
	scrubbedErr := ScrubWebhookSecrets(errBody, []string{"$.signing_secret"}, "tok_chan_99")
	// Neither the path secret nor extraSecrets may remain in scrubbed error output.
	if strings.Contains(string(scrubbedErr), "whsec_err") || strings.Contains(string(scrubbedErr), "tok_chan_99") {
		t.Fatalf("error body leaked secrets: %s", string(scrubbedErr))
	}

	// Missing secret fails closed.
	if _, _, err := ExtractAndScrubWebhookSecrets([]byte(`{"id":"sub_1"}`), []string{"$.signing_secret"}); !errors.Is(err, ErrWebhookSecretMissing) {
		t.Fatalf("missing secret err = %v, want ErrWebhookSecretMissing", err)
	}

	// Ambiguous wildcard selector fails closed.
	if _, _, err := ExtractAndScrubWebhookSecrets([]byte(`{"secrets":["a","b"]}`), []string{"$.secrets.*"}); !errors.Is(err, ErrWebhookSecretAmbiguous) {
		t.Fatalf("wildcard selector err = %v, want ErrWebhookSecretAmbiguous", err)
	}

	// Non-scalar container at secret path fails closed as ambiguous.
	if _, _, err := ExtractAndScrubWebhookSecrets([]byte(`{"signing_secret":{"a":"1"}}`), []string{"$.signing_secret"}); !errors.Is(err, ErrWebhookSecretAmbiguous) {
		t.Fatalf("object secret err = %v, want ErrWebhookSecretAmbiguous", err)
	}

	// Multiple conflicting secrets fail closed as ambiguous.
	if _, _, err := ExtractAndScrubWebhookSecrets([]byte(`{"s1":"aaa","s2":"bbb"}`), []string{"$.s1", "$.s2"}); !errors.Is(err, ErrWebhookSecretAmbiguous) {
		t.Fatalf("conflicting secrets err = %v, want ErrWebhookSecretAmbiguous", err)
	}

	// Float and overflowing JSON numbers must be rejected as ambiguous rather than coercing to "0",
	// while still scrubbing echoed copies from the returned bytes.
	if _, scrubbedFloat, err := ExtractAndScrubWebhookSecrets([]byte(`{"signing_secret":12.34,"echo":"12.34"}`), []string{"$.signing_secret"}); !errors.Is(err, ErrWebhookSecretAmbiguous) || strings.Contains(string(scrubbedFloat), "12.34") {
		t.Fatalf("float secret err=%v scrubbed=%s, want ErrWebhookSecretAmbiguous and redacted", err, string(scrubbedFloat))
	}
	const hugeNum = "99999999999999999999999999"
	if _, scrubbedOverflow, err := ExtractAndScrubWebhookSecrets([]byte(`{"signing_secret":`+hugeNum+`,"echo":"`+hugeNum+`"}`), []string{"$.signing_secret"}); !errors.Is(err, ErrWebhookSecretAmbiguous) || strings.Contains(string(scrubbedOverflow), hugeNum) {
		t.Fatalf("overflow secret err=%v scrubbed=%s, want ErrWebhookSecretAmbiguous and redacted", err, string(scrubbedOverflow))
	}

	// Exact int64 JSON numbers succeed using their original digits.
	if gotInt, scrubbedInt, err := ExtractAndScrubWebhookSecrets([]byte(`{"signing_secret":9876543210}`), []string{"$.signing_secret"}); err != nil || len(gotInt) != 1 || gotInt[0] != "9876543210" || strings.Contains(string(scrubbedInt), "9876543210") {
		t.Fatalf("int secret got=%v scrubbed=%s err=%v", gotInt, string(scrubbedInt), err)
	}

	// JSON Pointer with empty segment ("/a//b") must fail closed as ambiguous.
	if _, _, err := ExtractAndScrubWebhookSecrets([]byte(`{"a":{"b":"whsec_ptr"}}`), []string{"/a//b"}); !errors.Is(err, ErrWebhookSecretAmbiguous) {
		t.Fatalf("empty pointer segment err = %v, want ErrWebhookSecretAmbiguous", err)
	}

	// Invalid path combined with a valid path must still scrub the valid secret path before returning the error.
	if _, scrubbedMixed, err := ExtractAndScrubWebhookSecrets([]byte(`{"signing_secret":"whsec_must_scrub"}`), []string{"/a//b", "$.signing_secret"}); !errors.Is(err, ErrWebhookSecretAmbiguous) || strings.Contains(string(scrubbedMixed), "whsec_must_scrub") {
		t.Fatalf("mixed paths err=%v scrubbed=%s, want ErrWebhookSecretAmbiguous with valid path scrubbed", err, string(scrubbedMixed))
	}

	// Container secret leaves must be redacted from echoed copies without returning them as extracted secrets.
	containerBody := []byte(`{"signing_secret":{"nested":"whsec_leaf_echo","pin":424242},"note":"whsec_leaf_echo / 424242"}`)
	extractedContainer, scrubbedContainer, err := ExtractAndScrubWebhookSecrets(containerBody, []string{"$.signing_secret"})
	// Container secrets must return no extracted secret values alongside ErrWebhookSecretAmbiguous.
	if !errors.Is(err, ErrWebhookSecretAmbiguous) || len(extractedContainer) != 0 {
		t.Fatalf("container secret extracted=%v err=%v, want nil and ErrWebhookSecretAmbiguous", extractedContainer, err)
	}
	// Scalar leaf strings and numbers inside the rejected container must be scrubbed from echoed fields.
	if strings.Contains(string(scrubbedContainer), "whsec_leaf_echo") || strings.Contains(string(scrubbedContainer), "424242") {
		t.Fatalf("container leaf secret leaked in scrubbed body: %s", string(scrubbedContainer))
	}
}

// TestWebhookLifecycleCoordinatorScrubsSecretsAndFailsClosed verifies coordinator registration
// fails closed when a declared signing_secret_path is missing or ambiguous, and scrubs both
// signing secrets and echoed channel tokens before persisting non-secret state JSON.
func TestWebhookLifecycleCoordinatorScrubsSecretsAndFailsClosed(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	masterKey := testWebhookLifecycleMasterKey()

	newContract := func() *webhooklifecycle.Config {
		return &webhooklifecycle.Config{
			Version: webhooklifecycle.Version,
			Scope:   webhooklifecycle.ScopeWorkspace,
			Verify:  &webhooklifecycle.VerifyConfig{Mode: webhooklifecycle.VerifyInherited},
			Register: webhooklifecycle.OperationStep{
				OperationID: "webhooks.create",
				Extract: &webhooklifecycle.ResponseExtract{
					RemoteIDPath:      "id",
					SigningSecretPath: "secret",
					StatePaths: map[string]string{
						"echo": "debug_echo",
					},
				},
			},
		}
	}

	// 1. Missing declared signing secret fails closed with webhook_secret_missing.
	t.Run("missing_signing_secret_fails_closed", func(t *testing.T) {
		repo := newWebhookLifecycleTestStore()
		subID, webhookID, bucketID, svcID, verID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
		sub := store.WebhookSubscription{
			ID: subID, WebhookID: webhookID, ServiceID: svcID, ServiceVersionID: verID,
			BucketID: bucketID, Scope: webhooklifecycle.ScopeWorkspace,
			Status: store.WebhookSubscriptionStatusPending, ChannelID: "chan-1", LeaseOwner: "worker-1",
		}
		repo.putSub(sub)
		coord := NewWebhookLifecycleCoordinator(repo, masterKey,
			WithWebhookLifecycleClock(func() time.Time { return now }),
			WithWebhookLifecycleOperationExecutor(func(context.Context, store.BucketWebhook, store.WebhookSubscription, string, map[string]any) (int, json.RawMessage, error) {
				return http.StatusCreated, json.RawMessage(`{"id":"we_123"}`), nil
			}),
		)
		res, err := coord.ProcessClaimedSubscription(context.Background(), store.WebhookSubscriptionClaim{
			Webhook:      store.BucketWebhook{ID: webhookID, BucketID: bucketID, ServiceID: svcID, ServiceVersionID: verID, LifecyclePolicy: newContract()},
			Subscription: sub,
		})
		// Registration must fail closed rather than activating a subscription without its signing secret.
		if err == nil || res.FailureCode != "webhook_secret_missing" {
			t.Fatalf("got res=%#v err=%v, want FailureCode=webhook_secret_missing", res, err)
		}
		stored := repo.getSub(subID)
		// Subscription must stay in renew_failed rather than active.
		if stored.Status != store.WebhookSubscriptionStatusRenewFailed {
			t.Fatalf("stored status = %q, want renew_failed", stored.Status)
		}
	})

	// 2. Echoed signing secret in a state path is scrubbed to [REDACTED] while encrypted secret decrypts cleanly.
	t.Run("scrubs_echoed_secret_from_persisted_state", func(t *testing.T) {
		repo := newWebhookLifecycleTestStore()
		subID, webhookID, bucketID, svcID, verID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
		sub := store.WebhookSubscription{
			ID: subID, WebhookID: webhookID, ServiceID: svcID, ServiceVersionID: verID,
			BucketID: bucketID, Scope: webhooklifecycle.ScopeWorkspace,
			Status: store.WebhookSubscriptionStatusPending, ChannelID: "chan-2", LeaseOwner: "worker-1",
		}
		repo.putSub(sub)
		const rawSecret = "whsec_never_in_state_42"
		coord := NewWebhookLifecycleCoordinator(repo, masterKey,
			WithWebhookLifecycleClock(func() time.Time { return now }),
			WithWebhookLifecycleOperationExecutor(func(context.Context, store.BucketWebhook, store.WebhookSubscription, string, map[string]any) (int, json.RawMessage, error) {
				return http.StatusCreated, json.RawMessage(`{"id":"we_456","secret":"` + rawSecret + `","debug_echo":"received ` + rawSecret + `"}`), nil
			}),
		)
		res, err := coord.ProcessClaimedSubscription(context.Background(), store.WebhookSubscriptionClaim{
			Webhook:      store.BucketWebhook{ID: webhookID, BucketID: bucketID, ServiceID: svcID, ServiceVersionID: verID, LifecyclePolicy: newContract()},
			Subscription: sub,
		})
		// Valid registration with a declared signing secret must activate cleanly.
		if err != nil || res.Outcome != WebhookLifecycleOutcomeRegistered {
			t.Fatalf("got res=%#v err=%v, want registered", res, err)
		}
		stored := repo.getSub(subID)
		// Persisted non-secret state JSON must redact echoed signing secret occurrences.
		if strings.Contains(string(stored.State), rawSecret) || !strings.Contains(string(stored.State), RedactedWebhookSecret) {
			t.Fatalf("persisted state leaked secret or missed redaction: %s", string(stored.State))
		}
		plain, decErr := DecryptWebhookSubscriptionSecret(masterKey, stored.SecretCiphertext)
		// Encrypted verification secret slot must still hold the exact unredacted provider signing secret.
		if decErr != nil || plain != rawSecret {
			t.Fatalf("decrypted secret = %q err=%v, want %q", plain, decErr, rawSecret)
		}
	})

	// 3. Echoed channelToken in a prepare step response is scrubbed to [REDACTED] before persisting state JSONB.
	t.Run("scrubs_echoed_channel_token_from_prepare_step_state", func(t *testing.T) {
		repo := newWebhookLifecycleTestStore()
		subID, webhookID, bucketID, svcID, verID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
		sub := store.WebhookSubscription{
			ID: subID, WebhookID: webhookID, ServiceID: svcID, ServiceVersionID: verID,
			BucketID: bucketID, Scope: webhooklifecycle.ScopeWorkspace,
			Status: store.WebhookSubscriptionStatusPending, ChannelID: "chan-prepare-1", LeaseOwner: "worker-1",
		}
		repo.putSub(sub)
		contract := &webhooklifecycle.Config{
			Version: webhooklifecycle.Version,
			Scope:   webhooklifecycle.ScopeWorkspace,
			Verify: &webhooklifecycle.VerifyConfig{
				Mode:         webhooklifecycle.VerifyChannelToken,
				ChannelID:    &signaturepolicy.ValueSource{Location: signaturepolicy.LocationHeader, Name: "X-Channel-ID"},
				ChannelToken: &signaturepolicy.ValueSource{Location: signaturepolicy.LocationHeader, Name: "X-Channel-Token"},
			},
			Prepare: []webhooklifecycle.OperationStep{
				{
					OperationID: "webhooks.prepare",
					Bindings: []webhooklifecycle.ParameterBinding{
						{Location: webhooklifecycle.BindingLocationBody, Name: "token", Value: "${webhook.channel_token}"},
					},
					Extract: &webhooklifecycle.ResponseExtract{
						StatePaths: map[string]string{
							"cursor":       "cursor",
							"prepare_echo": "debug_echo",
						},
					},
				},
			},
			Register: webhooklifecycle.OperationStep{
				OperationID: "webhooks.register",
				Bindings: []webhooklifecycle.ParameterBinding{
					{Location: webhooklifecycle.BindingLocationBody, Name: "id", Value: "${webhook.channel_id}"},
					{Location: webhooklifecycle.BindingLocationBody, Name: "cursor", Value: "${webhook.state.cursor}"},
					{Location: webhooklifecycle.BindingLocationBody, Name: "token", Value: "${webhook.channel_token}"},
				},
				Extract: &webhooklifecycle.ResponseExtract{
					RemoteIDPath: "id",
				},
			},
		}
		var capturedChannelToken string
		coord := NewWebhookLifecycleCoordinator(repo, masterKey,
			WithWebhookLifecycleClock(func() time.Time { return now }),
			WithWebhookLifecycleOperationExecutor(func(_ context.Context, _ store.BucketWebhook, _ store.WebhookSubscription, opID string, params map[string]any) (int, json.RawMessage, error) {
				// Echo the Engine-generated channel token back in the prepare response to test state scrubbing.
				if opID == "webhooks.prepare" {
					tok, _ := params["token"].(string)
					capturedChannelToken = tok
					return http.StatusOK, json.RawMessage(`{"cursor":"cur_prep_1","debug_echo":"prepare saw ` + tok + `"}`), nil
				}
				return http.StatusCreated, json.RawMessage(`{"id":"we_prep_789"}`), nil
			}),
		)
		res, err := coord.ProcessClaimedSubscription(context.Background(), store.WebhookSubscriptionClaim{
			Webhook:      store.BucketWebhook{ID: webhookID, BucketID: bucketID, ServiceID: svcID, ServiceVersionID: verID, LifecyclePolicy: contract},
			Subscription: sub,
		})
		// Registration with a prepare step must activate cleanly once channelToken is generated and extracted.
		if err != nil || res.Outcome != WebhookLifecycleOutcomeRegistered {
			t.Fatalf("got res=%#v err=%v, want registered", res, err)
		}
		// Ensure the test actually observed a non-empty generated channelToken in the prepare step.
		if capturedChannelToken == "" {
			t.Fatal("expected prepare step to receive generated channelToken")
		}
		stored := repo.getSub(subID)
		stateText := string(stored.State)
		// Non-secret cursor must survive while the echoed channelToken is replaced with [REDACTED].
		if !strings.Contains(stateText, "cur_prep_1") || strings.Contains(stateText, capturedChannelToken) || !strings.Contains(stateText, RedactedWebhookSecret) {
			t.Fatalf("prepare persisted state leaked channelToken or lost cursor/redaction: %s", stateText)
		}
		plain, decErr := DecryptWebhookSubscriptionSecret(masterKey, stored.SecretCiphertext)
		// Encrypted verification secret slot must retain the exact unredacted channelToken.
		if decErr != nil || plain != capturedChannelToken {
			t.Fatalf("decrypted channelToken = %q err=%v, want %q", plain, decErr, capturedChannelToken)
		}
	})
}
