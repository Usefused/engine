package sandbox

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/retrypolicy"
	"github.com/google/uuid"
)

// TestSyntheticKeyDoesNotSendHeaderOrUnlockRetry verifies that an Engine-internal
// step checkpoint key (fused:run:...) neither injects an outbound Idempotency-Key
// header nor sets ContextWithIdempotencyKeyPresent nor enables retry_v3 unsafe POST retries.
func TestSyntheticKeyDoesNotSendHeaderOrUnlockRetry(t *testing.T) {
	synthetic := "fused:run:" + uuid.NewString() + ":call:1"
	// Step 1: paramsWithExecutionHeaders must strip synthetic keys from outbound headers.
	params := paramsWithExecutionHeaders(map[string]any{"amount": 100}, synthetic, "body-hash-1")
	headers, _ := params["_headers"].(map[string]any)
	if _, leaked := headers["Idempotency-Key"]; leaked {
		t.Fatalf("synthetic step key leaked into outbound Idempotency-Key header: %v", headers)
	}

	// Step 2: preparePhysicalExecutionContext keeps local key for Engine storage
	// while keeping provider key and ContextWithIdempotencyKeyPresent strictly false.
	ctx := preparePhysicalExecutionContext(context.Background(), PhysicalExecutionRequest{
		Params:            map[string]any{"amount": 100},
		StepCheckpointKey: synthetic,
		RequestBodyHash:   "body-hash-1",
	})
	if idempotencyKeyFromContext(ctx) != synthetic {
		t.Fatalf("expected local checkpoint key %q, got %q", synthetic, idempotencyKeyFromContext(ctx))
	}
	if providerIdempotencyKeyFromContext(ctx) != "" {
		t.Fatalf("synthetic key promoted to provider context: %q", providerIdempotencyKeyFromContext(ctx))
	}
	if engine.IdempotencyKeyPresentInContext(ctx) {
		t.Fatal("synthetic step key must not unlock ContextWithIdempotencyKeyPresent")
	}

	// Even if a caller mistakenly passed a fused:run:... string in IdempotencyKey,
	// it must still be blocked from provider headers and retry eligibility.
	spoofedCtx := preparePhysicalExecutionContext(context.Background(), PhysicalExecutionRequest{
		Params:          map[string]any{"amount": 100},
		IdempotencyKey:  synthetic,
		RequestBodyHash: "body-hash-1",
	})
	if providerIdempotencyKeyFromContext(spoofedCtx) != "" || engine.IdempotencyKeyPresentInContext(spoofedCtx) {
		t.Fatal("spoofed synthetic key in IdempotencyKey must not become a provider key or unlock retries")
	}

	// Step 3: Verify an unsafe POST returning 503 with a synthetic Idempotency-Key header
	// is NOT retried by retry_v3 (strictly 1 provider attempt).
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	service := &models.Service{
		BaseURL: srv.URL,
		RetryConfig: &models.RetryConfig{
			Version: retrypolicy.Version,
			Rules: []retrypolicy.Rule{{
				Predicates: retrypolicy.Predicates{
					Methods:           []string{http.MethodPost},
					Statuses:          []retrypolicy.StatusRange{{Min: 503, Max: 503}},
					BodyReplayability: retrypolicy.BodyReplayable,
					IdempotencyKey: retrypolicy.IdempotencyKeyPredicate{
						Requirement: retrypolicy.IdempotencyKeyRequired,
						Header:      "Idempotency-Key",
					},
				},
				Action: retrypolicy.Action{
					MaxAttempts:  3,
					MaxElapsedMs: 5000,
					Backoff:      retrypolicy.Backoff{Strategy: retrypolicy.BackoffFixed, BaseDelayMs: 10, MaxDelayMs: 10},
				},
			}},
		},
	}
	obj := &models.IntegrationObject{
		Method:               http.MethodPost,
		Path:                 "/charges",
		SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
	}
	// Supply the synthetic header directly in _headers to verify retry_v3 defense-in-depth.
	reqParams := map[string]any{
		"_headers": map[string]any{"Idempotency-Key": synthetic},
	}
	dispatcher := engine.NewDispatcher()
	stream := engine.NewBoundedBufferStream(1024)
	status, execErr := dispatcher.ExecuteStream(context.Background(), service, obj, reqParams, nil, nil, stream)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 status, got %d (err=%v)", status, execErr)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("unsafe POST with synthetic key retried: got %d attempts, want 1", got)
	}
}

// TestNormalizeProviderIdempotencyKeyAndHeaderStripping verifies the shared
// normalizer drops synthetic keys and paramsWithExecutionHeaders removes
// pre-populated synthetic Idempotency-Key headers even when no new headers are added.
func TestNormalizeProviderIdempotencyKeyAndHeaderStripping(t *testing.T) {
	synthetic := SyntheticStepKeyPrefix + uuid.NewString() + ":call:9"
	if got := normalizeProviderIdempotencyKey("  " + synthetic + "  "); got != "" {
		t.Fatalf("expected synthetic key dropped, got %q", got)
	}
	if got := normalizeProviderIdempotencyKey("  client-key-123  "); got != "client-key-123" {
		t.Fatalf("expected trimmed explicit key, got %q", got)
	}
	// Pre-populated synthetic header under mixed casing must be stripped even with empty key and body hash.
	params := paramsWithExecutionHeaders(map[string]any{
		"amount":   50,
		"_headers": map[string]any{"idempotency-key": synthetic, "X-Trace": "keep"},
	}, "", "")
	headers, _ := params["_headers"].(map[string]any)
	if _, leaked := headers["idempotency-key"]; leaked {
		t.Fatalf("pre-populated synthetic header leaked: %v", headers)
	}
	if headers["X-Trace"] != "keep" {
		t.Fatalf("unrelated header was dropped: %v", headers)
	}
	// Repeated header slice containing a synthetic entry must also be stripped.
	multiParams := paramsWithExecutionHeaders(map[string]any{
		"_headers": map[string]any{"Idempotency-Key": []string{"client-1", synthetic}},
	}, "", "")
	multiHeaders, _ := multiParams["_headers"].(map[string]any)
	if _, leaked := multiHeaders["Idempotency-Key"]; leaked {
		t.Fatalf("repeated synthetic header leaked: %v", multiHeaders)
	}
}
