import type { ReactNode } from "react";

/** Own the identity, metadata, and action layout shared by service and agent detail pages. */
export function IntegrationDetailHeader({ title, icon, identity, metadata, actions }: {
  title: string;
  icon: ReactNode;
  identity?: ReactNode;
  metadata?: ReactNode;
  actions?: ReactNode;
}) {
  return <header className="flex min-w-0 flex-col items-start justify-between gap-4 sm:flex-row">
    <div className="min-w-0 flex-1">
      <div className="flex min-w-0 items-start gap-3">
        {icon}
        <div className="min-w-0 flex-1">
          <h1 className="break-words text-xl font-semibold text-slate-900">{title}</h1>
          {identity}
        </div>
      </div>
      {/* Unresolved identities have no metadata row until their authoritative record loads. */}
      {metadata && <div className="mt-4 flex flex-wrap items-center gap-x-4 gap-y-2">{metadata}</div>}
    </div>
    {actions}
  </header>;
}
