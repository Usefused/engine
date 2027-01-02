import { type ComponentType } from "react";
import { Link } from "@remix-run/react";
import { Layers3, Plus, type LucideProps } from "lucide-react";
import { catalogueActionClassName } from "~/components/layout/CataloguePageHeader";
import { useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import { hasWorkspacePermission } from "~/lib/current-actor-access";
import type { AppCreationMode } from "~/lib/app-builder-contract";
import { serviceAppHref, type ServiceAppSource } from "~/lib/service-app-launch";

export type CreateAppOption = {
  mode: AppCreationMode;
  label: string;
  description: string;
  to: string;
  icon: ComponentType<LucideProps>;
};

type CreateAppMenuProps = {
  className?: string;
  appearance?: "primary" | "catalogue";
  align?: "end" | "center";
  service?: ServiceAppSource;
};

export const CREATE_APP_OPTIONS: CreateAppOption[] = [
  { mode: "unified_app", label: "Fused App", description: "Compose approved services into reusable functions", to: "/integrations/unified-apps/new", icon: Layers3 },
];

/** Renders a direct Fused App creation button gated by workspace app creation authority. */
export function CreateAppMenu({ className = "", appearance = "primary", service }: CreateAppMenuProps) {
  const { access } = useCurrentActorAccess();
  // Only actors holding app creation permission receive the creation action.
  const option = CREATE_APP_OPTIONS.find((item) => hasWorkspacePermission(access, `app.${item.mode}.create`));
  if (!option) return null;

  // Match catalogue header buttons on list views and primary emphasis on empty states or service pages.
  const buttonClass = appearance === "catalogue"
    ? catalogueActionClassName
    : "inline-flex h-11 w-full shrink-0 items-center justify-center gap-1.5 whitespace-nowrap rounded-lg bg-slate-950 px-3 text-sm font-medium text-white shadow-sm transition-colors hover:bg-slate-800 sm:h-9 sm:w-auto sm:gap-2 sm:px-4";

  return (
    <Link to={serviceAppHref(option.to, service)} className={`${buttonClass} ${className}`.trim()}>
      {/* Keep compact mobile labels readable while showing the plus icon whenever space permits. */}
      <Plus className={`h-4 w-4 shrink-0 ${service ? "hidden sm:block" : ""}`} aria-hidden="true" />
      {service ? "Use in App" : "Create App"}
    </Link>
  );
}
