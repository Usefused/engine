import type {
  ExecutionGrantApprovalStatus,
  GrantServiceApprovalStatus,
} from "~/lib/api";

const GRANT_STATUS_STYLES: Record<
  ExecutionGrantApprovalStatus,
  { label: string; className: string }
> = {
  approved: {
    label: "Approved",
    className: "border-emerald-200 bg-emerald-50 text-emerald-700",
  },
  pending_approval: {
    label: "Pending approval",
    className: "border-amber-200 bg-amber-50 text-amber-800",
  },
  rejected: {
    label: "Rejected",
    className: "border-red-200 bg-red-50 text-red-700",
  },
  revoked: {
    label: "Revoked",
    className: "border-slate-300 bg-slate-100 text-slate-600",
  },
};

const GATE_STATUS_STYLES: Record<
  GrantServiceApprovalStatus,
  { label: string; className: string }
> = {
  approved: {
    label: "Approved",
    className: "border-emerald-200 bg-emerald-50 text-emerald-700",
  },
  pending: {
    label: "Pending",
    className: "border-amber-200 bg-amber-50 text-amber-800",
  },
  rejected: {
    label: "Rejected",
    className: "border-red-200 bg-red-50 text-red-700",
  },
  revoked: {
    label: "Revoked",
    className: "border-slate-300 bg-slate-100 text-slate-600",
  },
};

const TOKEN_STATUS_STYLES: Record<
  "active" | "revoked" | "expired",
  { label: string; className: string }
> = {
  active: {
    label: "Active",
    className: "border-emerald-200 bg-emerald-50 text-emerald-700",
  },
  revoked: {
    label: "Revoked",
    className: "border-slate-300 bg-slate-100 text-slate-600",
  },
  expired: {
    label: "Expired",
    className: "border-amber-200 bg-amber-50 text-amber-800",
  },
};

/** Renders a consistent pill badge for an Execution Grant approval lifecycle state. */
export function GrantStatusBadge({
  status,
}: {
  status: ExecutionGrantApprovalStatus;
}) {
  // Fall back safely to neutral styling if Engine introduces an unrecognized state.
  const style = GRANT_STATUS_STYLES[status] ?? {
    label: status,
    className: "border-slate-200 bg-slate-50 text-slate-600",
  };
  return (
    <span
      className={`inline-flex items-center rounded-full border px-2.5 py-0.5 text-xs font-medium ${style.className}`}
    >
      {style.label}
    </span>
  );
}

/** Renders a consistent pill badge for one per-service or per-app owning-team approval gate. */
export function ApprovalGateBadge({
  status,
}: {
  status: GrantServiceApprovalStatus;
}) {
  // Fall back safely to neutral styling for unknown future gate statuses.
  const style = GATE_STATUS_STYLES[status] ?? {
    label: status,
    className: "border-slate-200 bg-slate-50 text-slate-600",
  };
  return (
    <span
      className={`inline-flex items-center rounded-full border px-2 py-0.5 text-xs font-medium ${style.className}`}
    >
      {style.label}
    </span>
  );
}

/** Renders a status pill for a static Execution Token (active, revoked, or expired). */
export function StaticTokenStatusBadge({
  status,
}: {
  status: "active" | "revoked" | "expired";
}) {
  const style = TOKEN_STATUS_STYLES[status];
  return (
    <span
      className={`inline-flex items-center rounded-full border px-2 py-0.5 text-xs font-medium ${style.className}`}
    >
      {style.label}
    </span>
  );
}
