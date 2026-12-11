import { useState, type ReactNode } from "react";
import { NestedActivityTabs } from "~/components/activity/NestedActivityTabs";

type IntegrationKind = "services" | "agents";

/** Keep both integration selectors in the same creation column and preserve their state across tab switches. */
export function AppIntegrationPicker({ services, agents, serviceCount, agentCount }: {
  services: ReactNode;
  agents?: ReactNode;
  serviceCount: number;
  agentCount: number;
}) {
  // Existing agent-only scope opens where it can be reviewed immediately.
  const [active, setActive] = useState<IntegrationKind>(agentCount > 0 && serviceCount === 0 ? "agents" : "services");
  // Losing agent-catalogue visibility must leave ordinary service selection reachable.
  const current = agents ? active : "services";
  return <section aria-label="App integrations" className="min-w-0 space-y-4">
    {/* Reuse the dashboard's subordinate tabs below the Describe/Select manually choice. */}
    {agents && <NestedActivityTabs<IntegrationKind> active={current} ariaLabel="Integration type" onChange={setActive} options={[
      { value: "services", label: "Services", badge: serviceCount },
      { value: "agents", label: "Agents", badge: agentCount },
    ]} />}
    <div hidden={current !== "services"}>{services}</div>
    {/* Keep the picker mounted so browsing, search, and expansion survive switching integration types. */}
    {agents && <div hidden={current !== "agents"}>{agents}</div>}
  </section>;
}
