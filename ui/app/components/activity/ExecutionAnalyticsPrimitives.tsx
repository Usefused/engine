import {
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type ComponentType,
} from "react";
import { Link } from "@remix-run/react";
import {
  AlertTriangle,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  Clock,
  Eye,
  EyeOff,
  KeyRound,
  Loader2,
  Lock,
  Search,
  X,
} from "lucide-react";
import { useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import { activateReceiptRow } from "~/components/activity/receiptRow";
import { useFusedAgent } from "~/components/agent/FusedAgentContext";
import { CopyButton } from "~/components/CopyValue";
import {
  api,
  type GrantExecutionAnalytics,
  type GrantExecutionBreakdown,
  type GrantExecutionLogEntry,
  type GrantExecutionLogPayload,
} from "~/lib/api";
import { errorMessage } from "~/lib/buckets";
import { hasWorkspacePermission } from "~/lib/current-actor-access";
import { formatDuration } from "~/lib/format";

type LogStatusFilter = "all" | "completed" | "failed" | "action_required";

const LOGS_PAGE_SIZE = 10;
const BREAKDOWN_PAGE_SIZE = 10;

export interface BreakdownModeConfig {
  value: string;
  buttonLabel: string;
  columnLabel: string;
  nounPlural: string;
  rows: GrantExecutionBreakdown[];
  getHref?: (row: GrantExecutionBreakdown) => string | undefined;
}

/** Formats aggregate latency values while keeping absent measurements explicit. */
export function formatLatency(value?: number | null): string {
  // Missing or zero/unrecorded latency displays an em-dash rather than blank cells.
  return formatDuration(value) || "—";
}

/** Pretty-prints a JSON string when valid, falling back to raw text without throwing. */
export function formatPrettyJSON(raw?: string | null): string {
  // Return empty string directly so absent payloads never enter JSON parsing.
  if (!raw) return "";
  try {
    return JSON.stringify(JSON.parse(raw), null, 2);
  } catch {
    return raw;
  }
}

/** Computes failure rate percentage text for execution analytics summary cards. */
export function formatFailureRate(
  analytics: GrantExecutionAnalytics | null
): string {
  // Avoid division by zero when no executions have been recorded yet.
  if (!analytics?.total_calls) return "0% failure rate";
  return `${((analytics.failed_calls / analytics.total_calls) * 100).toFixed(1)}% failure rate`;
}

/** Computes success rate percentage for one usage breakdown row. */
export function breakdownSuccessRate(row: GrantExecutionBreakdown): number {
  // Zero-call rows render 0.0% rather than NaN.
  if (row.total_calls === 0) return 0;
  return (
    ((row.total_calls - row.failed_calls - row.action_required_calls) /
      row.total_calls) *
    100
  );
}

/** Summarizes per-transport call counts for the Requests KPI subtitle. */
export function formatTransportSummary(
  analytics: GrantExecutionAnalytics | null
): string {
  const parts = (analytics?.by_transport ?? []).map(
    (entry) => `${entry.label}: ${entry.total_calls.toLocaleString()}`
  );
  // Show per-transport splits once traffic exists, or a neutral default label before first execution.
  return parts.length > 0 ? parts.join(" · ") : "Across runtime and MCP";
}

/** Formats a singular or plural request count with an optional leading qualifier such as "failed". */
export function formatRequestCount(count: number, qualifier?: string): string {
  // Keep singular/plural grammar accurate across 1-request and multi-request summaries.
  const noun = count === 1 ? "request" : "requests";
  // Insert an optional qualifier (e.g. "failed") cleanly without leaving extra spaces.
  return qualifier
    ? `${count.toLocaleString()} ${qualifier} ${noun}`
    : `${count.toLocaleString()} ${noun}`;
}

/** Renders one bounded KPI or highlight card, optionally linking to a scoped Grant or Bucket view. */
export function MetricCard({
  label,
  value,
  detail,
  icon: Icon,
  href,
  detailTone = "default",
  compactValue = false,
}: {
  label: string;
  value: string | number;
  detail?: string;
  icon: ComponentType<{ className?: string }>;
  href?: string;
  detailTone?: "default" | "danger";
  compactValue?: boolean;
}) {
  // Use danger accent coloring only when highlighting failure leaders.
  const iconToneClass =
    detailTone === "danger" ? "text-red-600" : "text-slate-900";
  // Match compact highlight headings for text labels while keeping large numerals for numeric KPIs.
  const valueSizeClass = compactValue ? "text-lg" : "text-2xl";
  // Tint linked values on hover so operators can distinguish navigable highlight cards.
  const valueHoverClass = href ? "group-hover:text-blue-700" : "";
  // Render crisp red text for failure highlight details and muted slate for neutral details.
  const detailClass =
    detailTone === "danger" ? "font-medium text-red-600" : "text-slate-500";
  const body = (
    <>
      <Icon
        className={`absolute right-4 top-4 h-12 w-12 opacity-5 ${iconToneClass}`}
        aria-hidden="true"
      />
      <p className="text-sm font-medium text-slate-500">{label}</p>
      <p
        className={`mt-1 truncate pr-8 font-bold tabular-nums text-slate-900 ${valueSizeClass} ${valueHoverClass}`}
        title={typeof value === "string" ? value : undefined}
      >
        {value}
      </p>
      {/* Omit detail paragraph when a caller supplies no subtitle text. */}
      {detail ? <p className={`mt-1 text-xs ${detailClass}`}>{detail}</p> : null}
    </>
  );

  // Wrap navigable leader cards in Remix Link while keeping non-linked cards static containers.
  if (href) {
    return (
      <Link
        to={href}
        className="group relative block min-w-0 overflow-hidden rounded-xl border border-slate-200 bg-white p-5 shadow-sm transition hover:border-blue-200 hover:shadow-md"
      >
        {body}
      </Link>
    );
  }
  return (
    <div className="relative min-w-0 overflow-hidden rounded-xl border border-slate-200 bg-white p-5 shadow-sm">
      {body}
    </div>
  );
}

/** Maps a persisted execution status into a concise color-coded pill badge. */
export function ExecutionStatusBadge({ status }: { status: string }) {
  // Distinguish completed, action_required, failed/indeterminate, and in-progress states visually.
  let classes = "bg-slate-100 text-slate-700";
  if (status === "completed") {
    classes = "bg-emerald-50 text-emerald-700";
  } else if (status === "failed" || status === "indeterminate") {
    classes = "bg-red-50 text-red-700";
  } else if (status === "action_required") {
    classes = "bg-amber-50 text-amber-800";
  }
  return (
    <span
      className={`inline-flex rounded-full px-2 py-0.5 text-xs font-medium ${classes}`}
    >
      {status.replace("_", " ")}
    </span>
  );
}

/** Renders one label/value detail item inside the execution receipt drawer. */
function ReceiptDetailField({
  label,
  value,
  mono = false,
  copyValue,
  href,
}: {
  label: string;
  value: string;
  mono?: boolean;
  copyValue?: string;
  href?: string;
}) {
  // Apply monospace styling for opaque IDs and raw identifiers.
  const textClass = `min-w-0 break-all ${mono ? "font-mono text-xs" : ""}`;
  return (
    <div className="min-w-0">
      <dt className="text-xs font-medium text-slate-500">{label}</dt>
      <dd className="mt-1 flex items-center gap-1.5 text-sm text-slate-900">
        {/* Link directly to the owning resource when a destination route is provided. */}
        {href ? (
          <Link to={href} className={`${textClass} text-blue-700 hover:underline`}>
            {value}
          </Link>
        ) : (
          <span className={textClass}>{value}</span>
        )}
        {/* Show copy control only for copyable identifiers. */}
        {copyValue ? <CopyButton value={copyValue} label={label} /> : null}
      </dd>
    </div>
  );
}

/** Renders one formatted JSON code block inside the on-demand payload reveal section. */
function PayloadCodeBlock({
  label,
  raw,
}: {
  label: string;
  raw?: string | null;
}) {
  // Omit sections whose persisted payload was absent.
  if (!raw) return null;
  const formatted = formatPrettyJSON(raw);
  return (
    <div className="space-y-1.5">
      <div className="flex items-center justify-between gap-2">
        <span className="text-xs font-medium text-slate-600">{label}</span>
        <CopyButton value={formatted} label={label} />
      </div>
      <pre className="max-h-72 overflow-auto rounded-lg border border-slate-200 bg-slate-950 p-3 text-xs leading-relaxed text-slate-100">
        <code>{formatted}</code>
      </pre>
    </div>
  );
}

/** Renders one visual latency breakdown bar matching the receipt timing rows. */
function ReceiptLatencyBar({
  label,
  value,
  total,
  barClassName,
}: {
  label: string;
  value?: number | null;
  total?: number | null;
  barClassName: string;
}) {
  const hasValue = value != null;
  const hasTotal = total != null && total > 0;
  // Compute percentage only when both component and total timings are present.
  const pct =
    hasValue && hasTotal
      ? Math.min(100, Math.max(0, Math.round((value / total) * 100)))
      : null;
  // Clamp rendered width to at least 2% for non-null positive shares so tiny timings stay visible.
  const width =
    hasValue && hasTotal
      ? Math.min(100, Math.max(2, (value / total) * 100))
      : 0;

  return (
    <div>
      <div className="flex items-center justify-between gap-3 text-xs">
        <span className="text-slate-600">{label}</span>
        <span className="font-medium tabular-nums text-slate-900">
          {/* Show explicit fallback when a timing segment was not recorded. */}
          {hasValue ? formatDuration(value) || `${value} ms` : "Not recorded"}
          {/* Append percentage share only when both component and total durations exist. */}
          {pct != null ? (
            <span className="ml-1.5 font-normal text-slate-400">({pct}%)</span>
          ) : null}
        </span>
      </div>
      <div className="mt-1.5 h-1.5 overflow-hidden rounded-full bg-slate-100">
        {/* Render a filled bar only when this timing component was recorded. */}
        {hasValue ? (
          <div
            className={`h-full rounded-full ${barClassName}`}
            style={{ width: `${width}%` }}
          />
        ) : null}
      </div>
    </div>
  );
}

/** Formats Grant attribution display text using name and ID when both are present. */
function formatGrantAttribution(entry: GrantExecutionLogEntry): string {
  // Show both human name and ID when both exist so operators can correlate names with audit IDs.
  if (entry.grant_name && entry.grant_id) {
    return `${entry.grant_name} (${entry.grant_id})`;
  }
  return entry.grant_name || entry.grant_id || "—";
}

/** Formats Bucket attribution display text using name and ID when both are present. */
function formatBucketAttribution(entry: GrantExecutionLogEntry): string {
  // Show both human name and ID when both exist, falling back cleanly to whichever is present.
  if (entry.bucket_name && entry.bucket_id) {
    return `${entry.bucket_name} (${entry.bucket_id})`;
  }
  return entry.bucket_name || entry.bucket_id || "—";
}

/** Formats concise Grant label for the Recent Executions table column. */
function formatGrantColumnLabel(entry: GrantExecutionLogEntry): string {
  // Prefer the readable Grant name, falling back to an 8-character ID prefix or dash.
  if (entry.grant_name) return entry.grant_name;
  return entry.grant_id ? entry.grant_id.slice(0, 8) : "—";
}

/** Builds the subtitle line displayed below the receipt drawer heading. */
function formatReceiptHeaderSubtitle(entry: GrantExecutionLogEntry): string {
  // Extract operation target prefix when service_slug is absent (e.g. Fused App invocations).
  const operationTarget = entry.operation.includes(":")
    ? entry.operation.slice(0, entry.operation.indexOf(":"))
    : "";
  const targetLabel =
    entry.service_slug || operationTarget || entry.kind || "Execution";
  const transportLabel = (entry.transport || "runtime").toUpperCase();
  // Append version tag only when the receipt recorded an explicit pinned version.
  const versionSuffix = entry.version ? ` · v${entry.version}` : "";
  return `${targetLabel} · ${transportLabel}${versionSuffix}`;
}

/** Computes Engine and Provider latency shares when split durations are present on a receipt. */
function computeLatencyShares(entry: GrantExecutionLogEntry): {
  hasBreakdown: boolean;
  engineSharePct: number;
  providerSharePct: number;
} {
  const hasBreakdown =
    entry.latency_ms != null &&
    entry.latency_ms > 0 &&
    entry.engine_latency_ms != null &&
    entry.provider_latency_ms != null;
  // Return zeroed shares when any latency component is absent.
  if (!hasBreakdown) {
    return { hasBreakdown: false, engineSharePct: 0, providerSharePct: 0 };
  }
  const engineSharePct = Math.min(
    100,
    Math.max(0, Math.round((entry.engine_latency_ms! / entry.latency_ms!) * 100))
  );
  return {
    hasBreakdown: true,
    engineSharePct,
    providerSharePct: Math.max(0, 100 - engineSharePct),
  };
}

/** Renders the execution error alert banner when an error code or message was persisted. */
function ReceiptErrorBanner({ entry }: { entry: GrantExecutionLogEntry }) {
  // Omit the error callout when the execution recorded no error metadata.
  if (!entry.error_code && !entry.error_message) return null;
  return (
    <div
      role="alert"
      className="space-y-1 rounded-xl border border-red-200 bg-red-50 p-4 text-sm text-red-800"
    >
      <div className="flex items-center gap-2 font-semibold text-red-900">
        <AlertTriangle className="h-4 w-4 shrink-0" />
        <span>{entry.error_code || "Execution failed"}</span>
        {/* Mark retryable failures explicitly so callers know whether retries are safe. */}
        {entry.error_retryable ? (
          <span className="rounded-full bg-red-100 px-2 py-0.5 text-[11px] font-medium text-red-700">
            Retryable
          </span>
        ) : null}
      </div>
      {/* Show diagnostic failure text only when recorded. */}
      {entry.error_message ? (
        <p className="text-xs text-red-800">{entry.error_message}</p>
      ) : null}
    </div>
  );
}

/** Renders the action-required banner when end-user OAuth or interactive action blocked completion. */
function ReceiptActionRequiredBanner({
  entry,
}: {
  entry: GrantExecutionLogEntry;
}) {
  // Omit the action-required callout when no interactive prompt occurred.
  if (!entry.action_required_type && !entry.action_required_reason) return null;
  return (
    <div className="space-y-1 rounded-xl border border-amber-200 bg-amber-50 p-4 text-sm text-amber-900">
      <div className="flex items-center gap-2 font-semibold">
        <KeyRound className="h-4 w-4 shrink-0 text-amber-700" />
        <span>
          Action required
          {/* Include the specific action type when supplied by the Engine. */}
          {entry.action_required_type ? `: ${entry.action_required_type}` : ""}
        </span>
      </div>
      {/* Show the reason explanation when available. */}
      {entry.action_required_reason ? (
        <p className="text-xs">{entry.action_required_reason}</p>
      ) : null}
      {/* Identify which downstream service requested interactive auth when recorded. */}
      {entry.action_required_service ? (
        <p className="font-mono text-xs text-amber-800">
          Service: {entry.action_required_service}
        </p>
      ) : null}
    </div>
  );
}

/** Renders failure and action-required callout banners inside the receipt drawer. */
function ReceiptAlertBanners({ entry }: { entry: GrantExecutionLogEntry }) {
  return (
    <>
      <ReceiptErrorBanner entry={entry} />
      <ReceiptActionRequiredBanner entry={entry} />
    </>
  );
}

/** Renders the Receipt summary card inside the slide-over inspector. */
function ReceiptSummarySection({ entry }: { entry: GrantExecutionLogEntry }) {
  // Append HTTP status code only when an upstream HTTP status was recorded.
  const statusDisplay = entry.status_code
    ? `${entry.status} (HTTP ${entry.status_code})`
    : entry.status;
  // Display an explicit in-progress label while completion time is unset.
  const completedDisplay = entry.completed_at
    ? new Date(entry.completed_at).toLocaleString()
    : "In progress";

  return (
    <section className="space-y-4 rounded-xl border border-slate-200 bg-white p-4">
      <h3 className="text-xs font-semibold uppercase tracking-wider text-slate-500">
        Receipt summary
      </h3>
      <dl className="grid grid-cols-1 gap-4 sm:grid-cols-2">
        <ReceiptDetailField
          label="Execution ID"
          value={entry.execution_id}
          mono
          copyValue={entry.execution_id}
        />
        <ReceiptDetailField label="Status" value={statusDisplay} />
        <ReceiptDetailField
          label="Latency"
          value={formatLatency(entry.latency_ms)}
        />
        <ReceiptDetailField
          label="Attempt"
          value={String(entry.attempt || 1)}
        />
        <ReceiptDetailField
          label="Started at"
          value={new Date(entry.created_at).toLocaleString()}
        />
        <ReceiptDetailField label="Completed at" value={completedDisplay} />
      </dl>
    </section>
  );
}

/** Renders Engine vs Provider latency bars inside the slide-over inspector. */
function ReceiptLatencySection({ entry }: { entry: GrantExecutionLogEntry }) {
  const { hasBreakdown, engineSharePct, providerSharePct } =
    computeLatencyShares(entry);

  return (
    <section className="space-y-4 rounded-xl border border-slate-200 bg-white p-4">
      <div className="flex items-center justify-between gap-2">
        <h3 className="text-xs font-semibold uppercase tracking-wider text-slate-500">
          Latency breakdown
        </h3>
        {/* Display Engine vs Provider legend only when split timings were recorded. */}
        {hasBreakdown ? (
          <div className="flex items-center gap-3 text-[11px] text-slate-500">
            <span className="inline-flex items-center gap-1.5">
              <span className="h-2 w-2 rounded-full bg-violet-500" />
              Engine {engineSharePct}%
            </span>
            <span className="inline-flex items-center gap-1.5">
              <span className="h-2 w-2 rounded-full bg-blue-500" />
              Provider {providerSharePct}%
            </span>
          </div>
        ) : null}
      </div>

      {/* Render stacked share bar only when both Engine and Provider durations exist. */}
      {hasBreakdown ? (
        <div
          className="flex h-2 w-full overflow-hidden rounded-full bg-slate-100"
          aria-label={`Engine ${engineSharePct}%, Provider ${providerSharePct}%`}
        >
          <div
            className="h-full bg-violet-500"
            style={{ width: `${engineSharePct}%` }}
          />
          <div
            className="h-full bg-blue-500"
            style={{ width: `${providerSharePct}%` }}
          />
        </div>
      ) : null}

      <div className="space-y-3">
        <ReceiptLatencyBar
          label="Total time"
          value={entry.latency_ms}
          total={entry.latency_ms}
          barClassName="bg-slate-800"
        />
        <ReceiptLatencyBar
          label="Engine time"
          value={entry.engine_latency_ms}
          total={entry.latency_ms}
          barClassName="bg-violet-500"
        />
        <ReceiptLatencyBar
          label="Provider time"
          value={entry.provider_latency_ms}
          total={entry.latency_ms}
          barClassName="bg-blue-500"
        />
      </div>
    </section>
  );
}

/** Builds an optional resource attribution field (Grant or Bucket) with name/ID display and link. */
function buildResourceAttributionField(
  label: string,
  name: string | null | undefined,
  id: string | null | undefined,
  value: string,
  buildHref: (resourceId: string) => string
) {
  // Omit the attribution field when neither name nor ID was persisted on the receipt.
  if (!name && !id) return null;
  return {
    label,
    value,
    mono: !name,
    copyValue: id || undefined,
    href: id ? buildHref(id) : undefined,
  };
}

/** Builds the ordered Attribution & routing field definitions present on one execution receipt. */
function buildReceiptAttributionFields(entry: GrantExecutionLogEntry): Array<{
  label: string;
  value: string;
  mono?: boolean;
  copyValue?: string;
  href?: string;
}> {
  const grantField = buildResourceAttributionField(
    "Execution Grant",
    entry.grant_name,
    entry.grant_id,
    formatGrantAttribution(entry),
    (id) => `/integrations/grants/${encodeURIComponent(id)}`
  );
  const bucketField = buildResourceAttributionField(
    "Bucket",
    entry.bucket_name,
    entry.bucket_id,
    formatBucketAttribution(entry),
    (id) => `/integrations/buckets?bucket=${encodeURIComponent(id)}`
  );
  const candidates = [
    { label: "Target kind", value: entry.kind || "service" },
    grantField,
    { label: "Token ID", value: entry.token_id, mono: true, copyValue: entry.token_id },
    // Include delegated parent token ID only when the execution ran under a child token.
    entry.parent_token_id
      ? { label: "Parent token ID", value: entry.parent_token_id, mono: true, copyValue: entry.parent_token_id }
      : null,
    bucketField,
    // Display end-user auth connection ID only when OAuth/OIDC connection routing applied.
    entry.auth_connection_id
      ? { label: "Auth connection ID", value: entry.auth_connection_id, mono: true, copyValue: entry.auth_connection_id }
      : null,
    { label: "Principal ID", value: entry.principal_id, mono: true, copyValue: entry.principal_id },
  ];
  return candidates.filter((field): field is NonNullable<typeof field> => Boolean(field));
}

/** Renders Grant, Token, Bucket, Connection, and Principal attribution fields. */
function ReceiptAttributionSection({
  entry,
}: {
  entry: GrantExecutionLogEntry;
}) {
  const fields = buildReceiptAttributionFields(entry);
  return (
    <section className="space-y-4 rounded-xl border border-slate-200 bg-white p-4">
      <h3 className="text-xs font-semibold uppercase tracking-wider text-slate-500">
        Attribution &amp; routing
      </h3>
      <dl className="grid grid-cols-1 gap-4 sm:grid-cols-2">
        {fields.map((field) => (
          <ReceiptDetailField key={field.label} {...field} />
        ))}
      </dl>
    </section>
  );
}

/** Renders the permission-gated on-demand payload reveal section inside the receipt drawer. */
function ReceiptPayloadSection({
  hasStoredPayload,
  canRevealPayload,
  payload,
  payloadLoading,
  payloadError,
  onReveal,
  onHide,
}: {
  hasStoredPayload: boolean;
  canRevealPayload: boolean;
  payload: GrantExecutionLogPayload | null;
  payloadLoading: boolean;
  payloadError: string;
  onReveal: () => void;
  onHide: () => void;
}) {
  return (
    <section className="space-y-3 rounded-xl border border-slate-200 bg-white p-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div>
          <h3 className="text-xs font-semibold uppercase tracking-wider text-slate-500">
            Request &amp; response payloads
          </h3>
          <p className="mt-0.5 text-xs text-slate-500">
            Payloads stay redacted by default and are fetched only when revealed.
          </p>
        </div>
        {/* Expose reveal/hide toggle only when the actor holds execution.payload.read and data exists. */}
        {canRevealPayload && hasStoredPayload ? (
          payload ? (
            <button
              type="button"
              onClick={onHide}
              className="inline-flex cursor-pointer items-center gap-1.5 rounded-lg border border-slate-200 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50"
            >
              <EyeOff className="h-3.5 w-3.5" aria-hidden="true" />
              Hide payload
            </button>
          ) : (
            <button
              type="button"
              onClick={onReveal}
              disabled={payloadLoading}
              className="inline-flex cursor-pointer items-center gap-1.5 rounded-lg border border-slate-900 bg-slate-900 px-3 py-1.5 text-xs font-medium text-white hover:bg-slate-800 disabled:opacity-50"
            >
              {/* Replace eye icon with spinner while fetching persisted payloads on demand. */}
              {payloadLoading ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin" />
              ) : (
                <Eye className="h-3.5 w-3.5" aria-hidden="true" />
              )}
              Reveal payload
            </button>
          )
        ) : null}
      </div>

      {/* Guide operators through absent payloads, missing permissions, fetch errors, or revealed JSON. */}
      {!hasStoredPayload ? (
        <p className="text-xs text-slate-400">
          No request input or response output was stored for this execution.
        </p>
      ) : !canRevealPayload ? (
        <div className="flex items-center gap-2 rounded-lg border border-slate-200 bg-slate-50 px-3 py-2.5 text-xs text-slate-600">
          <Lock className="h-3.5 w-3.5 shrink-0 text-slate-400" />
          <span>
            Requires the{" "}
            <code className="font-mono text-slate-800">
              execution.payload.read
            </code>{" "}
            permission to reveal request and response payloads.
          </span>
        </div>
      ) : payloadError ? (
        <p role="alert" className="text-xs text-red-600">
          {payloadError}
        </p>
      ) : payload ? (
        <div className="space-y-4 pt-1">
          <PayloadCodeBlock label="Request input" raw={payload.input_json} />
          <PayloadCodeBlock label="Response output" raw={payload.output_json} />
          <PayloadCodeBlock label="Selector" raw={payload.selector_json} />
          <PayloadCodeBlock label="Pagination" raw={payload.pagination_json} />
        </div>
      ) : null}
    </section>
  );
}

