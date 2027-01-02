import { useCallback, useEffect, useMemo, useState } from "react";
import {
  Link,
  useNavigate,
  useParams,
  useSearchParams,
  type MetaFunction,
} from "@remix-run/react";
import {
  AlertTriangle,
  ChevronDown,
  Loader2,
  Search,
  ShieldOff,
  Trash2,
} from "lucide-react";
import { useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import { CopyValue } from "~/components/CopyValue";
import { GrantAnalyticsTab } from "~/components/grants/GrantAnalyticsTab";
import { GrantApprovalsTab } from "~/components/grants/GrantApprovalsTab";
import { GrantCodeExportPanel } from "~/components/grants/GrantCodeExportPanel";
import { GrantOIDCBindingsTab } from "~/components/grants/GrantOIDCBindingsTab";
import { GrantStaticTokensTab } from "~/components/grants/GrantStaticTokensTab";
import { GrantStatusBadge } from "~/components/grants/GrantStatusBadge";
import { PageBackLink } from "~/components/layout/PageBackLink";
import { SectionTabs, type SectionTab } from "~/components/layout/SectionTabs";
import { useToast } from "~/components/Toast";
import { api, type ExecutionGrant } from "~/lib/api";
import { errorMessage, readBuckets } from "~/lib/buckets";
import {
  hasAnyPermission,
  hasWorkspacePermission,
} from "~/lib/current-actor-access";
import {
  formatGrantDuration,
  formatGrantTimestamp,
  type GrantCodegenOptions,
} from "~/lib/grants-codegen";
import { listTeams } from "~/lib/teams";

/** Keeps the browser title aligned with Execution Grant detail navigation. */
export const meta: MetaFunction = () => [{ title: "Grant details - Fused" }];

type GrantDetailTab = "overview" | "analytics" | "tokens" | "oidc" | "approvals";

/** Resolves the active detail tab while clamping denied Analytics or Static tokens access back to overview. */
function resolveDetailTab(
  rawTab: string | null,
  canViewTokens: boolean,
  canReadAnalytics: boolean
): GrantDetailTab {
  if (rawTab === "analytics" && canReadAnalytics) return "analytics";
  if (rawTab === "tokens" && canViewTokens) return "tokens";
  if (rawTab === "oidc") return "oidc";
  if (rawTab === "approvals") return "approvals";
  return "overview";
}

/** Loads optional bucket-name and team-slug lookup maps strictly behind their existing read permissions. */
function useGrantDisplayNameMaps(enabled: boolean): GrantCodegenOptions {
  const { access } = useCurrentActorAccess();
  const canReadBuckets = hasAnyPermission(access, "bucket.read");
  const canReadTeams = hasWorkspacePermission(access, "access.read");
  const [bucketNamesById, setBucketNamesById] = useState<Record<string, string>>({});
  const [teamSlugsById, setTeamSlugsById] = useState<Record<string, string>>({});

  useEffect(() => {
    if (!enabled) return;
    let active = true;
    // Populate friendly bucket labels for summary cards and exported code only when bucket.read is held.
    if (canReadBuckets) {
      readBuckets(100, 0)
        .then((res) => {
          if (!active) return;
          const map: Record<string, string> = {};
          for (const b of res.bucketSummaries) map[b.id] = b.name;
          setBucketNamesById(map);
        })
        .catch(() => {
          if (active) setBucketNamesById({});
        });
    }
    // Populate friendly team slugs for exported code only when access.read is held.
    if (canReadTeams) {
      listTeams("", false)
        .then((page) => {
          if (!active) return;
          const map: Record<string, string> = {};
          for (const t of page.items) map[t.id] = t.slug;
          setTeamSlugsById(map);
        })
        .catch(() => {
          if (active) setTeamSlugsById({});
        });
    }
    return () => {
      active = false;
    };
  }, [enabled, canReadBuckets, canReadTeams]);

  return useMemo(
    () => ({ bucketNamesById, teamSlugsById }),
    [bucketNamesById, teamSlugsById]
  );
}

const INLINE_SCOPE_FILTER_THRESHOLD = 12;

interface GroupedScopeItems {
  service: string;
  items: string[];
}

/** Groups "<service>:<item>" grant scope entries by service slug for collapsible display. */
function groupScopeEntriesByService(entries: string[]): GroupedScopeItems[] {
  const byService = new Map<string, string[]>();
  for (const raw of entries) {
    const colonIndex = raw.indexOf(":");
    // Split "<service>:<name>" pairs; keep unscoped identifiers under a fallback bucket.
    const service = colonIndex > 0 ? raw.slice(0, colonIndex) : "Other";
    const item = colonIndex > 0 ? raw.slice(colonIndex + 1) : raw;
    const bucket = byService.get(service);
    // Append to existing service group or initialize a new one.
    if (bucket) {
      bucket.push(item);
    } else {
      byService.set(service, [item]);
    }
  }
  return Array.from(byService.entries())
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([service, items]) => ({
      service,
      items: [...items].sort((a, b) => a.localeCompare(b)),
    }));
}

