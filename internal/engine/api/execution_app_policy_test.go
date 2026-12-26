package api

import (
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/retrypolicy"
)

// TestCompileOperationPolicy covers retry(0)/retry(n)/cap-16 compilation,
// unsafe-method idempotency guards, timeout bounds, case-insensitive header
// overrides, protected header rejection, and provenance tracking.
func TestCompileOperationPolicy(t *testing.T) {
	t.Run("retry zero disables retries even for POST without idempotency key", func(t *testing.T) {
		policy, err := CompileOperationPolicy("POST", "",
			PolicyLayerInput{Retry: models.IntPtr(3), Source: "parent"},
			PolicyLayerInput{Retry: models.IntPtr(0), Source: "app"},
		)
		if err != nil {
			t.Fatalf("CompileOperationPolicy failed: %v", err)
		}
		if policy.RetryConfig != nil {
			t.Fatalf("expected nil RetryConfig for retry(0), got %#v", policy.RetryConfig)
		}
		if policy.Sources["retry"] != "app" {
			t.Fatalf("retry provenance = %q, want app", policy.Sources["retry"])
		}
	})

	t.Run("retry(n) compiles to retrypolicy v3 with MaxAttempts n+1", func(t *testing.T) {
		policy, err := CompileOperationPolicy("GET", "read",
			PolicyLayerInput{Retry: models.IntPtr(2), TimeoutMs: models.IntPtr(5000), Source: "service"},
		)
		if err != nil {
			t.Fatalf("CompileOperationPolicy failed: %v", err)
		}
		if policy.RetryConfig == nil {
			t.Fatal("expected non-nil RetryConfig")
		}
		if policy.RetryConfig.Version != retrypolicy.Version {
			t.Fatalf("version = %d, want %d", policy.RetryConfig.Version, retrypolicy.Version)
		}
		if len(policy.RetryConfig.Rules) != 1 || policy.RetryConfig.Rules[0].Action.MaxAttempts != 3 {
			t.Fatalf("unexpected compiled rules: %#v", policy.RetryConfig.Rules)
		}
		if policy.RetryConfig.Rules[0].Action.MaxElapsedMs != 5000 {
			t.Fatalf("max_elapsed_ms = %d, want 5000", policy.RetryConfig.Rules[0].Action.MaxElapsedMs)
		}
		if err := retrypolicy.Validate(policy.RetryConfig); err != nil {
			t.Fatalf("compiled RetryConfig failed Validate: %v", err)
		}
	})

	t.Run("retry(n) caps MaxAttempts at 16", func(t *testing.T) {
		policy, err := CompileOperationPolicy("GET", "",
			PolicyLayerInput{Retry: models.IntPtr(25), Source: "app"},
		)
		if err != nil {
			t.Fatalf("CompileOperationPolicy failed: %v", err)
		}
		if got := policy.RetryConfig.Rules[0].Action.MaxAttempts; got != 16 {
			t.Fatalf("MaxAttempts = %d, want 16", got)
		}
	})

	t.Run("negative retry count is rejected", func(t *testing.T) {
		_, err := CompileOperationPolicy("GET", "",
			PolicyLayerInput{Retry: models.IntPtr(-1), Source: "app"},
		)
		if err == nil || !strings.Contains(err.Error(), "retry count must be >= 0") {
			t.Fatalf("expected negative retry error, got %v", err)
		}
	})

	unsafeCases := []struct {
		name   string
		method string
		kind   string
	}{
		{name: "POST without key", method: "POST", kind: ""},
		{name: "PATCH without key", method: "PATCH", kind: ""},
		{name: "GET mutation without key", method: "GET", kind: "mutation"},
		{name: "PUT write without key", method: "PUT", kind: "write"},
		{name: "wildcard without key", method: "", kind: ""},
		{name: "extension verb without key", method: "LOCK", kind: ""},
	}
	for _, tc := range unsafeCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CompileOperationPolicy(tc.method, tc.kind,
				PolicyLayerInput{Retry: models.IntPtr(2), Source: "app"},
			)
			if err == nil || !strings.Contains(err.Error(), "Idempotency-Key") {
				t.Fatalf("expected idempotency policy error for %s/%s, got %v", tc.method, tc.kind, err)
			}
		})
	}

	t.Run("POST with empty Idempotency-Key is rejected", func(t *testing.T) {
		_, err := CompileOperationPolicy("POST", "",
			PolicyLayerInput{
				Retry:          models.IntPtr(2),
				DefaultHeaders: map[string]string{"Idempotency-Key": "   "},
				Source:         "app",
			},
		)
		if err == nil || !strings.Contains(err.Error(), "Idempotency-Key") {
			t.Fatalf("expected empty idempotency key error, got %v", err)
		}
	})

	t.Run("POST with non-empty Idempotency-Key compiles safely", func(t *testing.T) {
		policy, err := CompileOperationPolicy("post", "mutation",
			PolicyLayerInput{
				Retry:          models.IntPtr(3),
				DefaultHeaders: map[string]string{"idempotency-key": "stable-key-123"},
				Source:         "app",
			},
		)
		if err != nil {
			t.Fatalf("CompileOperationPolicy failed: %v", err)
		}
		rule := policy.RetryConfig.Rules[0]
		if rule.Predicates.IdempotencyKey.Requirement != retrypolicy.IdempotencyKeyRequired {
			t.Fatalf("idempotency requirement = %q, want required", rule.Predicates.IdempotencyKey.Requirement)
		}
		if rule.Predicates.IdempotencyKey.Header != "idempotency-key" {
			t.Fatalf("idempotency header = %q, want idempotency-key", rule.Predicates.IdempotencyKey.Header)
		}
		if rule.Predicates.BodyReplayability != retrypolicy.BodyReplayable {
			t.Fatalf("body replayability = %q, want replayable", rule.Predicates.BodyReplayability)
		}
	})

	t.Run("timeout bounds accept 1..86400000 and reject out-of-range", func(t *testing.T) {
		for _, bad := range []int{-5, 0, 86_400_001} {
			if _, err := CompileOperationPolicy("GET", "", PolicyLayerInput{TimeoutMs: models.IntPtr(bad), Source: "app"}); err == nil {
				t.Fatalf("expected error for timeout_ms=%d", bad)
			}
		}
		for _, good := range []int{1, 86_400_000} {
			policy, err := CompileOperationPolicy("GET", "", PolicyLayerInput{Retry: models.IntPtr(1), TimeoutMs: models.IntPtr(good), Source: "app"})
			if err != nil {
				t.Fatalf("unexpected error for timeout_ms=%d: %v", good, err)
			}
			if policy.TimeoutMs == nil || *policy.TimeoutMs != good {
				t.Fatalf("timeout_ms = %v, want %d", policy.TimeoutMs, good)
			}
		}
	})

	t.Run("layer precedence merges headers case-insensitively and records provenance", func(t *testing.T) {
		policy, err := CompileOperationPolicy("GET", "",
			PolicyLayerInput{
				Source:         "parent:crm",
				Retry:          models.IntPtr(1),
				TimeoutMs:      models.IntPtr(10000),
				DefaultHeaders: map[string]string{"X-Tenant": "parent", "X-Region": "us-east"},
			},
			PolicyLayerInput{
				Source:         "service:salesforce",
				Retry:          models.IntPtr(2),
				DefaultHeaders: map[string]string{"x-tenant": "extended", "X-Env": "staging"},
			},
			PolicyLayerInput{
				Source:         "app:sync",
				TimeoutMs:      models.IntPtr(3000),
				DefaultHeaders: map[string]string{"X-Env": "prod"},
			},
		)
		if err != nil {
			t.Fatalf("CompileOperationPolicy failed: %v", err)
		}
		if len(policy.DefaultHeaders) != 3 {
			t.Fatalf("DefaultHeaders len = %d, got %#v", len(policy.DefaultHeaders), policy.DefaultHeaders)
		}
		if _, dup := policy.DefaultHeaders["X-Tenant"]; dup {
			t.Fatalf("expected X-Tenant casing to be replaced by x-tenant, got %#v", policy.DefaultHeaders)
		}
		if policy.DefaultHeaders["x-tenant"] != "extended" || policy.DefaultHeaders["X-Region"] != "us-east" || policy.DefaultHeaders["X-Env"] != "prod" {
			t.Fatalf("unexpected merged DefaultHeaders: %#v", policy.DefaultHeaders)
		}
		if policy.RetryConfig.Rules[0].Action.MaxAttempts != 3 {
			t.Fatalf("MaxAttempts = %d, want 3", policy.RetryConfig.Rules[0].Action.MaxAttempts)
		}
		if *policy.TimeoutMs != 3000 {
			t.Fatalf("TimeoutMs = %d, want 3000", *policy.TimeoutMs)
		}
		wantSources := map[string]string{
			"retry":            "service:salesforce",
			"timeout":          "app:sync",
			"headers.x-tenant": "service:salesforce",
			"headers.x-region": "parent:crm",
			"headers.x-env":    "app:sync",
		}
		for k, want := range wantSources {
			if policy.Sources[k] != want {
				t.Fatalf("Sources[%q] = %q, want %q", k, policy.Sources[k], want)
			}
		}
	})

	t.Run("protected and CRLF headers are rejected on every layer", func(t *testing.T) {
		_, err := CompileOperationPolicy("GET", "",
			PolicyLayerInput{Source: "parent", DefaultHeaders: map[string]string{"Authorization": "Bearer secret"}},
			PolicyLayerInput{Source: "app", DefaultHeaders: map[string]string{"X-Safe": "ok"}},
		)
		if err == nil || !strings.Contains(err.Error(), "protected header") {
			t.Fatalf("expected protected header error, got %v", err)
		}

		_, err = CompileOperationPolicy("GET", "",
			PolicyLayerInput{Source: "app", DefaultHeaders: map[string]string{"X-Bad": "a\r\nb"}},
		)
		if err == nil || !strings.Contains(err.Error(), "header value is invalid") {
			t.Fatalf("expected CRLF header error, got %v", err)
		}
	})

	t.Run("unknown operationKind is rejected", func(t *testing.T) {
		_, err := CompileOperationPolicy("GET", "bogus", PolicyLayerInput{Source: "app"})
		if err == nil || !strings.Contains(err.Error(), "unsupported operation kind") {
			t.Fatalf("expected unsupported operation kind error, got %v", err)
		}
	})

	t.Run("published retry_config propagates and respects layer precedence", func(t *testing.T) {
		publishedCfg := &retrypolicy.Config{
			Version: retrypolicy.Version,
			Rules: []retrypolicy.Rule{{
				Predicates: retrypolicy.Predicates{
					Methods:           []string{"GET"},
					OperationKinds:    []retrypolicy.OperationKind{retrypolicy.OperationRead},
					Statuses:          []retrypolicy.StatusRange{{Min: 503, Max: 503}},
					BodyReplayability: retrypolicy.BodyAny,
					IdempotencyKey:    retrypolicy.IdempotencyKeyPredicate{Requirement: retrypolicy.IdempotencyKeyAny},
				},
				Action: retrypolicy.Action{
					MaxAttempts:  4,
					MaxElapsedMs: 12_000,
					Backoff: retrypolicy.Backoff{
						Strategy:    retrypolicy.BackoffExponential,
						BaseDelayMs: 200,
						MaxDelayMs:  2_000,
						JitterMs:    50,
					},
				},
			}},
		}
		// Base published retry_config reaches compiled output with provenance intact.
		pol, err := CompileOperationPolicy("GET", "read",
			PolicyLayerInput{Source: "published_service:acme/crm@1.0.0", RetryConfig: publishedCfg},
		)
		if err != nil {
			t.Fatalf("CompileOperationPolicy with published retry_config failed: %v", err)
		}
		if pol.RetryConfig == nil || pol.RetryConfig.Rules[0].Action.MaxAttempts != 4 || pol.Sources["retry"] != "published_service:acme/crm@1.0.0" {
			t.Fatalf("unexpected retry policy/source: cfg=%#v source=%q", pol.RetryConfig, pol.Sources["retry"])
		}
		// Higher-layer shorthand retry(n) overrides lower-layer RetryConfig.
		overridden, err := CompileOperationPolicy("GET", "read",
			PolicyLayerInput{Source: "published_service:acme/crm@1.0.0", RetryConfig: publishedCfg},
			PolicyLayerInput{Source: "use_service:acme/crm", Retry: models.IntPtr(1)},
		)
		if err != nil {
			t.Fatalf("override with shorthand retry failed: %v", err)
		}
		if overridden.RetryConfig == nil || overridden.RetryConfig.Rules[0].Action.MaxAttempts != 2 || overridden.Sources["retry"] != "use_service:acme/crm" {
			t.Fatalf("expected shorthand override MaxAttempts=2, got %#v source=%q", overridden.RetryConfig, overridden.Sources["retry"])
		}
		// Higher-layer RetryConfig overrides lower-layer shorthand retry(n).
		cfgOverride, err := CompileOperationPolicy("GET", "read",
			PolicyLayerInput{Source: "app_global", Retry: models.IntPtr(1)},
			PolicyLayerInput{Source: "use_service:acme/crm", RetryConfig: publishedCfg},
		)
		if err != nil {
			t.Fatalf("override with retry_config failed: %v", err)
		}
		if cfgOverride.RetryConfig == nil || cfgOverride.RetryConfig.Rules[0].Action.MaxAttempts != 4 || cfgOverride.Sources["retry"] != "use_service:acme/crm" {
			t.Fatalf("expected retry_config override MaxAttempts=4, got %#v source=%q", cfgOverride.RetryConfig, cfgOverride.Sources["retry"])
		}
		// Setting both retry count and retry_config in one layer is ambiguous and rejected.
		if _, err := CompileOperationPolicy("GET", "read", PolicyLayerInput{Source: "app", Retry: models.IntPtr(1), RetryConfig: publishedCfg}); err == nil {
			t.Fatal("expected error when both Retry and RetryConfig are set in one layer")
		}
	})
}