/** Slide-over inspector showing full execution receipt metadata, latency breakdown, and optional gated payload reveal. */
export function ExecutionReceiptDrawer({
  entry,
  onClose,
}: {
  entry: GrantExecutionLogEntry;
  onClose: () => void;
}) {
  const agent = useFusedAgent();
  const { access } = useCurrentActorAccess();
  const canRevealPayload = hasWorkspacePermission(
    access,
    "execution.payload.read"
  );
  const titleRef = useRef<HTMLHeadingElement>(null);
  const [payload, setPayload] = useState<GrantExecutionLogPayload | null>(null);
  const [payloadLoading, setPayloadLoading] = useState(false);
  const [payloadError, setPayloadError] = useState("");

  // Restore keyboard focus to the invoking receipt row when the drawer closes.
  useLayoutEffect(() => {
    const trigger = document.activeElement;
    return () => {
      // Only refocus the original trigger if it is still attached to the DOM.
      if (trigger instanceof HTMLElement && trigger.isConnected) {
        trigger.focus({ preventScroll: true });
      }
    };
  }, []);

  // Move focus onto the drawer heading and drop any previously revealed payload whenever switching rows.
  useLayoutEffect(() => {
    setPayload(null);
    setPayloadError("");
    setPayloadLoading(false);
    titleRef.current?.focus({ preventScroll: true });
  }, [entry.execution_id]);

  // Dismiss the receipt drawer cleanly on Escape.
  useEffect(() => {
    /** Closes the slide-over inspector when the operator presses Escape. */
    const handleKey = (keyboardEvent: KeyboardEvent) => {
      // Ignore keys other than Escape so drawer interactions remain undisturbed.
      if (keyboardEvent.key === "Escape") onClose();
    };
    window.addEventListener("keydown", handleKey);
    return () => window.removeEventListener("keydown", handleKey);
  }, [onClose]);

  /** Fetches raw persisted input/output payloads strictly on explicit operator request. */
  async function handleRevealPayload() {
    setPayloadLoading(true);
    setPayloadError("");
    try {
      const result = await api.grants.getExecutionLogPayload(entry.execution_id);
      setPayload(result);
    } catch (cause) {
      setPayloadError(
        errorMessage(cause, "Failed to reveal execution payload.")
      );
    } finally {
      setPayloadLoading(false);
    }
  }

  /** Drops revealed payload bytes immediately from browser state. */
  function handleHidePayload() {
    setPayload(null);
    setPayloadError("");
  }

  return (
    <>
      <button
        type="button"
        aria-label="Close execution receipt"
        className="fixed inset-0 z-40 cursor-default bg-slate-900/20"
        onClick={onClose}
      />
      {/* Keep the slide-over accessible alongside the assistant panel, matching ExecutionDetailsDrawer. */}
      <aside
        data-fused-detail-sidebar
        role="dialog"
        aria-modal={!agent?.isOpen}
        aria-labelledby="execution-receipt-title"
        className="receipt-drawer-enter fixed inset-y-0 right-0 z-50 flex h-dvh max-h-dvh w-full max-w-full flex-col overflow-hidden border-l border-slate-200 bg-white shadow-2xl md:w-[calc(100%-4rem)] md:max-w-[780px]"
      >
        <div className="z-10 flex shrink-0 items-center justify-between gap-4 border-b border-slate-100 bg-white/90 px-4 py-4 backdrop-blur sm:px-6">
          <div className="min-w-0">
            <div className="flex flex-wrap items-center gap-2">
              <h2
                ref={titleRef}
                tabIndex={-1}
                id="execution-receipt-title"
                className="truncate font-mono text-base font-semibold text-slate-900 outline-none"
              >
                {entry.operation}
              </h2>
              <ExecutionStatusBadge status={entry.status} />
            </div>
            <p className="mt-0.5 truncate text-xs text-slate-500">
              {formatReceiptHeaderSubtitle(entry)}
            </p>
          </div>
          <button
            type="button"
            onClick={onClose}
            aria-label="Close execution receipt"
            className="cursor-pointer rounded-full p-2 text-slate-400 transition-colors hover:bg-slate-100 hover:text-slate-600"
          >
            <X className="h-5 w-5" />
          </button>
        </div>

        <div className="min-w-0 flex-1 space-y-6 overflow-y-auto overflow-x-hidden overscroll-contain p-4 [overflow-wrap:anywhere] sm:p-6">
          <ReceiptAlertBanners entry={entry} />
          <ReceiptSummarySection entry={entry} />
          <ReceiptLatencySection entry={entry} />
          <ReceiptAttributionSection entry={entry} />
          <ReceiptPayloadSection
            hasStoredPayload={entry.has_input || entry.has_output}
            canRevealPayload={canRevealPayload}
            payload={payload}
            payloadLoading={payloadLoading}
            payloadError={payloadError}
            onReveal={() => void handleRevealPayload()}
            onHide={handleHidePayload}
          />
        </div>
      </aside>
    </>
  );
}

