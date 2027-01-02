import type { ReactNode } from "react";
import { useSearchParams } from "@remix-run/react";
import { Settings } from "lucide-react";
import { useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import { CataloguePageHeader } from "~/components/layout/CataloguePageHeader";
import { SectionTabs, type SectionTab } from "~/components/layout/SectionTabs";
import { hasWorkspacePermission } from "~/lib/current-actor-access";

const ACCOUNT_SECTIONS = [
  { id: "general", label: "General" },
  { id: "connections", label: "Connections" },
  { id: "billing", label: "Billing" },
];

/** Resolves the active account settings section, defaulting unknown query values to general. */
export function settingsSection(requested: string | null) {
  return ACCOUNT_SECTIONS.find(/** Match only supported account sections. */ (tab) => tab.id === requested)?.id ?? "general";
}

/** Shares the settings header and simplified tab navigation across account settings and OAuth clients. */
export function SettingsLayout({ activeSection, children }: { activeSection: string; children: ReactNode }) {
  const { access } = useCurrentActorAccess();
  const [searchParams] = useSearchParams();
  const tabs: SectionTab[] = [];
  // Access-only administrators see OAuth Clients without links to account settings they cannot read.
  if (hasWorkspacePermission(access, "account.read")) {
    // Absolute destinations work from nested settings routes and preserve unrelated query parameters.
    for (const { id, label } of ACCOUNT_SECTIONS) {
      const params = new URLSearchParams(searchParams);
      params.set("tab", id);
      tabs.push({
        label,
        to: `/integrations/settings?${params.toString()}`,
        // Account sections share a pathname, so selection follows the resolved query section.
        isActive: () => activeSection === id,
      });
    }
  }
  // Surface OAuth Clients directly as a settings tab behind workspace access.read.
  if (hasWorkspacePermission(access, "access.read")) {
    tabs.push({
      label: "OAuth Clients",
      to: "/integrations/settings/oauth-clients",
      // Highlight the OAuth Clients tab when its dedicated route is active.
      isActive: () => activeSection === "oauth-clients",
    });
  }
  return (
    <div className="min-w-0 w-full space-y-6">
      <CataloguePageHeader title="Settings" icon={Settings} description="Manage your Engine, connections, billing, and OAuth clients." />
      <SectionTabs label="Settings sections" variant="segmented" tabs={tabs} />
      {children}
    </div>
  );
}
