import { createElement, type ReactNode } from "react";

interface FieldLabelProps {
  children?: ReactNode;
  required?: boolean;
}

/** Share one required marker across forms and metadata, retaining spoken meaning outside native controls. */
export function RequiredIndicator({ required = true, accessible = false, onDark = false }: { required?: boolean; accessible?: boolean; onDark?: boolean }) {
  // Optional controls keep their existing labels without a misleading mandatory marker.
  if (!required) return null;
  // Dark schema panels need a lighter red; form controls already announce their native required state.
  return createElement("span", { title: "Required", className: `inline-flex shrink-0 font-semibold ${onDark ? "text-red-400" : "text-red-600"}` },
    createElement("span", { "aria-hidden": true }, "*"),
    // Read-only metadata has no associated input to convey the requirement to assistive technology.
    accessible ? createElement("span", { className: "sr-only" }, "Required") : null,
  );
}

/** Marks required fields quietly while reserving equal label height for optional fields. */
export function FieldLabel({ children, required = false }: FieldLabelProps) {
  // Keep the marker beside its label instead of at the far edge of a wide input.
  return createElement("span", { className: "flex min-h-7 min-w-0 items-center gap-1" },
    createElement("span", { className: "min-w-0 break-words" }, children),
    // Native required or aria-required on the control supplies accessibility semantics without duplicating its name.
    createElement(RequiredIndicator, { required }),
  );
}
