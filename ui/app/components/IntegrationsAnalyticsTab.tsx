import { useMemo } from "react";
import {
  Activity,
  Clock3,
  Database,
  KeyRound,
  Loader2,
  Server,
  ServerCrash,
  Shield,
} from "lucide-react";
import {
  ExecutionUsageBreakdownCard,
  MetricCard,
  RecentExecutionsCard,
  formatFailureRate,
  formatLatency,
  formatRequestCount,
  formatTransportSummary,
  type BreakdownModeConfig,
} from "~/components/activity/ExecutionAnalyticsPrimitives";
import { Select } from "~/components/forms/Select.ts";
import type { GrantExecutionAnalytics, GrantExecutionBreakdown } from "~/lib/api";

export type WorkspaceActivityRange = "24h" | "7d" | "30d" | "90d";

interface IntegrationsAnalyticsTabProps {
  analytics: GrantExecutionAnalytics;
  range: WorkspaceActivityRange;
  onRangeChange: (range: WorkspaceActivityRange) => void;
  startDate: string;
  endDate: string;
  loading?: boolean;
  error?: string;
}

/** Picks the first breakdown entry with recorded traffic so zero-call rows never display as leaders. */
function topActiveBreakdown(
  rows?: GrantExecutionBreakdown[] | null
): GrantExecutionBreakdown | null {
  // Guard against empty arrays and zero-traffic placeholders.
  return rows?.find((row) => row.total_calls > 0) ?? null;
}

/** Returns the failure leader only when at least one failed request occurred in the selected window. */
function activeFailureLeader(
  analytics: GrantExecutionAnalytics
): GrantExecutionBreakdown | null {
  const leader = analytics.most_failed_service;
  // Treat zero-failure placeholders as no failures in the current reporting period.
  return leader && leader.failed_calls > 0 ? leader : null;
}

/** Formats a leader highlight card's display label and request-count subtitle cleanly. */
function usageLeaderCopy(item: GrantExecutionBreakdown | null): {
  value: string;
  detail: string;
} {
  // Fall back to explicit empty-window messaging when no traffic was recorded.
  if (!item) {
    return { value: "No activity", detail: "No requests in this period" };
  }
  return {
    value: item.label,
    detail: formatRequestCount(item.total_calls),
  };
}

/** Builds the Grant detail route when a breakdown row carries a non-empty Grant identifier. */
function grantHref(row?: GrantExecutionBreakdown | null): string | undefined {
  // Avoid linking rows without a concrete Grant key.
  return row?.key ? `/integrations/grants/${encodeURIComponent(row.key)}` : undefined;
}

/** Builds the Bucket selection route when a breakdown row carries a non-empty Bucket identifier. */
function bucketHref(row?: GrantExecutionBreakdown | null): string | undefined {
  // Avoid linking rows without a concrete Bucket key.
  return row?.key
    ? `/integrations/buckets?bucket=${encodeURIComponent(row.key)}`
    : undefined;
}

/** Builds the four workspace breakdown dimension configs shared with ExecutionUsageBreakdownCard. */
function workspaceBreakdownModes(
  analytics: GrantExecutionAnalytics
): BreakdownModeConfig[] {
  return [
    {
      value: "service",
      buttonLabel: "By service",
      columnLabel: "Service / App",
      nounPlural: "services",
      rows: analytics.by_service ?? [],
    },
    {
      value: "operation",
      buttonLabel: "By operation",
      columnLabel: "Operation",
      nounPlural: "operations",
      rows: analytics.by_operation ?? [],
    },
    {
      value: "grant",
      buttonLabel: "By grant",
      columnLabel: "Execution Grant",
      nounPlural: "grants",
      rows: analytics.by_grant ?? [],
      getHref: grantHref,
    },
    {
      value: "bucket",
      buttonLabel: "By bucket",
      columnLabel: "Bucket",
      nounPlural: "buckets",
      rows: analytics.by_bucket ?? [],
      getHref: bucketHref,
    },
  ];
}

