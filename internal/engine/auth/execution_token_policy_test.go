package auth

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

// ptrInt allocates a pointer to v for compact policy test fixtures.
func ptrInt(v int) *int { return &v }

// ptrDuration allocates a pointer to d for substitute TTL test fixtures.
func ptrDuration(d time.Duration) *time.Duration { return &d }

// baseDelegableParent builds a rich active root token suitable as a baseline for narrowing tests.
func baseDelegableParent(now time.Time, defaultBucket, slackBucket, orgGithubBucket uuid.UUID) store.ExecutionToken {
	expiresAt := now.Add(2 * time.Hour)
	return store.ExecutionToken{
		ID:              uuid.New(),
		Name:            "checkout-backend",
		PrincipalID:     uuid.New(),
		DefaultBucketID: &defaultBucket,
		ServiceBuckets:  map[string]uuid.UUID{"slack": slackBucket},
		WebhookBuckets:  map[string]uuid.UUID{"github": orgGithubBucket},
		AllowedOperations: []string{
			"acme-billing:getInvoice",
			"billing-ops:refundInvoice",
			"jira:*",
			"slack:postMessage",
		},
		VersionPins: map[string]string{
			"acme-billing": "1.0.0",
			"billing-ops":  "1",
		},
		AllowedEvents: []string{
			"github:push",
			"github/repo-a:issues.opened",
			"stripe:*",
		},
		AllowedTransports: []string{"runtime", "mcp", "webhooks"},
		BindingMode:       store.ExecutionTokenBindingDynamic,
		CanDelegate:       true,
		MaxChildTTLSec:    ptrInt(1800),
		RateLimitRPM:      ptrInt(60),
		ConcurrencyLimit:  ptrInt(8),
		ExpiresAt:         &expiresAt,
	}
}

// TestExecutionTokenGeneratorsUsePrefixEntropyAndSHA256 verifies root and substitute token format and uniqueness.
func TestExecutionTokenGeneratorsUsePrefixEntropyAndSHA256(t *testing.T) {
	rootPlain, rootHash, err := NewRootExecutionToken()
	if err != nil {
		t.Fatalf("NewRootExecutionToken: %v", err)
	}
	// Root token carries fused-tok- prefix plus 43-char base64url encoding of 32 bytes.
	if !strings.HasPrefix(rootPlain, RootExecutionTokenPrefix) || len(strings.TrimPrefix(rootPlain, RootExecutionTokenPrefix)) != 43 {
		t.Fatalf("unexpected root token shape: len=%d", len(rootPlain))
	}
	if rootHash != HashToken(rootPlain) || len(rootHash) != 64 {
		t.Fatalf("root hash mismatch: len=%d", len(rootHash))
	}

	subPlain, subHash, err := NewSubstituteExecutionToken()
	if err != nil {
		t.Fatalf("NewSubstituteExecutionToken: %v", err)
	}
	// Substitute token carries fused-sub- prefix plus 43-char base64url encoding of 32 bytes.
	if !strings.HasPrefix(subPlain, SubstituteExecutionTokenPrefix) || len(strings.TrimPrefix(subPlain, SubstituteExecutionTokenPrefix)) != 43 {
		t.Fatalf("unexpected substitute token shape: len=%d", len(subPlain))
	}
	if subHash != HashToken(subPlain) || subPlain == rootPlain {
		t.Fatal("substitute token digest mismatch or collision")
	}
}

// TestCatalogNormalizationRejectsMalformedInputs verifies strict validation for operations, events, pins, and transports.
func TestCatalogNormalizationRejectsMalformedInputs(t *testing.T) {
	ops, err := NormalizeAllowedOperations([]string{"Acme-Billing:getInvoice", "billing-ops:refundInvoice", "acme-billing:getInvoice"})
	if err != nil || len(ops) != 2 || ops[0] != "acme-billing:getInvoice" || ops[1] != "billing-ops:refundInvoice" {
		t.Fatalf("normalized ops = %v, err=%v", ops, err)
	}
	for _, badOp := range []string{"*", "*:*", "*:getInvoice", "acme-billing:", ":getInvoice", "acme-billing@1:getInvoice", "acme-billing:get*", "bad space:op"} {
		// Global wildcards, inline pins, partial globs, and whitespace must fail closed.
		if _, err := NormalizeAllowedOperations([]string{badOp}); !errors.Is(err, ErrInvalidTokenPolicy) {
			t.Fatalf("NormalizeAllowedOperations(%q) err = %v, want ErrInvalidTokenPolicy", badOp, err)
		}
	}

	events, err := NormalizeAllowedEvents([]string{"GitHub:push", "github/Repo-A:issues.opened"})
	if err != nil || len(events) != 2 || events[0] != "github/repo-a:issues.opened" || events[1] != "github:push" {
		t.Fatalf("normalized events = %v, err=%v", events, err)
	}
	for _, badEv := range []string{"*", "github", "github/a/b:push", "github/:push", ":push", "github:push*"} {
		// Malformed event selectors must fail closed.
		if _, err := NormalizeAllowedEvents([]string{badEv}); !errors.Is(err, ErrInvalidTokenPolicy) {
			t.Fatalf("NormalizeAllowedEvents(%q) err = %v, want ErrInvalidTokenPolicy", badEv, err)
		}
	}

	pins, err := NormalizeVersionPins(map[string]string{"Acme-Billing": "1.0.0", "billing-ops": "1", "preview": "2.1.0-rc.1"})
	if err != nil || pins["acme-billing"] != "1.0.0" || pins["billing-ops"] != "1" || pins["preview"] != "2.1.0-rc.1" {
		t.Fatalf("normalized pins = %v, err=%v", pins, err)
	}
	for _, badPin := range []string{"", "v1", "01", "1.0", "1.0.0-", "1.0.0+bad", "latest"} {
		// Non-canonical version pins must fail closed.
		if _, err := NormalizeVersionPins(map[string]string{"svc": badPin}); !errors.Is(err, ErrInvalidTokenPolicy) {
			t.Fatalf("NormalizeVersionPins(%q) err = %v, want ErrInvalidTokenPolicy", badPin, err)
		}
	}

	// Default transports populate runtime+mcp when nil, while explicit empty or unknown transports fail closed.
	defaultTransports, err := NormalizeAllowedTransports(nil, true)
	if err != nil || len(defaultTransports) != 2 {
		t.Fatalf("default transports = %v, err=%v", defaultTransports, err)
	}
	if _, err := NormalizeAllowedTransports([]string{}, true); !errors.Is(err, ErrInvalidTokenPolicy) {
		t.Fatalf("empty transports err = %v, want ErrInvalidTokenPolicy", err)
	}
	if _, err := NormalizeAllowedTransports([]string{"graphql"}, true); !errors.Is(err, ErrInvalidTokenPolicy) {
		t.Fatalf("unknown transport err = %v, want ErrInvalidTokenPolicy", err)
	}
}

