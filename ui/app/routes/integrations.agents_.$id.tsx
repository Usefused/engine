import { Link, useParams, type MetaFunction } from "@remix-run/react";
import { WorkspacePermissionGate } from "~/components/access/CurrentActorAccess";
import { AgentDetailsPage } from "~/components/agents/AgentDetailsPage";

/** Direct agent links must have their own page identity before registration data loads. */
export const meta: MetaFunction = () => [{ title: "Agent details - Fused" }];

/** Give agents the same independent detail-route and read boundary as other integration sources. */
export default function AgentDetailsRoute() {
  const { id } = useParams();
  // Missing identity must never issue an unscoped management request.
  if (!id) return <Link to="/integrations/agents">Back to agents</Link>;
  return <WorkspacePermissionGate permission="agent.read" area="registered agents">
    <AgentDetailsPage key={id} agentID={id} />
  </WorkspacePermissionGate>;
}