/** Renders the four workspace leader highlight cards (Grant, Service/App, Most-failed, Bucket). */
function WorkspaceLeaderCards({
  analytics,
}: {
  analytics: GrantExecutionAnalytics;
}) {
  const topGrant = topActiveBreakdown(analytics.by_grant);
  const topService = topActiveBreakdown(analytics.by_service);
  const topBucket = topActiveBreakdown(analytics.by_bucket);
  const mostFailed = activeFailureLeader(analytics);
  const grantCopy = usageLeaderCopy(topGrant);
  const serviceCopy = usageLeaderCopy(topService);
  const bucketCopy = usageLeaderCopy(topBucket);

  return (
    <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 xl:grid-cols-4">
      <MetricCard
        label="Most-used Grant"
        value={grantCopy.value}
        detail={grantCopy.detail}
        href={grantHref(topGrant)}
        icon={Shield}
        compactValue
      />
      <MetricCard
        label="Most-used Service / App"
        value={serviceCopy.value}
        detail={serviceCopy.detail}
        icon={Server}
        compactValue
      />
      <MetricCard
        label="Most-failed Service / App"
        value={mostFailed ? mostFailed.label : "No failures"}
        detail={
          mostFailed
            ? formatRequestCount(mostFailed.failed_calls, "failed")
            : "0 failed requests in this period"
        }
        detailTone={mostFailed ? "danger" : "default"}
        icon={ServerCrash}
        compactValue
      />
      <MetricCard
        label="Most-used Bucket"
        value={bucketCopy.value}
        detail={bucketCopy.detail}
        href={bucketHref(topBucket)}
        icon={Database}
        compactValue
      />
    </div>
  );
}

/** Renders the Fused v1 Workspace Activity overview with KPIs, workspace leaders, usage breakdown, and receipt inspection. */
export default function IntegrationsAnalyticsTab({
  analytics,
  range,
  onRangeChange,
  startDate,
  endDate,
  loading = false,
  error = "",
}: IntegrationsAnalyticsTabProps) {
  const transportDetail = useMemo(
    () => formatTransportSummary(analytics),
    [analytics]
  );
  const breakdownModes = useMemo(
    () => workspaceBreakdownModes(analytics),
    [analytics]
  );

  return (
    <div className="min-w-0 space-y-6">
      <ActivityRangeSelector
        value={range}
        onChange={onRangeChange}
        loading={loading}
      />

      {/* Keep inline refresh errors visible without discarding the last loaded window. */}
      {error ? (
        <div
          role="alert"
          className="rounded-xl border border-red-200 bg-red-50 px-4 py-3 text-sm text-red-700"
        >
          {error}
        </div>
      ) : null}

      <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-4">
        <MetricCard
          label="Requests"
          value={analytics.total_calls.toLocaleString()}
          detail={transportDetail}
          icon={Activity}
        />
        <MetricCard
          label="Failed"
          value={analytics.failed_calls.toLocaleString()}
          detail={formatFailureRate(analytics)}
          icon={ServerCrash}
        />
        <MetricCard
          label="Action required"
          value={analytics.action_required_calls.toLocaleString()}
          detail="End-user OAuth prompts"
          icon={KeyRound}
        />
        <MetricCard
          label="Average latency"
          value={formatLatency(analytics.average_latency_ms)}
          detail={`P95: ${formatLatency(analytics.p95_latency_ms)}`}
          icon={Clock3}
        />
      </div>

      <WorkspaceLeaderCards analytics={analytics} />

      <ExecutionUsageBreakdownCard
        modes={breakdownModes}
        subtitle="Requests executed across this workspace in the selected reporting window."
        emptySubject="in this period"
      />

      <RecentExecutionsCard
        startDate={startDate}
        endDate={endDate}
        showGrantColumn
      />
    </div>
  );
}

/** Maps the fixed workspace reporting windows to one explicit operator choice. */
function ActivityRangeSelector({
  value,
  onChange,
  loading,
}: {
  value: WorkspaceActivityRange;
  onChange: (range: WorkspaceActivityRange) => void;
  loading: boolean;
}) {
  return (
    <div className="flex w-full items-center gap-2 sm:justify-end">
      {/* Indicate background refreshes when switching date presets without unmounting the controls. */}
      {loading ? (
        <Loader2
          className="h-4 w-4 shrink-0 animate-spin text-slate-400"
          aria-hidden="true"
        />
      ) : null}
      <label className="grid w-full gap-1.5 text-sm text-slate-600 sm:flex sm:w-auto sm:items-center sm:gap-2">
        <span>Date range</span>
        <Select
          value={value}
          onChange={(event) =>
            onChange(event.target.value as WorkspaceActivityRange)
          }
          aria-label="Workspace activity date range"
          className="w-full rounded-lg border border-slate-200 bg-white px-3 py-2 text-sm font-medium text-slate-700 shadow-sm outline-none focus:border-blue-500 focus:ring-2 focus:ring-blue-100 sm:w-auto"
        >
          <option value="24h">Last 24 hours</option>
          <option value="7d">Last 7 days</option>
          <option value="30d">Last 30 days</option>
          <option value="90d">Last 90 days</option>
        </Select>
      </label>
    </div>
  );
}