// TestValidateSubstituteNarrowingHappyPath verifies valid monotonic narrowing across all 7 dimensions.
func TestValidateSubstituteNarrowingHappyPath(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	defaultBkt, slackBkt, orgGithubBkt := uuid.New(), uuid.New(), uuid.New()
	parent := baseDelegableParent(now, defaultBkt, slackBkt, orgGithubBkt)

	serviceID, connID, resID := uuid.New(), uuid.New(), uuid.New()
	req := SubstituteNarrowingRequest{
		Name: "triage-agent-session-4821",
		Allow: []string{
			"acme-billing:getInvoice",
			"billing-ops:refundInvoice",
			"jira:searchIssues", // Narrowed from parent's jira:* wildcard.
		},
		VersionPins: map[string]string{
			"billing-ops": "1.2.0", // Narrowed from parent's major pin "1".
			"jira":        "2",     // Newly pinned where parent was unpinned.
		},
		// Events omitted -> must default strictly to empty [].
		Transports: []string{"mcp"},
		// Retain parent's slack override because childDefault != slackBkt and billing-ops could reach slack transitively.
		ServiceBuckets: map[string]uuid.UUID{"slack": slackBkt},
		Bindings: []store.ExecutionTokenBinding{{
			ServiceID:        serviceID,
			AuthName:         "acme_oauth",
			AuthConnectionID: connID,
			ResourceID:       &resID,
		}},
		ExpiresIn:        ptrDuration(15 * time.Minute),
		RateLimitRPM:     ptrInt(20),
		ConcurrencyLimit: ptrInt(2),
	}

	got, err := ValidateSubstituteNarrowing(parent, nil, req, now)
	if err != nil {
		t.Fatalf("ValidateSubstituteNarrowing unexpected error: %v", err)
	}
	// Verify all 7 narrowed fields.
	if got.Token.ParentTokenID == nil || *got.Token.ParentTokenID != parent.ID || got.Token.CanDelegate {
		t.Fatalf("unexpected lineage/delegation flags: parent=%v canDelegate=%v", got.Token.ParentTokenID, got.Token.CanDelegate)
	}
	if len(got.Token.AllowedEvents) != 0 {
		t.Fatalf("omitted events must default empty, got %v", got.Token.AllowedEvents)
	}
	// Parent's exact pin on acme-billing must be inherited automatically even though omitted in request.
	if got.Token.VersionPins["acme-billing"] != "1.0.0" || got.Token.VersionPins["billing-ops"] != "1.2.0" || got.Token.VersionPins["jira"] != "2" {
		t.Fatalf("unexpected child version pins: %v", got.Token.VersionPins)
	}
	// No webhook events => webhook buckets default to empty rather than carrying org-github; retained service override stays intact.
	if len(got.Token.WebhookBuckets) != 0 || got.Token.ServiceBuckets["slack"] != slackBkt {
		t.Fatalf("unexpected child bucket maps, got service=%v webhook=%v", got.Token.ServiceBuckets, got.Token.WebhookBuckets)
	}
	if got.Token.BindingMode != store.ExecutionTokenBindingFixed || len(got.Bindings) != 1 || got.Bindings[0].AuthConnectionID != connID {
		t.Fatalf("unexpected child bindings: mode=%s bindings=%v", got.Token.BindingMode, got.Bindings)
	}
	if got.Token.ExpiresAt == nil || !got.Token.ExpiresAt.Equal(now.Add(15*time.Minute)) {
		t.Fatalf("unexpected child expiry: %v", got.Token.ExpiresAt)
	}
	if *got.Token.RateLimitRPM != 20 || *got.Token.ConcurrencyLimit != 2 {
		t.Fatalf("unexpected child quotas: rpm=%v conc=%v", got.Token.RateLimitRPM, got.Token.ConcurrencyLimit)
	}
}

