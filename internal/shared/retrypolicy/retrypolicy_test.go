package retrypolicy

import (
	"encoding/json"
	"testing"
)

const canonicalRetryV3 = `{"version":3,"rules":[{"predicates":{"methods":["GET"],"operation_kinds":["read"],"statuses":[{"min":429,"max":429}],"errors":[],"body_replayability":"any","idempotency_key":{"requirement":"any"},"required_provider_headers":[]},"action":{"max_attempts":3,"max_elapsed_ms":30000,"backoff":{"strategy":"exponential","base_delay_ms":250,"max_delay_ms":5000,"jitter_ms":100},"retry_after_headers":[]}}]}`

// TestCanonicalRetryV3Validates proves the standalone Engine accepts its exact
// retry v3 boundary without loading data from a sibling repository.
func TestCanonicalRetryV3Validates(t *testing.T) {
	var config Config
	if err := json.Unmarshal([]byte(canonicalRetryV3), &config); err != nil {
		t.Fatal(err)
	}
	if err := Validate(&config); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestLegacyRetryConfigFailsClosed(t *testing.T) {
	for _, raw := range []string{
		`{"strategy":"fixed","max_retries":2,"backoff_ms":100}`,
		`{"version":3,"rules":[],"unknown":true}`,
		`{"version":3,"rules":[]} {}`,
	} {
		var config Config
		if err := json.Unmarshal([]byte(raw), &config); err == nil {
			t.Fatalf("non-canonical retry contract unexpectedly accepted: %s", raw)
		}
	}
}

// TestRetryPolicySharedHelpers checks the exported enum, bounds, and HTTP
// idempotency classification shared by policy compilation and Engine retries.
func TestRetryPolicySharedHelpers(t *testing.T) {
	if MaxV3Attempts != 16 || MaxV3ElapsedMs != 86_400_000 {
		t.Fatalf("unexpected bounds: maxAttempts=%d maxElapsedMs=%d", MaxV3Attempts, MaxV3ElapsedMs)
	}
	for _, kind := range []OperationKind{OperationRead, OperationWrite, OperationDelete, OperationStream, OperationQuery, OperationMutation} {
		if !ValidOperationKind(kind) {
			t.Fatalf("expected ValidOperationKind(%q) = true", kind)
		}
	}
	if ValidOperationKind("bogus") {
		t.Fatal("expected ValidOperationKind(\"bogus\") = false")
	}
	for _, method := range []string{"GET", "get", " HEAD ", "PUT", "DELETE", "OPTIONS", "TRACE", "QUERY"} {
		if MethodRequiresIdempotencyKey(method) {
			t.Fatalf("expected MethodRequiresIdempotencyKey(%q) = false", method)
		}
	}
	for _, method := range []string{"", "  ", "POST", "PATCH", "CONNECT", "LOCK"} {
		if !MethodRequiresIdempotencyKey(method) {
			t.Fatalf("expected MethodRequiresIdempotencyKey(%q) = true", method)
		}
	}
}

// TestExtensionMethodRetryRequiresReplayProof verifies that non-standard HTTP
// methods (such as LOCK) reuse MethodRequiresIdempotencyKey during validation
// and fail closed unless body replayability and an idempotency key are required.
func TestExtensionMethodRetryRequiresReplayProof(t *testing.T) {
	unsafeRaw := `{"version":3,"rules":[{"predicates":{"methods":["LOCK"],"operation_kinds":["read"],"statuses":[{"min":503,"max":503}],"errors":[],"body_replayability":"any","idempotency_key":{"requirement":"any"},"required_provider_headers":[]},"action":{"max_attempts":2,"max_elapsed_ms":5000,"backoff":{"strategy":"fixed","base_delay_ms":100,"max_delay_ms":100,"jitter_ms":0},"retry_after_headers":[]}}]}`
	var unsafeCfg Config
	// Config.UnmarshalJSON invokes Validate, so LOCK without replay/idempotency proof must fail closed.
	if err := json.Unmarshal([]byte(unsafeRaw), &unsafeCfg); err == nil {
		t.Fatal("expected extension method LOCK retry without replay/idempotency proof to fail unmarshal validation")
	}

	safeRaw := `{"version":3,"rules":[{"predicates":{"methods":["LOCK"],"operation_kinds":["read"],"statuses":[{"min":503,"max":503}],"errors":[],"body_replayability":"replayable","idempotency_key":{"requirement":"required","header":"Idempotency-Key"},"required_provider_headers":[]},"action":{"max_attempts":2,"max_elapsed_ms":5000,"backoff":{"strategy":"fixed","base_delay_ms":100,"max_delay_ms":100,"jitter_ms":0},"retry_after_headers":[]}}]}`
	var safeCfg Config
	if err := json.Unmarshal([]byte(safeRaw), &safeCfg); err != nil {
		t.Fatalf("expected extension method LOCK retry with replay/idempotency proof to validate: %v", err)
	}
	// Mutating the decoded policy to drop the idempotency requirement must also fail direct Validate calls.
	safeCfg.Rules[0].Predicates.IdempotencyKey = IdempotencyKeyPredicate{Requirement: IdempotencyKeyAny}
	if err := Validate(&safeCfg); err == nil {
		t.Fatal("expected extension method LOCK retry without required idempotency key to fail Validate")
	}
}
