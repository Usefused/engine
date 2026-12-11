import { useEffect, useState } from "react";
import { Link } from "@remix-run/react";
import { RefreshCw } from "lucide-react";
import { api, type RegisteredAgent, type AgentGrant, type AgentTokenMetadata } from "~/lib/api";
import { useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import { hasWorkspacePermission } from "~/lib/current-actor-access";
import { Select } from "~/components/forms/Select";
import { FieldLabel } from "~/components/forms/FieldLabel";
import { SettingsDisclosureCard } from "~/components/settings/SettingsDisclosureCard";
import { useToast } from "~/components/Toast";
import { AgentCardForm } from "~/components/agents/AgentCardForm";
import { PageBackLink } from "~/components/layout/PageBackLink";
import { IntegrationDetailHeader } from "~/components/integration-details/IntegrationDetailHeader";
import { ServiceCatalogHeader } from "~/components/integration-details/ServiceCatalogHeader";
import { ServiceIcon } from "~/components/ServiceIcon";
import { catalogueSecondaryActionClassName } from "~/components/layout/CataloguePageHeader";

const field = "mt-1 min-h-11 w-full rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm";
const button = catalogueSecondaryActionClassName;
type CallerApp = { app_family_id: string; name: string; kind: string; version: string };

/** Bind registration management to a directly addressable agent page, like service details. */
export function AgentDetailsPage({ agentID }: { agentID: string }) {
  const toast = useToast();
  const { access } = useCurrentActorAccess();
  const canManage = hasWorkspacePermission(access, "agent.manage");
  const canGrant = hasWorkspacePermission(access, "access.manage");
  const [agents, setAgents] = useState<RegisteredAgent[]>([]);
  const [apps, setApps] = useState<CallerApp[]>([]);
  const [current, setCurrent] = useState<RegisteredAgent | null>(null);
  const [grants, setGrants] = useState<AgentGrant[]>([]);
  const [tokens, setTokens] = useState<AgentTokenMetadata[]>([]);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [loaded, setLoaded] = useState(false);
  const [revision, setRevision] = useState(0);
  const [callerKind, setCallerKind] = useState<"agent" | "app">("agent");
  const [callerID, setCallerID] = useState("");
  const [issued, setIssued] = useState<{
    token: string;
    metadata: { id: string; expires_at: string };
  } | null>(null);
  useEffect(
    /** Ignore late catalogue responses after navigation or refresh. */ () => {
      let active = true;
      setLoaded(false);
      setError("");
      Promise.all([api.agents.get(agentID), api.agents.list()])
        .then(
          /** Publish only the latest requested snapshot. */ ([registration, values]) => {
            // Navigation invalidates ownership of both the registration and its relationship labels.
            if (active) {
              setCurrent(registration);
              setAgents(values);
              setLoaded(true);
            }
          }
        )
        .catch(
          /** Distinguish failed reads from an empty registry. */ () => {
            // An unavailable detail record removes its actions instead of retaining stale authority.
            if (active) {
              setCurrent(null);
              setError("Unable to load this agent. It may be unavailable or you may no longer have access.");
              setLoaded(true);
            }
          }
        );
      return /** Dispose pending state updates when the request is no longer owned. */ () => {
        active = false;
      };
    },
    [agentID, revision]
  );
  useEffect(
    /** Reload directed relationships when the selected target changes. */ () => {
      let active = true;
      setGrants([]);
      setTokens([]);
      // Missing route identity cannot issue collection-level management requests.
      if (!agentID) return;
      api.agents
        .tokens(agentID)
        .then(
          /** Token inventory contains metadata only, never previously issued secrets. */ (
            values
          ) => {
            if (active) setTokens(values);
          }
        )
        .catch(
          /** Rotation errors must remain visible to the current deployment manager. */ () => {
            if (active) setError("Unable to load deployment tokens.");
          }
        );
      api.agents
        .grants(agentID)
        .then(
          /** Prevent an old target's access list from replacing the current one. */ (
            values
          ) => {
            if (active) setGrants(values);
          }
        )
        .catch(
          /** Expose permission or storage failures instead of showing an empty access list. */ () => {
            if (active) setError("Unable to load agent access.");
          }
        );
      return /** Detach this request from the next target selection. */ () => {
        active = false;
      };
    },
    [agentID, revision]
  );
  // A one-time credential must disappear when navigating away from its owning deployment.
  useEffect(
    /** Retain the issued credential through ordinary refresh while clearing it on target changes. */ () => {
      setIssued(null);
    },
    [agentID]
  );
  useEffect(
    /** App catalogue visibility is independent from agent-card visibility. */ () => {
      let active = true;
      // Only access managers need a caller picker for granting app-family access.
      if (!canGrant) return;
      api
        .mcpGraphql<{ apps: { items: CallerApp[] } }>(
          `query { apps(limit:100,offset:0) { items { app_family_id name kind version } } }`
        )
        .then(
          /** Collapse immutable versions into one caller-family choice. */ (
            result
          ) => {
            if (active)
              setApps(
                Array.from(
                  new Map(
                    result.apps.items
                      .filter(
                        /** Only supported consumer families can receive agent grants. */ (
                          item
                        ) => item.kind === "sdk" || item.kind === "mcp"
                      )
                      .map(
                        /** Stable family identity deduplicates SDK/MCP app versions. */ (
                          item
                        ) => [item.app_family_id, item]
                      )
                  ).values()
                )
              );
          }
        )
        .catch(
          /** App permission failures leave agent caller selection available. */ () => {
            if (active) setApps([]);
          }
        );
      return /** Stop stale app catalogue results updating the current view. */ () => {
        active = false;
      };
    },
    [canGrant]
  );

  /** Execute one management mutation and refresh from authoritative state afterwards. */
  async function mutate(action: () => Promise<unknown>, confirmation?: string) {
    // Revocations use the existing console confirmation flow before changing live caller access.
    if (confirmation && !(await toast.confirm(confirmation))) return;
    setBusy(true);
    setError("");
    try {
      await action();
      toast.success("Agent updated.");
      setRevision(
        /** Refresh against the latest mutation counter. */ (value) => value + 1
      );
    } catch (err) {
      // Unknown failures remain bounded without discarding the reviewed registration.
      setError(err instanceof Error ? err.message : "Agent operation failed.");
    } finally {
      setBusy(false);
    }
  }

  /** Revoke a directed caller edge through the existing confirmation flow. */
  async function revokeCaller(grant: AgentGrant) {
    // Navigation can clear the selected target before an asynchronous action begins.
    if (!current) return;
    await mutate(
      /** Preserve the caller namespace and exact target. */ () =>
        api.agents.grant(current.id, grant.caller, false),
      "Revoke this caller's access? New messages and task requests will be denied immediately."
    );
  }

  /** Revoke a runtime credential by metadata ID, independently from registration lifecycle. */
  async function revokeCredential(id: string) {
    // A token action must remain attached to its selected deployment.
    if (!current) return;
    await mutate(
      /** Never resend the token's secret during rotation. */ async () => {
        await api.agents.revokeToken(current.id, id);
        setIssued(null);
      },
      "Revoke this runtime token? Its deployment instance will lose access immediately."
    );
  }

  /** Preserve stable identity while explicitly changing the deployment's runnable state. */
  async function changeLifecycle() {
    // A cleared selection cannot provide an optimistic revision for mutation.
    if (!current) return;
    const active = current.status === "active";
    await mutate(
      /** Apply only the revision displayed in the current card. */ () =>
        api.agents.update(current.id, {
          expected_revision: current.revision,
          status: active ? "disabled" : "active",
        }),
      active
        ? "Disable this agent? Incoming and outgoing calls will be denied until it is enabled again."
        : undefined
    );
  }

  /** Update only the revision loaded from this detail URL; creation belongs to the catalogue. */
  async function save(input: Record<string, unknown>) {
    // Loading and failed reads provide no reviewed revision to update.
    if (!current) return;
    await mutate(
      /** Stable route identity and optimistic revision prevent cross-agent edits. */ () =>
        api.agents.update(current.id, { ...input, expected_revision: current.revision })
    );
  }

  useEffect(/** Give a directly opened agent its own browser title after its card loads. */ () => {
    // A failed read must not reuse another agent's title.
    document.title = current ? `${current.card.name} - Agent - Fused` : "Agent details - Fused";
  }, [current]);

  return <div className="min-w-0 space-y-5 sm:space-y-6">
    <PageBackLink to="/integrations/agents">Back to agents</PageBackLink>
    {/* The exact service header layout owns identity, metadata, and action alignment. */}
    <IntegrationDetailHeader
      title={current?.card.name ?? "Agent details"}
      icon={<ServiceIcon name={current?.card.name ?? "Agent"} />}
      identity={<p className="mt-1 text-sm text-slate-500">{current?.card.description}</p>}
      metadata={current && <><span className="text-sm text-slate-600">{current.environment}</span><span className="rounded-md bg-slate-100 px-2 py-0.5 text-xs text-slate-600">{current.status}</span><span className="text-xs text-slate-500">Card {current.card.version} · Revision {current.revision}</span>{/* Empty ownership metadata must not produce a blank label. */}{current.owner && <span className="text-xs text-slate-500">Owner: {current.owner}</span>}</>}
      actions={<button type="button" className={button} disabled={busy || !loaded} onClick={/** Reload this exact deployment without changing route identity. */ () => setRevision(/** Keep concurrent refreshes monotonic. */ value => value + 1)}><RefreshCw className="h-4 w-4" aria-hidden="true" />Refresh</button>}
    />
    {/* Pending and failed requests must not masquerade as an empty agent card. */}
    {!loaded && <p role="status" className="text-sm text-slate-500">Loading agent…</p>}
    {error && <p role="alert" className="rounded-lg bg-red-50 p-3 text-sm text-red-700">{error}</p>}
    {/* Unavailable identities never render management actions or another agent's details. */}
    {current && <>
              <section className="overflow-hidden rounded-xl border border-slate-200 bg-white shadow-sm">
                <ServiceCatalogHeader title="Capabilities" description="What this agent can do, as described by its Agent Card." />
                <ul className="space-y-3 p-5">
                  {current.card.skills.map(
                    /** Skills remain descriptive rather than permission switches. */ (
                      skill
                    ) => (
                      <li key={skill.id}>
                        <strong className="text-sm">{skill.name}</strong>
                        <p className="text-sm text-slate-600">
                          {skill.description}
                        </p>
                      </li>
                    )
                  )}
                </ul>
              </section>
              <section className="rounded-xl border border-slate-200 bg-white p-5">
                <h2 className="font-semibold">Allowed callers</h2>
                <p className="mt-1 text-sm text-slate-500">
                  These agents and apps can communicate with this agent.
                </p>
                <ul className="mt-3 space-y-2">
                  {grants
                    .filter(
                      /** Show incoming active edges from the shared grant graph. */ (
                        grant
                      ) => grant.target_id === current.id && grant.active
                    )
                    .map(
                      /** Caller kind and stable identity together distinguish principals. */ (
                        grant
                      ) => (
                        <li
                          key={grant.caller.kind + grant.caller.id}
                          className="flex flex-wrap items-center justify-between gap-2 text-sm"
                        >
                          {/* Registered callers link to the same stable detail route as the catalogue. */}
                          {grant.caller.kind === "agent" ? <Link className="font-medium hover:underline" to={`/integrations/agents/${encodeURIComponent(grant.caller.id)}`}>{callerLabel(grant.caller, agents, apps)}</Link> : <span>{callerLabel(grant.caller, agents, apps)}</span>}
                          {/* Revocation remains an explicit access-manager action. */}
                          {canGrant && (
                            <button
                              disabled={busy}
                              className={button}
                              onClick={
                                /** Revoke the exact edge without affecting the caller's other targets. */ () =>
                                  void revokeCaller(grant)
                              }
                            >
                              Revoke
                            </button>
                          )}
                        </li>
                      )
                    )}
                </ul>
                {/* A caller selection requests a directed grant to this exact target. */}
                {canGrant && (
                  <form
                    className="mt-4 flex flex-wrap items-end gap-3"
                    onSubmit={
                      /** Grant only the selected stable principal, never a card name. */ (
                        event
                      ) => {
                        event.preventDefault();
                        void mutate(
                          /** Grant only the explicitly selected caller identity. */ () =>
                            api.agents.grant(
                              current.id,
                              { kind: callerKind, id: callerID },
                              true
                            )
                        );
                      }
                    }
                  >
                    <label className="text-sm">
                      <FieldLabel>Caller type</FieldLabel>
                      <Select
                        className={field}
                        value={callerKind}
                        onChange={
                          /** A type change clears any identity from the previous namespace. */ (
                            event
                          ) => {
                            setCallerKind(
                              event.target.value as "agent" | "app"
                            );
                            setCallerID("");
                          }
                        }
                      >
                        <option value="agent">Registered agent</option>
                        <option value="app">MCP / SDK app</option>
                      </Select>
                    </label>
                    <label className="min-w-48 flex-1 text-sm">
                      <FieldLabel required>Caller</FieldLabel>
                      <Select
                        className={field}
                        required
                        value={callerID}
                        onChange={
                          /** IDs are selected from the authorized management catalogue. */ (
                            event
                          ) => setCallerID(event.target.value)
                        }
                      >
                        <option value="">Select caller</option>
                        {/* The chosen namespace determines the identity type being granted. */}
                        {callerKind === "agent"
                          ? agents.map(
                              /** Display deployment context while submitting stable IDs. */ (
                                item
                              ) => (
                                <option key={item.id} value={item.id}>
                                  {item.card.name} · {item.environment}
                                </option>
                              )
                            )
                          : apps.map(
                              /** Versions of a combined app share this one family grant. */ (
                                item
                              ) => (
                                <option
                                  key={item.app_family_id}
                                  value={item.app_family_id}
                                >
                                  {item.name} · {item.kind}
                                </option>
                              )
                            )}
                      </Select>
                    </label>
                    <button className={button} disabled={busy || !callerID}>
                      Grant access
                    </button>
                  </form>
                )}
              </section>
              <section className="rounded-xl border border-slate-200 bg-white p-5">
                <h2 className="font-semibold">Required agents</h2>
                {/* An empty declaration is distinct from an unavailable dependency. */}
                {current.requires_agents.length === 0 && <p className="mt-2 text-sm text-slate-500">No agent dependencies declared.</p>}
                <ul className="mt-2 space-y-2">
                  {current.requires_agents.map(
                    /** Compare declarations with the one effective directed grant graph. */ (
                      ref
                    ) => {
                      const target = agents.find(
                        /** Resolve the declared deployment without substituting another environment. */ (item) =>
                          item.name === ref.agent &&
                          item.environment === ref.environment
                      );
                      const allowed = grants.some(
                        /** Outgoing access is the same directed edge used at runtime. */ (grant) =>
                          grant.active &&
                          grant.caller.kind === "agent" &&
                          grant.caller.id === current.id &&
                          grant.target_id === target?.id
                      );
                      return (
                        <li
                          className="text-sm"
                          key={ref.environment + ref.agent}
                        >
                          {/* A resolved dependency opens its own first-class details page. */}
                          {target ? <Link className="font-medium hover:underline" to={`/integrations/agents/${encodeURIComponent(target.id)}`}>{target.card.name}</Link> : ref.agent} · {ref.environment} —{" "}
                          {/* Declarations alone never imply runtime authorization. */}
                          {allowed ? "Access granted" : "Pending access"}
                        </li>
                      );
                    }
                  )}
                </ul>
              </section>
              {/* Runtime credential issuance and disablement remain behind registration-management authority. */}
              {canManage && (
                <section className="space-y-3 rounded-xl border border-slate-200 bg-white p-5">
                  <h2 className="font-semibold">Deployment access</h2>
                  <ul className="space-y-2">
                    {tokens.map(
                      /** Metadata supports revoking a token after the one-time issuance view is closed. */ (
                        token
                      ) => (
                        <li
                          key={token.id}
                          className="flex items-center justify-between gap-2 text-sm"
                        >
                          <span>
                            {token.name} · expires{" "}
                            {new Date(token.expires_at).toLocaleDateString()}
                          </span>
                          {/* Revoked credentials remain visible without offering a misleading second revocation. */}
                          {!token.revoked_at && (
                            <button
                              className={button}
                              disabled={busy}
                              onClick={
                                /** Revoke only the selected credential while preserving other deployment instances. */ () =>
                                  void revokeCredential(token.id)
                              }
                            >
                              Revoke token
                            </button>
                          )}
                        </li>
                      )
                    )}
                  </ul>
                  <div className="flex flex-wrap gap-3">
                    <button
                      disabled={busy || current.status !== "active"}
                      className={button}
                      onClick={
                        /** Rotate by issuing a new credential before explicitly revoking the previous one. */ () =>
                          void mutate(
                            /** Keep one-time token material only in this page state. */ async () => {
                              setIssued(
                                await api.agents.token(
                                  current.id,
                                  "console deployment"
                                )
                              );
                            }
                          )
                      }
                    >
                      Issue runtime token
                    </button>
                    <button
                      disabled={busy}
                      className={button}
                      onClick={
                        /** Lifecycle changes preserve registration identity and use an optimistic revision. */ () =>
                          void changeLifecycle()
                      }
                    >
                      {current.status === "active"
                        ? "Disable agent"
                        : "Enable agent"}
                    </button>
                  </div>
                  {/* A new credential is displayed only in this transient response and can be immediately revoked. */}
                  {issued && (
                    <div className="rounded-lg bg-slate-50 p-3">
                      <p className="text-sm">
                        Save this token now. It will not be shown again.
                      </p>
                      <code className="mt-2 block break-all text-xs">
                        {issued.token}
                      </code>
                      <button
                        className={button + " mt-3"}
                        disabled={busy}
                        onClick={
                          /** Revoke by metadata ID without transmitting the secret again. */ () =>
                            void revokeCredential(issued.metadata.id)
                        }
                      >
                        Revoke this token
                      </button>
                    </div>
                  )}
                </section>
              )}
      {/* Registration editing uses the same form and disclosure as the catalogue workflow. */}
      {canManage && (
            <SettingsDisclosureCard
              id="agent-registration"
              title="Edit registration"
              description="Update the Agent Card, ownership, or deployment connection."
            >
              <AgentCardForm
                key={current.id + ":" + current.revision}
                agents={agents}
                value={current}
                busy={busy}
                onSave={save}
              />
            </SettingsDisclosureCard>
      )}
    </>}
  </div>;
}

/** Resolve readable caller names without treating a missing catalogue label as proof of revoked access. */
function callerLabel(
  caller: AgentGrant["caller"],
  agents: RegisteredAgent[],
  apps: CallerApp[]
): string {
  // Agent and app identities occupy independent namespaces.
  if (caller.kind === "agent")
    return (
      agents.find(
        /** Match stable registration identity only. */ (value) =>
          value.id === caller.id
      )?.card.name ?? caller.id
    );
  // A hidden or removed app label cannot change the underlying caller identity.
  return (
    apps.find(
      /** Match the stable app family rather than an immutable version ID. */ (
        value
      ) => value.app_family_id === caller.id
    )?.name ?? caller.id
  );
}
