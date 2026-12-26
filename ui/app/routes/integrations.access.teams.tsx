import { FieldLabel } from "~/components/forms/FieldLabel";
import { Select } from "~/components/forms/Select";
import { useCallback, useEffect, useState, type FormEvent } from "react";
import type { MetaFunction } from "@remix-run/react";
import { Users, Plus, Archive } from "lucide-react";
import { useToast } from "~/components/Toast";
import {
  TeamAccessControls,
  teamResourceLevels,
  teamWorkspaceRole,
} from "~/components/access/TeamAccessControls";
import { TeamMembersControls } from "~/components/access/TeamMembersControls";
import { WorkspacePermissionGate, useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import { hasAnyPermission, hasWorkspacePermission } from "~/lib/current-actor-access";
import {
  addTeamMember,
  listTeamMembers,
  removeTeamMember,
  type TeamMember,
  type TeamMembershipRole,
} from "~/lib/people";
import {
  archiveTeam,
  changeTeamAppAccess,
  changeTeamResourceAccess,
  createTeam,
  listTeams,
  loadTeamEditor,
  setTeamWorkspaceRole,
  updateTeam,
  type Team,
  type TeamAccessLevel,
  type TeamAppAccessLevel,
  type TeamEditorData,
  type TeamResourceType,
  type TeamWorkspaceRole,
} from "~/lib/teams";
import { AccessTabs } from "~/components/access/AccessTabs";
import {
  deactivateImpactedApp,
  grantOperationAccess,
  listOperationGrants,
  operationGrantAppHref,
  previewOperationGrantImpact,
  revokeOperationAccess,
  type OperationGrant,
  type OperationGrantImpact,
} from "~/lib/operation-grants-api";

export const meta: MetaFunction = () => [{ title: "Teams - Fused" }];

/** Shares responsive Access navigation while retaining this page's permission boundary. */
export default function TeamsPage() {
	const { access } = useCurrentActorAccess();
	return <>
		<AccessTabs />
		<WorkspacePermissionGate permission="access.read" area="teams and workspace access">
			<TeamsManager
        canManage={hasWorkspacePermission(access, "access.manage")}
        canManageOwners={hasWorkspacePermission(access, "account.manage")}
        canReadServices={hasAnyPermission(access, "service.read")}
        canReadBuckets={hasAnyPermission(access, "bucket.read")}
      />
		</WorkspacePermissionGate>
	</>;
}

/** Coordinates independently authorized team metadata and resource selectors. */
function TeamsManager({ canManage, canManageOwners, canReadServices, canReadBuckets }: {
  canManage: boolean;
  canManageOwners: boolean;
  canReadServices: boolean;
  canReadBuckets: boolean;
}) {
  const toast = useToast();
  const [teams, setTeams] = useState<Team[]>([]);
  const [selectedId, setSelectedId] = useState("");
  const [editor, setEditor] = useState<TeamEditorData | null>(null);
  const [members, setMembers] = useState<TeamMember[]>([]);
  const [includeArchived, setIncludeArchived] = useState(false);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [newName, setNewName] = useState("");
  const [newDescription, setNewDescription] = useState("");
  const [editName, setEditName] = useState("");
  const [editDescription, setEditDescription] = useState("");

  const refreshTeams = useCallback(async (preferredId = "") => {
    const page = await listTeams("", includeArchived);
    setTeams(page.items);
    setSelectedId((current) => selectAvailableTeam(page.items, preferredId || current));
  }, [includeArchived]);

  const refreshEditor = useCallback(async () => {
    if (!selectedId) {
      setEditor(null);
      setMembers([]);
      return;
    }
    const [data, memberPage] = await Promise.all([
      loadTeamEditor(selectedId, { services: canReadServices, buckets: canReadBuckets }),
      listTeamMembers(selectedId),
    ]);
    setEditor(data);
    setMembers(memberPage.items);
    setEditName(data.team.name);
    setEditDescription(data.team.description);
  }, [canReadBuckets, canReadServices, selectedId]);

  useEffect(() => {
    setLoading(true);
    refreshTeams().catch((error: unknown) => toast.error(errorMessage(error))).finally(() => setLoading(false));
  }, [refreshTeams]);

  useEffect(() => {
    refreshEditor().catch((error: unknown) => toast.error(errorMessage(error)));
  }, [refreshEditor]);

  async function handleCreate(event: FormEvent) {
    event.preventDefault();
    if (!newName.trim()) return;
    await runChange(async () => {
      const payload = await createTeam({ name: newName.trim(), description: newDescription.trim() });
      setNewName("");
      setNewDescription("");
      await refreshTeams(payload.team.id);
      toast.success("Team created.");
    });
  }

  async function handleUpdate(event: FormEvent) {
    event.preventDefault();
    if (!editor || !editName.trim()) return;
    await runChange(async () => {
      await updateTeam(editor.team.id, { name: editName.trim(), description: editDescription.trim() });
      await Promise.all([refreshTeams(editor.team.id), refreshEditor()]);
      toast.success("Team details saved.");
    });
  }

  async function handleArchive() {
    if (!editor || !window.confirm(`Archive ${editor.team.name}? Remove its access and reassign owned SDKs first.`)) return;
    await runChange(async () => {
      await archiveTeam(editor.team.id);
      await refreshTeams();
      toast.success("Team archived.");
    });
  }

  async function handleWorkspaceRole(role: TeamWorkspaceRole | null) {
    if (!editor) return;
    await runChange(async () => {
      await setTeamWorkspaceRole(editor.team.id, role);
      await refreshEditor();
      toast.success("Workspace role updated.");
    });
  }

  async function handleResourceAccess(resourceType: TeamResourceType, resourceId: string, level: TeamAccessLevel | null) {
    if (!editor) return;
    await runChange(async () => {
      await replaceResourceAccess(editor.team, resourceType, resourceId, level);
      await refreshEditor();
      toast.success("Team access updated.");
    });
  }

  async function handleAppAccess(appFamilyId: string, level: TeamAppAccessLevel | null) {
    if (!editor) return;
    await runChange(async () => {
      await replaceAppAccess(editor.team, appFamilyId, level);
      await refreshEditor();
      toast.success(level ? "Build shared with this team." : "Build access removed.");
    });
  }

  async function handleAddMember(email: string, role: TeamMembershipRole) {
    if (!editor) return;
    await runChange(async () => {
      const payload = await addTeamMember(editor.team.id, email, role);
      const page = await listTeamMembers(editor.team.id);
      setMembers(page.items);
      toast.success(payload.changed ? "Person added to the team." : "Team membership is already up to date.");
    });
  }

  async function handleRemoveMember(userId: string) {
    if (!editor) return;
    await runChange(async () => {
      await removeTeamMember(editor.team.id, userId);
      const page = await listTeamMembers(editor.team.id);
      setMembers(page.items);
      toast.success("Person removed from the team.");
    });
  }

  async function runChange(change: () => Promise<void>) {
    setSaving(true);
    try {
      await change();
    } catch (error: unknown) {
      // APIRequestError carries the server's safe permission guidance, so the
      // page never replaces an actionable denial with a generic failure.
      toast.error(errorMessage(error));
    } finally {
      setSaving(false);
    }
  }

  return (
    <div className="space-y-6">
      <header>
        <p className="text-sm font-medium text-blue-600">Access</p>
        <h1 className="text-2xl font-bold text-slate-900 flex items-center gap-2"><Users className="w-6 h-6" /> Teams</h1>
        <p className="text-slate-500 mt-1">Give groups a workspace role and simple Use or Manage access.</p>
      </header>

      <TeamCreateControls canManage={canManage} name={newName} description={newDescription} saving={saving} onName={setNewName} onDescription={setNewDescription} onCreate={handleCreate} />

      <div className={`grid gap-6 ${editor ? "lg:grid-cols-[280px_1fr]" : ""}`}>
        <TeamsList teams={teams} selectedId={selectedId} includeArchived={includeArchived} loading={loading} onIncludeArchived={setIncludeArchived} onSelect={setSelectedId} />
        {editor && <TeamEditorPanel editor={editor} members={members} name={editName} description={editDescription} saving={saving} canManage={canManage} canManageOwners={canManageOwners} onName={setEditName} onDescription={setEditDescription} onUpdate={handleUpdate} onArchive={handleArchive} onWorkspaceRole={handleWorkspaceRole} onResourceAccess={handleResourceAccess} onAppAccess={handleAppAccess} onAddMember={handleAddMember} onRemoveMember={handleRemoveMember} />}
      </div>
    </div>
  );
}

/** Uses visible required labels while preserving the team creation permission gate. */
function TeamCreateControls(props: { canManage: boolean; name: string; description: string; saving: boolean; onName: (value: string) => void; onDescription: (value: string) => void; onCreate: (event: FormEvent) => void }) {
  // Read-only viewers cannot submit team creation.
  if (!props.canManage) return <p className="rounded-lg border border-slate-200 bg-white px-4 py-3 text-sm text-slate-600" role="status">You have read-only access to teams.</p>;
  return <section className="bg-white border border-slate-200 rounded-xl p-5 shadow-sm"><h2 className="text-base font-semibold text-slate-900 mb-3">Create a team</h2><form onSubmit={props.onCreate} className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,12rem),1fr))] items-end gap-3" toolname="create_team" tooldescription="Create a workspace team."><label className="flex min-w-0 flex-col gap-1 text-sm font-medium text-slate-700"><FieldLabel required>Team name</FieldLabel><input value={props.name} onChange={(event) => props.onName(event.target.value)} required maxLength={100} placeholder="Team name" aria-label="Team name" className="rounded-lg border border-slate-300 px-3 py-2 text-sm" /></label><label className="flex min-w-0 flex-col gap-1 text-sm font-medium text-slate-700"><FieldLabel>Description</FieldLabel><input value={props.description} onChange={(event) => props.onDescription(event.target.value)} maxLength={500} placeholder="What does this team work on?" aria-label="Team description" className="rounded-lg border border-slate-300 px-3 py-2 text-sm" /></label><button type="submit" disabled={props.saving} className="inline-flex items-center justify-center gap-2 rounded-lg bg-slate-950 px-4 py-2 text-sm font-semibold text-white hover:bg-slate-800 disabled:opacity-50"><Plus className="w-4 h-4" /> Create</button></form></section>;
}