/** Renders one collapsible service group of allowed operations or webhook events with inline search for large lists. */
function ScopeServiceGroupRow({
  group,
  singularLabel,
  defaultOpen,
}: {
  group: GroupedScopeItems;
  singularLabel: string;
  defaultOpen: boolean;
}) {
  const [query, setQuery] = useState("");
  const showFilter = group.items.length > INLINE_SCOPE_FILTER_THRESHOLD;
  const filteredItems = useMemo(() => {
    const q = query.trim().toLowerCase();
    // Avoid copying when the inline filter is empty.
    if (!q) return group.items;
    return group.items.filter((item) => item.toLowerCase().includes(q));
  }, [group.items, query]);

  const countText = `${group.items.length} ${
    group.items.length === 1 ? singularLabel : `${singularLabel}s`
  }`;

  return (
    <details className="group" open={defaultOpen}>
      <summary className="flex cursor-pointer list-none items-center justify-between gap-3 bg-slate-50/80 px-3.5 py-2.5 marker:content-none hover:bg-slate-100/80">
        <span className="min-w-0 break-all font-mono text-xs font-semibold text-slate-800">
          {group.service}
        </span>
        <span className="flex shrink-0 items-center gap-2 text-xs text-slate-500">
          <span>{countText}</span>
          <ChevronDown
            className="h-3.5 w-3.5 text-slate-400 transition-transform group-open:rotate-180"
            aria-hidden="true"
          />
        </span>
      </summary>

      <div className="bg-white px-3.5 py-3 space-y-2.5">
        {showFilter && (
          <div className="relative max-w-xs">
            <Search
              className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-slate-400"
              aria-hidden="true"
            />
            <input
              type="text"
              value={query}
              onChange={(e) => setQuery(e.target.value)}
              placeholder={`Filter ${group.service} ${singularLabel}s…`}
              className="w-full rounded-md border border-slate-200 bg-slate-50/60 py-1 pl-8 pr-2.5 text-xs text-slate-800 placeholder:text-slate-400 focus:border-slate-400 focus:bg-white focus:outline-none"
            />
          </div>
        )}

        {filteredItems.length === 0 ? (
          <p className="text-xs text-slate-400">
            No {singularLabel}s match &ldquo;{query}&rdquo;.
          </p>
        ) : (
          <div className="flex flex-wrap gap-1.5">
            {filteredItems.map((item) => (
              <span
                key={`${group.service}:${item}`}
                className="rounded-md border border-slate-200 bg-slate-50 px-2 py-0.5 font-mono text-xs text-slate-800"
              >
                {item}
              </span>
            ))}
          </div>
        )}
      </div>
    </details>
  );
}

/** Renders a service-grouped collapsible list for allowed operations or webhook events. */
function GroupedScopeList({
  entries,
  singularLabel,
}: {
  entries: string[];
  singularLabel: string;
}) {
  const groups = useMemo(() => groupScopeEntriesByService(entries), [entries]);
  // Keep tiny single-service grants expanded by default while collapsing multi-service or large lists.
  const defaultOpen = groups.length === 1 && entries.length <= 5;

  return (
    <div className="overflow-hidden rounded-lg border border-slate-200 bg-white divide-y divide-slate-100">
      {groups.map((group) => (
        <ScopeServiceGroupRow
          key={group.service}
          group={group}
          singularLabel={singularLabel}
          defaultOpen={defaultOpen}
        />
      ))}
    </div>
  );
}

