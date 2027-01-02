package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

// dependencyTestWorkspaceStore provides minimal workspace service fixtures for dependency resolution tests.
type dependencyTestWorkspaceStore struct {
	services []store.WorkspaceService
	versions map[uuid.UUID][]store.WorkspaceServiceVersion
}

// ListWorkspaceServices returns all seeded workspace services for dependency resolution.
func (s *dependencyTestWorkspaceStore) ListWorkspaceServices(_ context.Context, _ []string) ([]store.WorkspaceService, error) {
	return s.services, nil
}

// ListWorkspaceServiceVersionsForServices returns seeded version rows when configured, or an empty map.
func (s *dependencyTestWorkspaceStore) ListWorkspaceServiceVersionsForServices(_ context.Context, ids []uuid.UUID) (map[uuid.UUID][]store.WorkspaceServiceVersion, error) {
	out := make(map[uuid.UUID][]store.WorkspaceServiceVersion, len(ids))
	for _, id := range ids {
		if vers, ok := s.versions[id]; ok {
			out[id] = append([]store.WorkspaceServiceVersion(nil), vers...)
		}
	}
	return out, nil
}

// dependencyTestAppCatalog provides deterministic Capability App snapshots for dependency resolution tests.
type dependencyTestAppCatalog struct {
	apps []CapabilityAppSnapshot
}

// ListCapabilityApps returns all seeded Capability App snapshots.
func (c *dependencyTestAppCatalog) ListCapabilityApps(_ context.Context) ([]CapabilityAppSnapshot, error) {
	return c.apps, nil
}

// mustCapabilityManifest builds a valid v1 Capability App manifest JSON payload with explicit entry operations.
func mustCapabilityManifest(t *testing.T, appName, version string, entries map[string][]string) json.RawMessage {
	t.Helper()
	entryDocs := make(map[string]any, len(entries))
	for name, ops := range entries {
		// Normalize nil operation slices to empty JSON arrays to satisfy strict v1 manifest validation.
		if ops == nil {
			ops = []string{}
		}
		entryDocs[name] = map[string]any{
			"idempotency":  "on",
			"inputSchema":  map[string]any{"type": "object"},
			"outputSchema": map[string]any{"type": "object"},
			"operations":   ops,
		}
	}
	raw, err := json.Marshal(map[string]any{
		"schemaVersion": 1,
		"kind":          "capability_app",
		"app": map[string]any{
			"name":    appName,
			"version": version,
		},
		"entries": entryDocs,
	})
	// Abort test immediately if fixture serialization fails.
	if err != nil {
		t.Fatalf("marshal capability manifest: %v", err)
	}
	return raw
}