function TeamsList(props: { teams: Team[]; selectedId: string; includeArchived: boolean; loading: boolean; onIncludeArchived: (value: boolean) => void; onSelect: (id: string) => void }) {
  return <section className="bg-white border border-slate-200 rounded-xl shadow-sm overflow-hidden"><div className="px-4 py-3 border-b border-slate-200 flex items-center justify-between"><h2 className="font-semibold text-slate-900">Teams</h2><label className="text-xs text-slate-500 flex items-center gap-1.5"><input type="checkbox" checked={props.includeArchived} onChange={(event) => props.onIncludeArchived(event.target.checked)} /> Archived</label></div><div className="divide-y divide-slate-100">{props.loading && <p className="p-4 text-sm text-slate-500">Loading teams…</p>}{!props.loading && props.teams.length === 0 && <p className="p-4 text-sm text-slate-500">No teams yet.</p>}{props.teams.map((team) => <TeamListButton key={team.id} team={team} selected={team.id === props.selectedId} onSelect={props.onSelect} />)}</div></section>;
}

function TeamEditorPanel(props: { editor: TeamEditorData | null; members: TeamMember[]; name: string; description: string; saving: boolean; canManage: boolean; canManageOwners: boolean; onName: (value: string) => void; onDescription: (value: string) => void; onUpdate: (event: FormEvent) => void; onArchive: () => void; onWorkspaceRole: (role: TeamWorkspaceRole | null) => void; onResourceAccess: (resourceType: TeamResourceType, resourceId: string, level: TeamAccessLevel | null) => void; onAppAccess: (appFamilyId: string, level: TeamAppAccessLevel | null) => void; onAddMember: (email: string, role: TeamMembershipRole) => void; onRemoveMember: (userId: string) => void }) {
  if (!props.editor) return <section className="bg-white border border-slate-200 rounded-xl p-5 shadow-sm"><p className="text-sm text-slate-500">Select a team to manage its access.</p></section>;
  // access.manage covers ordinary teams; account.manage is additionally
  // required for an existing Owner team so Admins never see controls that the
  // transactional Owner-protection fence will reject.
  const canEditTeam = props.canManage && (props.canManageOwners || teamWorkspaceRole(props.editor.team) !== "OWNER");
  const disabled = !canEditTeam || teamEditorDisabled(props.saving, props.editor.team.status);
  return <section className="bg-white border border-slate-200 rounded-xl p-5 shadow-sm"><TeamEditorHeader team={props.editor.team} canManage={canEditTeam} saving={props.saving} onArchive={props.onArchive} /><TeamDetailsForm team={props.editor.team} name={props.name} description={props.description} saving={props.saving} canManage={canEditTeam} onName={props.onName} onDescription={props.onDescription} onUpdate={props.onUpdate} /><TeamAccessControls team={props.editor.team} services={props.editor.services} buckets={props.editor.buckets} disabled={disabled} canManageOwners={props.canManageOwners} onWorkspaceRoleChange={props.onWorkspaceRole} onResourceAccessChange={props.onResourceAccess} onAppAccessChange={props.onAppAccess} /><OperationGrantsPanel teamId={props.editor.team.id} services={props.editor.services} disabled={disabled} /><TeamMembersControls members={props.members} disabled={disabled} onAdd={props.onAddMember} onRemove={props.onRemoveMember} /></section>;
}