/** Renders the shared collapsible card header button used by Usage breakdown and Recent executions. */
function CollapsibleCardHeader({
  title,
  count,
  subtitle,
  open,
  onToggle,
}: {
  title: string;
  count: number;
  subtitle: string;
  open: boolean;
  onToggle: () => void;
}) {
  return (
    <button
      type="button"
      onClick={onToggle}
      aria-expanded={open}
      className={`flex w-full cursor-pointer items-center justify-between gap-4 px-5 py-4 text-left transition-colors hover:bg-slate-50/70 ${
        open ? "border-b border-slate-100" : ""
      }`}
    >
      <div className="min-w-0">
        <div className="flex items-center gap-2">
          <h3 className="font-semibold text-slate-900">{title}</h3>
          <span className="rounded-full bg-slate-100 px-2 py-0.5 text-xs font-medium tabular-nums text-slate-600">
            {count.toLocaleString()}
          </span>
        </div>
        <p className="mt-0.5 text-xs text-slate-500">{subtitle}</p>
      </div>
      <ChevronDown
        className={`h-4 w-4 shrink-0 text-slate-400 transition-transform ${
          open ? "rotate-180" : ""
        }`}
        aria-hidden="true"
      />
    </button>
  );
}

/** Renders a breakdown row label, optionally linked when the active mode supplies a destination URL. */
function BreakdownRowLabel({
  row,
  href,
  className,
}: {
  row: GrantExecutionBreakdown;
  href?: string;
  className: string;
}) {
  // Link rows such as Grants or Buckets to their dedicated management routes when addressable.
  if (href) {
    return (
      <Link to={href} className={`${className} text-blue-700 hover:underline`}>
        {row.label}
      </Link>
    );
  }
  return <span className={className}>{row.label}</span>;
}