/** Renders the Grant scope summary card (operations, events, transports, and version pins). */
function GrantScopeSummaryCard({ grant }: { grant: ExecutionGrant }) {
  const pinEntries = Object.entries(grant.version_pins || {});
  return (
    <section className="rounded-xl border border-slate-200 bg-white p-4 space-y-4">
      <h2 className="text-sm font-semibold text-slate-900">Authorized scope</h2>

      <div className="space-y-1.5">
        <span className="block text-xs font-medium text-slate-500">
          Allowed operations ({grant.allowed_operations.length})
        </span>
        {grant.allowed_operations.length === 0 ? (
          <p className="text-xs text-slate-400">None</p>
        ) : (
          <GroupedScopeList
            entries={grant.allowed_operations}
            singularLabel="operation"
          />
        )}
      </div>

      {grant.allowed_events.length > 0 && (
        <div className="space-y-1.5">
          <span className="block text-xs font-medium text-slate-500">
            Allowed webhook events ({grant.allowed_events.length})
          </span>
          <GroupedScopeList
            entries={grant.allowed_events}
            singularLabel="event"
          />
        </div>
      )}

      <div className="flex flex-wrap gap-6 text-xs">
        <div>
          <span className="block font-medium text-slate-500">Transports</span>
          <span className="mt-1 inline-block font-mono text-slate-800">
            {grant.allowed_transports.join(", ") || "none"}
          </span>
        </div>
        {pinEntries.length > 0 && (
          <div>
            <span className="block font-medium text-slate-500">Version pins</span>
            <span className="mt-1 inline-block font-mono text-slate-800">
              {pinEntries.map(([k, v]) => `${k}=${v}`).join(", ")}
            </span>
          </div>
        )}
      </div>
    </section>
  );
}

/** Formats a Grant's delegation status including optional child TTL cap. */
function formatDelegationLabel(grant: ExecutionGrant): string {
  if (!grant.can_delegate) return "Disabled";
  return grant.max_child_ttl_sec
    ? `Enabled (max ${formatGrantDuration(grant.max_child_ttl_sec)})`
    : "Enabled";
}

/** Formats a Grant's rate-limit and concurrency quota pair concisely. */
function formatQuotaSummary(grant: ExecutionGrant): string {
  const rpm = grant.rate_limit_rpm ? `${grant.rate_limit_rpm} RPM` : "No RPM cap";
  const conc = grant.concurrency_limit ? `${grant.concurrency_limit} conc.` : "Unlimited";
  return `${rpm} · ${conc}`;
}

/** Renders bucket bindings, policy toggles, TTLs, quotas, and principal identity summary cards. */
function GrantPolicyAndBucketsCards({
  grant,
  codegenOptions,
}: {
  grant: ExecutionGrant;
  codegenOptions: GrantCodegenOptions;
}) {
  const bucketLabel = (id?: string) =>
    id ? codegenOptions.bucketNamesById?.[id] || id : "Workspace default / none";
  const serviceBucketEntries = Object.entries(grant.service_buckets || {});
  const webhookBucketEntries = Object.entries(grant.webhook_buckets || {});

  return (
    <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
      <section className="rounded-xl border border-slate-200 bg-white p-4 space-y-3">
        <h2 className="text-sm font-semibold text-slate-900">
          Bucket bindings &amp; identity
        </h2>
        <dl className="space-y-2 text-xs">
          <div className="flex items-center justify-between gap-2">
            <dt className="text-slate-500">Default bucket</dt>
            <dd className="font-mono text-slate-800">
              {bucketLabel(grant.default_bucket_id)}
            </dd>
          </div>
          {serviceBucketEntries.length > 0 && (
            <div>
              <dt className="text-slate-500">Service bucket overrides</dt>
              <dd className="mt-1 flex flex-wrap gap-1.5">
                {serviceBucketEntries.map(([svc, id]) => (
                  <span
                    key={svc}
                    className="rounded border border-slate-200 bg-slate-50 px-2 py-0.5 font-mono text-slate-700"
                  >
                    {svc}={bucketLabel(id)}
                  </span>
                ))}
              </dd>
            </div>
          )}
          {webhookBucketEntries.length > 0 && (
            <div>
              <dt className="text-slate-500">Webhook bucket overrides</dt>
              <dd className="mt-1 flex flex-wrap gap-1.5">
                {webhookBucketEntries.map(([svc, id]) => (
                  <span
                    key={svc}
                    className="rounded border border-slate-200 bg-slate-50 px-2 py-0.5 font-mono text-slate-700"
                  >
                    {svc}={bucketLabel(id)}
                  </span>
                ))}
              </dd>
            </div>
          )}
        </dl>
        <div className="pt-1">
          <span className="mb-1 block text-xs text-slate-500">Principal ID</span>
          <CopyValue
            sensitive={false}
            label="Grant principal ID"
            value={grant.principal_id}
          />
        </div>
      </section>

      <section className="rounded-xl border border-slate-200 bg-white p-4 space-y-3">
        <h2 className="text-sm font-semibold text-slate-900">
          Token &amp; execution policy
        </h2>
        <dl className="grid grid-cols-2 gap-x-4 gap-y-2 text-xs">
          <div>
            <dt className="text-slate-500">Actor mode</dt>
            <dd className="font-mono font-medium text-slate-800">
              {grant.actor_mode}
            </dd>
          </div>
          <div>
            <dt className="text-slate-500">Binding mode</dt>
            <dd className="font-mono font-medium text-slate-800">
              {grant.binding_mode}
            </dd>
          </div>
          <div>
            <dt className="text-slate-500">Default / Max TTL</dt>
            <dd className="font-mono font-medium text-slate-800">
              {formatGrantDuration(grant.default_ttl_sec)} /{" "}
              {formatGrantDuration(grant.max_ttl_sec)}
            </dd>
          </div>
          <div>
            <dt className="text-slate-500">Quotas</dt>
            <dd className="font-mono font-medium text-slate-800">
              {formatQuotaSummary(grant)}
            </dd>
          </div>
          <div>
            <dt className="text-slate-500">Allow static tokens</dt>
            <dd className="font-medium text-slate-800">
              {grant.allow_static_tokens ? "Enabled" : "Disabled"}
            </dd>
          </div>
          <div>
            <dt className="text-slate-500">Allow developer mint</dt>
            <dd className="font-medium text-slate-800">
              {grant.allow_developer_mint ? "Enabled" : "Disabled"}
            </dd>
          </div>
          <div>
            <dt className="text-slate-500">Can delegate</dt>
            <dd className="font-medium text-slate-800">
              {formatDelegationLabel(grant)}
            </dd>
          </div>
          <div>
            <dt className="text-slate-500">Updated</dt>
            <dd className="text-slate-700">
              {formatGrantTimestamp(grant.updated_at)}
            </dd>
          </div>
        </dl>
      </section>
    </div>
  );
}

