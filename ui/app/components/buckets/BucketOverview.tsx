import { type ReactNode } from "react";
import { Link } from "@remix-run/react";
import { PlugZap } from "lucide-react";
import {
  type ActivatedService,
  type BucketSummary,
  type BucketServiceSummary,
} from "~/lib/api";
import { BucketConnectAccount } from "./BucketConnectAccount";
import { BucketPagination } from "~/components/buckets/BucketPagination";
import { BucketServiceSelect } from "~/components/buckets/BucketServiceSelect";
import { bucketServiceIdentity } from "~/lib/bucket-service-identity";
import { serviceDetailPath } from "~/lib/service-navigation";

type BucketOverviewProps = {
  bucket: BucketSummary;
  services: BucketServiceSummary[];
  workspaceServices: ActivatedService[];
  serviceTotal: number;
  servicePage: number;
  serviceSearch: string;
  pageSize: number;
  onServicePageChange: (page: number) => void;
  onServiceSearchChange: (search: string) => void;
  showServices: boolean;
};

/** Gives service usage the drawer width, with account consent scoped to each service. */
export function BucketOverview({
  bucket,
  services,
  workspaceServices,
  serviceTotal,
  servicePage,
  serviceSearch,
  pageSize,
  onServicePageChange,
  onServiceSearchChange,
  showServices,
}: BucketOverviewProps) {
  return (
    <section className="grid gap-4 border-b border-slate-100 px-6 py-4">
      {/* Preserve service visibility checks when switching usage sections. */}
      {showServices && <OverviewList
        title="Services using this bucket"
        total={serviceTotal}
        empty={serviceEmptyText(serviceSearch)}
        page={servicePage}
        pageSize={pageSize}
        onPageChange={onServicePageChange}
        actions={
          <BucketServiceSelect
            id="bucket-linked-service-search"
            label="Service"
            placeholder="All services"
            options={bucketServiceOptions(services, workspaceServices)}
            search={serviceSearch}
            className="min-w-0 w-full sm:w-64"
            hideLabel
            allowAll
            allLabel="All services"
            onSearchChange={onServiceSearchChange}
          />
        }
      >
        {services.map((service) => (
          <ServiceRow
            key={service.service_id}
            service={service}
            bucket={bucket}
            workspaceServices={workspaceServices}
          />
        ))}
      </OverviewList>}
    </section>
  );
}

/** Allows narrow filters to shrink within their card without clipping expanded menus. */
function OverviewList({
  title,
  total,
  empty,
  page,
  pageSize,
  onPageChange,
  actions,
  children,
}: {
  title: string;
  total: number;
  empty: string;
  page: number;
  pageSize: number;
  onPageChange: (page: number) => void;
  actions?: ReactNode;
  children: ReactNode;
}) {
  return (
    // Clipping the whole card cuts off the service selector's menu below its header.
    <div className="min-w-0 rounded-lg border border-slate-200">
      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-100 px-4 py-3">
        <h3 className="text-sm font-semibold text-slate-900">{title}</h3>
        <div className={`flex min-w-0 max-w-full items-center gap-3 ${
          // Only headers with a filter need a full mobile row; a count stays beside its title.
          actions ? "w-full sm:w-auto" : "shrink-0"
        }`}>
          {actions}
          <span className="shrink-0 text-xs text-slate-500">{total}</span>
        </div>
      </div>
      <div className="divide-y divide-slate-100 overflow-hidden rounded-b-lg">
        {/* Empty results keep the filter available so users can recover without closing the drawer. */}
        {total === 0 ? (
          <p className="px-4 py-5 text-sm text-slate-400">{empty}</p>
        ) : (
          children
        )}
      </div>
      <BucketPagination
        total={total}
        page={page}
        pageSize={pageSize}
        onPageChange={onPageChange}
      />
    </div>
  );
}

/** Keeps service navigation and account connection as separate actions for the same bucket-owned entry. */
function ServiceRow({
  service,
  bucket,
  workspaceServices,
}: {
  service: BucketServiceSummary;
  bucket: BucketSummary;
  workspaceServices: ActivatedService[];
}) {
  const identity = bucketServiceIdentity(service, workspaceServices);
  const workspaceService = workspaceServices.find((item) => item.service_id === service.service_id);
  return (
    <div className="px-4 py-3">
    {/* Keep metrics below names because overview cards stay narrow even on wide screens. */}
    <Link
      to={serviceDetailHref(service, workspaceServices)}
      className="grid gap-3 transition-colors hover:bg-slate-50"
    >
      <div className="flex min-w-0 items-center gap-3">
        <PlugZap className="h-4 w-4 shrink-0 text-slate-400" />
        <div className="min-w-0">
          <p className="truncate text-sm font-medium text-slate-900">{identity.name}</p>
          <p className="truncate text-xs text-slate-500">
            {identity.detail}
          </p>
        </div>
      </div>
      <div className="grid grid-cols-2 gap-2 text-center text-xs sm:grid-cols-4">
        <ServiceMetric label="Secrets" value={service.secret_count} strong />
        <ServiceMetric label="Values" value={service.value_count} />
        <ServiceMetric label="OAuth apps" value={service.application_credential_count} />
        <ServiceMetric label="Users" value={service.connected_user_count} />
      </div>
    </Link>
    <BucketConnectAccount key={`${bucket.id}:${service.service_id}`} bucket={bucket} service={workspaceService} />
    </div>
  );
}

function ServiceMetric({
  label,
  value,
  strong,
}: {
  label: string;
  value: number;
  strong?: boolean;
}) {
  return (
    <span
      className={`rounded-md border px-2 py-1 ${
        strong
          ? "border-blue-100 bg-blue-50 text-blue-700"
          : "border-slate-100 bg-slate-50 text-slate-600"
      }`}
    >
      <span className="font-semibold">{value}</span> {label}
    </span>
  );
}

/** Distinguishes a filtered search miss from a bucket without service usage. */
function serviceEmptyText(search: string): string {
  return search.trim()
    ? "No services match this search."
    : "No services use this bucket yet.";
}

/** Gives the service selector the same readable identities as its rows. */
function bucketServiceOptions(services: BucketServiceSummary[], workspaceServices: ActivatedService[]) {
  return services.map((service) => ({
    id: service.service_id,
    label: bucketServiceIdentity(service, workspaceServices).name,
  }));
}

/** Uses the Registry reference when local membership no longer carries a slug. */
function serviceDetailHref(
  service: BucketServiceSummary,
  workspaceServices: ActivatedService[]
): string {
  const workspaceService = workspaceServices.find(
    (item) => item.service_id === service.service_id
  );
  return serviceDetailPath(service.service_id, service.service_slug || workspaceService?.service_slug);
}
