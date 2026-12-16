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
  return <section aria-label="App integrations" className="min-w-0 overflow-hidden rounded-xl border border-slate-200 bg-white shadow-sm">
    {/* Reuse dashboard tabs for authorized catalogues and keep the header aligned with setup in service-only workspaces. */}
    {agents ? <div className="px-4 pt-5"><NestedActivityTabs<IntegrationKind> active={current} ariaLabel="Integration type" onChange={setActive} options={[
      { value: "services", label: "Services", badge: serviceCount },
      { value: "agents", label: "Agents", badge: agentCount },
    ]} /></div> : <h2 className="border-b border-slate-200 px-4 py-4 text-sm font-semibold text-slate-900">Services</h2>}
    <div hidden={current !== "services"}>{services}</div>
    {/* Keep the picker mounted so browsing, search, and expansion survive switching integration types. */}
    {agents && <div hidden={current !== "agents"}>{agents}</div>}
  </section>;
}
