package models

import "testing"

// TestRuntimeEntitlementDriftGate prevents a paused Registry from being treated as an active watcher.
func TestRuntimeEntitlementDriftGate(t *testing.T) {
	// Neither a missing nor a disabled entitlement should cause drift polling.
	if DefaultRuntimeEntitlement().DriftMonitoringEnabled || (RuntimeEntitlement{}).Normalized().DriftMonitoringEnabled {
		t.Fatal("drift must stay disabled without an explicit capability")
	}
	// Preserve compatibility with a later release that resumes monitoring.
	if !(RuntimeEntitlement{DriftMonitoringEnabled: true}).Normalized().DriftMonitoringEnabled {
		t.Fatal("explicit drift capability was lost")
	}
}

// TestRuntimeEntitlementNormalizedDefaultsMissingLimits keeps older Registry bundles compatible with every Engine limit.
func TestRuntimeEntitlementNormalizedDefaultsMissingLimits(t *testing.T) {
	entitlement := (RuntimeEntitlement{}).Normalized()

	assertEntitlementLimit(t, "max buckets", entitlement.MaxBuckets, -1)
	assertEntitlementLimit(t, "max API families", entitlement.MaxAPIFamilies, -1)
	assertEntitlementLimit(t, "max SDK families", entitlement.MaxSDKFamilies, -1)
	assertEntitlementLimit(t, "max MCP families", entitlement.MaxMCPFamilies, -1)
	assertEntitlementLimit(t, "max Unified App families", entitlement.MaxUnifiedAppFamilies, -1)
	assertEntitlementLimit(t, "max Unified App concurrency", entitlement.MaxUnifiedAppConcurrency, 4)
	assertEntitlementLimit(t, "max services", entitlement.MaxServices, -1)
	assertEntitlementLimit(t, "max sandbox concurrency", entitlement.MaxSandboxConcurrency, -1)
	assertEntitlementLimit(t, "execution retention days", entitlement.ExecutionRetentionDays, 30)
}

// TestRuntimeEntitlementNormalizedPreservesExplicitZeroLimits proves an explicit deny survives normalization for every capability.
func TestRuntimeEntitlementNormalizedPreservesExplicitZeroLimits(t *testing.T) {
	zero := 0
	entitlement := (RuntimeEntitlement{
		MaxBuckets:               &zero,
		MaxAPIFamilies:           &zero,
		MaxSDKFamilies:           &zero,
		MaxMCPFamilies:           &zero,
		MaxUnifiedAppFamilies:    &zero,
		MaxUnifiedAppConcurrency: &zero,
		MaxServices:              &zero,
		MaxSandboxConcurrency:    &zero,
		ExecutionRetentionDays:   &zero,
	}).Normalized()

	assertEntitlementLimit(t, "max buckets", entitlement.MaxBuckets, 0)
	assertEntitlementLimit(t, "max API families", entitlement.MaxAPIFamilies, 0)
	assertEntitlementLimit(t, "max SDK families", entitlement.MaxSDKFamilies, 0)
	assertEntitlementLimit(t, "max MCP families", entitlement.MaxMCPFamilies, 0)
	assertEntitlementLimit(t, "max Unified App families", entitlement.MaxUnifiedAppFamilies, 0)
	assertEntitlementLimit(t, "max Unified App concurrency", entitlement.MaxUnifiedAppConcurrency, 0)
	assertEntitlementLimit(t, "max services", entitlement.MaxServices, 0)
	assertEntitlementLimit(t, "max sandbox concurrency", entitlement.MaxSandboxConcurrency, 0)
	assertEntitlementLimit(t, "execution retention days", entitlement.ExecutionRetentionDays, 0)
}

func assertEntitlementLimit(t *testing.T, name string, got *int, want int) {
	t.Helper()
	if got == nil || *got != want {
		t.Fatalf("%s = %v, want %d", name, got, want)
	}
}