// TestResolveTokenServiceDependenciesDirectTransitiveAndEvents verifies direct services, "@provider/slug"
// suffix matching, nested Capability App traversal with version pinning, wildcard expansion, and webhook events.
func TestResolveTokenServiceDependenciesDirectTransitiveAndEvents(t *testing.T) {
	stripeID := uuid.New()
	slackID := uuid.New()
	githubID := uuid.New()
	innerAppV1ID := uuid.New()
	innerAppV2ID := uuid.New()
	outerAppV1ID := uuid.New()

	wsStore := &dependencyTestWorkspaceStore{
		services: []store.WorkspaceService{
			{ServiceID: stripeID, ServiceSlug: "@acme/stripe"},
			{ServiceID: slackID, ServiceSlug: "slack"},
			{ServiceID: githubID, ServiceSlug: "@org/github"},
		},
	}
	appCatalog := &dependencyTestAppCatalog{
		apps: []CapabilityAppSnapshot{
			{
				AppFamilyID: uuid.New(),
				Slug:        "inner-billing",
				Versions: []CapabilityAppVersionSnapshot{
					{
						AppID:     innerAppV1ID,
						Version:   "1.0.0",
						Status:    store.AppStatusActive,
						CreatedAt: time.Now().Add(-time.Hour),
						Bundle: &store.UnifiedAppBundle{
							Manifest: mustCapabilityManifest(t, "inner-billing", "1.0.0", map[string][]string{
								"refund": {"stripe:createRefund"},
							}),
						},
					},
					{
						AppID:     innerAppV2ID,
						Version:   "2.0.0",
						Status:    store.AppStatusActive,
						CreatedAt: time.Now(),
						Bundle: &store.UnifiedAppBundle{
							Manifest: mustCapabilityManifest(t, "inner-billing", "2.0.0", map[string][]string{
								"refund": {"stripe:createRefund", "slack:postMessage"},
							}),
						},
					},
				},
			},
			{
				AppFamilyID: uuid.New(),
				Slug:        "outer-ops",
				Versions: []CapabilityAppVersionSnapshot{
					{
						AppID:     outerAppV1ID,
						Version:   "1.2.0",
						Status:    store.AppStatusActive,
						CreatedAt: time.Now(),
						Bundle: &store.UnifiedAppBundle{
							Manifest: mustCapabilityManifest(t, "outer-ops", "1.2.0", map[string][]string{
								"handleDispute": {"inner-billing@1.0.0:refund"},
								"notifyOnly":    {"slack:postMessage"},
							}),
						},
					},
				},
			},
		},
	}

	resolver := NewFlatCatalogResolverWithSources(wsStore, nil, nil, nil, appCatalog)

	// 1. Concrete entry outer-ops:handleDispute resolves inner-billing@1.0.0 -> @acme/stripe ONLY (not slack),
	// plus direct event github/repo-a:push -> @org/github, and pins BOTH outer-ops and inner-billing.
	res, err := resolver.ResolveTokenServiceDependencies(context.Background(), TokenServiceDependencyInput{
		AllowedOperations: []string{"outer-ops:handleDispute"},
		AllowedEvents:     []string{"github/repo-a:push"},
	})
	if err != nil {
		t.Fatalf("ResolveTokenServiceDependencies failed: %v", err)
	}
	if len(res.Services) != 2 {
		t.Fatalf("got %d services (%+v), want 2", len(res.Services), res.Services)
	}
	if res.Services[0].ServiceID != stripeID || len(res.Services[0].ViaApps) != 2 || res.Services[0].ViaApps[0] != "inner-billing" || res.Services[0].ViaApps[1] != "outer-ops" {
		t.Fatalf("unexpected stripe transitive service: %+v", res.Services[0])
	}
	if res.Services[1].ServiceID != githubID || len(res.Services[1].ViaApps) != 0 {
		t.Fatalf("unexpected github direct event service: %+v", res.Services[1])
	}
	if res.AppVersionPins["outer-ops"].AppID != outerAppV1ID || res.AppVersionPins["outer-ops"].Version != "1.2.0" {
		t.Fatalf("unexpected outer-ops pin: %+v", res.AppVersionPins["outer-ops"])
	}
	if res.AppVersionPins["inner-billing"].AppID != innerAppV1ID || res.AppVersionPins["inner-billing"].Version != "1.0.0" {
		t.Fatalf("unexpected inner-billing pin: %+v", res.AppVersionPins["inner-billing"])
	}

	// 2. Wildcard outer-ops:* takes the union of ALL entries (handleDispute + notifyOnly -> stripe + slack).
	wildRes, err := resolver.ResolveTokenServiceDependencies(context.Background(), TokenServiceDependencyInput{
		AllowedOperations: []string{"outer-ops:*"},
	})
	if err != nil {
		t.Fatalf("wildcard resolve failed: %v", err)
	}
	if len(wildRes.Services) != 2 {
		t.Fatalf("wildcard services = %+v, want 2 (stripe + slack)", wildRes.Services)
	}
}

