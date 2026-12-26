import { useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import { hasWorkspacePermission } from "~/lib/current-actor-access";
import { SectionTabs } from "~/components/layout/SectionTabs";

/** Group service and Bridge catalogues under their existing workspace visibility boundaries. */
export function IntegrationSourceTabs() {
  const { access } = useCurrentActorAccess();
  // Local installations remain discoverable only to workspace Bridge readers.
  const bridgeTabs = hasWorkspacePermission(access, "bridge.read")
    ? [{ label: "Bridges", to: "/integrations/bridges" }]
    : [];
  // Registered agents live inside each Service's Agent tab; operational grants/tokens live under Settings -> Advanced.
  return <SectionTabs label="Integration sources" variant="segmented" tabs={[
    {
      label: "Services",
      to: "/integrations",
      // The parent URL must not select Services while the Bridge catalogue is open.
      isActive: (pathname) => pathname === "/integrations",
    },
    ...bridgeTabs,
  ]} />;
}
