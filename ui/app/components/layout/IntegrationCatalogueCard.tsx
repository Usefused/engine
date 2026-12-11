import type { ReactNode } from "react";
import { Link } from "@remix-run/react";
import { openServiceLink } from "~/lib/service-navigation";
import { stripMarkdown, truncateWords } from "~/lib/format";

/** Keep service and agent catalogues on the same responsive grid. */
export function IntegrationCatalogueGrid({ children }: { children: ReactNode }) {
  return <div className="grid grid-cols-1 items-start gap-4 md:grid-cols-2 xl:grid-cols-3">{children}</div>;
}

/** Share native detail navigation, hit areas, identity layout, and action placement across integration kinds. */
export function IntegrationCatalogueCard({ href, title, icon, identity, badges, children, footer }: {
  href: string;
  title: string;
  icon: ReactNode;
  identity?: ReactNode;
  badges?: ReactNode;
  children?: ReactNode;
  footer?: ReactNode;
}) {
  return <article className="group relative flex cursor-pointer flex-col overflow-hidden rounded-2xl border border-slate-200/90 bg-white p-5 shadow-sm transition-[border-color,box-shadow] duration-200 hover:border-black hover:shadow-lg hover:shadow-slate-200/70">
    {/* Preserve the service catalogue's authenticated detail-tab behavior and native modified clicks. */}
    <Link to={href} target="_blank" rel="noopener noreferrer" onClick={/** Open the exact stable destination without selecting an inline panel. */ event => openServiceLink(event, href)} className="absolute inset-0 z-10 cursor-pointer rounded-2xl focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-blue-600">
      <span className="sr-only">{title}</span>
    </Link>
    <div className="pointer-events-none">
      <div className="flex items-start justify-between gap-3">
        <div className="flex min-w-0 items-center gap-3">
          {icon}
          <div className="min-w-0"><h3 className="truncate text-sm font-semibold text-slate-900 group-hover:text-blue-700">{title}</h3>{identity}</div>
        </div>
        {/* Cards without badges must not reserve empty header space. */}
        {badges && <div className="flex shrink-0 items-center gap-1.5">{badges}</div>}
      </div>
      {children}
    </div>
    {/* Only actionable catalogue cards need a footer; its controls retain their own hit targets. */}
    {footer && <div className="pointer-events-none mt-5 flex justify-end border-t border-slate-100 pt-4">{footer}</div>}
  </article>;
}

/** Preview provider-authored prose consistently while retaining the complete text on the detail page. */
export function IntegrationDescription({ description }: { description?: string }) {
  const content = description?.trim();
  // Missing descriptions must not invent catalogue copy.
  if (!content) return null;
  const excerpt = truncateWords(stripMarkdown(content), 30);
  return <p className="mt-4 whitespace-pre-wrap break-words text-sm leading-6 text-slate-600">{excerpt}</p>;
}
