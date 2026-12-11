import { useEffect, useState, type FormEvent } from "react";
import { type MetaFunction } from "@remix-run/react";
import { Bot, Plus, RefreshCw } from "lucide-react";
import {
  api,
  type RegisteredAgent,
  type AgentGrant,
  type AgentTokenMetadata,
} from "~/lib/api";
import {
  WorkspacePermissionGate,
  useCurrentActorAccess,
} from "~/components/access/CurrentActorAccess";
import { hasWorkspacePermission } from "~/lib/current-actor-access";
import { IntegrationSourceTabs } from "~/components/layout/IntegrationSourceTabs";
import { Select } from "~/components/forms/Select";
import { FieldLabel } from "~/components/forms/FieldLabel";
import { SettingsDisclosureCard } from "~/components/settings/SettingsDisclosureCard";
import { useToast } from "~/components/Toast";
import {
  CataloguePageHeader,
  catalogueActionClassName,
  catalogueSecondaryActionClassName,
} from "~/components/layout/CataloguePageHeader";

/** Label the independent agent registry alongside other integration sources. */
export const meta: MetaFunction = () => [{ title: "Agents - Fused" }];
const field =
  "mt-1 min-h-11 w-full rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm";
const button =
  "inline-flex min-h-11 items-center justify-center gap-2 rounded-lg border border-slate-300 bg-white px-3 text-sm font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-slate-950";
type CallerApp = {
  app_family_id: string;
  name: string;
  kind: string;
  version: string;
};

/** Keep private agent metadata behind the management catalogue permission. */
export default function AgentsPage() {
  return (
    <>
      <IntegrationSourceTabs />
      <WorkspacePermissionGate permission="agent.read" area="registered agents">
        <AgentRegistry />
      </WorkspacePermissionGate>
    </>
  );
}

