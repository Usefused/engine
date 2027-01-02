import { useCallback, useEffect, useMemo, useState } from "react";
import {
  Link,
  useNavigate,
  useSearchParams,
  type MetaFunction,
} from "@remix-run/react";
import {
  AlertCircle,
  ChevronRight,
  KeyRound,
  Plus,
  Search,
  Shield,
  ShieldCheck,
} from "lucide-react";
import { useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import { CreateGrantModal } from "~/components/grants/CreateGrantModal";
import { GrantStatusBadge } from "~/components/grants/GrantStatusBadge";
import { OIDCProvidersTab } from "~/components/grants/OIDCProvidersTab";
import {
  CataloguePageHeader,
  catalogueActionClassName,
} from "~/components/layout/CataloguePageHeader";
import { SectionTabs, type SectionTab } from "~/components/layout/SectionTabs";
import {
  api,
  type ExecutionGrant,
  type ExecutionGrantApprovalStatus,
} from "~/lib/api";
import { errorMessage } from "~/lib/buckets";
import { hasWorkspacePermission } from "~/lib/current-actor-access";
import { formatGrantDuration } from "~/lib/grants-codegen";

/** Keeps the browser title aligned with the Grants navigation destination. */
export const meta: MetaFunction = () => [{ title: "Grants - Fused" }];

type StatusFilter = "all" | ExecutionGrantApprovalStatus;

const STATUS_FILTERS: ReadonlyArray<{ value: StatusFilter; label: string }> = [
  { value: "all", label: "All" },
  { value: "pending_approval", label: "Pending approval" },
  { value: "approved", label: "Approved" },
  { value: "rejected", label: "Rejected" },
  { value: "revoked", label: "Revoked" },
];

/** Reports whether a Grant has any pending initial or staged widening approval action. */
function hasPendingApproval(grant: ExecutionGrant): boolean {
  return (
    grant.approval_status === "pending_approval" ||
    Boolean(grant.pending_change_request)
  );
}

/** Filters grants by status and optional search query across grant name and allowed operations. */
function filterGrants(
  grants: ExecutionGrant[],
  statusFilter: StatusFilter,
  query: string
): ExecutionGrant[] {
  const lowered = query.trim().toLowerCase();
  return grants.filter((grant) => {
    // Match explicit approval status filter when not showing all statuses.
    if (statusFilter !== "all" && grant.approval_status !== statusFilter) {
      return false;
    }
    if (!lowered) return true;
    return (
      grant.name.toLowerCase().includes(lowered) ||
      grant.allowed_operations.some((op) => op.toLowerCase().includes(lowered)) ||
      grant.allowed_events.some((ev) => ev.toLowerCase().includes(lowered))
    );
  });
}

/** Formats a singular or plural count label cleanly for Grant summary metadata. */
function pluralize(count: number, noun: string): string {
  return `${count} ${noun}${count === 1 ? "" : "s"}`;
}

/** Renders one clickable Execution Grant summary row that navigates directly into the Grant detail page. */
function GrantListRow({ grant }: { grant: ExecutionGrant }) {
  const navigate = useNavigate();
  const needsReview = hasPendingApproval(grant);
  const bindingCount = (grant.oidc_bindings ?? []).length;
  const transportsLabel = grant.allowed_transports.join(", ") || "none";
  const detailPath = `/integrations/grants/${encodeURIComponent(grant.id)}`;

  /** Navigates into the Grant detail view when activating the row with Enter or Space. */
  function handleKeyDown(e: React.KeyboardEvent<HTMLDivElement>) {
    // Only trigger row navigation when the card itself (not a nested link) handles the keystroke.
    if (e.target === e.currentTarget && (e.key === "Enter" || e.key === " ")) {
      e.preventDefault();
      navigate(detailPath);
    }
  }

  return (
    <div
      role="link"
      tabIndex={0}
      aria-label={`Open grant ${grant.name}`}
      onClick={() => navigate(detailPath)}
      onKeyDown={handleKeyDown}
      className="group cursor-pointer rounded-xl border border-slate-200 bg-white p-4 transition-colors hover:border-slate-300 hover:bg-slate-50/60 focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
    >
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="min-w-0 space-y-1.5">
          <div className="flex flex-wrap items-center gap-2">
            <span className="font-mono text-sm font-semibold text-slate-900 group-hover:text-[var(--brand-violet)]">
              {grant.name}
            </span>
            <GrantStatusBadge status={grant.approval_status} />
            <span className="font-mono text-xs text-slate-400">
              rev {grant.grant_rev}
            </span>
            {grant.pending_change_request && (
              <span className="inline-flex items-center gap-1 rounded-full border border-amber-200 bg-amber-50 px-2 py-0.5 text-[11px] font-medium text-amber-800">
                <AlertCircle className="h-3 w-3" />
                Staged widening
              </span>
            )}
          </div>

          <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-slate-500">
            <span className="font-medium text-slate-700">
              {pluralize(grant.allowed_operations.length, "operation")}
            </span>
            {grant.allowed_events.length > 0 && (
              <span className="font-medium text-slate-700">
                {pluralize(grant.allowed_events.length, "event")}
              </span>
            )}
            <span>
              Transports:{" "}
              <span className="font-mono text-slate-700">{transportsLabel}</span>
            </span>
            <span className="inline-flex items-center gap-1">
              <ShieldCheck className="h-3.5 w-3.5 text-slate-400" />
              {pluralize(bindingCount, "OIDC binding")}
            </span>
            <span className="inline-flex items-center gap-1">
              <KeyRound className="h-3.5 w-3.5 text-slate-400" />
              Static tokens:{" "}
              <strong className="font-medium text-slate-700">
                {grant.allow_static_tokens ? "Enabled" : "Disabled"}
              </strong>
            </span>
            <span>Max TTL {formatGrantDuration(grant.max_ttl_sec)}</span>
          </div>
        </div>

        <div className="flex shrink-0 items-center gap-2">
          {needsReview && (
            <Link
              to={`${detailPath}?tab=approvals`}
              onClick={(e) => e.stopPropagation()}
              className="inline-flex items-center gap-1.5 rounded-lg border border-amber-300 bg-amber-50 px-3 py-1.5 text-xs font-medium text-amber-900 hover:bg-amber-100"
            >
              Review approval
            </Link>
          )}
          <ChevronRight
            className="h-4 w-4 text-slate-400 transition-transform group-hover:translate-x-0.5 group-hover:text-slate-600"
            aria-hidden="true"
          />
        </div>
      </div>
    </div>
  );
}

/** Displays the filterable Execution Grants list tab. */
function GrantsListTab({
  grants,
  loading,
  error,
  onRetry,
}: {
  grants: ExecutionGrant[];
  loading: boolean;
  error: string;
  onRetry: () => void;
}) {
  const [statusFilter, setStatusFilter] = useState<StatusFilter>("all");
  const [search, setSearch] = useState("");
  const visible = useMemo(
    () => filterGrants(grants, statusFilter, search),
    [grants, statusFilter, search]
  );

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div
          role="group"
          aria-label="Filter grants by approval status"
          className="flex flex-wrap items-center gap-1.5"
        >
          {STATUS_FILTERS.map((filter) => (
            <button
              key={filter.value}
              type="button"
              onClick={() => setStatusFilter(filter.value)}
              className={`rounded-full border px-3 py-1 text-xs font-medium transition-colors cursor-pointer ${
                // Visually distinguish the active status pill from unselected filters.
                statusFilter === filter.value
                  ? "border-slate-900 bg-slate-900 text-white"
                  : "border-slate-200 bg-white text-slate-600 hover:bg-slate-50"
              }`}
            >
              {filter.label}
            </button>
          ))}
        </div>

        <div className="relative w-full sm:w-64">
          <Search
            className="pointer-events-none absolute left-3 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-slate-400"
            aria-hidden="true"
          />
          <input
            type="search"
            value={search}
            onChange={(e) => setSearch(e.target.value)}
            placeholder="Filter by name or operation…"
            aria-label="Filter grants"
            className="w-full rounded-lg border border-slate-200 bg-white py-1.5 pl-8 pr-3 text-xs text-slate-800 placeholder:text-slate-400 focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
          />
        </div>
      </div>

      {error && (
        <div
          role="alert"
          className="flex items-center justify-between gap-3 rounded-xl border border-red-200 bg-red-50 p-4 text-sm text-red-700"
        >
          <span>{error}</span>
          <button
            type="button"
            onClick={onRetry}
            className="rounded-md border border-red-300 bg-white px-2.5 py-1 text-xs font-medium text-red-700 hover:bg-red-50 cursor-pointer"
          >
            Retry
          </button>
        </div>
      )}

      {loading ? (
        <div className="rounded-xl border border-slate-200 bg-white p-8 text-center text-sm text-slate-500">
          Loading execution grants…
        </div>
      ) : visible.length === 0 ? (
        <div className="rounded-xl border border-dashed border-slate-300 bg-white p-8 text-center">
          <p className="text-sm font-medium text-slate-900">
            {grants.length === 0
              ? "No execution grants visible yet"
              : "No grants match the current filter"}
          </p>
          <p className="mt-1 text-xs text-slate-500">
            {grants.length === 0
              ? "Create a Grant to authorize workloads via short-lived OIDC tokens or optional break-glass static tokens."
              : "Adjust the status filter or search term to see matching Grants."}
          </p>
        </div>
      ) : (
        <div className="space-y-3">
          {visible.map((grant) => (
            <GrantListRow key={grant.id} grant={grant} />
          ))}
        </div>
      )}
    </div>
  );
}