// TestValidateSubstituteNarrowingMonotonicityMatrix verifies every widening attempt across all 7 dimensions fails closed.
func TestValidateSubstituteNarrowingMonotonicityMatrix(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	defaultBkt, slackBkt, orgGithubBkt, foreignBkt := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	serviceID, connA, connB, resA, resB := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()

	baseReq := func() SubstituteNarrowingRequest {
		return SubstituteNarrowingRequest{
			Name:       "child",
			Allow:      []string{"acme-billing:getInvoice"},
			Transports: []string{"mcp"},
			ExpiresIn:  ptrDuration(10 * time.Minute),
		}
	}

	t.Run("dimension_a_depth_one_and_active_parent", func(t *testing.T) {
		parent := baseDelegableParent(now, defaultBkt, slackBkt, orgGithubBkt)

		// Depth-2: a substitute token cannot delegate further.
		grandparentID := uuid.New()
		subAsParent := parent
		subAsParent.ParentTokenID = &grandparentID
		if _, err := ValidateSubstituteNarrowing(subAsParent, nil, baseReq(), now); !errors.Is(err, ErrDelegationForbidden) {
			t.Fatalf("depth-2 err = %v, want ErrDelegationForbidden", err)
		}

		// Non-delegable root cannot mint substitutes.
		nonDelegable := parent
		nonDelegable.CanDelegate = false
		if _, err := ValidateSubstituteNarrowing(nonDelegable, nil, baseReq(), now); !errors.Is(err, ErrDelegationForbidden) {
			t.Fatalf("non-delegable err = %v, want ErrDelegationForbidden", err)
		}

		// Child requesting can_delegate = true is forbidden.
		reqDelegate := baseReq()
		reqDelegate.CanDelegate = true
		if _, err := ValidateSubstituteNarrowing(parent, nil, reqDelegate, now); !errors.Is(err, ErrDelegationForbidden) {
			t.Fatalf("child can_delegate err = %v, want ErrDelegationForbidden", err)
		}

		// Revoked parent fails closed.
		revokedAt := now.Add(-time.Second)
		revokedParent := parent
		revokedParent.RevokedAt = &revokedAt
		if _, err := ValidateSubstituteNarrowing(revokedParent, nil, baseReq(), now); !errors.Is(err, ErrParentTokenInactive) {
			t.Fatalf("revoked parent err = %v, want ErrParentTokenInactive", err)
		}

		// Expired parent fails closed.
		expiredAt := now.Add(-time.Second)
		expiredParent := parent
		expiredParent.ExpiresAt = &expiredAt
		if _, err := ValidateSubstituteNarrowing(expiredParent, nil, baseReq(), now); !errors.Is(err, ErrParentTokenInactive) {
			t.Fatalf("expired parent err = %v, want ErrParentTokenInactive", err)
		}
	})

	t.Run("dimension_b_operations_and_version_pins", func(t *testing.T) {
		parent := baseDelegableParent(now, defaultBkt, slackBkt, orgGithubBkt)

		// Ungranted operation cannot be added.
		reqExtraOp := baseReq()
		reqExtraOp.Allow = []string{"acme-billing:createRefund"}
		if _, err := ValidateSubstituteNarrowing(parent, nil, reqExtraOp, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("ungranted op err = %v, want ErrNarrowingViolation", err)
		}

		// Explicit parent entry cannot be expanded into a target wildcard.
		reqWildcard := baseReq()
		reqWildcard.Allow = []string{"acme-billing:*"}
		if _, err := ValidateSubstituteNarrowing(parent, nil, reqWildcard, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("wildcard expansion err = %v, want ErrNarrowingViolation", err)
		}

		// Exact parent version pin (1.0.0) cannot be loosened to major pin (1).
		reqLoosenPin := baseReq()
		reqLoosenPin.VersionPins = map[string]string{"acme-billing": "1"}
		if _, err := ValidateSubstituteNarrowing(parent, nil, reqLoosenPin, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("loosen exact pin err = %v, want ErrNarrowingViolation", err)
		}

		// Exact parent version pin (1.0.0) cannot be switched to another patch (1.0.1).
		reqSwitchExact := baseReq()
		reqSwitchExact.VersionPins = map[string]string{"acme-billing": "1.0.1"}
		if _, err := ValidateSubstituteNarrowing(parent, nil, reqSwitchExact, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("switch exact pin err = %v, want ErrNarrowingViolation", err)
		}

		// Major parent pin (1) cannot be switched to major 2.
		reqSwitchMajor := baseReq()
		reqSwitchMajor.Allow = []string{"billing-ops:refundInvoice"}
		reqSwitchMajor.VersionPins = map[string]string{"billing-ops": "2.0.0"}
		if _, err := ValidateSubstituteNarrowing(parent, nil, reqSwitchMajor, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("switch major pin err = %v, want ErrNarrowingViolation", err)
		}
	})

	t.Run("dimension_c_events", func(t *testing.T) {
		parent := baseDelegableParent(now, defaultBkt, slackBkt, orgGithubBkt)

		// Narrowing from parent stripe:* wildcard to explicit stripe:invoice.paid succeeds.
		reqValidEv := baseReq()
		reqValidEv.Events = []string{"stripe:invoice.paid", "github/repo-a:issues.opened"}
		got, err := ValidateSubstituteNarrowing(parent, nil, reqValidEv, now)
		if err != nil || len(got.Token.AllowedEvents) != 2 {
			t.Fatalf("valid narrowed events = %v, err=%v", got, err)
		}

		// Explicit github:push cannot widen to github:*.
		reqEvWild := baseReq()
		reqEvWild.Events = []string{"github:*"}
		if _, err := ValidateSubstituteNarrowing(parent, nil, reqEvWild, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("event wildcard expansion err = %v, want ErrNarrowingViolation", err)
		}

		// Hook-scoped github/repo-a:issues.opened cannot widen to unqualified github:issues.opened.
		reqUnqual := baseReq()
		reqUnqual.Events = []string{"github:issues.opened"}
		if _, err := ValidateSubstituteNarrowing(parent, nil, reqUnqual, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("hook->unqualified widening err = %v, want ErrNarrowingViolation", err)
		}
	})

	t.Run("dimension_d_buckets", func(t *testing.T) {
		parent := baseDelegableParent(now, defaultBkt, slackBkt, orgGithubBkt)

		// Attaching a foreign default_bucket_id must fail.
		reqForeignDefault := baseReq()
		reqForeignDefault.DefaultBucketID = &foreignBkt
		if _, err := ValidateSubstituteNarrowing(parent, nil, reqForeignDefault, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("foreign default bucket err = %v, want ErrNarrowingViolation", err)
		}

		// Promoting a parent's per-service bucket to default_bucket_id would widen other services and must fail.
		reqSwapDefault := baseReq()
		reqSwapDefault.DefaultBucketID = &slackBkt
		if _, err := ValidateSubstituteNarrowing(parent, nil, reqSwapDefault, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("swap default bucket err = %v, want ErrNarrowingViolation", err)
		}

		// Attaching a foreign bucket in service_buckets must fail.
		reqForeignSvc := baseReq()
		reqForeignSvc.ServiceBuckets = map[string]uuid.UUID{"acme-billing": foreignBkt}
		if _, err := ValidateSubstituteNarrowing(parent, nil, reqForeignSvc, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("foreign service bucket err = %v, want ErrNarrowingViolation", err)
		}

		// Attaching a foreign bucket in webhook_buckets must fail.
		reqForeignHook := baseReq()
		reqForeignHook.Events = []string{"github:push"}
		reqForeignHook.WebhookBuckets = map[string]uuid.UUID{"github": foreignBkt}
		if _, err := ValidateSubstituteNarrowing(parent, nil, reqForeignHook, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("foreign webhook bucket err = %v, want ErrNarrowingViolation", err)
		}

		// Dropping parent's slack override while keeping slack:postMessage would redirect slack to defaultBkt and must fail.
		reqRedirectSlack := baseReq()
		reqRedirectSlack.Allow = []string{"slack:postMessage"}
		reqRedirectSlack.ServiceBuckets = map[string]uuid.UUID{}
		if _, err := ValidateSubstituteNarrowing(parent, nil, reqRedirectSlack, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("silently redirecting active service bucket err = %v, want ErrNarrowingViolation", err)
		}

		// BLOCKER 3 regression: App capability (billing-ops:refundInvoice) could transitively reach slack,
		// so dropping parent's slack override while childDefault != slackBkt must fail closed.
		reqAppTransitive := baseReq()
		reqAppTransitive.Allow = []string{"billing-ops:refundInvoice"}
		reqAppTransitive.ServiceBuckets = map[string]uuid.UUID{}
		if _, err := ValidateSubstituteNarrowing(parent, nil, reqAppTransitive, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("dropping service bucket with App capability err = %v, want ErrNarrowingViolation", err)
		}

		// BLOCKER 3 regression: UUID-keyed service_buckets override cannot be omitted or swapped via slug -> defaultBkt.
		uuidKeyedParent := baseDelegableParent(now, defaultBkt, slackBkt, orgGithubBkt)
		acmeSvcUUID := uuid.New()
		githubSvcUUID := uuid.New()
		uuidKeyedParent.ServiceBuckets = map[string]uuid.UUID{acmeSvcUUID.String(): slackBkt}
		uuidKeyedParent.WebhookBuckets = map[string]uuid.UUID{githubSvcUUID.String(): orgGithubBkt}

		reqDropUUIDSvc := baseReq()
		reqDropUUIDSvc.ServiceBuckets = map[string]uuid.UUID{}
		if _, err := ValidateSubstituteNarrowing(uuidKeyedParent, nil, reqDropUUIDSvc, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("omitting UUID-keyed service_buckets override err = %v, want ErrNarrowingViolation", err)
		}

		// Attempting to map slug "acme-billing" to defaultBkt while parent holds a distinct UUID override fails closed.
		reqSlugVsUUIDSwap := baseReq()
		reqSlugVsUUIDSwap.ServiceBuckets = map[string]uuid.UUID{
			acmeSvcUUID.String(): slackBkt,
			"acme-billing":       defaultBkt,
		}
		if _, err := ValidateSubstituteNarrowing(uuidKeyedParent, nil, reqSlugVsUUIDSwap, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("slug-vs-UUID swap to default bucket err = %v, want ErrNarrowingViolation", err)
		}

		// Omitting a UUID-keyed webhook_buckets override while retaining webhook events fails closed.
		reqDropUUIDHook := baseReq()
		reqDropUUIDHook.Events = []string{"github:push"}
		reqDropUUIDHook.WebhookBuckets = map[string]uuid.UUID{}
		if _, err := ValidateSubstituteNarrowing(uuidKeyedParent, nil, reqDropUUIDHook, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("omitting UUID-keyed webhook_buckets override err = %v, want ErrNarrowingViolation", err)
		}

		// Positive control: when parent has NO default_bucket_id, omitting unneeded service overrides is safe and allowed.
		noDefaultParent := baseDelegableParent(now, defaultBkt, slackBkt, orgGithubBkt)
		noDefaultParent.DefaultBucketID = nil
		noDefaultParent.ServiceBuckets = map[string]uuid.UUID{"acme-billing": defaultBkt, "slack": slackBkt}
		reqPruneNoDefault := baseReq()
		reqPruneNoDefault.ServiceBuckets = map[string]uuid.UUID{"acme-billing": defaultBkt}
		if _, err := ValidateSubstituteNarrowing(noDefaultParent, nil, reqPruneNoDefault, now); err != nil {
			t.Fatalf("pruning service_buckets when default_bucket_id is nil failed: %v", err)
		}
	})

	t.Run("dimension_e_fixed_bindings", func(t *testing.T) {
		parent := baseDelegableParent(now, defaultBkt, slackBkt, orgGithubBkt)
		parent.BindingMode = store.ExecutionTokenBindingFixed
		parentBindings := []store.ExecutionTokenBinding{{
			ServiceID: serviceID, AuthName: "acme_oauth", AuthConnectionID: connA, ResourceID: &resA,
		}}

		// Fixed parent cannot be widened back to dynamic mode.
		reqDynamic := baseReq()
		reqDynamic.BindingMode = store.ExecutionTokenBindingDynamic
		if _, err := ValidateSubstituteNarrowing(parent, parentBindings, reqDynamic, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("fixed->dynamic err = %v, want ErrNarrowingViolation", err)
		}

		// Fixed parent cannot switch auth_connection_id.
		reqSwitchConn := baseReq()
		reqSwitchConn.Bindings = []store.ExecutionTokenBinding{{
			ServiceID: serviceID, AuthName: "acme_oauth", AuthConnectionID: connB, ResourceID: &resA,
		}}
		if _, err := ValidateSubstituteNarrowing(parent, parentBindings, reqSwitchConn, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("switch auth_connection_id err = %v, want ErrNarrowingViolation", err)
		}

		// Fixed parent with pinned resource_id cannot widen to nil resource_id.
		reqWidenRes := baseReq()
		reqWidenRes.Bindings = []store.ExecutionTokenBinding{{
			ServiceID: serviceID, AuthName: "acme_oauth", AuthConnectionID: connA, ResourceID: nil,
		}}
		if _, err := ValidateSubstituteNarrowing(parent, parentBindings, reqWidenRes, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("widen resource_id err = %v, want ErrNarrowingViolation", err)
		}

		// Fixed parent with pinned resource_id cannot switch to a different resource_id.
		reqSwitchRes := baseReq()
		reqSwitchRes.Bindings = []store.ExecutionTokenBinding{{
			ServiceID: serviceID, AuthName: "acme_oauth", AuthConnectionID: connA, ResourceID: &resB,
		}}
		if _, err := ValidateSubstituteNarrowing(parent, parentBindings, reqSwitchRes, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("switch resource_id err = %v, want ErrNarrowingViolation", err)
		}

		// Fixed parent with nil resource_id CAN narrow to a specific resource_id on the exact same connection.
		unpinnedResParentBindings := []store.ExecutionTokenBinding{{
			ServiceID: serviceID, AuthName: "acme_oauth", AuthConnectionID: connA, ResourceID: nil,
		}}
		reqNarrowRes := baseReq()
		reqNarrowRes.Bindings = []store.ExecutionTokenBinding{{
			ServiceID: serviceID, AuthName: "acme_oauth", AuthConnectionID: connA, ResourceID: &resA,
		}}
		got, err := ValidateSubstituteNarrowing(parent, unpinnedResParentBindings, reqNarrowRes, now)
		if err != nil || len(got.Bindings) != 1 || got.Bindings[0].ResourceID == nil || *got.Bindings[0].ResourceID != resA {
			t.Fatalf("narrow nil->resource_id failed: got=%v err=%v", got, err)
		}

		// Omitting bindings on a fixed parent inherits the parent's exact bindings.
		gotInherited, err := ValidateSubstituteNarrowing(parent, parentBindings, baseReq(), now)
		if err != nil || len(gotInherited.Bindings) != 1 || gotInherited.Bindings[0].AuthConnectionID != connA || *gotInherited.Bindings[0].ResourceID != resA {
			t.Fatalf("inherit fixed bindings failed: got=%v err=%v", gotInherited, err)
		}

		// BLOCKER 1 regression: fixed-mode parent MUST reject adding an extra (service_id, auth_name) binding
		// outside the parent's pinned set, even when all existing parent bindings are preserved.
		extraServiceID := uuid.New()
		reqExtraService := baseReq()
		reqExtraService.Bindings = []store.ExecutionTokenBinding{
			{ServiceID: serviceID, AuthName: "acme_oauth", AuthConnectionID: connA, ResourceID: &resA},
			{ServiceID: extraServiceID, AuthName: "slack_oauth", AuthConnectionID: connB},
		}
		if _, err := ValidateSubstituteNarrowing(parent, parentBindings, reqExtraService, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("fixed parent extra service binding err = %v, want ErrNarrowingViolation", err)
		}

		// Same service_id with a different auth_name outside the parent's pinned set must also fail closed.
		reqExtraAuthName := baseReq()
		reqExtraAuthName.Bindings = []store.ExecutionTokenBinding{
			{ServiceID: serviceID, AuthName: "acme_oauth_alt", AuthConnectionID: connA},
		}
		if _, err := ValidateSubstituteNarrowing(parent, parentBindings, reqExtraAuthName, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("fixed parent extra auth_name binding err = %v, want ErrNarrowingViolation", err)
		}
	})

	t.Run("dimension_f_transports", func(t *testing.T) {
		parent := baseDelegableParent(now, defaultBkt, slackBkt, orgGithubBkt)
		parent.AllowedTransports = []string{"runtime"}

		// Adding mcp transport when parent only grants runtime must fail.
		reqWidenTransport := baseReq()
		reqWidenTransport.Transports = []string{"runtime", "mcp"}
		if _, err := ValidateSubstituteNarrowing(parent, nil, reqWidenTransport, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("widen transport err = %v, want ErrNarrowingViolation", err)
		}

		// Explicitly empty transports fail closed.
		reqEmptyTransport := baseReq()
		reqEmptyTransport.Transports = []string{}
		if _, err := ValidateSubstituteNarrowing(parent, nil, reqEmptyTransport, now); !errors.Is(err, ErrInvalidTokenPolicy) {
			t.Fatalf("empty transport err = %v, want ErrInvalidTokenPolicy", err)
		}
	})

	t.Run("dimension_g_expiry_and_quotas", func(t *testing.T) {
		parent := baseDelegableParent(now, defaultBkt, slackBkt, orgGithubBkt)

		// Exceeding parent.MaxChildTTLSec (1800s = 30m) must fail even when below parent.ExpiresAt (2h).
		reqExceedTTL := baseReq()
		reqExceedTTL.ExpiresIn = ptrDuration(45 * time.Minute)
		if _, err := ValidateSubstituteNarrowing(parent, nil, reqExceedTTL, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("exceed max_child_ttl_sec err = %v, want ErrNarrowingViolation", err)
		}

		// Exceeding parent.ExpiresAt when MaxChildTTLSec is nil must fail.
		noChildTTLParent := parent
		noChildTTLParent.MaxChildTTLSec = nil
		reqExceedParentExp := baseReq()
		reqExceedParentExp.ExpiresIn = ptrDuration(3 * time.Hour)
		if _, err := ValidateSubstituteNarrowing(noChildTTLParent, nil, reqExceedParentExp, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("exceed parent expires_at err = %v, want ErrNarrowingViolation", err)
		}

		// Omitting child expiry inherits min(parent.ExpiresAt, now + MaxChildTTLSec) = now + 30m.
		reqOmitExpiry := baseReq()
		reqOmitExpiry.ExpiresIn = nil
		got, err := ValidateSubstituteNarrowing(parent, nil, reqOmitExpiry, now)
		if err != nil || got.Token.ExpiresAt == nil || !got.Token.ExpiresAt.Equal(now.Add(30*time.Minute)) {
			t.Fatalf("inherited expiry = %v, err=%v, want +30m", got, err)
		}

		// Exceeding parent rate_limit_rpm (60) must fail.
		reqExceedRPM := baseReq()
		reqExceedRPM.RateLimitRPM = ptrInt(61)
		if _, err := ValidateSubstituteNarrowing(parent, nil, reqExceedRPM, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("exceed rate_limit_rpm err = %v, want ErrNarrowingViolation", err)
		}

		// Exceeding parent concurrency_limit (8) must fail.
		reqExceedConc := baseReq()
		reqExceedConc.ConcurrencyLimit = ptrInt(9)
		if _, err := ValidateSubstituteNarrowing(parent, nil, reqExceedConc, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("exceed concurrency_limit err = %v, want ErrNarrowingViolation", err)
		}
	})
}

