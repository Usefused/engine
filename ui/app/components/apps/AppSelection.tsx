import { useId, type FormEvent, type ReactNode } from "react";
import { Bot, ChevronDown, ChevronRight, Filter, Loader2, Plus, Search, X } from "lucide-react";
import { ServiceIcon } from "~/components/ServiceIcon";
import { SelectionCheckbox, type SelectionCheckboxProps } from "~/components/SelectionCheckboxRow";

/** Keep catalogue identities, selection feedback and disclosure controls aligned for both integration types. */
export function AppSelectionCard({ name, reference, iconURL, checkbox, selectedCount, expanded, loading = false, onExpand, children }: {
  name: string;
  reference: string;
  iconURL?: string | null;
  checkbox?: SelectionCheckboxProps;
  selectedCount: number;
  expanded: boolean;
  loading?: boolean;
  onExpand: () => void;
  children: ReactNode;
}) {
  const contentID = useId();
  // A selected deployment stays visible alongside the other results without rearranging the list.
  const rowStyle = selectedCount > 0 ? "bg-violet-50/70" : "hover:bg-slate-50";
  return <div className="min-w-0">
    <div className={`flex items-center gap-1 px-3 transition-colors ${rowStyle}`}>
      <button type="button" aria-expanded={expanded} aria-controls={contentID} onClick={onExpand}
        className="flex min-w-0 flex-1 items-center gap-3 rounded-lg px-1 py-3.5 text-left focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-violet-500">
        {/* Whole-agent rows have their own checkbox. Service disclosure opens the individual operation choices. */}
        {checkbox
          ? <span className="flex h-10 w-10 shrink-0 items-center justify-center rounded-lg bg-[var(--brand-violet-tint)] text-[var(--brand-violet-hover)]"><Bot aria-hidden="true" className="h-5 w-5" /></span>
          : <span aria-hidden="true"><ServiceIcon name={name} iconURL={iconURL} /></span>}
        <span className="min-w-0 flex-1">
          <span className="block truncate text-sm font-semibold text-slate-900" title={name}>{name}</span>
          <span className="mt-0.5 block truncate text-xs text-slate-500" title={reference}>{reference}</span>
        </span>
        {/* Operation counts clarify partial service selections. The agent checkbox already shows its full state. */}
        {!checkbox && selectedCount > 0 && <span className="shrink-0 rounded-md bg-[var(--brand-violet-tint)] px-2 py-1 text-xs font-medium text-[var(--brand-violet-hover)]">{selectedCount} selected</span>}
        {/* Keep the disclosure and selection independent for keyboard and pointer users. */}
        {expanded ? <ChevronDown className="h-4 w-4 shrink-0 text-slate-500" aria-hidden="true" /> : <ChevronRight className="h-4 w-4 shrink-0 text-slate-500" aria-hidden="true" />}
      </button>
      {/* The generous label target permits selecting an entire deployment in one click. */}
      {checkbox && <label className="flex h-10 w-10 shrink-0 cursor-pointer items-center justify-center rounded-lg hover:bg-violet-100/60">
        <SelectionCheckbox {...checkbox} />
      </label>}
    </div>
    <div id={contentID} hidden={!expanded} className="max-h-[500px] min-w-0 overflow-x-hidden overflow-y-auto border-t border-slate-100 bg-slate-50/60">
      {/* Only mount expanded contracts, and withhold stale choices until the version is available. */}
      {expanded && (loading ? <div role="status" className="flex items-center justify-center gap-2 py-6 text-sm text-slate-500"><Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" />Loading…</div> : children)}
    </div>
  </div>;
}

/** Keep filtering explicit so selecting an item never collapses the rest of the catalogue. */
export function AppSelectionHeader({ kind, selectedCount, browsing, onBrowse, disabled = false, children }: {
  kind: "services" | "agents";
  selectedCount: number;
  browsing: boolean;
  onBrowse: (browsing: boolean) => void;
  disabled?: boolean;
  children: ReactNode;
}) {
  return <div className="flex min-h-16 items-center justify-between gap-2 border-b border-slate-100 p-3">
    {/* The active tab already names the list. Only the filtered view needs a heading. */}
    {browsing ? children : <h3 className="pl-1 text-sm font-medium text-slate-700">Selected {kind}</h3>}
    {/* With nothing selected, search can use the whole row. */}
    {selectedCount > 0 && <button type="button" disabled={disabled}
      onClick={/** Scope remains unchanged when switching between review and search. */ () => onBrowse(!browsing)}
      className="inline-flex h-10 shrink-0 items-center gap-1.5 rounded-lg border border-slate-200 px-3 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50">
      {/* Review offers a direct route back to the full catalogue. */}
      {browsing ? <><Filter className="h-3.5 w-3.5" aria-hidden="true" />Selected</> : <><Plus className="h-3.5 w-3.5" aria-hidden="true" />Add {kind}</>}
    </button>}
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
  return <form onSubmit={onSearch} className="relative min-w-0 flex-1" toolname={toolName} tooldescription={toolDescription}>
    <button data-track={trackingName} type="submit" disabled={searching || disabled} className="absolute left-3 top-1/2 -translate-y-1/2 cursor-pointer text-slate-400 hover:text-slate-600 disabled:opacity-50" title={label}>
      {/* Progress replaces the icon without moving the input or clear action. */}
      {searching ? <Loader2 className="h-4 w-4 animate-spin" aria-hidden="true" /> : <Search className="h-4 w-4" aria-hidden="true" />}
    </button>
    <input type="text" aria-label={label} placeholder={placeholder} value={query} disabled={disabled} onChange={/** Search edits never mutate the selected capabilities. */ event => onChange(event.target.value)} className="h-10 w-full rounded-lg border border-slate-200 bg-slate-50/70 pl-9 pr-9 text-sm placeholder:text-slate-500 focus:border-[var(--brand-violet)] focus:bg-white focus:outline-none focus:ring-2 focus:ring-violet-100" />
    {/* Clearing is offered only for an active filter and retains all parent-owned selections. */}
    {query && <button data-track={clearTrackingName} type="button" disabled={disabled} onClick={onClear} className="absolute right-3 top-1/2 -translate-y-1/2 cursor-pointer text-slate-400 hover:text-slate-600" title="Clear search"><X className="h-4 w-4" aria-hidden="true" /></button>}
  </form>;
}
