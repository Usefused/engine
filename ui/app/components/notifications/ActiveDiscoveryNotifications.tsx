import { Link } from "@remix-run/react";
import { Loader2, XCircle } from "lucide-react";
import type { DiscoverySnapshot } from "~/lib/api";

interface ActiveDiscoveryNotificationsProps {
  sessions: DiscoverySnapshot[];
  dense?: boolean;
  canManage?: boolean;
  onSelect?: () => void;
  onCancel: (session: DiscoverySnapshot) => void | Promise<void>;
}

// ActiveDiscoveryNotifications renders ongoing service discovery runs inside notification surfaces.
export function ActiveDiscoveryNotifications({
  sessions,
  dense = false,
  canManage = false,
  onSelect,
  onCancel,
}: ActiveDiscoveryNotificationsProps) {
  // Hide the entire ongoing-imports section when no discovery runs are active.
  if (sessions.length === 0) return null;
  const headerSpacing = dense ? "px-3 py-2 text-[11px]" : "px-4 py-2.5 text-xs";
  const rowSpacing = dense ? "px-3 py-3" : "px-4 py-4";

  return (
    <div className="border-b border-slate-200">
      <div className={`flex items-center justify-between bg-amber-50/70 font-semibold uppercase tracking-wide text-amber-800 ${headerSpacing}`}>
        <span>Ongoing imports</span>
        <span>{sessions.length}</span>
      </div>
      <div className="flex min-w-0 flex-col">
        {sessions.map((session) => (
          <div
            key={session.session_id}
            className={`flex min-w-0 items-start gap-3 border-l-4 border-l-amber-400 border-b border-slate-100 last:border-b-0 ${rowSpacing}`}
          >
            <div className="mt-0.5 shrink-0 rounded-lg bg-amber-50 p-1.5 text-amber-600">
              <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />
            </div>
            <div className="min-w-0 flex-1">
              <div className="flex flex-wrap items-center gap-2">
                <p className={`truncate font-semibold text-slate-900 ${dense ? "text-xs" : "text-sm"}`}>
                  Discovery {session.session_id.slice(0, 8)}
                </p>
                <span className="shrink-0 rounded-full bg-amber-100 px-1.5 py-0.5 text-[10px] font-bold tracking-wide text-amber-800">
                  {session.state.toUpperCase().replaceAll("_", " ")}
                </span>
              </div>
              <p className="mt-1 text-xs text-slate-500">
                Revision {session.revision}{session.draft_revision ? ` · Draft ${session.draft_revision}` : ""} · {session.payload?.operations?.length || 0} operations
              </p>
            </div>
            <div className="flex shrink-0 items-center gap-1.5">
              <Link
                data-track="resume_pending_integration"
                to={`/integrations?session=${encodeURIComponent(session.session_id)}`}
                onClick={onSelect}
                className="rounded-md border border-slate-200 bg-white px-2.5 py-1 text-xs font-medium text-slate-900 hover:bg-slate-50"
              >
                Resume
              </Link>
              {/* Only actors with catalogue.import may cancel an active discovery run. */}
              {canManage && (
                <button
                  type="button"
                  data-track="cancel_pending_integration"
                  onClick={() => void onCancel(session)}
                  className="cursor-pointer rounded-md p-1 text-slate-500 hover:bg-slate-100 hover:text-slate-900"
                  title="Cancel discovery run"
                  aria-label={`Cancel discovery ${session.session_id.slice(0, 8)}`}
                >
                  <XCircle className="h-4 w-4" aria-hidden="true" />
                </button>
              )}
            </div>
          </div>
        ))}
      </div>
    </div>
  );
}