/** Manages narrow per-operation grants and impact previews for the selected team. */
function OperationGrantsPanel({ teamId, services, disabled }: {
  teamId: string;
  services: Array<{ id: string; name: string }>;
  disabled: boolean;
}) {
  const toast = useToast();
  const [grants, setGrants] = useState<OperationGrant[]>([]);
  const [includeRevoked, setIncludeRevoked] = useState(false);
  const [serviceId, setServiceId] = useState("");
  const [operationKey, setOperationKey] = useState("");
  const [versionId, setVersionId] = useState("");
  const [busy, setBusy] = useState(false);
  const [selectedGrantId, setSelectedGrantId] = useState("");
  const [impacts, setImpacts] = useState<OperationGrantImpact[]>([]);

  /** Reloads operation grants for the selected team and revoked-row filter. */
  const refreshGrants = useCallback(async () => {
    const items = await listOperationGrants({ team_id: teamId, include_revoked: includeRevoked });
    setGrants(items);
  }, [includeRevoked, teamId]);

  useEffect(() => {
    setSelectedGrantId("");
    setImpacts([]);
    refreshGrants().catch((error: unknown) => toast.error(errorMessage(error)));
  }, [refreshGrants]);

  /** Handles grant form submission and refreshes the team's grant list on success. */
  async function handleGrant(event: FormEvent) {
    event.preventDefault();
    const trimmedKey = operationKey.trim();
    // Require a target service and canonical operation key before calling the Engine mutation.
    if (!serviceId || !trimmedKey) return;
    setBusy(true);
    try {
      const payload = await grantOperationAccess({
        team_id: teamId,
        service_id: serviceId,
        stable_operation_key: trimmedKey,
        service_version_id: versionId.trim() || undefined,
      });
      setOperationKey("");
      setVersionId("");
      await refreshGrants();
      toast.success(payload.changed ? "Operation grant added." : "Operation grant already active.");
    } catch (error: unknown) {
      toast.error(errorMessage(error));
    } finally {
      setBusy(false);
    }
  }

  /** Fetches and stores impact rows for grantId, letting callers own busy state and error handling. */
  async function loadImpact(grantId: string) {
    const rows = await previewOperationGrantImpact(grantId);
    setSelectedGrantId(grantId);
    setImpacts(rows);
  }

  /** Loads the impact preview for an operator-selected grant while managing panel busy state. */
  async function handlePreviewImpact(grantId: string) {
    setBusy(true);
    try {
      await loadImpact(grantId);
    } catch (error: unknown) {
      toast.error(errorMessage(error));
    } finally {
      setBusy(false);
    }
  }

  /** Revokes a grant and distinguishes revocation errors from follow-up refresh failures. */
  async function handleRevoke(grantId: string) {
    // Confirm before revoking because subsequent plans/applies will be blocked immediately.
    if (!window.confirm("Revoke this operation grant? Future plan/apply runs will be blocked. To cut off live traffic immediately, revoke app tokens or deactivate affected versions.")) return;
    setBusy(true);
    try {
      await revokeOperationAccess(grantId);
    } catch (error: unknown) {
      toast.error(errorMessage(error));
      setBusy(false);
      return;
    }
    try {
      await Promise.all([refreshGrants(), loadImpact(grantId)]);
      toast.success("Operation grant revoked. Future plan/apply runs are blocked.");
    } catch (error: unknown) {
      // Surface partial refresh failure explicitly instead of masking it behind a success toast.
      toast.error(`Operation grant revoked, but refreshing grants or impact preview failed: ${errorMessage(error)}`);
    } finally {
      setBusy(false);
    }
  }

  /** Deactivates an impacted app version and refreshes its impact preview without toggling busy twice. */
  async function handleDeactivate(appId: string, label: string) {
    // Deactivation is irreversible so require explicit operator confirmation.
    if (!window.confirm(`Deactivate ${label}? Live traffic to this version will stop immediately.`)) return;
    setBusy(true);
    try {
      const deactivated = await deactivateImpactedApp(appId);
      // Surface an error instead of claiming success when the mutation returns false.
      if (!deactivated) {
        toast.error("App version could not be deactivated.");
        return;
      }
      // Reload impact only when a grant preview is currently open.
      if (selectedGrantId) await loadImpact(selectedGrantId);
      toast.success("App version deactivated.");
    } catch (error: unknown) {
      toast.error(errorMessage(error));
    } finally {
      setBusy(false);
    }
  }

  const serviceName = (id: string) => services.find((svc) => svc.id === id)?.name ?? id;

  return (
    <div className="mt-6 border-t border-slate-200 pt-5 space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div>
          <h3 className="text-sm font-semibold text-slate-900">Operation grants</h3>
          <p className="text-xs text-slate-500">Narrow single-operation access. Revoking blocks future plan/apply runs; revoke app tokens or deactivate affected versions for immediate traffic cutoff.</p>
        </div>
        <label className="text-xs text-slate-500 flex items-center gap-1.5">
          <input type="checkbox" checked={includeRevoked} onChange={(event) => setIncludeRevoked(event.target.checked)} />
          Show revoked
        </label>
      </div>

      {!disabled && (
        <form onSubmit={handleGrant} className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,11rem),1fr))] items-end gap-2">
          <label className="flex flex-col gap-1 text-xs font-medium text-slate-700">
            Service
            <Select value={serviceId} onChange={(event) => setServiceId(event.target.value)} required className="rounded-lg border border-slate-300 px-2.5 py-2 text-sm">
              <option value="">Select service</option>
              {services.map((svc) => <option key={svc.id} value={svc.id}>{svc.name}</option>)}
            </Select>
          </label>
          <label className="flex flex-col gap-1 text-xs font-medium text-slate-700">
            Stable operation key
            <input value={operationKey} onChange={(event) => setOperationKey(event.target.value)} required placeholder="rest:POST:/v1/charges" className="rounded-lg border border-slate-300 px-2.5 py-2 text-sm font-mono" />
          </label>
          <label className="flex flex-col gap-1 text-xs font-medium text-slate-700">
            Version pin (optional)
            <input value={versionId} onChange={(event) => setVersionId(event.target.value)} placeholder="UUID" className="rounded-lg border border-slate-300 px-2.5 py-2 text-sm font-mono" />
          </label>
          <button type="submit" disabled={busy} className="rounded-lg bg-slate-950 px-3 py-2 text-sm font-semibold text-white hover:bg-slate-800 disabled:opacity-50">Grant operation</button>
        </form>
      )}

      {grants.length === 0 ? (
        <p className="text-xs text-slate-500">No narrow operation grants for this team.</p>
      ) : (
        <div className="divide-y divide-slate-100 rounded-lg border border-slate-200">
          {grants.map((grant) => (
            <div key={grant.grant_id} className="flex flex-wrap items-center justify-between gap-2 px-3 py-2 text-xs">
              <div className="min-w-0">
                <p className="font-medium text-slate-900 truncate">{serviceName(grant.service_id)}</p>
                <p className="font-mono text-slate-600 truncate">{grant.stable_operation_key}</p>
                {grant.revoked_at && <p className="text-slate-500">Revoked</p>}
              </div>
              <div className="flex items-center gap-2">
                <button type="button" disabled={busy} onClick={() => handlePreviewImpact(grant.grant_id)} className="rounded border border-slate-300 px-2 py-1 text-slate-700 hover:bg-slate-50 disabled:opacity-50">Preview impact</button>
                {!disabled && !grant.revoked_at && (
                  <button type="button" disabled={busy} onClick={() => handleRevoke(grant.grant_id)} className="rounded border border-slate-300 px-2 py-1 text-slate-900 hover:bg-slate-50 disabled:opacity-50">Revoke</button>
                )}
              </div>
            </div>
          ))}
        </div>
      )}

      {selectedGrantId && (
        <div className="rounded-lg border border-slate-200 bg-slate-50 p-3 space-y-2">
          <p className="text-xs font-semibold text-slate-900">Impact preview</p>
          {impacts.length === 0 ? (
            <p className="text-xs text-slate-600">No deployed app versions were approved under this grant.</p>
          ) : (
            <ul className="space-y-2">
              {impacts.map((impact) => (
                <li key={`${impact.app_id}:${impact.entry_id}:${impact.operation_id}`} className="flex flex-wrap items-center justify-between gap-2 rounded border border-slate-200 bg-white px-2.5 py-2 text-xs">
                  <div>
                    <p className="font-medium text-slate-900">{impact.display_name} ({impact.version}) · {impact.promoted ? "Promoted" : "Not promoted"}</p>
                    <p className="font-mono text-slate-600">{impact.entry_id} → {impact.stable_operation_key}</p>
                  </div>
                  <div className="flex items-center gap-2">
                    <a href={operationGrantAppHref(impact)} className="rounded border border-slate-300 px-2 py-1 text-slate-700 hover:bg-slate-50">Revoke tokens / view app</a>
                    {/* Offer immediate deactivation only to managers while the version is still active. */}
                    {!disabled && impact.status !== "deactivated" && (
                      <button type="button" disabled={busy} onClick={() => handleDeactivate(impact.app_id, `${impact.display_name} ${impact.version}`)} className="rounded border border-slate-900 px-2 py-1 font-medium text-slate-900 hover:bg-slate-100 disabled:opacity-50">Deactivate version</button>
                    )}
                  </div>
                </li>
              ))}
            </ul>
          )}
        </div>
      )}
    </div>
  );
}

