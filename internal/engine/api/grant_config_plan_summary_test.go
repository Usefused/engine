package api

import (
	"strings"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/store"
)

// TestClassifyDeclarativeGrantPlanActionAndDiff verifies that adding operations to an unlocked
// Grant classifies as "update" (never "tighten") and lists the exact added/removed operations.
func TestClassifyDeclarativeGrantPlanActionAndDiff(t *testing.T) {
	now := time.Now().UTC()
	existing := &store.ExecutionGrant{
		Name:              "main-token",
		ApprovalStatus:    store.ExecutionGrantApproved,
		AllowedOperations: []string{"stripe:GetPaymentLinks", "stripe:GetWebhookEndpointsWebhookEndpoint"},
		AllowedTransports: []string{"runtime", "mcp"},
		BindingMode:       store.ExecutionTokenBindingDynamic,
		ActorMode:         store.ExecutionGrantActorNone,
		DefaultTTLSec:     300,
		MaxTTLSec:         600,
		ScopeDigest:       "old-digest",
	}

	// Adding payment:run without pending external team approvals must classify as "update", not "tighten".
	widenSpec := store.ProposedGrantSpec{
		AllowedOperations: []string{"payment:run", "stripe:GetPaymentLinks", "stripe:GetWebhookEndpointsWebhookEndpoint"},
		AllowedTransports: []string{"runtime", "mcp"},
		BindingMode:       store.ExecutionTokenBindingDynamic,
		ActorMode:         store.ExecutionGrantActorNone,
		DefaultTTLSec:     300,
		MaxTTLSec:         600,
	}
	action, changes, _, _ := classifyDeclarativeGrantPlan(existing, widenSpec, nil, nil, "new-digest", &grantServiceApprovalEval{}, now)
	if action != grantPlanActionUpdate {
		t.Fatalf("expected action=%q when adding an operation, got %q (changes=%v)", grantPlanActionUpdate, action, changes)
	}
	joined := strings.Join(changes, "; ")
	if !strings.Contains(joined, "+payment:run") {
		t.Fatalf("expected diff to name added operation +payment:run, got %v", changes)
	}

	// Removing an operation monotonically must still classify as "tighten" and name the removed operation.
	narrowSpec := store.ProposedGrantSpec{
		AllowedOperations: []string{"stripe:GetPaymentLinks"},
		AllowedTransports: []string{"runtime", "mcp"},
		BindingMode:       store.ExecutionTokenBindingDynamic,
		ActorMode:         store.ExecutionGrantActorNone,
		DefaultTTLSec:     300,
		MaxTTLSec:         600,
	}
	tightAction, tightChanges, _, _ := classifyDeclarativeGrantPlan(existing, narrowSpec, nil, nil, "narrow-digest", &grantServiceApprovalEval{}, now)
	if tightAction != grantPlanActionTighten {
		t.Fatalf("expected action=%q when removing an operation, got %q (changes=%v)", grantPlanActionTighten, tightAction, tightChanges)
	}
	if !strings.Contains(strings.Join(tightChanges, "; "), "-stripe:GetWebhookEndpointsWebhookEndpoint") {
		t.Fatalf("expected diff to name removed operation, got %v", tightChanges)
	}
}