/** Main Grants & OIDC Providers catalogue page at /integrations/grants. */
export default function GrantsIndexPage() {
  const navigate = useNavigate();
  const [searchParams] = useSearchParams();
  const { access } = useCurrentActorAccess();
  const canManageGrants = hasWorkspacePermission(access, "token.manage");
  const canViewProviders =
    hasWorkspacePermission(access, "access.read") ||
    hasWorkspacePermission(access, "access.manage");

  const requestedTab = searchParams.get("tab");
  // Clamp unauthorized OIDC Providers tab selections safely back to Grants.
  const activeTab =
    requestedTab === "oidc-providers" && canViewProviders
      ? "oidc-providers"
      : "grants";

  const [grants, setGrants] = useState<ExecutionGrant[]>([]);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState("");
  const [createOpen, setCreateOpen] = useState(false);

  /** Loads all Execution Grants visible to the current signed-in actor. */
  const loadGrants = useCallback(async () => {
    setLoading(true);
    setLoadError("");
    try {
      const { grants: list } = await api.grants.list();
      setGrants(list);
    } catch (err) {
      setLoadError(errorMessage(err, "Failed to load Execution Grants."));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    // Load grants whenever the Grants tab is active.
    if (activeTab === "grants") void loadGrants();
  }, [activeTab, loadGrants]);

  const tabs: SectionTab[] = [
    {
      label: "Grants",
      to: "/integrations/grants",
      isActive: () => activeTab === "grants",
    },
    ...(canViewProviders
      ? [
          {
            label: "OIDC Providers",
            to: "/integrations/grants?tab=oidc-providers",
            isActive: () => activeTab === "oidc-providers",
          },
        ]
      : []),
  ];

  return (
    <div className="space-y-6">
      <CataloguePageHeader
        title="Grants"
        icon={Shield}
        description="Team-approvable Execution Grants backing short-lived OIDC runtime tokens and optional break-glass static tokens."
        actions={
          canManageGrants ? (
            <button
              type="button"
              onClick={() => setCreateOpen(true)}
              className={`${catalogueActionClassName} cursor-pointer`}
            >
              <Plus className="h-4 w-4" aria-hidden="true" />
              Create grant
            </button>
          ) : undefined
        }
      />

      <SectionTabs tabs={tabs} label="Grants sections" />

      {activeTab === "oidc-providers" ? (
        <OIDCProvidersTab />
      ) : (
        <GrantsListTab
          grants={grants}
          loading={loading}
          error={loadError}
          onRetry={loadGrants}
        />
      )}

      <CreateGrantModal
        open={createOpen}
        onClose={() => setCreateOpen(false)}
        onCreated={(created) => {
          setCreateOpen(false);
          navigate(`/integrations/grants/${encodeURIComponent(created.id)}`);
        }}
      />
    </div>
  );
}