/** Presents permitted team lifecycle actions without borrowing status colors. */
function TeamEditorHeader({ team, canManage, saving, onArchive }: { team: Team; canManage: boolean; saving: boolean; onArchive: () => void }) {
  return <div className="flex items-start justify-between gap-4 mb-5"><div><h2 className="text-lg font-semibold text-slate-900">{team.name}</h2><p className="text-xs text-slate-500">{team.status === "active" ? "Active" : "Archived"} · {team.slug}</p></div>{canManage && team.status === "active" && <button type="button" onClick={onArchive} disabled={saving} className="inline-flex items-center gap-1.5 text-sm text-slate-950 hover:text-slate-950 disabled:opacity-50"><Archive className="w-4 h-4" /> Archive</button>}</div>;
}

/** Keeps editable identity fields aligned with the same required labels as team creation. */
function TeamDetailsForm(props: { team: Team; name: string; description: string; saving: boolean; canManage: boolean; onName: (value: string) => void; onDescription: (value: string) => void; onUpdate: (event: FormEvent) => void }) {
  return <form onSubmit={props.onUpdate} className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,12rem),1fr))] items-end gap-3 mb-6"><label className="flex min-w-0 flex-col gap-1 text-sm font-medium text-slate-700"><FieldLabel required>Team name</FieldLabel><input value={props.name} disabled={!props.canManage} onChange={(event) => props.onName(event.target.value)} required maxLength={100} aria-label="Edit team name" className="rounded-lg border border-slate-300 px-3 py-2 text-sm disabled:bg-slate-50" /></label><label className="flex min-w-0 flex-col gap-1 text-sm font-medium text-slate-700"><FieldLabel>Description</FieldLabel><input value={props.description} disabled={!props.canManage} onChange={(event) => props.onDescription(event.target.value)} maxLength={500} placeholder="Team description" aria-label="Edit team description" className="rounded-lg border border-slate-300 px-3 py-2 text-sm disabled:bg-slate-50" /></label>{props.canManage && <button type="submit" disabled={teamEditorDisabled(props.saving, props.team.status)} className="rounded-lg border border-slate-300 px-4 py-2 text-sm font-semibold text-slate-700 disabled:opacity-50">Save</button>}</form>;
}

