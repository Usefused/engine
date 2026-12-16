import type { ReactNode } from "react";

export type SelectionCheckboxProps = {
  checked: boolean;
  disabled: boolean;
  onChange: (checked: boolean) => void;
  label?: string;
};

/** Render the same native checkbox inside an operation row or beside a separate disclosure button. */
export function SelectionCheckbox({ checked, disabled, onChange, label }: SelectionCheckboxProps) {
  return <input type="checkbox" aria-label={label} checked={checked} disabled={disabled}
    onChange={/** Explicit checkbox events alone change scope. */ event => onChange(event.target.checked)}
    className="h-4 w-4 shrink-0 cursor-pointer rounded border-slate-300 accent-[var(--brand-violet)] focus-visible:outline-[var(--brand-violet)] disabled:cursor-not-allowed disabled:opacity-50" />;
}

/** Keep operation and whole-agent choices on the same accessible selection row without conflating their scope. */
export function SelectionCheckboxRow({ children, ...checkbox }: SelectionCheckboxProps & { children: ReactNode }) {
  // Selected scope uses the existing operation-row highlight for every capability kind.
  const emphasis = checkbox.checked ? "bg-blue-50/40" : "hover:bg-slate-50";
  return <label className={`flex cursor-pointer items-start gap-3 p-3 transition-colors ${emphasis}`}>
    <span className="mt-1 flex"><SelectionCheckbox {...checkbox} /></span>
    <div className="min-w-0 flex-1">{children}</div>
  </label>;
}
