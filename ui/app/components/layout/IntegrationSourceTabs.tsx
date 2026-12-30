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
  // A2A Agent Cards live inside each Service's Agent tab; operational grants and tokens live under Grants.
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