// TestNarrowVersionPinsPreservesTransitiveCapabilityAppPins verifies B5b: transitive Capability App pins sealed
// on a parent token/Grant survive narrowing even when the child allowlist only names the outer Capability App.
func TestNarrowVersionPinsPreservesTransitiveCapabilityAppPins(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	defaultBkt := uuid.New()
	exp := now.Add(time.Hour)
	parent := store.ExecutionToken{
		ID:                uuid.New(),
		Name:              "outer-app-parent",
		PrincipalID:       uuid.New(),
		DefaultBucketID:   &defaultBkt,
		AllowedOperations: []string{"outer-app:run"},
		VersionPins: map[string]string{
			"outer-app": "1.0.0",
			"inner-app": "2.3.4",
		},
		AllowedTransports: []string{"runtime"},
		BindingMode:       store.ExecutionTokenBindingDynamic,
		CanDelegate:       true,
		ExpiresAt:         &exp,
	}

	// 1. Omitting version_pins preserves BOTH outer-app and transitive inner-app pins automatically.
	gotOmit, err := ValidateSubstituteNarrowing(parent, nil, SubstituteNarrowingRequest{
		Name:       "child-omit",
		Allow:      []string{"outer-app:run"},
		Transports: []string{"runtime"},
		ExpiresIn:  ptrDuration(10 * time.Minute),
	}, now)
	if err != nil {
		t.Fatalf("narrowing omitting version_pins failed: %v", err)
	}
	if gotOmit.Token.VersionPins["outer-app"] != "1.0.0" || gotOmit.Token.VersionPins["inner-app"] != "2.3.4" {
		t.Fatalf("transitive inner-app pin was stripped: %v", gotOmit.Token.VersionPins)
	}

	// 2. Explicitly carrying forward parent's transitive inner-app pin succeeds (needed by MintedJWTValidator).
	gotCarry, err := ValidateSubstituteNarrowing(parent, nil, SubstituteNarrowingRequest{
		Name:        "child-carry",
		Allow:       []string{"outer-app:run"},
		VersionPins: map[string]string{"outer-app": "1.0.0", "inner-app": "2.3.4"},
		Transports:  []string{"runtime"},
		ExpiresIn:   ptrDuration(10 * time.Minute),
	}, now)
	if err != nil || gotCarry.Token.VersionPins["inner-app"] != "2.3.4" {
		t.Fatalf("carrying forward transitive inner-app pin failed: got=%v err=%v", gotCarry, err)
	}

	// 3. Attempting to widen a transitive pin OR invent a pin for an unrelated ungranted target MUST fail closed.
	if _, err := ValidateSubstituteNarrowing(parent, nil, SubstituteNarrowingRequest{
		Name:        "child-widen-transitive",
		Allow:       []string{"outer-app:run"},
		VersionPins: map[string]string{"inner-app": "2"},
		Transports:  []string{"runtime"},
		ExpiresIn:   ptrDuration(10 * time.Minute),
	}, now); !errors.Is(err, ErrNarrowingViolation) {
		t.Fatalf("widening transitive pin err = %v, want ErrNarrowingViolation", err)
	}
	if _, err := ValidateSubstituteNarrowing(parent, nil, SubstituteNarrowingRequest{
		Name:        "child-brand-new-ungranted",
		Allow:       []string{"outer-app:run"},
		VersionPins: map[string]string{"unrelated-svc": "1.0.0"},
		Transports:  []string{"runtime"},
		ExpiresIn:   ptrDuration(10 * time.Minute),
	}, now); !errors.Is(err, ErrNarrowingViolation) {
		t.Fatalf("inventing pin for unrelated target err = %v, want ErrNarrowingViolation", err)
	}
}

