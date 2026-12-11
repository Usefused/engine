import type { ReactNode } from "react";

/** Keep operation and whole-agent choices on the same accessible selection row without conflating their scope. */
export function SelectionCheckboxRow({ checked, disabled, onChange, label, children }: {
  checked: boolean;
  disabled: boolean;
  onChange: (checked: boolean) => void;
  label?: string;
  children: ReactNode;
}) {
  // Selected scope uses the existing operation-row highlight for every capability kind.
  const emphasis = checked ? "bg-blue-50/40" : "hover:bg-slate-50";
  return <label className={`flex cursor-pointer items-start gap-3 p-3 transition-colors ${emphasis}`}>
    <input type="checkbox" aria-label={label} checked={checked} disabled={disabled} onChange={/** Only explicit checkbox changes update the reviewed draft. */ event => onChange(event.target.checked)} className="mt-1 h-4 w-4 flex-shrink-0 cursor-pointer rounded border-slate-300 text-blue-600 focus:ring-blue-500 disabled:cursor-not-allowed disabled:opacity-50" />
    <div className="min-w-0 flex-1">{children}</div>
  </label>;
}
