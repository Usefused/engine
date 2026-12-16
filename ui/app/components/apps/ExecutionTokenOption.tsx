/** Makes initial token issuance an explicit creation choice shared by every app adapter. */
export function ExecutionTokenOption({ checked, disabled, onChange, inline = false }: { inline?: boolean; checked: boolean; disabled?: boolean; onChange: (checked: boolean) => void }) {
  // Grouped settings already have a separator. Standalone editors retain their bordered option.
  const surface = inline ? "" : "rounded-lg border border-slate-200 bg-slate-50 p-3";
  return <label className={`flex cursor-pointer items-start gap-2.5 ${surface}`}>
    <input type="checkbox" checked={checked} disabled={disabled} onChange={/** Issuance remains an explicit preference of the new app. */ (event) => onChange(event.target.checked)} className="mt-0.5 h-4 w-4 shrink-0 accent-[var(--brand-violet)]" />
    <span><span className="block text-sm font-medium text-slate-900">Generate execution token</span><span className="mt-0.5 block text-xs font-normal leading-4 text-slate-500">You can also create a token later.</span></span>
  </label>;
}
