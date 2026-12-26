import { AlertTriangle, Clock } from "lucide-react";
import { AppDetailSection } from "~/components/apps/AppDetailBody";
import {
  formatWebhookRenewalTimestamp,
  parseWebhookSubscriptionSummary,
  webhookSubscriptionCountItems,
  type WebhookSubscriptionCountItem,
  type WebhookSubscriptionSummary,
} from "~/lib/webhook-discovery-contract";

// Map semantic lifecycle tones to existing Fused border, surface, and typography tokens.
const countTileClasses: Record<WebhookSubscriptionCountItem["tone"], string> = {
  emerald: "border-emerald-200 bg-emerald-50/70 text-emerald-900",
  amber: "border-amber-200 bg-amber-50/70 text-amber-900",
  red: "border-red-200 bg-red-50/70 text-red-900",
  slate: "border-slate-200 bg-slate-50/70 text-slate-900",
};

const countLabelClasses: Record<WebhookSubscriptionCountItem["tone"], string> = {
  emerald: "text-emerald-700",
  amber: "text-amber-800",
  red: "text-red-700",
  slate: "text-slate-500",
};

/** Renders the read-only managed webhook lifecycle summary card on the webhook detail page. */
export function WebhookManagedLifecycle({
  subscriptions,
  className,
}: {
  subscriptions?: Partial<WebhookSubscriptionSummary> | null;
  className?: string;
}) {
  const summary = parseWebhookSubscriptionSummary(subscriptions);
  const counts = webhookSubscriptionCountItems(summary);
  const nextRenewLabel = formatWebhookRenewalTimestamp(summary.next_renew_at);
  return (
    <AppDetailSection title="Managed Lifecycle" className={className}>
      <div className="space-y-4">
        <p className="text-sm text-slate-600">
          Fused automatically registers and renews remote provider webhook subscriptions for this webhook.
        </p>
        {/* Only show OAuth reconnect guidance when one or more subscriptions are paused awaiting re-authentication. */}
        {summary.reconnect_required > 0 && (
          <div
            role="status"
            className="flex items-start gap-2.5 rounded-lg border border-amber-200 bg-amber-50 px-3.5 py-2.5 text-sm text-amber-900"
          >
            <AlertTriangle aria-hidden="true" className="mt-0.5 h-4 w-4 shrink-0 text-amber-600" />
            <p>
              One or more subscriptions are paused because the OAuth connection needs to be reconnected. Fused pauses
              renewals automatically and resumes them once the user reconnects.
            </p>
          </div>
        )}
        <dl aria-label="Managed subscription counts" className="grid grid-cols-2 gap-3 sm:grid-cols-3 @3xl:grid-cols-6">
          {counts.map((entry) => (
            <div key={entry.key} className={`rounded-lg border px-3 py-2.5 ${countTileClasses[entry.tone]}`}>
              <dt className={`text-xs font-medium ${countLabelClasses[entry.tone]}`}>{entry.label}</dt>
              <dd className="mt-1 text-xl font-semibold tabular-nums">{entry.count}</dd>
            </div>
          ))}
        </dl>
        <div className="flex flex-wrap items-center justify-between gap-3 border-t border-slate-100 pt-3 text-xs text-slate-600">
          <div className="flex items-center gap-1.5">
            <Clock aria-hidden="true" className="h-3.5 w-3.5 text-slate-400" />
            <span className="font-medium text-slate-500">Next renewal:</span>
            {/* Display an exact formatted timestamp only when a valid future or scheduled renewal exists. */}
            {nextRenewLabel && summary.next_renew_at ? (
              <time dateTime={summary.next_renew_at} className="font-medium text-slate-800">
                {nextRenewLabel}
              </time>
            ) : (
              <span className="text-slate-500">Not scheduled</span>
            )}
          </div>
          {/* Render the sanitized error code badge strictly when Engine reports a non-empty failure code. */}
          {summary.last_error_code && (
            <div
              role="alert"
              className="inline-flex items-center gap-1.5 rounded-md border border-red-200 bg-red-50 px-2.5 py-1 text-xs font-medium text-red-700"
            >
              <span>Last error:</span>
              <code className="font-mono">{summary.last_error_code}</code>
            </div>
          )}
        </div>
      </div>
    </AppDetailSection>
  );
}
