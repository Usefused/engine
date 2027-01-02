import { useEffect, useMemo, useState } from "react";
import { useSearchParams, type MetaFunction } from "@remix-run/react";
import { Loader2 } from "lucide-react";
import IntegrationsAnalyticsTab, {
  type WorkspaceActivityRange,
} from "~/components/IntegrationsAnalyticsTab";
import { api, type GrantExecutionAnalytics } from "~/lib/api";
import { NotificationsContent } from "~/components/notifications/NotificationsContent";
import {
  AccessDenied,
  useCurrentActorAccess,
} from "~/components/access/CurrentActorAccess";
import {
  selectedWorkspaceActivityTab,
  workspaceActivityTabs,
  type WorkspaceActivityTab,
} from "~/lib/activity-access";

export const meta: MetaFunction = ({ matches }) => {
  const parentMeta = matches
    .filter((match) => match.id === "root")
    .flatMap((match) => match.meta ?? []);
  return [
    ...parentMeta.filter((item) => !("title" in item)),
    { title: "Activity - Fused" },
  ];
};

/** Loads Fused v1 workspace execution analytics and shares exact window bounds with the receipt list. */
function WorkspaceOverview() {
  const [analytics, setAnalytics] = useState<GrantExecutionAnalytics | null>(
    null
  );
  const [range, setRange] = useState<WorkspaceActivityRange>("7d");
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  // Memoize ISO bounds per range preset so KPIs and recent execution logs query the exact same window without re-firing on re-render.
  const windowBounds = useMemo(() => workspaceActivityRange(range), [range]);

  useEffect(() => {
    let active = true;
    setLoading(true);
    setError("");
    api.grants
      .getAnalytics(windowBounds)
      .then((summary) => {
        // Ignore stale preset responses that arrive after the user selected another range.
        if (active) setAnalytics(summary);
      })
      .catch((cause) => {
        // Report load failures only while this window selection remains active.
        if (active) {
          setError(
            cause instanceof Error
              ? cause.message
              : "Failed to load workspace activity"
          );
        }
      })
      .finally(() => {
        // Only the active request controls the loading indicator.
        if (active) setLoading(false);
      });
    // A stale preset response must not overwrite a newer user selection.
    return () => {
      active = false;
    };
  }, [windowBounds]);

  // Show a full-area spinner only on the initial load before any aggregate snapshot exists.
  if (loading && !analytics) {
    return (
      <div className="flex items-center justify-center gap-2 py-16 text-sm text-slate-500">
        <Loader2 className="h-5 w-5 animate-spin" /> Loading activity...
      </div>
    );
  }
  // Surface blocking load failures when no prior analytics data is available to display.
  if (error && !analytics) {
    return (
      <div className="rounded-xl border border-slate-200 bg-white p-10 text-center text-sm text-red-600">
        {error}
      </div>
    );
  }
  // Guard against rendering the panel before analytics has resolved.
  if (!analytics) return null;
  return (
    <IntegrationsAnalyticsTab
      analytics={analytics}
      range={range}
      onRangeChange={setRange}
      startDate={windowBounds.startDate}
      endDate={windowBounds.endDate}
      loading={loading}
      error={error}
    />
  );
}

/** Converts each fixed reporting preset into exact ISO bounds for Engine analytics and execution log queries. */
function workspaceActivityRange(range: WorkspaceActivityRange) {
  const endDate = new Date();
  // Translate "24h" directly to hours and day-based presets to multiples of 24 hours.
  const durationHours = range === "24h" ? 24 : Number.parseInt(range, 10) * 24;
  const startDate = new Date(
    endDate.getTime() - durationHours * 60 * 60 * 1000
  );
  return { startDate: startDate.toISOString(), endDate: endDate.toISOString() };
}

/** Keeps workspace execution health and actionable notifications on one canonical route. */
export default function ActivityPage() {
  const { access, loading, failed } = useCurrentActorAccess();
  const [searchParams, setSearchParams] = useSearchParams();
  const tabs = workspaceActivityTabs(access);
  const tab = selectedWorkspaceActivityTab(searchParams.get("tab"), tabs);

  /** Persists non-default tab choices in the URL while keeping Overview clean. */
  const setTab = (next: WorkspaceActivityTab) => {
    const params = new URLSearchParams(searchParams);
    // Keep the canonical /integrations/activity URL free of redundant tab=overview query parameters.
    if (next === "overview") params.delete("tab");
    else params.set("tab", next);
    setSearchParams(params, { replace: true });
  };

  // Hold rendering protected tabs until workspace permissions finish loading.
  if (loading) {
    return (
      <p
        role="status"
        className="rounded-xl border border-slate-200 bg-white p-6 text-sm text-slate-600"
      >
        Checking your workspace access…
      </p>
    );
  }
  // Fail closed when the access check fails rather than mounting partial views.
  if (failed) {
    return (
      <p
        role="alert"
        className="rounded-xl border border-slate-200 bg-white p-6 text-sm text-slate-600"
      >
        We couldn't check your workspace access. Refresh the page and try again.
      </p>
    );
  }
  // Block actors who hold neither audit.read nor workspace.read.
  if (!tab) return <AccessDenied area="workspace activity or notifications" />;

  return (
    <div className="min-w-0 space-y-5 sm:space-y-6">
      <div>
        <h1 className="text-xl font-semibold text-slate-900">Activity</h1>
        <p className="mt-1 text-sm text-slate-500">
          Workspace execution health and changes that need attention.
        </p>
      </div>
      <div className="fused-tabs-scroll w-full rounded-lg bg-slate-100 p-1 sm:w-fit">
        {tabs.map((value) => (
          <button
            key={value}
            type="button"
            data-track={`view_activity_${value}_tab`}
            onClick={() => setTab(value)}
            className={`min-w-0 rounded-md px-3 py-2 text-sm font-medium capitalize sm:px-4 sm:py-1.5 ${
              tab === value
                ? "bg-white text-slate-900 shadow-sm"
                : "text-slate-500 hover:text-slate-700"
            }`}
          >
            {value}
          </button>
        ))}
      </div>
      {/* Render either the workspace analytics overview or the notifications inbox. */}
      {tab === "overview" ? <WorkspaceOverview /> : <NotificationsContent />}
    </div>
  );
}
