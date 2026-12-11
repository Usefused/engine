import { useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import { hasWorkspacePermission } from "~/lib/current-actor-access";
import { SectionTabs } from "~/components/layout/SectionTabs";

/** Group service, agent, and Bridge catalogues under their existing workspace visibility boundaries. */
export function IntegrationSourceTabs() {
  const { access } = useCurrentActorAccess();
  // Local installations remain discoverable only to workspace Bridge readers.
  const bridgeTabs = hasWorkspacePermission(access, "bridge.read")
    ? [{ label: "Bridges", to: "/integrations/bridges" }]
    : [];
  // Private agent cards require their own catalogue-read permission.
  const agentTabs = hasWorkspacePermission(access,"agent.read") ? [{label:"Agents",to:"/integrations/agents"}] : [];
  return <SectionTabs label="Integration sources" variant="segmented" tabs={[
    {
      label: "Services",
      to: "/integrations",
      // The parent URL must not select Services while the Bridge catalogue is open.
      isActive: (pathname) => pathname === "/integrations",
    },
    ...bridgeTabs,
    ...agentTabs,
  ]} />;
}