// TestResolveTokenServiceDependenciesCyclesDepthAndFailClosed verifies cycle detection,
// recursion depth ceiling (>8), ambiguous suffix rejection, corrupt manifest rejection, and unknown targets.
func TestResolveTokenServiceDependenciesCyclesDepthAndFailClosed(t *testing.T) {
	stripeID := uuid.New()
	wsStore := &dependencyTestWorkspaceStore{
		services: []store.WorkspaceService{
			{ServiceID: stripeID, ServiceSlug: "stripe"},
			{ServiceID: uuid.New(), ServiceSlug: "@org-a/dup"},
			{ServiceID: uuid.New(), ServiceSlug: "@org-b/dup"},
		},
	}

	// Build a cyclic pair (cycle-a <-> cycle-b -> stripe) plus a 10-deep chain (chain-0 -> ... -> chain-9 -> stripe)
	// plus a corrupt-manifest app.
	apps := []CapabilityAppSnapshot{
		{
			AppFamilyID: uuid.New(),
			Slug:        "cycle-a",
			Versions: []CapabilityAppVersionSnapshot{{
				AppID:   uuid.New(),
				Version: "1.0.0",
				Status:  store.AppStatusActive,
				Bundle: &store.UnifiedAppBundle{
					Manifest: mustCapabilityManifest(t, "cycle-a", "1.0.0", map[string][]string{
						"run": {"cycle-b:run"},
					}),
				},
			}},
		},
		{
			AppFamilyID: uuid.New(),
			Slug:        "cycle-b",
			Versions: []CapabilityAppVersionSnapshot{{
				AppID:   uuid.New(),
				Version: "1.0.0",
				Status:  store.AppStatusActive,
				Bundle: &store.UnifiedAppBundle{
					Manifest: mustCapabilityManifest(t, "cycle-b", "1.0.0", map[string][]string{
						"run": {"cycle-a:run", "stripe:charge"},
					}),
				},
			}},
		},
		{
			AppFamilyID: uuid.New(),
			Slug:        "broken-app",
			Versions: []CapabilityAppVersionSnapshot{{
				AppID:   uuid.New(),
				Version: "1.0.0",
				Status:  store.AppStatusActive,
				Bundle:  &store.UnifiedAppBundle{Manifest: json.RawMessage(`{"schemaVersion":1,"entries":{}}`)},
			}},
		},
	}
	for i := 0; i <= 9; i++ {
		nextOp := "stripe:charge"
		if i < 9 {
			nextOp = fmt.Sprintf("chain-%d:step", i+1)
		}
		slug := fmt.Sprintf("chain-%d", i)
		apps = append(apps, CapabilityAppSnapshot{
			AppFamilyID: uuid.New(),
			Slug:        slug,
			Versions: []CapabilityAppVersionSnapshot{{
				AppID:   uuid.New(),
				Version: "1.0.0",
				Status:  store.AppStatusActive,
				Bundle: &store.UnifiedAppBundle{
					Manifest: mustCapabilityManifest(t, slug, "1.0.0", map[string][]string{
						"step": {nextOp},
					}),
				},
			}},
		})
	}

	resolver := NewFlatCatalogResolverWithSources(wsStore, nil, nil, nil, &dependencyTestAppCatalog{apps: apps})

	// 1. Cyclic app reference terminates cleanly and discovers stripe via cycle-a & cycle-b.
	cycleRes, err := resolver.ResolveTokenServiceDependencies(context.Background(), TokenServiceDependencyInput{
		AllowedOperations: []string{"cycle-a:run"},
	})
	if err != nil {
		t.Fatalf("cyclic resolution failed: %v", err)
	}
	if len(cycleRes.Services) != 1 || cycleRes.Services[0].ServiceID != stripeID {
		t.Fatalf("cycle resolved services = %+v, want [stripe]", cycleRes.Services)
	}

	// 2. Non-cyclic nesting deeper than maxCapabilityRecursionDepth (8) must fail closed.
	if _, err := resolver.ResolveTokenServiceDependencies(context.Background(), TokenServiceDependencyInput{
		AllowedOperations: []string{"chain-0:step"},
	}); !errors.Is(err, ErrCapabilityRecursionLimitExceeded) {
		t.Fatalf("deep chain error = %v, want ErrCapabilityRecursionLimitExceeded", err)
	}

	// 3. Ambiguous bare "@org-a/dup" vs "@org-b/dup" suffix must fail closed.
	if _, err := resolver.ResolveTokenServiceDependencies(context.Background(), TokenServiceDependencyInput{
		AllowedOperations: []string{"dup:read"},
	}); !errors.Is(err, ErrFlatCatalogTargetAmbiguous) {
		t.Fatalf("ambiguous suffix error = %v, want ErrFlatCatalogTargetAmbiguous", err)
	}

	// 4. Corrupt/unparseable manifest must fail closed.
	if _, err := resolver.ResolveTokenServiceDependencies(context.Background(), TokenServiceDependencyInput{
		AllowedOperations: []string{"broken-app:anything"},
	}); !errors.Is(err, ErrCapabilityBundleInvalid) {
		t.Fatalf("corrupt manifest error = %v, want ErrCapabilityBundleInvalid", err)
	}

	// 5. Unknown service or event target must fail closed.
	if _, err := resolver.ResolveTokenServiceDependencies(context.Background(), TokenServiceDependencyInput{
		AllowedOperations: []string{"does-not-exist:op"},
	}); !errors.Is(err, ErrFlatCatalogOperationNotFound) {
		t.Fatalf("unknown target error = %v, want ErrFlatCatalogOperationNotFound", err)
	}
	if _, err := resolver.ResolveTokenServiceDependencies(context.Background(), TokenServiceDependencyInput{
		AllowedEvents: []string{"does-not-exist:event"},
	}); !errors.Is(err, ErrFlatCatalogOperationNotFound) {
		t.Fatalf("unknown event target error = %v, want ErrFlatCatalogOperationNotFound", err)
	}
}