/** Marks the current team with a neutral outline so selection remains visible without a colored fill. */
function TeamListButton({ team, selected, onSelect }: { team: Team; selected: boolean; onSelect: (id: string) => void }) {
  // Preserve the selected row distinction with an outline instead of a colored background.
  const selectedClass = selected ? "bg-white text-slate-950 ring-1 ring-inset ring-slate-950" : "hover:bg-slate-50 text-slate-700";
  return <button type="button" onClick={() => onSelect(team.id)} className={`w-full text-left px-4 py-3 ${selectedClass}`}>
    <span className="block text-sm font-medium truncate">{team.name}</span>
    <span className="block text-xs text-slate-500 mt-0.5">{team.status === "active" ? "Active" : "Archived"}</span>
  </button>;
}

function selectAvailableTeam(teams: Team[], preferredId: string): string {
  if (preferredId && teams.some((team) => team.id === preferredId)) return preferredId;
  return teams[0]?.id ?? "";
}

async function replaceResourceAccess(team: Team, resourceType: TeamResourceType, resourceId: string, desired: TeamAccessLevel | null): Promise<void> {
  const existing = teamResourceLevels(team, resourceType, resourceId);
  // Grant first so changing levels never creates a temporary loss of access if
  // the second mutation is interrupted.
  if (desired && !existing.includes(desired)) await changeTeamResourceAccess("grant", resourceType, team.id, resourceId, desired);
  for (const level of existing) {
    if (level !== desired) await changeTeamResourceAccess("revoke", resourceType, team.id, resourceId, level);
  }
}

async function replaceAppAccess(team: Team, appFamilyId: string, desired: TeamAppAccessLevel | null): Promise<void> {
  const existing = team.bindings.flatMap((binding) => {
    if (binding.resource_type !== "app" || binding.resource_id !== appFamilyId) return [];
    if (binding.role_slug === "app-reader") return ["READER" as const];
    if (binding.role_slug === "app-manager") return ["MANAGER" as const];
    return [];
  });
  // Grant first so moving between Read and Manage cannot briefly remove a
  // second team's runtime access if the follow-up revoke is interrupted.
  if (desired && !existing.includes(desired)) await changeTeamAppAccess("grant", team.id, appFamilyId, desired);
  for (const level of existing) {
    if (level !== desired) await changeTeamAppAccess("revoke", team.id, appFamilyId, level);
  }
}

function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message : "The request could not be completed.";
}

function teamEditorDisabled(saving: boolean, status: Team["status"]): boolean {
  return saving || status !== "active";
}