/** Renders the Grant detail page header including status, revision, and Revoke/Delete controls. */
function GrantDetailsHeader({
  grant,
  canManage,
  mutating,
  onRevoke,
  onDelete,
}: {
  grant: ExecutionGrant;
  canManage: boolean;
  mutating: "revoke" | "delete" | null;
  onRevoke: () => void;
  onDelete: () => void;
}) {
  const isRevoked =
    grant.approval_status === "revoked" || Boolean(grant.revoked_at);
  return (
    <header className="flex flex-wrap items-start justify-between gap-4">
      <div className="min-w-0 space-y-1">
        <div className="flex flex-wrap items-center gap-2.5">
          <h1 className="font-mono text-xl font-semibold text-slate-900">
            {grant.name}
          </h1>
          <GrantStatusBadge status={grant.approval_status} />
          <span className="rounded-md bg-slate-100 px-2 py-0.5 font-mono text-xs text-slate-600">
            rev {grant.grant_rev}
          </span>
        </div>
        <p className="text-xs text-slate-500">
          Created {formatGrantTimestamp(grant.created_at)} · Scope digest{" "}
          <code className="font-mono text-slate-700">
            {grant.scope_digest.slice(0, 12)}…
          </code>
        </p>
      </div>

      {canManage && (
        <div className="flex flex-wrap items-center gap-2">
          {!isRevoked && (
            <button
              type="button"
              disabled={mutating !== null}
              onClick={onRevoke}
              className="inline-flex h-9 items-center gap-1.5 rounded-md border border-amber-300 bg-amber-50 px-3 text-xs font-medium text-amber-900 hover:bg-amber-100 disabled:opacity-50 cursor-pointer"
            >
              {mutating === "revoke" ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin" />
              ) : (
                <ShieldOff className="h-3.5 w-3.5" />
              )}
              Revoke grant
            </button>
          )}
          <button
            type="button"
            disabled={mutating !== null}
            onClick={onDelete}
            className="inline-flex h-9 items-center gap-1.5 rounded-md border border-red-200 bg-white px-3 text-xs font-medium text-red-700 hover:bg-red-50 disabled:opacity-50 cursor-pointer"
          >
            {mutating === "delete" ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" />
            ) : (
              <Trash2 className="h-3.5 w-3.5" />
            )}
            Delete grant
          </button>
        </div>
      )}
    </header>
  );
}