// TestScopedProviderCatalogTargetsInTokenPolicy verifies `@<provider>/<slug>` operations, wildcards,
// version pins, bucket maps, events (with and without named webhooks), and substitute narrowing.
func TestScopedProviderCatalogTargetsInTokenPolicy(t *testing.T) {
	// 1. Operations normalize provider-scoped targets to lowercase while still rejecting inline `@version` pins.
	ops, err := NormalizeAllowedOperations([]string{
		"@Local/Stripe:GetWebhookEndpoints",
		"@acme/billing:*",
		"@acme_1/billing.v2:getInvoice",
		"@a/b:run",
		"@fused-2/github:repos/get",
		"@fused-2/github:2fa/verify",
	})
	if err != nil || len(ops) != 6 || ops[0] != "@a/b:run" || ops[1] != "@acme/billing:*" || ops[2] != "@acme_1/billing.v2:getInvoice" || ops[3] != "@fused-2/github:2fa/verify" || ops[4] != "@fused-2/github:repos/get" || ops[5] != "@local/stripe:GetWebhookEndpoints" {
		t.Fatalf("NormalizeAllowedOperations(scoped) = %v, err=%v", ops, err)
	}
	for _, badOp := range []string{
		"@local/stripe@1:GetWebhookEndpoints",
		"@local/stripe@1.0.0:GetWebhookEndpoints",
		"@local/stripe@:GetWebhookEndpoints",
		"@@local/stripe:GetWebhookEndpoints",
		"@local:GetWebhookEndpoints",
		"@/stripe:GetWebhookEndpoints",
		"@local/:GetWebhookEndpoints",
		"@a/b/c:GetWebhookEndpoints",
		"@local/a..b:GetWebhookEndpoints",
		"@local/stripe--2:GetWebhookEndpoints",
		"@local--a/stripe:GetWebhookEndpoints",
		"@local/*:GetWebhookEndpoints",
		"@-local/stripe:GetWebhookEndpoints",
		"@local/.stripe:GetWebhookEndpoints",
		"@" + strings.Repeat("a", 64) + "/stripe:run",
		"@local/" + strings.Repeat("b", 64) + ":run",
		"@fused-2/github:../escape",
		"@fused-2/github:repos/../escape",
		"@fused-2/github:repos/..",
		"@fused-2/github:repos/./get",
		"@fused-2/github:repos/.",
		"@fused-2/github:repos//get",
		"@fused-2/github:/leading",
		"@fused-2/github:trailing/",
		"@fused-2/github:_leading",
	} {
		// Every inline-pinned or malformed scoped operation must fail closed with ErrInvalidTokenPolicy.
		if _, err := NormalizeAllowedOperations([]string{badOp}); !errors.Is(err, ErrInvalidTokenPolicy) {
			t.Fatalf("NormalizeAllowedOperations(%q) err = %v, want ErrInvalidTokenPolicy", badOp, err)
		}
	}

	// 2. Events accept `@<provider>/<slug>:<event>` and `@<provider>/<slug>/<webhook>:<event>` while rejecting extra slashes.
	events, err := NormalizeAllowedEvents([]string{
		"@Local/Stripe:invoice.paid",
		"@Local/Stripe/EU-Prod:invoice.paid",
		"@acme/billing:*",
	})
	if err != nil || len(events) != 3 || events[0] != "@acme/billing:*" || events[1] != "@local/stripe/eu-prod:invoice.paid" || events[2] != "@local/stripe:invoice.paid" {
		t.Fatalf("NormalizeAllowedEvents(scoped) = %v, err=%v", events, err)
	}
	for _, badEv := range []string{
		"@local:invoice.paid",
		"@local/:invoice.paid",
		"@/stripe:invoice.paid",
		"@local/stripe/:invoice.paid",
		"@local/stripe/eu-prod/extra:invoice.paid",
		"@local/stripe/@hook:invoice.paid",
		"github/@hook:push",
		"@local/a..b/eu-prod:invoice.paid",
		"@local/stripe/a..b:invoice.paid",
		"@local/stripe@1:invoice.paid",
	} {
		// Malformed scoped event selectors and extra slashes must fail closed.
		if _, err := NormalizeAllowedEvents([]string{badEv}); !errors.Is(err, ErrInvalidTokenPolicy) {
			t.Fatalf("NormalizeAllowedEvents(%q) err = %v, want ErrInvalidTokenPolicy", badEv, err)
		}
	}

	// 3. VersionPins and BucketMaps accept scoped `@<provider>/<slug>` keys normalized to lowercase.
	pins, err := NormalizeVersionPins(map[string]string{"@Local/Stripe": "1", "@acme/billing": "1.2.3"})
	if err != nil || pins["@local/stripe"] != "1" || pins["@acme/billing"] != "1.2.3" {
		t.Fatalf("NormalizeVersionPins(scoped) = %v, err=%v", pins, err)
	}
	if _, err := NormalizeVersionPins(map[string]string{"@local/stripe@1": "1.0.0"}); !errors.Is(err, ErrInvalidTokenPolicy) {
		t.Fatalf("NormalizeVersionPins with trailing @ err = %v, want ErrInvalidTokenPolicy", err)
	}
	svcBkt, hookBkt, defaultBkt := uuid.New(), uuid.New(), uuid.New()
	buckets, err := NormalizeBucketMap(map[string]uuid.UUID{"@Local/Stripe": svcBkt})
	if err != nil || buckets["@local/stripe"] != svcBkt {
		t.Fatalf("NormalizeBucketMap(scoped) = %v, err=%v", buckets, err)
	}
	if _, err := NormalizeBucketMap(map[string]uuid.UUID{"@a/b/c": svcBkt}); !errors.Is(err, ErrInvalidTokenPolicy) {
		t.Fatalf("NormalizeBucketMap multi-slash err = %v, want ErrInvalidTokenPolicy", err)
	}

	// 4. Substitute narrowing preserves and narrows scoped operations, events, version pins, and bucket overrides cleanly.
	now := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	exp := now.Add(time.Hour)
	parent := store.ExecutionToken{
		ID:                uuid.New(),
		Name:              "scoped-root",
		PrincipalID:       uuid.New(),
		DefaultBucketID:   &defaultBkt,
		ServiceBuckets:    map[string]uuid.UUID{"@local/stripe": svcBkt},
		WebhookBuckets:    map[string]uuid.UUID{"@local/stripe": hookBkt},
		AllowedOperations: []string{"@local/stripe:*"},
		VersionPins:       map[string]string{"@local/stripe": "1"},
		AllowedEvents:     []string{"@local/stripe/eu-prod:*"},
		AllowedTransports: []string{"runtime", "webhooks"},
		BindingMode:       store.ExecutionTokenBindingDynamic,
		CanDelegate:       true,
		ExpiresAt:         &exp,
	}
	got, err := ValidateSubstituteNarrowing(parent, nil, SubstituteNarrowingRequest{
		Name:           "scoped-child",
		Allow:          []string{"@local/stripe:GetWebhookEndpoints"},
		Events:         []string{"@local/stripe/eu-prod:invoice.paid"},
		VersionPins:    map[string]string{"@local/stripe": "1.2.0"},
		ServiceBuckets: map[string]uuid.UUID{"@local/stripe": svcBkt},
		WebhookBuckets: map[string]uuid.UUID{"@local/stripe": hookBkt},
		Transports:     []string{"runtime", "webhooks"},
		ExpiresIn:      ptrDuration(10 * time.Minute),
	}, now)
	// Narrowing a scoped parent token must succeed and keep full `@local/stripe` pin and bucket keys intact.
	if err != nil {
		t.Fatalf("ValidateSubstituteNarrowing(scoped) failed: %v", err)
	}
	if got.Token.VersionPins["@local/stripe"] != "1.2.0" || got.Token.ServiceBuckets["@local/stripe"] != svcBkt || got.Token.WebhookBuckets["@local/stripe"] != hookBkt {
		t.Fatalf("unexpected narrowed scoped token: %+v", got.Token)
	}

	// 5. ExecutionTokenIdentity.AllowsOperation and AllowsEvent match scoped targets cleanly.
	got.Token.ID = uuid.New()
	identity, err := BuildExecutionTokenIdentity(&store.AuthorizedExecutionToken{Token: got.Token}, now)
	if err != nil {
		t.Fatalf("BuildExecutionTokenIdentity(scoped) failed: %v", err)
	}
	if !identity.AllowsOperation("@local/stripe:GetWebhookEndpoints") || identity.AllowsOperation("@local/stripe:createRefund") {
		t.Fatal("AllowsOperation did not enforce exact scoped operation grant")
	}
	if !identity.AllowsEvent("@local/stripe/eu-prod:invoice.paid") || identity.AllowsEvent("@local/stripe:invoice.paid") {
		t.Fatal("AllowsEvent did not enforce exact scoped webhook grant")
	}
}

