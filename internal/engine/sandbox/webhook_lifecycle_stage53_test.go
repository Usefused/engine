package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/store"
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
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(extracted) != 1 || extracted[0] != "whsec_top_secret" {
		t.Fatalf("extracted = %v, want [whsec_top_secret]", extracted)
	}
	if strings.Contains(string(scrubbed), "whsec_top_secret") || !strings.Contains(string(scrubbed), RedactedWebhookSecret) {
		t.Fatalf("scrubbed body leaked secret or missed [REDACTED]: %s", string(scrubbed))
	}

	// Error body scrubbing redacts both declared path values and extra known secrets.
	errBody := []byte(`{"error":"bad request","signing_secret":"whsec_err","detail":"tok_chan_99"}`)
	scrubbedErr := ScrubWebhookSecrets(errBody, []string{"$.signing_secret"}, "tok_chan_99")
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
	if !errors.Is(err, ErrWebhookSecretAmbiguous) || len(extractedContainer) != 0 {
		t.Fatalf("container secret extracted=%v err=%v, want nil and ErrWebhookSecretAmbiguous", extractedContainer, err)
	}
	if strings.Contains(string(scrubbedContainer), "whsec_leaf_echo") || strings.Contains(string(scrubbedContainer), "424242") {
		t.Fatalf("container leaf secret leaked in scrubbed body: %s", string(scrubbedContainer))
	}
}

// TestIsAmbiguousRegisterError verifies transport uncertainty detection covers timeout, EOF, and reset errors.
func TestIsAmbiguousRegisterError(t *testing.T) {
	// Every listed transport uncertainty case must pause automatic register retries.
	for _, err := range []error{
		context.DeadlineExceeded,
		io.EOF,
		io.ErrUnexpectedEOF,
		errors.New("dial tcp timeout"),
		errors.New("read: connection reset by peer"),
		errors.New("write: broken pipe"),
	} {
		if !IsAmbiguousRegisterError(err) {
			t.Fatalf("expected IsAmbiguousRegisterError(%v) = true", err)
		}
	}
	// Ordinary validation or nil errors must not be flagged ambiguous.
	if IsAmbiguousRegisterError(nil) || IsAmbiguousRegisterError(errors.New("invalid json")) {
		t.Fatal("expected nil/validation errors not to be ambiguous")
	}
}

// stage53HookExecutor double captures register/remove requests and returns deterministic outcomes.
type stage53HookExecutor struct {
	registerFn func(context.Context, WebhookLifecycleHookRegisterRequest) (WebhookLifecycleHookRegisterResult, error)
	removeFn   func(context.Context, WebhookLifecycleHookRemoveRequest) (WebhookLifecycleHookRemoveResult, error)
}

// RegisterWebhookHook delegates to the test fixture's register handler.
func (f *stage53HookExecutor) RegisterWebhookHook(ctx context.Context, req WebhookLifecycleHookRegisterRequest) (WebhookLifecycleHookRegisterResult, error) {
	return f.registerFn(ctx, req)
}

// RemoveWebhookHook delegates to the test fixture's remove handler.
func (f *stage53HookExecutor) RemoveWebhookHook(ctx context.Context, req WebhookLifecycleHookRemoveRequest) (WebhookLifecycleHookRemoveResult, error) {
	return f.removeFn(ctx, req)
}