/** Builds SectionTabs descriptors for the Grant detail page respecting audit and token-read permissions. */
function buildGrantDetailTabs(
  grant: ExecutionGrant,
  activeTab: GrantDetailTab,
  canViewTokens: boolean,
  canReadAnalytics: boolean,
  pendingApprovalNeeded: boolean
): SectionTab[] {
  const basePath = `/integrations/grants/${encodeURIComponent(grant.id)}`;
  return [
    {
      label: "Overview & Export",
      to: `${basePath}?tab=overview`,
      isActive: () => activeTab === "overview",
    },
    ...(canReadAnalytics
      ? [
          {
            label: "Analytics",
            to: `${basePath}?tab=analytics`,
            isActive: () => activeTab === "analytics",
          },
        ]
      : []),
    ...(canViewTokens
      ? [
          {
            label: "Static tokens",
            to: `${basePath}?tab=tokens`,
            isActive: () => activeTab === "tokens",
          },
        ]
      : []),
    {
      label: `OIDC trust (${(grant.oidc_bindings ?? []).length})`,
      to: `${basePath}?tab=oidc`,
      isActive: () => activeTab === "oidc",
    },
    {
      label: pendingApprovalNeeded ? "Approvals •" : "Approvals",
      to: `${basePath}?tab=approvals`,
      isActive: () => activeTab === "approvals",
    },
  ];
}

/** Renders the active detail tab panel for a hydrated Execution Grant. */
function GrantDetailTabBody({
  activeTab,
  grant,
  canManage,
  canViewTokens,
  canReadAnalytics,
  codegenOptions,
  onReload,
}: {
  activeTab: GrantDetailTab;
  grant: ExecutionGrant;
  canManage: boolean;
  canViewTokens: boolean;
  canReadAnalytics: boolean;
  codegenOptions: GrantCodegenOptions;
  onReload: () => Promise<void>;
}) {
  if (activeTab === "analytics" && canReadAnalytics) {
    return <GrantAnalyticsTab grant={grant} />;
  }
  if (activeTab === "tokens" && canViewTokens) {
    return <GrantStaticTokensTab grant={grant} canManage={canManage} />;
  }
  if (activeTab === "oidc") {
    return (
      <GrantOIDCBindingsTab
        grant={grant}
        canManage={canManage}
        onReload={onReload}
      />
    );
  }
  if (activeTab === "approvals") {
    return <GrantApprovalsTab grant={grant} onReload={onReload} />;
  }
  return (
    <div className="space-y-5">
      <GrantScopeSummaryCard grant={grant} />
      <GrantPolicyAndBucketsCards grant={grant} codegenOptions={codegenOptions} />
      <GrantCodeExportPanel grant={grant} codegenOptions={codegenOptions} />
    </div>
  );
}

/** Renders the pending-approval warning banner when an initial or staged approval is required. */
function PendingApprovalCallout({
  grant,
  basePath,
  activeTab,
}: {
  grant: ExecutionGrant;
  basePath: string;
  activeTab: GrantDetailTab;
}) {
  const needsApproval =
    grant.approval_status === "pending_approval" ||
    Boolean(grant.pending_change_request);
  // Hide banner when no initial or staged approval action is outstanding.
  if (!needsApproval) return null;
  return (
    <div
      role="status"
      className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-amber-200 bg-amber-50 px-4 py-3 text-sm text-amber-950"
    >
      <div className="flex items-center gap-2.5">
        <AlertTriangle className="h-4 w-4 shrink-0 text-amber-600" />
        <span>
          {grant.pending_change_request
            ? "A zero-downtime staged widening change request is waiting for owning-team approval."
            : "This Execution Grant is waiting for owning-team approval before workloads can mint tokens."}
        </span>
      </div>
      {activeTab !== "approvals" && (
        <Link
          to={`${basePath}?tab=approvals`}
          className="rounded-lg border border-amber-300 bg-white px-3 py-1.5 text-xs font-medium text-amber-900 hover:bg-amber-100"
        >
          Open Approvals
        </Link>
      )}
    </div>
  );
}