// TestSurfaceQualifiedOperationTargetsPolicyAndNarrowing verifies SplitOperationTarget, NormalizeAllowedOperations,
// AllowsOperation, and ValidateSubstituteNarrowing across primary, `/mcp`, and `/a2a` operation surfaces.
func TestSurfaceQualifiedOperationTargetsPolicyAndNarrowing(t *testing.T) {
	// 1. SplitOperationTarget accepts plain and scoped targets with optional closed-set /mcp or /a2a surfaces.
	validSplits := []struct {
		raw        string
		base       string
		surface    string
		hasSurface bool
	}{
		{"stripe", "stripe", "", false},
		{"Stripe/MCP", "stripe", OperationSurfaceMCP, true},
		{"dispute-agent/a2a", "dispute-agent", OperationSurfaceA2A, true},
		{"@local/stripe", "@local/stripe", "", false},
		{"@Local/Stripe/mcp", "@local/stripe", OperationSurfaceMCP, true},
		{"@Org/Agent/A2A", "@org/agent", OperationSurfaceA2A, true},
	}
	for _, tc := range validSplits {
		base, surface, hasSurface, ok := SplitOperationTarget(tc.raw)
		// Valid primary and secondary surface targets must split into canonical lowercase base and surface parts.
		if !ok || base != tc.base || surface != tc.surface || hasSurface != tc.hasSurface {
			t.Fatalf("SplitOperationTarget(%q) = (%q, %q, %v, %v), want (%q, %q, %v, true)",
				tc.raw, base, surface, hasSurface, ok, tc.base, tc.surface, tc.hasSurface)
		}
	}
	for _, badTarget := range []string{
		"",
		"stripe/foo",
		"stripe/mcp/extra",
		"stripe/",
		"/mcp",
		"@local/stripe/foo",
		"@local/stripe/mcp/extra",
		"@local/stripe/",
		"stripe/mcp@1.0.0",
		"@local/stripe/mcp@1.0.0",
	} {
		// Unknown surfaces, extra slashes, empty segments, and inline pins must fail closed.
		if _, _, _, ok := SplitOperationTarget(badTarget); ok {
			t.Fatalf("SplitOperationTarget(%q) succeeded, want false", badTarget)
		}
	}

	// 2. NormalizeAllowedOperations canonicalizes surface-qualified ops & wildcards while rejecting unknown surfaces.
	ops, err := NormalizeAllowedOperations([]string{
		"GitHub-MCP/MCP:get_me",
		"GitHub-MCP/mcp:*",
		"@Local/Stripe/MCP:get_stripe_account_info",
		"Dispute-Agent/A2A:sendMessage",
		"@Org/Dispute-Agent/a2a:*",
	})
	// Valid surface-qualified entries must lowercase target and surface while preserving activity casing.
	if err != nil || len(ops) != 5 ||
		ops[0] != "@local/stripe/mcp:get_stripe_account_info" ||
		ops[1] != "@org/dispute-agent/a2a:*" ||
		ops[2] != "dispute-agent/a2a:sendMessage" ||
		ops[3] != "github-mcp/mcp:*" ||
		ops[4] != "github-mcp/mcp:get_me" {
		t.Fatalf("NormalizeAllowedOperations(surface) = (%v, %v)", ops, err)
	}
	for _, badOp := range []string{
		"github-mcp/foo:get_me",
		"@local/stripe/foo:bar",
		"github-mcp/mcp/extra:get_me",
		"github-mcp/mcp@1.0.0:get_me",
		"@local/stripe/mcp@1.0.0:get_me",
	} {
		// Unknown surfaces and inline version suffixes in allow lists must fail closed.
		if _, err := NormalizeAllowedOperations([]string{badOp}); !errors.Is(err, ErrInvalidTokenPolicy) {
			t.Fatalf("NormalizeAllowedOperations(%q) err = %v, want ErrInvalidTokenPolicy", badOp, err)
		}
	}

	// Version pins and bucket maps remain keyed strictly on base service targets (never /mcp or /a2a).
	bktID := uuid.New()
	for _, badKey := range []string{"stripe/mcp", "stripe/a2a", "@local/stripe/mcp", "@local/stripe/a2a"} {
		// Reject surface-qualified version_pins keys fail-closed.
		if _, err := NormalizeVersionPins(map[string]string{badKey: "1.0.0"}); !errors.Is(err, ErrInvalidTokenPolicy) {
			t.Fatalf("NormalizeVersionPins(%q) err = %v, want ErrInvalidTokenPolicy", badKey, err)
		}
		// Reject surface-qualified bucket map keys fail-closed.
		if _, err := NormalizeBucketMap(map[string]uuid.UUID{badKey: bktID}); !errors.Is(err, ErrInvalidTokenPolicy) {
			t.Fatalf("NormalizeBucketMap(%q) err = %v, want ErrInvalidTokenPolicy", badKey, err)
		}
	}

	// 3. ExecutionTokenIdentity.AllowsOperation enforces base wildcard -> all surfaces and surface wildcard isolation.
	now := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	exp := now.Add(time.Hour)
	baseWildID, err := BuildExecutionTokenIdentity(&store.AuthorizedExecutionToken{
		Token: store.ExecutionToken{
			ID:                uuid.New(),
			AllowedOperations: []string{"github-mcp:*", "@local/stripe:*"},
			AllowedTransports: []string{ExecutionTransportRuntime},
			ExpiresAt:         &exp,
		},
	}, now)
	if err != nil {
		t.Fatalf("BuildExecutionTokenIdentity(baseWild) failed: %v", err)
	}
	// Base wildcard `<service>:*` authorizes primary, `/mcp`, and `/a2a` operations on that service.
	for _, allowedOp := range []string{
		"github-mcp:get_me",
		"github-mcp/mcp:get_me",
		"github-mcp/a2a:sendMessage",
		"@local/stripe:listCharges",
		"@local/stripe/mcp:get_stripe_account_info",
		"@local/stripe/a2a:getTask",
	} {
		if !baseWildID.AllowsOperation(allowedOp) {
			t.Fatalf("base wildcard token denied %q, want allowed", allowedOp)
		}
	}
	// Unknown surfaces must still fail closed even under `<service>:*`.
	if baseWildID.AllowsOperation("github-mcp/foo:bar") {
		t.Fatal("base wildcard token admitted unknown surface github-mcp/foo:bar")
	}

	mcpOnlyID, err := BuildExecutionTokenIdentity(&store.AuthorizedExecutionToken{
		Token: store.ExecutionToken{
			ID:                uuid.New(),
			AllowedOperations: []string{"github-mcp/mcp:*", "dispute-agent/a2a:*"},
			AllowedTransports: []string{ExecutionTransportRuntime},
			ExpiresAt:         &exp,
		},
	}, now)
	if err != nil {
		t.Fatalf("BuildExecutionTokenIdentity(surfaceWild) failed: %v", err)
	}
	// `/mcp:*` authorizes `/mcp` ops only, and `/a2a:*` authorizes `/a2a` ops only.
	if !mcpOnlyID.AllowsOperation("github-mcp/mcp:get_me") || !mcpOnlyID.AllowsOperation("dispute-agent/a2a:sendMessage") {
		t.Fatal("surface wildcard token denied matching surface operation")
	}
	for _, deniedOp := range []string{
		"github-mcp:get_me",
		"github-mcp/a2a:sendMessage",
		"dispute-agent:sendMessage",
		"dispute-agent/mcp:sendMessage",
	} {
		// Cross-surface checks must fail closed when only one surface wildcard was granted.
		if mcpOnlyID.AllowsOperation(deniedOp) {
			t.Fatalf("surface wildcard token admitted cross-surface op %q", deniedOp)
		}
	}

	// 4. ValidateSubstituteNarrowing enforces svc:* -> svc/mcp:* -> svc/mcp:get_me and rejects all cross-surface widening.
	defaultBkt, svcBkt := uuid.New(), uuid.New()
	rootBaseWild := store.ExecutionToken{
		ID:                uuid.New(),
		Name:              "multi-surface-root",
		PrincipalID:       uuid.New(),
		DefaultBucketID:   &defaultBkt,
		ServiceBuckets:    map[string]uuid.UUID{"github-mcp": svcBkt},
		AllowedOperations: []string{"github-mcp:*"},
		VersionPins:       map[string]string{"github-mcp": "1"},
		AllowedTransports: []string{ExecutionTransportRuntime, ExecutionTransportMCP},
		BindingMode:       store.ExecutionTokenBindingDynamic,
		CanDelegate:       true,
		ExpiresAt:         &exp,
	}
	// Narrowing `github-mcp:*` -> `github-mcp/mcp:*` succeeds and preserves base-keyed version pin + bucket override.
	mcpChild, err := ValidateSubstituteNarrowing(rootBaseWild, nil, SubstituteNarrowingRequest{
		Name:           "mcp-surface-child",
		Allow:          []string{"github-mcp/mcp:*"},
		VersionPins:    map[string]string{"github-mcp": "1.2.0"},
		ServiceBuckets: map[string]uuid.UUID{"github-mcp": svcBkt},
		Transports:     []string{ExecutionTransportMCP},
		ExpiresIn:      ptrDuration(10 * time.Minute),
	}, now)
	if err != nil {
		t.Fatalf("narrowing svc:* -> svc/mcp:* failed: %v", err)
	}
	if len(mcpChild.Token.AllowedOperations) != 1 || mcpChild.Token.AllowedOperations[0] != "github-mcp/mcp:*" || mcpChild.Token.VersionPins["github-mcp"] != "1.2.0" {
		t.Fatalf("unexpected mcp child token: %+v", mcpChild.Token)
	}

	// Narrowing `github-mcp:*` -> `github-mcp/a2a:sendMessage` also succeeds cleanly.
	if _, err := ValidateSubstituteNarrowing(rootBaseWild, nil, SubstituteNarrowingRequest{
		Name:           "a2a-child",
		Allow:          []string{"github-mcp/a2a:sendMessage"},
		ServiceBuckets: map[string]uuid.UUID{"github-mcp": svcBkt},
		Transports:     []string{ExecutionTransportRuntime},
		ExpiresIn:      ptrDuration(10 * time.Minute),
	}, now); err != nil {
		t.Fatalf("narrowing svc:* -> svc/a2a:sendMessage failed: %v", err)
	}

	rootMCPWild := rootBaseWild
	rootMCPWild.AllowedOperations = []string{"github-mcp/mcp:*"}
	// Narrowing `github-mcp/mcp:*` -> `github-mcp/mcp:get_me` succeeds cleanly.
	if _, err := ValidateSubstituteNarrowing(rootMCPWild, nil, SubstituteNarrowingRequest{
		Name:           "mcp-single-tool-child",
		Allow:          []string{"github-mcp/mcp:get_me"},
		ServiceBuckets: map[string]uuid.UUID{"github-mcp": svcBkt},
		Transports:     []string{ExecutionTransportMCP},
		ExpiresIn:      ptrDuration(10 * time.Minute),
	}, now); err != nil {
		t.Fatalf("narrowing svc/mcp:* -> svc/mcp:get_me failed: %v", err)
	}

	// Surface-scoped parent `github-mcp/mcp:*` must NEVER widen to `github-mcp:*`, primary `github-mcp:get_me`, or `github-mcp/a2a:sendMessage`.
	for _, widenedOp := range []string{"github-mcp:*", "github-mcp:get_me", "github-mcp/a2a:*", "github-mcp/a2a:sendMessage"} {
		if _, err := ValidateSubstituteNarrowing(rootMCPWild, nil, SubstituteNarrowingRequest{
			Name:           "widening-attempt",
			Allow:          []string{widenedOp},
			ServiceBuckets: map[string]uuid.UUID{"github-mcp": svcBkt},
			Transports:     []string{ExecutionTransportRuntime},
			ExpiresIn:      ptrDuration(10 * time.Minute),
		}, now); !errors.Is(err, ErrNarrowingViolation) {
			t.Fatalf("widening svc/mcp:* -> %q err = %v, want ErrNarrowingViolation", widenedOp, err)
		}
	}

	// Unknown surfaces in substitute requests fail closed with ErrInvalidTokenPolicy.
	if _, err := ValidateSubstituteNarrowing(rootBaseWild, nil, SubstituteNarrowingRequest{
		Name:           "unknown-surface",
		Allow:          []string{"github-mcp/foo:bar"},
		ServiceBuckets: map[string]uuid.UUID{"github-mcp": svcBkt},
		Transports:     []string{ExecutionTransportRuntime},
		ExpiresIn:      ptrDuration(10 * time.Minute),
	}, now); !errors.Is(err, ErrInvalidTokenPolicy) {
		t.Fatalf("unknown surface substitute err = %v, want ErrInvalidTokenPolicy", err)
	}
}