/** Manage cards, lifecycle, and directed caller grants through the same API as the CLI. */
function AgentRegistry() {
  const toast = useToast();
  const { access } = useCurrentActorAccess();
  const canManage = hasWorkspacePermission(access, "agent.manage");
  const canGrant = hasWorkspacePermission(access, "access.manage");
  const [agents, setAgents] = useState<RegisteredAgent[]>([]);
  const [apps, setApps] = useState<CallerApp[]>([]);
  const [selected, setSelected] = useState("");
  const [grants, setGrants] = useState<AgentGrant[]>([]);
  const [tokens, setTokens] = useState<AgentTokenMetadata[]>([]);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [loaded, setLoaded] = useState(false);
  const [revision, setRevision] = useState(0);
  const [creating, setCreating] = useState(false);
  const [callerKind, setCallerKind] = useState<"agent" | "app">("agent");
  const [callerID, setCallerID] = useState("");
  const [issued, setIssued] = useState<{
    token: string;
    metadata: { id: string; expires_at: string };
  } | null>(null);
  const current = agents.find(
    /** Selection remains tied to the stable registration ID. */ (agent) =>
      agent.id === selected
  );

  useEffect(
    /** Ignore late catalogue responses after navigation or refresh. */ () => {
      let active = true;
      setLoaded(false);
      setError("");
      api.agents
        .list()
        .then(
          /** Publish only the latest requested snapshot. */ (values) => {
            if (active) {
              setAgents(values);
              setLoaded(true);
            }
          }
        )
        .catch(
          /** Distinguish failed reads from an empty registry. */ () => {
            // A failed request settles loading while preserving the last successful snapshot.
            if (active) {
              setError("Unable to load registered agents.");
              setLoaded(true);
            }
          }
        );
      return /** Dispose pending state updates when the request is no longer owned. */ () => {
        active = false;
      };
    },
    [revision]
  );
  useEffect(
    /** Reload directed relationships when the selected target changes. */ () => {
      let active = true;
      setGrants([]);
      setTokens([]);
      // Creation has no stable target whose callers could be loaded.
      if (!selected) return;
      api.agents
        .tokens(selected)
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
        .grants(selected)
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
    [selected, revision]
  );
  // A one-time credential must disappear when navigating away from its owning deployment.
  useEffect(
    /** Retain the issued credential through ordinary refresh while clearing it on target changes. */ () => {
      setIssued(null);
    },
    [selected]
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

  /** Save registration metadata with the revision the user actually reviewed. */
  async function save(input: Record<string, unknown>) {
    await mutate(
      /** Creation allocates a stable identity; updates preserve it through an explicit revision. */ async () => {
        const saved =
          current && !creating
            ? await api.agents.update(current.id, {
                ...input,
                expected_revision: current.revision,
              })
            : await api.agents.create(input);
        setSelected(saved.id);
        setCreating(false);
      }
    );
  }

  return (
    <div className="space-y-6">
      <CataloguePageHeader
        title="Agents"
        icon={Bot}
        description="Register agents hosted anywhere and control which agents and apps can call them."
        actions={
          <div className="flex items-center gap-2">
            <button
              className={catalogueSecondaryActionClassName}
              onClick={
                /** Fetch a fresh catalogue without changing authorization. */ () =>
                  setRevision(revision + 1)
              }
            >
              <RefreshCw className="h-4 w-4" />
              Refresh
            </button>
            {/* Registration requires management authority independently of card visibility. */}
            {canManage && (
              <button
                className={catalogueActionClassName}
                onClick={
                  /** Start a distinct registration without reusing an existing identity. */ () => {
                    setCreating(true);
                    setSelected("");
                  }
                }
              >
                <Plus className="h-4 w-4" />
                Register agent
              </button>
            )}
          </div>
        }
      />
      {/* Failures remain visible while preserving the last successful snapshot for context. */}
      {error && (
        <p
          role="alert"
          className="rounded-lg bg-red-50 p-3 text-sm text-red-700"
        >
          {error}
        </p>
      )}
      <div className="grid gap-6 lg:grid-cols-[280px_1fr]">
        <section aria-label="Registered agents" className="space-y-2">
          {/* Initial loading and an empty registry have distinct explanations. */}
          {!loaded && <p role="status">Loading agents…</p>}
          {loaded && !error && agents.length === 0 && (
            <p className="rounded-xl border border-slate-200 bg-white p-5 text-sm text-slate-500">
              Register an Agent Card to bring your first agent into Fused.
            </p>
          )}
          {agents.map(
            /** The stable identity keeps selection intact across card revisions. */ (
              agent
            ) => (
              <button
                key={agent.id}
                onClick={
                  /** Selecting a card never grants communication access. */ () => {
                    setSelected(agent.id);
                    setCreating(false);
                  }
                }
                className={`w-full rounded-xl border p-4 text-left ${
                  selected === agent.id
                    ? "border-slate-950 bg-slate-50"
                    : "border-slate-200 bg-white"
                }`}
              >
                <strong className="block">{agent.card.name}</strong>
                <span className="text-xs text-slate-500">
                  {agent.environment} · {agent.status} · revision{" "}
                  {agent.revision}
                </span>
              </button>
            )
          )}
        </section>
        <div className="min-w-0 space-y-5">
          {/* Create and update use one form so their metadata validation stays consistent. */}
          {creating && (
            <AgentCardForm agents={agents} busy={busy} onSave={save} />
          )}
          {/* Editing stays collapsed so descriptions and caller access lead the detail view. */}
          {current && canManage && !creating && (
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
          {current && !creating && (
            <>
              <section className="rounded-xl border border-slate-200 bg-white p-5">
                <h2 className="text-lg font-semibold">{current.card.name}</h2>
                <p className="mt-2 text-sm text-slate-600">
                  {current.card.description}
                </p>
                <p className="mt-2 text-xs text-slate-500">
                  Owner: {current.owner} · Card version: {current.card.version}
                </p>
                <h3 className="mt-5 font-medium">Capabilities</h3>
                <ul className="mt-2 space-y-3">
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
                          <span>{callerLabel(grant.caller, agents, apps)}</span>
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
                <h2 className="font-semibold">Agents this agent needs</h2>
                <ul className="mt-2 space-y-2">
                  {current.requires_agents.map(
                    /** Compare declarations with the one effective directed grant graph. */ (
                      ref
                    ) => {
                      const target = agents.find(
                        (item) =>
                          item.name === ref.agent &&
                          item.environment === ref.environment
                      );
                      const allowed = grants.some(
                        (grant) =>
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
                          {ref.agent} · {ref.environment} —{" "}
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
            </>
          )}
        </div>
      </div>
    </div>
  );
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
  return (
    apps.find(
      /** Match the stable app family rather than an immutable version ID. */ (
        value
      ) => value.app_family_id === caller.id
    )?.name ?? caller.id
  );
}

/** Upload a card with separate Fused metadata and an explicit upstream-change acknowledgement. */
function AgentCardForm({
  agents,
  value,
  busy,
  onSave,
}: {
  agents: RegisteredAgent[];
  value?: RegisteredAgent;
  busy: boolean;
  onSave: (input: Record<string, unknown>) => Promise<void>;
}) {
  const [card, setCard] = useState(
    value ? JSON.stringify(value.card, null, 2) : ""
  );
  const [error, setError] = useState("");
  /** Convert the reviewed form into one optimistic management request. */
  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    setError("");
    const data = new FormData(event.currentTarget);
    try {
      const input: Record<string, unknown> = {
        name: data.get("name"),
        environment: data.get("environment"),
        owner: data.get("owner"),
        card: JSON.parse(card),
        accept_binding_change: data.get("accept") === "on",
        requires_agents: data.getAll("dependencies").map(
          /** Selector values retain the exact registered name and environment. */ (
            raw
          ) => {
            const [environment, agent] = String(raw).split("/");
            return { agent, environment };
          }
        ),
      };
      const endpoint = String(data.get("endpoint") ?? "");
      const bucket = String(data.get("bucket") ?? "");
      const secret = String(data.get("secret") ?? "");
      // Explicit routing/auth edits are sent together; omitted settings retain the reviewed card interface.
      if (endpoint || bucket || secret)
        input.upstream = {
          url: endpoint,
          ...(bucket ? { bucket_id: bucket } : {}),
          ...(secret ? { secret_ref: secret } : {}),
        };
      await onSave(input);
    } catch {
      setError(
        "Enter a valid Agent Card JSON document and complete the registration fields."
      );
    }
  }
  return (
    <form
      onSubmit={submit}
      className="space-y-4 rounded-xl border border-slate-200 bg-white p-5"
    >
      <h2 className="font-semibold">
        {value ? "Update registration" : "Register agent"}
      </h2>
      <div className="grid gap-3 sm:grid-cols-3">
        <label className="text-sm">
          <FieldLabel required>Registration name</FieldLabel>
          <input
            required
            name="name"
            defaultValue={value?.name}
            pattern="[a-z][a-z0-9_-]{0,63}"
            className={field}
          />
        </label>
        <label className="text-sm">
          <FieldLabel required>Environment</FieldLabel>
          <input
            required
            name="environment"
            defaultValue={value?.environment ?? "production"}
            className={field}
          />
        </label>
        <label className="text-sm">
          <FieldLabel>Owner</FieldLabel>
          <input name="owner" defaultValue={value?.owner} className={field} />
        </label>
      </div>
      <label className="block text-sm">
        <FieldLabel>Agent Card file</FieldLabel>
        <input
          type="file"
          accept="application/json,.json"
          className={field}
          onChange={
            /** Read local metadata without uploading code or credentials. */ async (
              event
            ) => {
              const file = event.target.files?.[0];
              // Dismissing the file chooser preserves the existing reviewed card.
              if (!file) return;
              // Oversized files must fail before allocating their preview.
              if (file.size > 1048576) {
                setError("Card must be no larger than 1 MiB.");
                return;
              }
              setCard(await file.text());
            }
          }
        />
      </label>
      <label className="block text-sm">
        <FieldLabel required>Agent Card JSON</FieldLabel>
        <textarea
          required
          value={card}
          onChange={
            /** The preview remains editable before the user submits the revision. */ (
              event
            ) => setCard(event.target.value)
          }
          rows={7}
          className={field + " font-mono text-xs"}
        />
      </label>
      <label className="block text-sm">
        <FieldLabel>Agents this agent needs</FieldLabel>
        <Select
          multiple
          name="dependencies"
          className="mt-1 w-full"
          defaultValue={(value?.requires_agents ?? []).map(
            /** Preserve declared references independently from currently granted access. */ (
              ref
            ) => ref.environment + "/" + ref.agent
          )}
        >
          {Array.from(
            new Set([
              ...agents.map(
                /** Only deployment references enter this selector, never skill permissions. */ (
                  item
                ) => item.environment + "/" + item.name
              ),
              ...(value?.requires_agents ?? []).map(
                /** Retain pending references even before their target is registered. */ (
                  ref
                ) => ref.environment + "/" + ref.agent
              ),
            ])
          ).map(
            /** Stable reference values prevent display labels from changing authorization intent. */ (
              reference
            ) => (
              <option key={reference} value={reference}>
                {reference}
              </option>
            )
          )}
        </Select>
        <span className="mt-1 block text-xs text-slate-500">
          Declare required agents here. An access manager grants communication
          separately.
        </span>
      </label>
      <details>
        <summary className="cursor-pointer text-sm font-medium">
          Deployment connection
        </summary>
        <label className="mt-3 block text-sm">
          <FieldLabel>A2A endpoint</FieldLabel>
          <input
            name="endpoint"
            type="url"
            defaultValue={value?.upstream.url}
            className={field}
          />
        </label>
        <label className="mt-3 block text-sm">
          <FieldLabel>Credential bucket ID</FieldLabel>
          <input
            name="bucket"
            defaultValue={
              value?.upstream.secret_ref ? value.upstream.bucket_id : ""
            }
            className={field}
          />
        </label>
        <label className="mt-3 block text-sm">
          <FieldLabel>Bearer secret reference</FieldLabel>
          <input
            name="secret"
            placeholder="${bucket.secrets.AGENT_TOKEN}"
            defaultValue={value?.upstream.secret_ref}
            className={field}
          />
        </label>
        <label className="mt-3 flex gap-2 text-sm">
          <input type="checkbox" name="accept" />I reviewed the deployment
          connection change.
        </label>
      </details>
      {/* Parsing failures keep the user's draft intact for correction. */}
      {error && (
        <p role="alert" className="text-sm text-red-700">
          {error}
        </p>
      )}
      <button disabled={busy} className={catalogueActionClassName}>
        {value ? "Save new revision" : "Register agent"}
      </button>
    </form>
  );
}
