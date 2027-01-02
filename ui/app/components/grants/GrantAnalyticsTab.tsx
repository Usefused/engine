import { useEffect, useMemo, useState } from "react";
import { Activity, Clock3, KeyRound, ServerCrash } from "lucide-react";
import {
  ExecutionUsageBreakdownCard,
  MetricCard,
  RecentExecutionsCard,
  formatFailureRate,
  formatLatency,
  formatTransportSummary,
  type BreakdownModeConfig,
} from "~/components/activity/ExecutionAnalyticsPrimitives";
import {
  api,
  type ExecutionGrant,
  type GrantExecutionAnalytics,
  type GrantExecutionBreakdown,
} from "~/lib/api";
import { errorMessage } from "~/lib/buckets";

/** Extracts unique normalized service/app target prefixes declared in a Grant's allowed_operations. */
function declaredGrantTargets(grant: ExecutionGrant): string[] {
  const seen = new Set<string>();
  for (const op of grant.allowed_operations ?? []) {
    const colon = op.indexOf(":");
    // Only extract "<target>:<operation>" prefixes; strip /mcp and /a2a suffixes so multi-surface operations group under their base service.
    if (colon > 0) {
      const normalized = op.slice(0, colon).replace(/\/(mcp|a2a)$/, "");
      // Guard against degenerate prefixes that collapse to an empty string after normalization.
      if (normalized) seen.add(normalized);
    }
  }
  return Array.from(seen).sort((a, b) => a.localeCompare(b));
}

/** Joins declared Grant targets with recorded analytics so unused authorized services stay visible. */
function mergeServiceBreakdown(
  grant: ExecutionGrant,
  analytics: GrantExecutionAnalytics | null
): GrantExecutionBreakdown[] {
  const recorded = analytics?.by_service ?? [];
  const byKey = new Map<string, GrantExecutionBreakdown>();
  for (const row of recorded) {
    byKey.set(row.key, row);
  }
  // Seed zero-call rows for declared services that have not received traffic yet.
  for (const target of declaredGrantTargets(grant)) {
    const matched = recorded.some(
      (row) => row.key === target || row.key.endsWith(`/${target}`)
    );
    // Avoid duplicating a declared target when analytics already includes it under a bare or qualified key.
    if (!matched) {
      byKey.set(target, {
        key: target,
        label: target,
        total_calls: 0,
        failed_calls: 0,
        action_required_calls: 0,
        p95_latency_ms: 0,
      });
    }
  }
  return Array.from(byKey.values()).sort(
    (a, b) => b.total_calls - a.total_calls || a.label.localeCompare(b.label)
  );
}

/** Displays Grant-scoped execution analytics, searchable usage breakdown, and clickable recent execution receipts. */
export function GrantAnalyticsTab({ grant }: { grant: ExecutionGrant }) {
  const [analytics, setAnalytics] = useState<GrantExecutionAnalytics | null>(
    null
  );
  const [loadError, setLoadError] = useState("");

  useEffect(() => {
    let active = true;
    setLoadError("");
    api.grants
      .getAnalytics(grant.id)
      .then((res) => {
        // Ignore stale Grant analytics responses after navigating to another Grant.
        if (active) setAnalytics(res);
      })
      .catch((cause) => {
        // Surface load errors only while this Grant still owns the tab.
        if (active) {
          setLoadError(
            errorMessage(cause, "Failed to load Execution Grant analytics.")
          );
        }
      });
    return () => {
      active = false;
    };
  }, [grant.id]);

  const serviceRows = useMemo(
    () => mergeServiceBreakdown(grant, analytics),
    [grant, analytics]
  );
  const operationRows = analytics?.by_operation ?? [];
  const transportDetail = useMemo(
    () => formatTransportSummary(analytics),
    [analytics]
  );
  const breakdownModes = useMemo<BreakdownModeConfig[]>(
    () => [
      {
        value: "service",
        buttonLabel: "By service",
        columnLabel: "Service / App",
        nounPlural: "services",
        rows: serviceRows,
      },
      {
        value: "operation",
        buttonLabel: "By operation",
        columnLabel: "Operation",
        nounPlural: "operations",
        rows: operationRows,
      },
    ],
    [serviceRows, operationRows]
  );

  return (
    <div className="space-y-6">
      {/* Surface aggregate fetch failures inline without blocking the receipt table below. */}
      {loadError ? (
        <div
          role="alert"
          className="rounded-xl border border-red-200 bg-red-50 px-4 py-3 text-sm text-red-700"
        >
          {loadError}
        </div>
      ) : null}

      <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-4">
        <MetricCard
          label="Requests"
          value={analytics ? analytics.total_calls.toLocaleString() : "—"}
          detail={transportDetail}
          icon={Activity}
        />
        <MetricCard
          label="Failed"
          value={analytics ? analytics.failed_calls.toLocaleString() : "—"}
          detail={formatFailureRate(analytics)}
          icon={ServerCrash}
        />
        <MetricCard
          label="Action required"
          value={
            analytics ? analytics.action_required_calls.toLocaleString() : "—"
          }
          detail="End-user OAuth prompts"
          icon={KeyRound}
        />
        <MetricCard
          label="Average latency"
          value={analytics ? formatLatency(analytics.average_latency_ms) : "—"}
          detail={
            // Show P95 latency once aggregates load, or a neutral subtitle before data arrives.
            analytics
              ? `P95: ${formatLatency(analytics.p95_latency_ms)}`
              : "End-to-end execution time"
          }
          icon={Clock3}
        />
      </div>

      <ExecutionUsageBreakdownCard
        modes={breakdownModes}
        subtitle="Requests executed through tokens issued under this Grant."
        emptySubject="with this Grant yet"
      />

      <RecentExecutionsCard grantId={grant.id} />
    </div>
  );
}