/** Renders the responsive breakdown rows (mobile cards + desktop table) and pagination footer. */
function BreakdownRowsView({
  rows,
  activeMode,
  totalFiltered,
  pageStart,
  safePage,
  totalPages,
  onPageChange,
}: {
  rows: GrantExecutionBreakdown[];
  activeMode: BreakdownModeConfig;
  totalFiltered: number;
  pageStart: number;
  safePage: number;
  totalPages: number;
  onPageChange: (next: number | ((previous: number) => number)) => void;
}) {
  return (
    <>
      <div className="divide-y divide-slate-100 md:hidden">
        {rows.map((row) => {
          const href = activeMode.getHref?.(row);
          return (
            <div key={row.key} className="p-4">
              <div className="min-w-0 break-all">
                <BreakdownRowLabel
                  row={row}
                  href={href}
                  className="font-mono text-xs font-semibold text-slate-800"
                />
              </div>
              <dl className="mt-3 grid grid-cols-2 gap-x-4 gap-y-2.5 text-sm">
                <div>
                  <dt className="text-xs text-slate-500">Requests</dt>
                  <dd className="mt-0.5 tabular-nums text-slate-800">
                    {row.total_calls.toLocaleString()}
                  </dd>
                </div>
                <div>
                  <dt className="text-xs text-slate-500">Failed</dt>
                  <dd
                    className={`mt-0.5 tabular-nums ${
                      row.failed_calls > 0
                        ? "font-medium text-red-600"
                        : "text-slate-400"
                    }`}
                  >
                    {row.failed_calls.toLocaleString()}
                  </dd>
                </div>
                <div>
                  <dt className="text-xs text-slate-500">Action required</dt>
                  <dd
                    className={`mt-0.5 tabular-nums ${
                      row.action_required_calls > 0
                        ? "font-medium text-amber-700"
                        : "text-slate-400"
                    }`}
                  >
                    {row.action_required_calls.toLocaleString()}
                  </dd>
                </div>
                <div>
                  <dt className="text-xs text-slate-500">P95 latency</dt>
                  <dd className="mt-0.5 tabular-nums text-slate-700">
                    {formatLatency(row.p95_latency_ms)}
                  </dd>
                </div>
                <div>
                  <dt className="text-xs text-slate-500">Success rate</dt>
                  <dd className="mt-0.5 tabular-nums text-slate-700">
                    {breakdownSuccessRate(row).toFixed(1)}%
                  </dd>
                </div>
              </dl>
            </div>
          );
        })}
      </div>

      <div className="hidden overflow-x-auto md:block">
        <table className="w-full min-w-[640px] text-left text-sm">
          <thead className="bg-slate-50 text-xs uppercase tracking-wide text-slate-500">
            <tr>
              <th className="px-5 py-3">{activeMode.columnLabel}</th>
              <th className="px-5 py-3 text-right">Requests</th>
              <th className="px-5 py-3 text-right">Failed</th>
              <th className="px-5 py-3 text-right">Action required</th>
              <th className="px-5 py-3 text-right">P95 latency</th>
              <th className="px-5 py-3 text-right">Success rate</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-slate-100">
            {rows.map((row) => {
              const href = activeMode.getHref?.(row);
              return (
                <tr key={row.key}>
                  <td className="px-5 py-3.5">
                    <BreakdownRowLabel
                      row={row}
                      href={href}
                      className="font-mono text-xs font-medium text-slate-800"
                    />
                  </td>
                  <td className="px-5 py-3.5 text-right tabular-nums text-slate-700">
                    {row.total_calls.toLocaleString()}
                  </td>
                  <td
                    className={`px-5 py-3.5 text-right tabular-nums ${
                      row.failed_calls > 0
                        ? "font-medium text-red-600"
                        : "text-slate-400"
                    }`}
                  >
                    {row.failed_calls.toLocaleString()}
                  </td>
                  <td
                    className={`px-5 py-3.5 text-right tabular-nums ${
                      row.action_required_calls > 0
                        ? "font-medium text-amber-700"
                        : "text-slate-400"
                    }`}
                  >
                    {row.action_required_calls.toLocaleString()}
                  </td>
                  <td className="px-5 py-3.5 text-right tabular-nums text-slate-600">
                    {formatLatency(row.p95_latency_ms)}
                  </td>
                  <td className="px-5 py-3.5 text-right tabular-nums text-slate-600">
                    {breakdownSuccessRate(row).toFixed(1)}%
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>

      <div className="flex flex-wrap items-center justify-between gap-3 border-t border-slate-100 px-5 py-3 text-xs text-slate-600">
        <span>
          Showing {pageStart + 1}–
          {Math.min(pageStart + BREAKDOWN_PAGE_SIZE, totalFiltered)} of{" "}
          {totalFiltered.toLocaleString()} {activeMode.nounPlural}
        </span>
        <div className="flex items-center gap-1.5">
          <button
            type="button"
            onClick={() => onPageChange((p) => Math.max(1, p - 1))}
            disabled={safePage <= 1}
            className="inline-flex cursor-pointer items-center gap-1 rounded-md border border-slate-200 bg-white px-2.5 py-1 font-medium text-slate-700 hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-45"
          >
            <ChevronLeft className="h-3.5 w-3.5" aria-hidden="true" />
            Previous
          </button>
          <span className="px-2 text-slate-500">
            Page {safePage} of {totalPages}
          </span>
          <button
            type="button"
            onClick={() => onPageChange((p) => Math.min(totalPages, p + 1))}
            disabled={safePage >= totalPages}
            className="inline-flex cursor-pointer items-center gap-1 rounded-md border border-slate-200 bg-white px-2.5 py-1 font-medium text-slate-700 hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-45"
          >
            Next
            <ChevronRight className="h-3.5 w-3.5" aria-hidden="true" />
          </button>
        </div>
      </div>
    </>
  );
}

/** Renders a collapsible, searchable, paginated usage breakdown card shared by Grant and Workspace Activity. */
export function ExecutionUsageBreakdownCard({
  modes,
  subtitle,
  emptySubject = "in this period",
}: {
  modes: BreakdownModeConfig[];
  subtitle: string;
  emptySubject?: string;
}) {
  const [open, setOpen] = useState(true);
  const [modeValue, setModeValue] = useState(() => modes[0]?.value ?? "");
  const [query, setQuery] = useState("");
  const [page, setPage] = useState(1);

  // Fall back to the first configured mode whenever the active value is not in the provided list.
  const activeMode =
    modes.find((candidate) => candidate.value === modeValue) ?? modes[0];
  const rows = activeMode?.rows ?? [];

  const filteredRows = useMemo(() => {
    const q = query.trim().toLowerCase();
    // Skip array filtering when the search box is empty.
    if (!q) return rows;
    return rows.filter(
      (row) =>
        row.label.toLowerCase().includes(q) || row.key.toLowerCase().includes(q)
    );
  }, [rows, query]);

  const totalPages = Math.max(
    1,
    Math.ceil(filteredRows.length / BREAKDOWN_PAGE_SIZE)
  );
  // Clamp current page within bounds whenever filtering or mode changes shrink the list.
  const safePage = Math.min(page, totalPages);
  const pageStart = (safePage - 1) * BREAKDOWN_PAGE_SIZE;
  const paginatedRows = useMemo(
    () => filteredRows.slice(pageStart, pageStart + BREAKDOWN_PAGE_SIZE),
    [filteredRows, pageStart]
  );

  /** Updates the breakdown filter query, resets to page 1, and expands the panel so matches are visible. */
  function handleQueryChange(next: string) {
    setQuery(next);
    setPage(1);
    // Automatically reveal the list when an operator types a filter while collapsed.
    if (!open && next.trim()) setOpen(true);
  }

  /** Switches breakdown dimensions, resetting pagination to page 1. */
  function handleModeChange(next: string) {
    setModeValue(next);
    setPage(1);
    // Expand the card when switching dimensions so the newly chosen breakdown is immediately visible.
    if (!open) setOpen(true);
  }

  // Guard against degenerate callers that supply no breakdown dimensions.
  if (!activeMode) return null;

  return (
    <div className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-sm">
      <CollapsibleCardHeader
        title="Usage breakdown"
        count={filteredRows.length}
        subtitle={subtitle}
        open={open}
        onToggle={() => setOpen((prev) => !prev)}
      />

      {/* Render filter controls, rows, and pagination only while expanded. */}
      {open ? (
        <>
          <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-100 bg-slate-50/40 px-5 py-2.5">
            <div className="relative w-full sm:w-64">
              <Search
                className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-slate-400"
                aria-hidden="true"
              />
              <input
                type="search"
                value={query}
                onChange={(e) => handleQueryChange(e.target.value)}
                placeholder={`Filter ${activeMode.nounPlural}…`}
                aria-label="Filter usage breakdown"
                className="h-9 w-full rounded-lg border border-slate-200 bg-white pl-8 pr-2.5 text-xs text-slate-800 placeholder:text-slate-400 focus:border-slate-400 focus:outline-none"
              />
            </div>
            <div className="flex min-h-9 flex-wrap items-center gap-1 rounded-lg bg-slate-100 p-1">
              {modes.map((candidate) => (
                <button
                  key={candidate.value}
                  type="button"
                  onClick={() => handleModeChange(candidate.value)}
                  className={`cursor-pointer rounded-md px-3 py-1.5 text-xs font-medium ${
                    activeMode.value === candidate.value
                      ? "bg-white text-slate-900 shadow-sm"
                      : "text-slate-500 hover:text-slate-700"
                  }`}
                >
                  {candidate.buttonLabel}
                </button>
              ))}
            </div>
          </div>

          {/* Distinguish filter misses from periods with no recorded traffic. */}
          {filteredRows.length === 0 ? (
            <div className="py-12 text-center text-sm text-slate-500">
              {query.trim()
                ? `No ${activeMode.nounPlural} match "${query.trim()}".`
                : `No ${activeMode.nounPlural} recorded ${emptySubject}.`}
            </div>
          ) : (
            <BreakdownRowsView
              rows={paginatedRows}
              activeMode={activeMode}
              totalFiltered={filteredRows.length}
              pageStart={pageStart}
              safePage={safePage}
              totalPages={totalPages}
              onPageChange={setPage}
            />
          )}
        </>
      ) : null}
    </div>
  );
}

/** Renders inline error or action-required diagnostic copy under an execution operation name. */
function ExecutionEntryDiagnostic({
  entry,
  className,
}: {
  entry: GrantExecutionLogEntry;
  className: string;
}) {
  // Prioritize persisted execution errors over secondary action-required prompts.
  if (entry.error_message) {
    return (
      <p className={`${className} text-red-600`}>
        {entry.error_code ? `${entry.error_code}: ` : ""}
        {entry.error_message}
      </p>
    );
  }
  // Surface action-required guidance when end-user authorization interrupted execution.
  if (entry.action_required_reason) {
    return (
      <p className={`${className} text-amber-700`}>
        {entry.action_required_reason}
      </p>
    );
  }
  return null;
}

/** Renders responsive recent execution rows (mobile cards + desktop table) and pagination controls. */
function RecentExecutionsTable({
  items,
  showGrantColumn,
  total,
  page,
  totalPages,
  onSelect,
  onPageChange,
}: {
  items: GrantExecutionLogEntry[];
  showGrantColumn: boolean;
  total: number;
  page: number;
  totalPages: number;
  onSelect: (entry: GrantExecutionLogEntry) => void;
  onPageChange: (next: number | ((previous: number) => number)) => void;
}) {
  return (
    <>
      <div className="divide-y divide-slate-100 md:hidden">
        {items.map((entry) => (
          <button
            key={entry.execution_id}
            type="button"
            aria-haspopup="dialog"
            aria-label={`Inspect execution ${entry.operation}`}
            onClick={() => onSelect(entry)}
            className="block w-full min-w-0 cursor-pointer p-4 text-left transition-colors hover:bg-slate-50"
          >
            <div className="flex items-start justify-between gap-3">
              <span className="min-w-0 break-all font-mono text-xs font-medium text-slate-800">
                {entry.operation}
              </span>
              <ExecutionStatusBadge status={entry.status} />
            </div>
            <ExecutionEntryDiagnostic
              entry={entry}
              className="mt-1 break-words text-xs"
            />
            <dl className="mt-3 grid grid-cols-2 gap-x-4 gap-y-2 text-xs">
              {/* Show Grant attribution on mobile cards in Workspace Activity mode. */}
              {showGrantColumn ? (
                <div>
                  <dt className="text-slate-400">Grant</dt>
                  <dd className="mt-0.5 truncate text-slate-700">
                    {formatGrantColumnLabel(entry)}
                  </dd>
                </div>
              ) : null}
              <div>
                <dt className="text-slate-400">Transport</dt>
                <dd className="mt-0.5 uppercase text-slate-700">
                  {entry.transport || "runtime"}
                </dd>
              </div>
              <div>
                <dt className="text-slate-400">Latency</dt>
                <dd className="mt-0.5 tabular-nums text-slate-700">
                  {formatLatency(entry.latency_ms)}
                </dd>
              </div>
              <div>
                <dt className="text-slate-400">Timestamp</dt>
                <dd className="mt-0.5 text-slate-600">
                  {new Date(entry.created_at).toLocaleString()}
                </dd>
              </div>
            </dl>
          </button>
        ))}
      </div>

      <div className="hidden overflow-x-auto md:block">
        <table className="w-full min-w-[680px] text-left text-sm">
          <thead className="bg-slate-50 text-xs uppercase tracking-wide text-slate-500">
            <tr>
              <th className="px-5 py-3">Operation</th>
              {/* Show the Grant column only on multi-Grant Workspace Activity views. */}
              {showGrantColumn ? <th className="px-4 py-3">Grant</th> : null}
              <th className="px-4 py-3">Transport</th>
              <th className="px-4 py-3">Status</th>
              <th className="px-4 py-3 text-right">Latency</th>
              <th className="px-4 py-3 text-right">Timestamp</th>
              <th className="px-4 py-3 text-right">Execution ID</th>
              <th className="w-8 px-3 py-3" aria-hidden="true" />
            </tr>
          </thead>
          <tbody className="divide-y divide-slate-100">
            {items.map((entry) => (
              <tr
                key={entry.execution_id}
                role="button"
                tabIndex={0}
                aria-haspopup="dialog"
                aria-label={`Inspect execution ${entry.operation}`}
                onClick={() => onSelect(entry)}
                onKeyDown={(keyboardEvent) =>
                  activateReceiptRow(keyboardEvent, () => onSelect(entry))
                }
                className="cursor-pointer align-top transition-colors hover:bg-slate-50 focus:bg-slate-50 focus:outline-none"
              >
                <td className="px-5 py-3">
                  <div className="font-mono text-xs font-medium text-slate-800">
                    {entry.operation}
                  </div>
                  <ExecutionEntryDiagnostic
                    entry={entry}
                    className="mt-1 max-w-sm text-xs"
                  />
                </td>
                {/* Show Grant name or shortened ID when Workspace Activity aggregates across Grants. */}
                {showGrantColumn ? (
                  <td className="px-4 py-3 text-xs text-slate-700">
                    <span
                      className="block max-w-[180px] truncate"
                      title={entry.grant_name || entry.grant_id || undefined}
                    >
                      {formatGrantColumnLabel(entry)}
                    </span>
                  </td>
                ) : null}
                <td className="px-4 py-3 text-xs uppercase text-slate-600">
                  {entry.transport || "runtime"}
                </td>
                <td className="px-4 py-3">
                  <ExecutionStatusBadge status={entry.status} />
                </td>
                <td className="px-4 py-3 text-right text-xs tabular-nums text-slate-600">
                  {formatLatency(entry.latency_ms)}
                </td>
                <td className="px-4 py-3 text-right text-xs text-slate-500">
                  {new Date(entry.created_at).toLocaleString()}
                </td>
                <td
                  className="px-4 py-3 text-right"
                  onClick={(e) => e.stopPropagation()}
                >
                  <div className="inline-flex items-center gap-1.5">
                    <span
                      className="font-mono text-xs text-slate-500"
                      title={entry.execution_id}
                    >
                      {entry.execution_id.slice(0, 8)}
                    </span>
                    <CopyButton
                      value={entry.execution_id}
                      label={`execution ID ${entry.execution_id}`}
                    />
                  </div>
                </td>
                <td className="px-3 py-3 text-slate-400">
                  <ChevronRight className="h-4 w-4" aria-hidden="true" />
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>

      <div className="flex flex-wrap items-center justify-between gap-3 border-t border-slate-100 px-5 py-3 text-xs text-slate-600">
        <span>
          Showing {(page - 1) * LOGS_PAGE_SIZE + 1}–
          {Math.min(page * LOGS_PAGE_SIZE, total)} of {total.toLocaleString()}{" "}
          executions
        </span>
        <div className="flex items-center gap-1.5">
          <button
            type="button"
            onClick={() => onPageChange((p) => Math.max(1, p - 1))}
            disabled={page <= 1}
            className="inline-flex cursor-pointer items-center gap-1 rounded-md border border-slate-200 bg-white px-2.5 py-1 font-medium text-slate-700 hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-45"
          >
            <ChevronLeft className="h-3.5 w-3.5" aria-hidden="true" />
            Previous
          </button>
          <span className="px-2 text-slate-500">
            Page {page} of {totalPages}
          </span>
          <button
            type="button"
            onClick={() => onPageChange((p) => Math.min(totalPages, p + 1))}
            disabled={page >= totalPages}
            className="inline-flex cursor-pointer items-center gap-1 rounded-md border border-slate-200 bg-white px-2.5 py-1 font-medium text-slate-700 hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-45"
          >
            Next
            <ChevronRight className="h-3.5 w-3.5" aria-hidden="true" />
          </button>
        </div>
      </div>
    </>
  );
}

/** Renders the search input, status pills, and body state inside RecentExecutionsCard. */
function RecentExecutionsPanelBody({
  searchInput,
  searchPlaceholder,
  status,
  loading,
  error,
  items,
  debouncedSearch,
  emptyWindowPhrase,
  showGrantColumn,
  total,
  page,
  totalPages,
  onSearchChange,
  onStatusChange,
  onSelect,
  onPageChange,
}: {
  searchInput: string;
  searchPlaceholder: string;
  status: LogStatusFilter;
  loading: boolean;
  error: string;
  items: GrantExecutionLogEntry[];
  debouncedSearch: string;
  emptyWindowPhrase: string;
  showGrantColumn: boolean;
  total: number;
  page: number;
  totalPages: number;
  onSearchChange: (next: string) => void;
  onStatusChange: (next: LogStatusFilter) => void;
  onSelect: (entry: GrantExecutionLogEntry) => void;
  onPageChange: (next: number | ((previous: number) => number)) => void;
}) {
  // Distinguish active search misses from empty filtered windows.
  const emptyMessage = debouncedSearch
    ? `No executions match "${debouncedSearch}".`
    : `No ${status === "all" ? "" : `${status.replace("_", " ")} `}executions ${emptyWindowPhrase}.`;

  return (
    <>
      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-100 bg-slate-50/40 px-5 py-2.5">
        <div className="relative w-full sm:w-72">
          <Search
            className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-slate-400"
            aria-hidden="true"
          />
          <input
            type="search"
            value={searchInput}
            onChange={(e) => onSearchChange(e.target.value)}
            placeholder={searchPlaceholder}
            aria-label="Search executions"
            className="h-9 w-full rounded-lg border border-slate-200 bg-white pl-8 pr-2.5 text-xs text-slate-800 placeholder:text-slate-400 focus:border-slate-400 focus:outline-none"
          />
        </div>

        <div className="grid h-9 w-full grid-cols-4 rounded-lg bg-slate-100 p-1 sm:w-auto">
          {(
            [
              ["all", "All"],
              ["completed", "Completed"],
              ["failed", "Failed"],
              ["action_required", "Action"],
            ] as [LogStatusFilter, string][]
          ).map(([value, label]) => (
            <button
              key={value}
              type="button"
              onClick={() => onStatusChange(value)}
              className={`cursor-pointer rounded-md px-2.5 text-xs font-medium ${
                status === value
                  ? "bg-white text-slate-900 shadow-sm"
                  : "text-slate-500 hover:text-slate-700"
              }`}
            >
              {label}
            </button>
          ))}
        </div>
      </div>

      {/* Render explicit loading, error, empty, or receipt list states. */}
      {loading ? (
        <div className="flex items-center justify-center gap-2 py-12 text-sm text-slate-500">
          <Loader2 className="h-4 w-4 animate-spin" />
          Loading executions…
        </div>
      ) : error ? (
        <div
          role="alert"
          className="px-5 py-10 text-center text-sm text-red-600"
        >
          {error}
        </div>
      ) : items.length === 0 ? (
        <div className="flex flex-col items-center py-12 text-center text-slate-500">
          <Clock className="mb-2 h-5 w-5 text-slate-400" />
          <p className="text-sm">{emptyMessage}</p>
        </div>
      ) : (
        <RecentExecutionsTable
          items={items}
          showGrantColumn={showGrantColumn}
          total={total}
          page={page}
          totalPages={totalPages}
          onSelect={onSelect}
          onPageChange={onPageChange}
        />
      )}
    </>
  );
}

/** Builds the scope key that resets RecentExecutionsCard pagination whenever Grant or date bounds change. */
function executionScopeKey(
  grantId?: string,
  startDate?: string,
  endDate?: string
): string {
  return `${grantId ?? ""}|${startDate ?? ""}|${endDate ?? ""}`;
}

/** Derives context-aware placeholder and empty-state labels for RecentExecutionsCard. */
function recentExecutionsCopy(
  showGrantColumn: boolean,
  startDate?: string,
  endDate?: string
): { searchPlaceholder: string; emptyWindowPhrase: string } {
  return {
    // Mention Grant searchability on Workspace Activity where receipts span multiple Grants.
    searchPlaceholder: showGrantColumn
      ? "Search operation, service, grant, ID…"
      : "Search operation, service, ID…",
    // Tailor empty-state copy to bounded reporting windows vs lifetime Grant history.
    emptyWindowPhrase:
      startDate || endDate ? "recorded in this period" : "recorded yet",
  };
}

/** Renders collapsible, searchable, status-filtered, paginated recent executions with slide-over receipt inspection. */
export function RecentExecutionsCard({
  grantId,
  startDate,
  endDate,
  showGrantColumn = false,
}: {
  grantId?: string;
  startDate?: string;
  endDate?: string;
  showGrantColumn?: boolean;
}) {
  const scopeKey = executionScopeKey(grantId, startDate, endDate);
  const [open, setOpen] = useState(true);
  const [status, setStatus] = useState<LogStatusFilter>("all");
  const [searchInput, setSearchInput] = useState("");
  const [debouncedSearch, setDebouncedSearch] = useState("");
  const [pageState, setPageState] = useState({ scopeKey, page: 1 });
  const [items, setItems] = useState<GrantExecutionLogEntry[]>([]);
  const [total, setTotal] = useState(0);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [selectedEntry, setSelectedEntry] =
    useState<GrantExecutionLogEntry | null>(null);

  // Derive the active page synchronously so changing Grant or date bounds immediately reloads page 1 without a stale-page request.
  const page = pageState.scopeKey === scopeKey ? pageState.page : 1;

  /** Updates pagination within the current Grant and date-window scope. */
  function setPage(next: number | ((previous: number) => number)) {
    setPageState((previous) => {
      // Base relative page updates on page 1 whenever the outer scope has changed.
      const current = previous.scopeKey === scopeKey ? previous.page : 1;
      const resolved = typeof next === "function" ? next(current) : next;
      return { scopeKey, page: resolved };
    });
  }

  // Debounce server-side search input so typing does not fire a GraphQL query per keystroke.
  useEffect(() => {
    const trimmed = searchInput.trim();
    // Skip scheduling a timer or resetting pagination when the normalized query is unchanged.
    if (trimmed === debouncedSearch) return;
    const timer = window.setTimeout(() => {
      setDebouncedSearch(trimmed);
      setPageState((previous) => ({ scopeKey: previous.scopeKey, page: 1 }));
    }, 250);
    return () => window.clearTimeout(timer);
  }, [searchInput, debouncedSearch]);

  // Reload execution receipts whenever scope, reporting window, page, status filter, or search term changes.
  useEffect(() => {
    let active = true;
    setLoading(true);
    setError("");
    // Close any open receipt drawer when switching windows, pages, statuses, or search terms.
    setSelectedEntry(null);
    api.grants
      .listExecutionLogs({
        grant: grantId,
        startDate,
        endDate,
        // Send an empty string for "all" so the Engine does not constrain execution status.
        status: status === "all" ? "" : status,
        search: debouncedSearch,
        limit: LOGS_PAGE_SIZE,
        offset: (page - 1) * LOGS_PAGE_SIZE,
      })
      .then((result) => {
        // Drop stale responses that completed after a newer query superseded them.
        if (!active) return;
        setItems(result.items);
        setTotal(result.total);
      })
      .catch((cause) => {
        // Surface errors only for the active request.
        if (!active) return;
        setError(errorMessage(cause, "Failed to load execution logs."));
      })
      .finally(() => {
        // Only the active request clears the loading indicator.
        if (active) setLoading(false);
      });
    return () => {
      active = false;
    };
  }, [grantId, startDate, endDate, page, status, debouncedSearch]);

  const totalPages = Math.max(1, Math.ceil(total / LOGS_PAGE_SIZE));
  const { searchPlaceholder, emptyWindowPhrase } = recentExecutionsCopy(
    showGrantColumn,
    startDate,
    endDate
  );

  /** Resets pagination back to page 1 and expands the panel when switching execution status filters. */
  function selectStatus(next: LogStatusFilter) {
    setStatus(next);
    setPage(1);
    // Reveal the filtered list automatically if the card was collapsed.
    if (!open) setOpen(true);
  }

  /** Updates the execution search box and expands the panel if collapsed. */
  function handleSearchChange(next: string) {
    setSearchInput(next);
    // Reveal search matches automatically when the operator types into a collapsed card.
    if (!open && next.trim()) setOpen(true);
  }

  return (
    <>
      <div className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-sm">
        <CollapsibleCardHeader
          title="Recent executions"
          count={total}
          subtitle="Click any row to inspect its execution receipt and optionally reveal payloads."
          open={open}
          onToggle={() => setOpen((prev) => !prev)}
        />

        {/* Render search controls, receipt rows, and pagination only while expanded. */}
        {open ? (
          <RecentExecutionsPanelBody
            searchInput={searchInput}
            searchPlaceholder={searchPlaceholder}
            status={status}
            loading={loading}
            error={error}
            items={items}
            debouncedSearch={debouncedSearch}
            emptyWindowPhrase={emptyWindowPhrase}
            showGrantColumn={showGrantColumn}
            total={total}
            page={page}
            totalPages={totalPages}
            onSearchChange={handleSearchChange}
            onStatusChange={selectStatus}
            onSelect={setSelectedEntry}
            onPageChange={setPage}
          />
        ) : null}
      </div>

      {/* Mount the slide-over receipt drawer only while an operator has selected a row. */}
      {selectedEntry ? (
        <ExecutionReceiptDrawer
          entry={selectedEntry}
          onClose={() => setSelectedEntry(null)}
        />
      ) : null}
    </>
  );
}
