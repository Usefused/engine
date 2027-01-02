import { type ReactNode, useEffect, useRef, useState } from "react";
import { ChevronDown, Database, KeyRound, Lock, Plus } from "lucide-react";
import { type BucketEntryKind } from "~/lib/buckets";

type BucketAddDropdownProps = {
  disabled?: boolean;
  onSelect: (kind: BucketEntryKind) => void;
  allowedKinds: BucketEntryKind[];
};

/** Keeps entry creation secondary to creating a bucket while offering only authorized entry kinds. */
export function BucketAddDropdown({ disabled, onSelect, allowedKinds }: BucketAddDropdownProps) {
  const [open, setOpen] = useState(false);
  const rootRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    const closeOnOutsideClick = (event: MouseEvent) => {
      if (!rootRef.current?.contains(event.target as Node)) {
        setOpen(false);
      }
    };
    document.addEventListener("mousedown", closeOnOutsideClick);
    return () => document.removeEventListener("mousedown", closeOnOutsideClick);
  }, []);

  const choose = (kind: BucketEntryKind) => {
    setOpen(false);
    onSelect(kind);
  };

  return (
    <div className="relative" ref={rootRef}>
      <button
        type="button"
        disabled={disabled}
        onClick={() => setOpen((value) => !value)}
        className="inline-flex items-center gap-2 rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50"
      >
        <Plus className="w-4 h-4" />
        Add
        <ChevronDown className="w-4 h-4" />
      </button>
      {open && (
        <div className="absolute right-0 top-full z-20 mt-2 w-44 rounded-lg border border-slate-200 bg-white p-1 shadow-lg">
          {/* "secret" is a per-service auth credential, so it's labeled "Service Auth" to distinguish it from the generic, service-independent kind below. */}
          {allowedKinds.includes("secret") && <MenuItem icon={<KeyRound className="w-4 h-4" />} label="Service Auth" onClick={() => choose("secret")} />}
          {/* Bucket secrets are generic, service-independent credentials (no service selector); labeled plain "Secret" since it's the simpler/default case. */}
          {allowedKinds.includes("bucket_secret") && <MenuItem icon={<Lock className="w-4 h-4" />} label="Secret" onClick={() => choose("bucket_secret")} />}
          {allowedKinds.includes("value") && <MenuItem icon={<Database className="w-4 h-4" />} label="Value" onClick={() => choose("value")} />}
        </div>
      )}
    </div>
  );
}

function MenuItem({ icon, label, onClick }: { icon: ReactNode; label: string; onClick: () => void }) {
  return (
    <button
      type="button"
      onClick={onClick}
      className="flex w-full items-center gap-2 rounded-md px-3 py-2 text-left text-sm font-medium text-slate-700 hover:bg-slate-50"
    >
      <span className="text-slate-400">{icon}</span>
      {label}
    </button>
  );
}
