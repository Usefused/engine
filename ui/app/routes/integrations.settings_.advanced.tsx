import { Link, type MetaFunction } from "@remix-run/react";
import { Bot, KeyRound } from "lucide-react";
import { useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import { SettingsLayout } from "~/components/settings/SettingsLayout";
import { hasWorkspacePermission } from "~/lib/current-actor-access";

/** Label the administrative settings destination in browser navigation. */
export const meta: MetaFunction = () => [{ title: "Advanced settings - Fused" }];

/** Keep advanced administration in the shared settings shell without widening access. */
export default function AdvancedSettingsPage() {
  const { access } = useCurrentActorAccess();
  const canReadOAuth = hasWorkspacePermission(access, "access.read");
  const canReadAgents = hasWorkspacePermission(access, "agent.read");
  return <SettingsLayout activeSection="advanced">
    {/* Surface each administrative section only to actors holding its dedicated read permission. */}
    {!canReadOAuth && !canReadAgents && (
      <p className="rounded-xl border border-slate-200 bg-white p-5 text-sm text-slate-500">
        You do not have permission to view advanced settings.
      </p>
    )}
    <div className="space-y-4">
      {canReadOAuth && (
        <Link to="/integrations/settings/oauth-clients" className="flex items-start gap-3 rounded-xl border border-slate-200 bg-white p-5 shadow-sm hover:border-slate-300 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-blue-500">
          <KeyRound className="mt-0.5 h-5 w-5 shrink-0 text-slate-500" aria-hidden="true" />
          <span><span className="block font-semibold text-slate-900">OAuth Clients</span><span className="mt-1 block text-sm leading-6 text-slate-500">Register applications allowed to request access through Fused OAuth. Each user reviews their grants in Authorized Apps.</span></span>
        </Link>
      )}
      {canReadAgents && (
        <Link to="/integrations/agents" className="flex items-start gap-3 rounded-xl border border-slate-200 bg-white p-5 shadow-sm hover:border-slate-300 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-blue-500">
          <Bot className="mt-0.5 h-5 w-5 shrink-0 text-slate-500" aria-hidden="true" />
          <span><span className="block font-semibold text-slate-900">Agents</span><span className="mt-1 block text-sm leading-6 text-slate-500">Manage A2A agent caller grants, required agents, and deployment tokens.</span></span>
        </Link>
      )}
    </div>
  </SettingsLayout>;
}