/** Detail page for one Execution Grant at /integrations/grants/:id. */
export default function GrantDetailsPage() {
  const { id = "" } = useParams();
  const navigate = useNavigate();
  const toast = useToast();
  const [searchParams] = useSearchParams();
  const { access } = useCurrentActorAccess();

  const canManage = hasWorkspacePermission(access, "token.manage");
  const canViewTokens =
    hasWorkspacePermission(access, "token.read") || canManage;
  const canReadAnalytics = hasWorkspacePermission(access, "audit.read");

  const activeTab = resolveDetailTab(
    searchParams.get("tab"),
    canViewTokens,
    canReadAnalytics
  );
  const [grant, setGrant] = useState<ExecutionGrant | null>(null);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState("");
  const [mutating, setMutating] = useState<"revoke" | "delete" | null>(null);
  const codegenOptions = useGrantDisplayNameMaps(Boolean(grant));

  /** Loads the hydrated Execution Grant record from Engine. */
  const loadGrant = useCallback(async () => {
    if (!id) return;
    setLoadError("");
    try {
      const { grant: loaded } = await api.grants.get(id);
      setGrant(loaded);
    } catch (err) {
      setLoadError(errorMessage(err, "Failed to load Execution Grant."));
    } finally {
      setLoading(false);
    }
  }, [id]);

  useEffect(() => {
    setLoading(true);
    void loadGrant();
  }, [loadGrant]);

  /** Confirms and terminally revokes this Execution Grant, killing all live tokens and sessions. */
  async function handleRevokeGrant() {
    if (!grant) return;
    const confirmed = await toast.confirm(
      `Revoke Execution Grant "${grant.name}"? This is permanent and immediately kills all minted JWTs, static tokens, MCP sessions, and SSE streams.`,
      { confirmLabel: "Revoke grant" }
    );
    if (!confirmed) return;
    setMutating("revoke");
    try {
      const { grant: revoked } = await api.grants.revoke(grant.id);
      setGrant(revoked);
      toast.success(`Revoked Execution Grant "${grant.name}".`);
    } catch (err) {
      toast.error(errorMessage(err, "Failed to revoke Execution Grant."));
    } finally {
      setMutating(null);
    }
  }

  /** Confirms and permanently deletes this Execution Grant, returning to the Grants list on success. */
  async function handleDeleteGrant() {
    if (!grant) return;
    const confirmed = await toast.confirm(
      `Delete Execution Grant "${grant.name}"? Grants still referenced by static tokens cannot be deleted until tokens are revoked.`,
      { confirmLabel: "Delete grant" }
    );
    if (!confirmed) return;
    setMutating("delete");
    try {
      await api.grants.delete(grant.id);
      toast.success(`Deleted Execution Grant "${grant.name}".`);
      navigate("/integrations/grants", { replace: true });
    } catch (err) {
      toast.error(errorMessage(err, "Failed to delete Execution Grant."));
    } finally {
      setMutating(null);
    }
  }

  if (loading) {
    return (
      <div className="space-y-4">
        <PageBackLink to="/integrations/grants">Back to Grants</PageBackLink>
        <div className="rounded-xl border border-slate-200 bg-white p-8 text-center text-sm text-slate-500">
          Loading execution grant…
        </div>
      </div>
    );
  }

  if (loadError || !grant) {
    return (
      <div className="space-y-4">
        <PageBackLink to="/integrations/grants">Back to Grants</PageBackLink>
        <div
          role="alert"
          className="rounded-xl border border-red-200 bg-red-50 p-6 text-sm text-red-700"
        >
          {loadError || "Execution Grant not found."}
        </div>
      </div>
    );
  }

  const basePath = `/integrations/grants/${encodeURIComponent(grant.id)}`;
  const pendingApprovalNeeded =
    grant.approval_status === "pending_approval" ||
    Boolean(grant.pending_change_request);
  const tabs = buildGrantDetailTabs(
    grant,
    activeTab,
    canViewTokens,
    canReadAnalytics,
    pendingApprovalNeeded
  );

  return (
    <div className="space-y-6">
      <PageBackLink to="/integrations/grants">Back to Grants</PageBackLink>

      <GrantDetailsHeader
        grant={grant}
        canManage={canManage}
        mutating={mutating}
        onRevoke={handleRevokeGrant}
        onDelete={handleDeleteGrant}
      />

      <PendingApprovalCallout
        grant={grant}
        basePath={basePath}
        activeTab={activeTab}
      />

      <SectionTabs tabs={tabs} label="Grant sections" />

      <GrantDetailTabBody
        activeTab={activeTab}
        grant={grant}
        canManage={canManage}
        canViewTokens={canViewTokens}
        canReadAnalytics={canReadAnalytics}
        codegenOptions={codegenOptions}
        onReload={loadGrant}
      />
    </div>
  );
}