// TestParseOperationPreservesPrereleaseTagCase verifies the minor audit fix: splitting '@' before lowercasing
// preserves case-sensitive semver prerelease tags (e.g. "1.0.0-RC1") while normalizing target slugs to lowercase.
func TestParseOperationPreservesPrereleaseTagCase(t *testing.T) {
	target, hasSurface, activity, pin, err := parseDependencyOperation("My-App@1.0.0-RC1:run", nil, false)
	if err != nil {
		t.Fatalf("parseDependencyOperation failed: %v", err)
	}
	// Primary app entries must omit surface qualification while preserving prerelease tag case.
	if target != "my-app" || hasSurface || activity != "run" || pin != "1.0.0-RC1" {
		t.Fatalf("parseDependencyOperation = (%q, %v, %q, %q), want (my-app, false, run, 1.0.0-RC1)", target, hasSurface, activity, pin)
	}

	cTarget, cActivity, _, cPin, err := parseCapabilityCatalogOperation("My-App@1.0.0-RC1:run", nil)
	if err != nil {
		t.Fatalf("parseCapabilityCatalogOperation failed: %v", err)
	}
	if cTarget != "my-app" || cActivity != "run" || cPin != "1.0.0-RC1" {
		t.Fatalf("parseCapabilityCatalogOperation = (%q, %q, %q), want (my-app, run, 1.0.0-RC1)", cTarget, cActivity, cPin)
	}

	// Scoped targets with and without inline version pins must split strictly after '/'.
	sTarget, sHasSurface, sActivity, sPin, err := parseDependencyOperation("@Acme/Billing@1.0.0-RC1:getInvoice", nil, false)
	if err != nil || sTarget != "@acme/billing" || sHasSurface || sActivity != "getInvoice" || sPin != "1.0.0-RC1" {
		t.Fatalf("parseDependencyOperation(scoped pinned) = (%q, %v, %q, %q, %v)", sTarget, sHasSurface, sActivity, sPin, err)
	}
	sTarget, sHasSurface, sActivity, sPin, err = parseDependencyOperation("@Local/Stripe:*", map[string]string{"@local/stripe": "2"}, true)
	if err != nil || sTarget != "@local/stripe" || sHasSurface || sActivity != "*" || sPin != "2" {
		t.Fatalf("parseDependencyOperation(scoped wildcard) = (%q, %v, %q, %q, %v)", sTarget, sHasSurface, sActivity, sPin, err)
	}
	// Surface-qualified scoped targets with inline version pins must strip /mcp and reconcile against base service pins.
	mTarget, mHasSurface, mActivity, mPin, err := parseDependencyOperation("@Local/Stripe/mcp@1.0.0-RC1:get_account", map[string]string{"@local/stripe": "1"}, false)
	if err != nil || mTarget != "@local/stripe" || !mHasSurface || mActivity != "get_account" || mPin != "1.0.0-RC1" {
		t.Fatalf("parseDependencyOperation(scoped mcp pinned) = (%q, %v, %q, %q, %v)", mTarget, mHasSurface, mActivity, mPin, err)
	}
}

// TestResolveTokenServiceDependenciesScopedTargetsAndEvents proves direct and transitive scoped
// `@<provider>/<slug>` operations and named webhook events resolve cleanly even when bare slugs collide.
func TestResolveTokenServiceDependenciesScopedTargetsAndEvents(t *testing.T) {
	acmeID := uuid.New()
	partnerID := uuid.New()
	githubID := uuid.New()
	wsStore := &dependencyTestWorkspaceStore{
		services: []store.WorkspaceService{
			{ServiceID: acmeID, ServiceSlug: "@acme/billing"},
			{ServiceID: partnerID, ServiceSlug: "@partner/billing"},
			{ServiceID: githubID, ServiceSlug: "@org/github"},
		},
	}
	appCatalog := &dependencyTestAppCatalog{
		apps: []CapabilityAppSnapshot{{
			AppFamilyID: uuid.New(),
			Slug:        "scoped-app",
			Versions: []CapabilityAppVersionSnapshot{{
				AppID:   uuid.New(),
				Version: "1.0.0",
				Status:  store.AppStatusActive,
				Bundle: &store.UnifiedAppBundle{
					Manifest: mustCapabilityManifest(t, "scoped-app", "1.0.0", map[string][]string{
						"sync": {"@acme/billing@1.0.0:getInvoice"},
					}),
				},
			}},
		}},
	}
	resolver := NewFlatCatalogResolverWithSources(wsStore, nil, nil, nil, appCatalog)
	res, err := resolver.ResolveTokenServiceDependencies(context.Background(), TokenServiceDependencyInput{
		AllowedOperations: []string{"scoped-app:sync", "@partner/billing:getInvoice"},
		AllowedEvents:     []string{"@org/github/repo-a:push"},
	})
	// Scoped targets must disambiguate colliding bare slugs cleanly across direct ops, app manifests, and webhook events.
	if err != nil || len(res.Services) != 3 {
		t.Fatalf("ResolveTokenServiceDependencies(scoped) = (%+v, %v), want 3 services", res, err)
	}
}
