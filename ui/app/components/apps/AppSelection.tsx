import { useId, type FormEvent, type ReactNode } from "react";
import { ChevronDown, ChevronRight, Loader2, Search, X } from "lucide-react";

/** Keep service and agent disclosure cards on one identity, selection-count, and content layout. */
export function AppSelectionCard({ name, reference, selectedCount, expanded, loading = false, onExpand, children }: {
  name: string;
  reference: string;
  selectedCount: number;
  expanded: boolean;
  loading?: boolean;
  onExpand: () => void;
  children: ReactNode;
}) {
  const contentID = useId();
  // Expanded cards share their lower border with the capability selector.
  const roundedClass = expanded ? "rounded-t-xl" : "rounded-xl";
  return <div className="min-w-0 overflow-hidden rounded-xl border border-slate-200 bg-white shadow-sm transition-shadow hover:shadow-md">
    <button type="button" aria-expanded={expanded} aria-controls={contentID} onClick={onExpand} className={`flex w-full items-center justify-between gap-3 p-4 text-left transition-colors hover:bg-slate-50 ${roundedClass}`}>
      <span className="min-w-0 flex-1">
        <span className="flex flex-wrap items-center gap-2 font-semibold text-slate-900">
          <span className="truncate">{name}</span>
          {/* Only selected scope gets a badge; catalogue availability never implies selection. */}
          {selectedCount > 0 && <span className="rounded bg-slate-100 px-1.5 py-0.5 text-[10px] font-medium text-slate-500">{selectedCount} selected</span>}
        </span>
        <span className="mt-1 block truncate text-sm text-slate-500">{reference}</span>
      </span>
      {/* One keyboard-accessible disclosure owns the same bounded content panel for every integration kind. */}
      {expanded ? <ChevronDown className="h-4 w-4 shrink-0 text-slate-400" aria-hidden="true" /> : <ChevronRight className="h-4 w-4 shrink-0 text-slate-400" aria-hidden="true" />}
    </button>
    {/* Collapsing removes hidden capability controls from keyboard navigation without changing parent-owned selections. */}
    {expanded && <div id={contentID} className="max-h-[500px] min-w-0 overflow-x-hidden overflow-y-auto border-t border-slate-100 bg-slate-50/50">
      {/* A pending contract cannot expose stale selectable capabilities. */}
      {loading ? <div role="status" className="flex items-center justify-center gap-2 py-6 text-slate-400"><Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" /><span className="text-sm">Loading…</span></div> : children}
    </div>}
  </div>;
}

/** Give catalogue browsing and selected-scope review one shared heading and add/done control. */
export function AppSelectionHeader({ kind, selectedCount, browsing, onBrowse, disabled = false }: {
  kind: "services" | "agents";
  selectedCount: number;
  browsing: boolean;
  onBrowse: (browsing: boolean) => void;
  disabled?: boolean;
}) {
  return <div className="mb-4 flex items-center justify-between gap-3">
    {/* Review counts selected integrations, never all available catalogue entries. */}
    <h3 className="text-sm font-semibold text-slate-900">{browsing ? `Choose ${kind}` : `Selected ${kind} (${selectedCount})`}</h3>
    {/* Empty selections already show their catalogue, so they need no second discovery action. */}
    {selectedCount > 0 && <button type="button" disabled={disabled} onClick={/** Switching views must preserve the draft scope. */ () => onBrowse(!browsing)} className="rounded-lg border border-slate-200 bg-white px-3 py-2 text-sm font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50">{browsing ? "Done selecting" : `Add ${kind}`}</button>}
  </div>;
}

/** Share the search control while each integration kind retains ownership of its search transport. */
export function AppSelectionSearch({ query, onChange, onSearch, onClear, searching = false, disabled = false, label, placeholder, trackingName, clearTrackingName, toolName, toolDescription }: {
  query: string;
  onChange: (query: string) => void;
  onSearch: (event: FormEvent<HTMLFormElement>) => void;
  onClear: () => void;
  searching?: boolean;
  disabled?: boolean;
  label: string;
  placeholder: string;
  trackingName?: string;
  clearTrackingName?: string;
  toolName?: string;
  toolDescription?: string;
}) {
  return <form onSubmit={onSearch} className="relative mb-4 w-full" toolname={toolName} tooldescription={toolDescription}>
    <button data-track={trackingName} type="submit" disabled={searching || disabled} className="absolute left-3 top-1/2 -translate-y-1/2 cursor-pointer text-slate-400 hover:text-slate-600 disabled:opacity-50" title={label}>
      {/* Progress replaces the icon without moving the input or clear action. */}
      {searching ? <Loader2 className="h-5 w-5 animate-spin" aria-hidden="true" /> : <Search className="h-5 w-5" aria-hidden="true" />}
    </button>
    <input type="text" aria-label={label} placeholder={placeholder} value={query} disabled={disabled} onChange={/** Search edits never mutate the selected capabilities. */ event => onChange(event.target.value)} className="w-full rounded-xl border border-slate-200 bg-white py-3 pl-10 pr-10 text-sm shadow-sm transition-all focus:border-blue-500 focus:outline-none focus:ring-2 focus:ring-blue-500/20" />
    {/* Clearing is offered only for an active filter and retains all parent-owned selections. */}
    {query && <button data-track={clearTrackingName} type="button" disabled={disabled} onClick={onClear} className="absolute right-3 top-1/2 -translate-y-1/2 cursor-pointer text-slate-400 hover:text-slate-600" title="Clear search"><X className="h-5 w-5" aria-hidden="true" /></button>}
  </form>;
}
