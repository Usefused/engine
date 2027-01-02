import type { ReactNode } from "react";
import { PageBackLink } from "~/components/layout/PageBackLink";
import { AppRuntimeStatus } from "~/components/apps/AppRuntimeStatus";

export interface AppDetailVersion {
  id: string;
  version: string;
}

export interface AppDetailTab<T extends string> {
  value: T;
  label: string;
}

const APP_DETAIL_SUMMARY = "Combine approved services into one typed capability app.";

interface AppDetailHeaderProps {
  name: string;
  summary?: string;
  status?: string;
  version?: string;
  createdAt?: string;
  action?: ReactNode;
}

interface AppDetailPrimaryActionProps {
  icon: ReactNode;
  label: string;
  onClick: () => void;
}

interface AppDetailBackLinkProps {
  to: string;
  className?: string;
}

interface AppVersionSwitcherProps {
  label: string;
  versions: AppDetailVersion[];
  currentId: string;
  onSelect: (id: string) => void;
}

interface AppDetailTabsProps<T extends string> {
  label: string;
  active: T;
  tabs: Array<AppDetailTab<T>>;
  onChange: (tab: T) => void;
}

/** Formats one optional app creation date without leaking locale work into adapter routes. */
function appCreatedDate(value?: string): string {
  // Missing historical timestamps should not produce an invalid browser date.
  return value ? new Date(value).toLocaleDateString() : "";
}

/** Owns the identity layout and metadata design for Fused App detail pages. */
export function AppDetailHeader({ name, summary, status, action, ...metadata }: AppDetailHeaderProps) {
  return (
    <header className="flex min-w-0 flex-col justify-between gap-4 md:flex-row md:items-start">
      <div className="min-w-0">
        <h1 className="break-words text-2xl font-bold text-slate-900">{name}</h1>
        <p className="mt-1 text-slate-500">{summary || APP_DETAIL_SUMMARY}</p>
        <AppRuntimeStatus className="mt-1.5" status={status} />
        <AppDetailMetadata {...metadata} />
      </div>
      {action}
    </header>
  );
}

/** Displays immutable App version and creation timestamp consistently across detail views. */
function AppDetailMetadata({ version, createdAt }: Omit<AppDetailHeaderProps, "name">) {
  // Omit the metadata row entirely when neither version nor creation timestamp is present.
  if (!version && !createdAt) return null;
  return (
    <div className="mt-3 flex flex-wrap items-center gap-3 text-sm">
      {version && <span className="rounded bg-slate-100 px-2.5 py-1 font-medium text-slate-700">{version}</span>}
      {createdAt && <time dateTime={createdAt} className="text-slate-600">Created {appCreatedDate(createdAt)}</time>}
    </div>
  );
}

/** Returns every app adapter to its owning catalogue from the shared row above page actions. */
export function AppDetailBackLink({ to, className = "" }: AppDetailBackLinkProps) {
  return <PageBackLink to={to} className={className}>Back to apps</PageBackLink>;
}

/** Applies one consistent primary-action treatment while allowing each adapter to own its behavior. */
export function AppDetailPrimaryAction({ icon, label, onClick }: AppDetailPrimaryActionProps) {
  return (
    <button type="button" onClick={onClick} className="inline-flex w-full cursor-pointer items-center justify-center gap-2 rounded-lg bg-slate-950 px-4 py-2 text-sm font-medium text-white shadow-sm transition-colors hover:bg-slate-800 md:w-auto">
      {icon}
      {label}
    </button>
  );
}

/** Renders scrollable immutable-version navigation and hides it for single-version families. */
export function AppVersionSwitcher({ label, versions, currentId, onSelect }: AppVersionSwitcherProps) {
  // A single immutable version needs no secondary family navigation.
  if (versions.length <= 1) return null;
  return (
    <div className="flex flex-wrap items-center gap-2">
      <span className="mr-1 text-xs font-medium uppercase tracking-wider text-slate-500">{label}</span>
      <div className="fused-tabs-scroll gap-0.5 rounded-lg bg-slate-100/80 p-1">
        {versions.map((version) => (
          <button key={version.id} type="button" onClick={() => onSelect(version.id)} className={`cursor-pointer rounded-md px-3 py-1 text-xs font-medium transition-all ${version.id === currentId ? "bg-white text-slate-900 shadow-sm" : "text-slate-500 hover:text-slate-700"}`}>
            {version.version}
          </button>
        ))}
      </div>
    </div>
  );
}

/** Keeps primary detail tabs touch-friendly on phones while retaining the compact desktop treatment. */
export function AppDetailTabs<T extends string>({ label, active, tabs, onChange }: AppDetailTabsProps<T>) {
  return (
    <nav aria-label={label} className="flex max-w-full overflow-x-auto whitespace-nowrap rounded-lg bg-slate-100/80 p-1 [scrollbar-width:none] [&::-webkit-scrollbar]:hidden">
      {tabs.map((tab) => (
        <button key={tab.value} type="button" onClick={() => onChange(tab.value)} className={`shrink-0 cursor-pointer rounded-md px-3 py-3 text-sm font-medium transition-all sm:px-4 sm:py-1.5 ${tab.value === active ? "bg-white text-slate-900 shadow-sm" : "text-slate-500 hover:text-slate-700"}`}>
          {tab.label}
        </button>
      ))}
    </nav>
  );
}
