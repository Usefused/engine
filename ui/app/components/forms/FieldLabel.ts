import { createElement, type ReactNode } from "react";

interface FieldLabelProps {
  children?: ReactNode;
  required?: boolean;
}

/** Marks required fields quietly while reserving equal label height for optional fields. */
export function FieldLabel({ children, required = false }: FieldLabelProps) {
  // Keep the marker beside its label instead of at the far edge of a wide input.
  return createElement("span", { className: "flex min-h-7 min-w-0 items-center gap-1" },
    createElement("span", { className: "min-w-0 break-words" }, children),
    // Native required or aria-required on the control supplies accessibility semantics without duplicating its name.
    required ? createElement("span", { "aria-hidden": true, title: "Required", className: "shrink-0 text-sm font-semibold text-red-600" }, "*") : null,
  );
}