// TestWebhookLifecycleAppHookCoordination verifies coordinator routing for useWebhook hooks:
// secret extraction, ambiguous register pausing, pinned remove attribution, and blocked cleanup.
func TestWebhookLifecycleAppHookCoordination(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	masterKey := testWebhookLifecycleMasterKey()
	appID := uuid.New()
	regEntry := "entry_wh_reg"
	remEntry := "entry_wh_rem"
	lifecycle := &webhooklifecycle.Config{
		Version: webhooklifecycle.Version,
		Scope:   webhooklifecycle.ScopeWorkspace,
		Verify:  &webhooklifecycle.VerifyConfig{Mode: webhooklifecycle.VerifyInherited},
		Register: webhooklifecycle.OperationStep{
			OperationID: "createWebhook",
			Extract:     &webhooklifecycle.ResponseExtract{RemoteIDPath: "$.id", SigningSecretPath: "$.secret"},
		},
	}

	makeClaim := func(status store.WebhookSubscriptionStatus, remoteID string) store.WebhookSubscriptionClaim {
		return store.WebhookSubscriptionClaim{
			Subscription: store.WebhookSubscription{
				ID:                  uuid.New(),
				WebhookID:           uuid.New(),
				ServiceID:           uuid.New(),
				ServiceVersionID:    uuid.New(),
				Scope:               webhooklifecycle.ScopeWorkspace,
				Status:              status,
				ChannelID:           "chan-53",
				RemoteID:            remoteID,
				LeaseOwner:          "worker-53",
				RegisteringAppID:    &appID,
				RegisterHookEntryID: &regEntry,
				RemoveHookEntryID:   &remEntry,
			},
			Webhook: store.WorkspaceWebhook{
				CallbackURL:     "https://engine.test/webhooks/cb",
				LifecyclePolicy: lifecycle,
				ManagedConfig:   &store.WebhookManagedConfig{Events: []string{"issue.opened"}},
			},
		}
	}

	t.Run("registers and encrypts extracted secret", func(t *testing.T) {
		mem := newWebhookLifecycleTestStore()
		claim := makeClaim(store.WebhookSubscriptionStatusPending, "")
		subCopy := claim.Subscription
		mem.subs[claim.Subscription.ID] = &subCopy
		coord := NewWebhookLifecycleCoordinator(mem, masterKey,
			WithWebhookLifecycleClock(func() time.Time { return now }),
			WithWebhookLifecycleHookExecutor(&stage53HookExecutor{
				registerFn: func(_ context.Context, req WebhookLifecycleHookRegisterRequest) (WebhookLifecycleHookRegisterResult, error) {
					if req.CallbackURL != "https://engine.test/webhooks/cb" {
						t.Fatalf("unexpected callback URL: %q", req.CallbackURL)
					}
					return WebhookLifecycleHookRegisterResult{
						RemoteID:         "rem_53",
						StatusCode:       http.StatusCreated,
						ExtractedSecrets: []string{"whsec_53"},
					}, nil
				},
			}),
		)
		res, err := coord.ProcessClaimedSubscription(context.Background(), claim)
		if err != nil || res.Outcome != WebhookLifecycleOutcomeRegistered {
			t.Fatalf("res=%+v err=%v", res, err)
		}
		stored := mem.subs[claim.Subscription.ID]
		plain, decErr := DecryptWebhookSubscriptionSecret(masterKey, stored.SecretCiphertext)
		if decErr != nil || plain != "whsec_53" {
			t.Fatalf("decrypted secret = %q err=%v", plain, decErr)
		}
	})

	t.Run("ambiguous register pauses retries in far future", func(t *testing.T) {
		mem := newWebhookLifecycleTestStore()
		claim := makeClaim(store.WebhookSubscriptionStatusPending, "")
		subCopy := claim.Subscription
		mem.subs[claim.Subscription.ID] = &subCopy
		coord := NewWebhookLifecycleCoordinator(mem, masterKey,
			WithWebhookLifecycleClock(func() time.Time { return now }),
			WithWebhookLifecycleHookExecutor(&stage53HookExecutor{
				registerFn: func(_ context.Context, _ WebhookLifecycleHookRegisterRequest) (WebhookLifecycleHookRegisterResult, error) {
					return WebhookLifecycleHookRegisterResult{Ambiguous: true, ErrorCode: "register_outcome_ambiguous"}, context.DeadlineExceeded
				},
			}),
		)
		res, _ := coord.ProcessClaimedSubscription(context.Background(), claim)
		if res.Outcome != WebhookLifecycleOutcomeReconciliationRequired {
			t.Fatalf("outcome = %q, want reconciliation_required", res.Outcome)
		}
		stored := mem.subs[claim.Subscription.ID]
		if stored.NextActionAt.Year() < 9000 {
			t.Fatalf("expected far-future pause on ambiguous register, got %v", stored.NextActionAt)
		}
	})

	t.Run("revoked credentials block cleanup and stop blind retries", func(t *testing.T) {
		mem := newWebhookLifecycleTestStore()
		claim := makeClaim(store.WebhookSubscriptionStatusDraining, "rem_old_53")
		subCopy := claim.Subscription
		mem.subs[claim.Subscription.ID] = &subCopy
		coord := NewWebhookLifecycleCoordinator(mem, masterKey,
			WithWebhookLifecycleClock(func() time.Time { return now }),
			WithWebhookLifecycleHookExecutor(&stage53HookExecutor{
				removeFn: func(_ context.Context, req WebhookLifecycleHookRemoveRequest) (WebhookLifecycleHookRemoveResult, error) {
					if req.RegisteringAppID != appID || req.RemoveHookEntryID != remEntry || req.RemoteSubscriptionID != "rem_old_53" {
						t.Fatalf("remove request lost immutable pin: %+v", req)
					}
					return WebhookLifecycleHookRemoveResult{
						StatusCode:           http.StatusUnauthorized,
						Blocked:              true,
						CleanupBlockedReason: "credential_revoked",
					}, errors.New("unauthorized")
				},
			}),
		)
		res, _ := coord.ProcessClaimedSubscription(context.Background(), claim)
		if res.Outcome != WebhookLifecycleOutcomeCleanupBlocked {
			t.Fatalf("outcome = %q, want cleanup_blocked", res.Outcome)
		}
		stored := mem.subs[claim.Subscription.ID]
		if stored.Status != store.WebhookSubscriptionStatusDraining || stored.NextActionAt.Year() < 9000 {
			t.Fatalf("expected draining paused in far future, got status=%s next=%v", stored.Status, stored.NextActionAt)
		}
	})

	t.Run("hookExecutor nil fails closed on register, recreate rotation, and remove", func(t *testing.T) {
		mem := newWebhookLifecycleTestStore()
		regClaim := makeClaim(store.WebhookSubscriptionStatusPending, "")
		regCopy := regClaim.Subscription
		mem.subs[regClaim.Subscription.ID] = &regCopy
		rotClaim := makeClaim(store.WebhookSubscriptionStatusActive, "rem_old_rot_nil")
		rotClaim.Webhook.LifecyclePolicy = &webhooklifecycle.Config{
			Version: webhooklifecycle.Version,
			Scope:   webhooklifecycle.ScopeWorkspace,
			Verify:  &webhooklifecycle.VerifyConfig{Mode: webhooklifecycle.VerifyInherited},
			Register: webhooklifecycle.OperationStep{
				OperationID: "createWebhook",
				Extract:     &webhooklifecycle.ResponseExtract{RemoteIDPath: "$.id"},
			},
			Renewal: &webhooklifecycle.RenewalConfig{
				Strategy:            webhooklifecycle.RenewalRecreate,
				RequestedTTLSeconds: 3600,
				DefaultTTLSeconds:   3600,
				RenewBeforeSeconds:  300,
			},
		}
		rotCopy := rotClaim.Subscription
		mem.subs[rotClaim.Subscription.ID] = &rotCopy
		remClaim := makeClaim(store.WebhookSubscriptionStatusDraining, "rem_old_nil")
		remCopy := remClaim.Subscription
		mem.subs[remClaim.Subscription.ID] = &remCopy
		coord := NewWebhookLifecycleCoordinator(mem, masterKey,
			WithWebhookLifecycleClock(func() time.Time { return now }),
		)
		regRes, regErr := coord.ProcessClaimedSubscription(context.Background(), regClaim)
		// Initial register must fail closed when hookExecutor is nil instead of calling executeBoundStep.
		if regErr == nil || regRes.FailureCode != "webhook_hook_executor_unavailable" {
			t.Fatalf("expected register fail-closed when hookExecutor is nil, got res=%+v err=%v", regRes, regErr)
		}
		rotRes, rotErr := coord.ProcessClaimedSubscription(context.Background(), rotClaim)
		// Recreate rotation must also fail closed when hookExecutor is nil rather than falling back to executeBoundStep.
		if rotErr == nil || rotRes.FailureCode != "webhook_hook_executor_unavailable" {
			t.Fatalf("expected recreate rotation fail-closed when hookExecutor is nil, got res=%+v err=%v", rotRes, rotErr)
		}
		remRes, remErr := coord.ProcessClaimedSubscription(context.Background(), remClaim)
		// Removal must fail closed while keeping status = draining instead of marking stopped.
		if remErr == nil || mem.subs[remClaim.Subscription.ID].Status != store.WebhookSubscriptionStatusDraining {
			t.Fatalf("expected remove fail-closed in draining when hookExecutor is nil, got res=%+v err=%v status=%s", remRes, remErr, mem.subs[remClaim.Subscription.ID].Status)
		}
	})

	t.Run("post-2xx empty RemoteID pauses for reconciliation", func(t *testing.T) {
		mem := newWebhookLifecycleTestStore()
		claim := makeClaim(store.WebhookSubscriptionStatusPending, "")
		subCopy := claim.Subscription
		mem.subs[claim.Subscription.ID] = &subCopy
		coord := NewWebhookLifecycleCoordinator(mem, masterKey,
			WithWebhookLifecycleClock(func() time.Time { return now }),
			WithWebhookLifecycleHookExecutor(&stage53HookExecutor{
				registerFn: func(_ context.Context, _ WebhookLifecycleHookRegisterRequest) (WebhookLifecycleHookRegisterResult, error) {
					return WebhookLifecycleHookRegisterResult{
						RemoteID:         "",
						StatusCode:       http.StatusCreated,
						ExtractedSecrets: []string{"whsec_53"},
					}, nil
				},
			}),
		)
		res, _ := coord.ProcessClaimedSubscription(context.Background(), claim)
		if res.Outcome != WebhookLifecycleOutcomeReconciliationRequired || mem.subs[claim.Subscription.ID].NextActionAt.Year() < 9000 {
			t.Fatalf("expected reconciliation_required parked in far future, got res=%+v next=%v", res, mem.subs[claim.Subscription.ID].NextActionAt)
		}
	})

	t.Run("remove reconnect error blocks cleanup", func(t *testing.T) {
		mem := newWebhookLifecycleTestStore()
		claim := makeClaim(store.WebhookSubscriptionStatusDraining, "rem_reconn")
		subCopy := claim.Subscription
		mem.subs[claim.Subscription.ID] = &subCopy
		coord := NewWebhookLifecycleCoordinator(mem, masterKey,
			WithWebhookLifecycleClock(func() time.Time { return now }),
			WithWebhookLifecycleHookExecutor(&stage53HookExecutor{
				removeFn: func(_ context.Context, _ WebhookLifecycleHookRemoveRequest) (WebhookLifecycleHookRemoveResult, error) {
					return WebhookLifecycleHookRemoveResult{}, &ReconnectRequiredError{Reason: "oauth_revoked"}
				},
			}),
		)
		res, _ := coord.ProcessClaimedSubscription(context.Background(), claim)
		if res.Outcome != WebhookLifecycleOutcomeCleanupBlocked {
			t.Fatalf("expected cleanup_blocked on ReconnectRequiredError, got %+v", res)
		}
	})

	t.Run("handleRecreateRotation copies all registering attribution columns", func(t *testing.T) {
		mem := newWebhookLifecycleTestStore()
		familyID := uuid.New()
		rotLifecycle := &webhooklifecycle.Config{
			Version: webhooklifecycle.Version,
			Scope:   webhooklifecycle.ScopeWorkspace,
			Verify:  &webhooklifecycle.VerifyConfig{Mode: webhooklifecycle.VerifyInherited},
			Register: webhooklifecycle.OperationStep{
				OperationID: "createWebhook",
				Extract:     &webhooklifecycle.ResponseExtract{RemoteIDPath: "$.id"},
			},
			Renewal: &webhooklifecycle.RenewalConfig{
				Strategy:            webhooklifecycle.RenewalRecreate,
				RequestedTTLSeconds: 3600,
				DefaultTTLSeconds:   3600,
				RenewBeforeSeconds:  300,
			},
		}
		claim := makeClaim(store.WebhookSubscriptionStatusActive, "rem_old")
		claim.Subscription.RegisteringAppFamilyID = &familyID
		claim.Webhook.LifecyclePolicy = rotLifecycle
		subCopy := claim.Subscription
		mem.subs[claim.Subscription.ID] = &subCopy
		hookCalled := false
		coord := NewWebhookLifecycleCoordinator(mem, masterKey,
			WithWebhookLifecycleClock(func() time.Time { return now }),
			WithWebhookLifecycleOperationExecutor(func(_ context.Context, _ store.WorkspaceWebhook, _ store.WebhookSubscription, _ string, _ map[string]any) (int, json.RawMessage, error) {
				t.Fatal("executeBoundStep operationExecutor must not be called directly during app-owned recreate rotation")
				return 0, nil, nil
			}),
			WithWebhookLifecycleHookExecutor(&stage53HookExecutor{
				registerFn: func(_ context.Context, req WebhookLifecycleHookRegisterRequest) (WebhookLifecycleHookRegisterResult, error) {
					hookCalled = true
					return WebhookLifecycleHookRegisterResult{
						RemoteID:   "rem_new",
						StatusCode: http.StatusCreated,
					}, nil
				},
			}),
		)
		res, err := coord.ProcessClaimedSubscription(context.Background(), claim)
		if err != nil || res.Outcome != WebhookLifecycleOutcomeRotated || !hookCalled {
			t.Fatalf("rotation res=%+v err=%v hookCalled=%v", res, err, hookCalled)
		}
		var replacement *store.WebhookSubscription
		for id, s := range mem.subs {
			// Locate the newly promoted replacement row alongside the draining predecessor.
			if id != claim.Subscription.ID {
				replacement = s
				break
			}
		}
		if replacement == nil {
			t.Fatal("expected replacement subscription after rotation")
		}
		if replacement.RegisteringAppFamilyID == nil || *replacement.RegisteringAppFamilyID != familyID ||
			replacement.RegisteringAppID == nil || *replacement.RegisteringAppID != appID ||
			replacement.RegisterHookEntryID == nil || *replacement.RegisterHookEntryID != regEntry ||
			replacement.RemoveHookEntryID == nil || *replacement.RemoveHookEntryID != remEntry {
			t.Fatalf("replacement lost registering attribution columns: %+v", replacement)
		}
	})
}
