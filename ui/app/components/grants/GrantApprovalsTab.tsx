import { useCallback, useEffect, useState } from "react";
import { Check, Loader2, ShieldAlert, X } from "lucide-react";
import { CopyValue } from "~/components/CopyValue";
import {
  ApprovalGateBadge,
  GrantStatusBadge,
} from "~/components/grants/GrantStatusBadge";
import { useToast } from "~/components/Toast";
import {
  api,
  type ExecutionGrant,
  type GrantApprovalsResponse,
  type GrantChangeRequest,
  type GrantServiceApproval,
} from "~/lib/api";
import { errorMessage } from "~/lib/buckets";
import {
  buildGateDecisionPayload,
  formatGrantTimestamp,
} from "~/lib/grants-codegen";

/** Resolves the human-readable target name and resource kind for one approval gate row. */
function gateTargetInfo(gate: GrantServiceApproval): {
  kind: "Service" | "App" | "Team";
  label: string;
} {
  // Distinguish locked workspace services from team-owned Apps explicitly.
  if (gate.service_id) {
    return { kind: "Service", label: gate.service_slug || gate.service_id };
  }
  // Team-owned Apps report their slug or stable family ID for operator review.
  if (gate.app_family_id) {
    return { kind: "App", label: gate.app_slug || gate.app_family_id };
  }
  return {
    kind: "Team",
    label: gate.approving_team_name || gate.approving_team_slug || gate.approving_team_id,
  };
}

/** Renders the Approve, Reject, or Instant-Kill Revoke buttons for one approval gate row. */
function ApprovalGateActions({
  gate,
  changeRequestId,
  isBusy,
  onDecide,
  onRevokeApproval,
}: {
  gate: GrantServiceApproval;
  changeRequestId?: string;
  isBusy: boolean;
  onDecide: (
    gate: GrantServiceApproval,
    approve: boolean,
    changeRequestId?: string
  ) => void;
  onRevokeApproval?: (gate: GrantServiceApproval) => void;
}) {
  // Pending gates allow owning-team approve or reject decisions.
  if (gate.status === "pending") {
    return (
      <div className="flex flex-wrap items-center gap-2">
        <button
          type="button"
          disabled={isBusy}
          onClick={() => onDecide(gate, true, changeRequestId)}
          className="inline-flex items-center gap-1.5 rounded-lg border border-emerald-700 bg-emerald-700 px-3 py-1.5 text-xs font-medium text-white hover:bg-emerald-800 disabled:opacity-50 cursor-pointer"
        >
          {isBusy ? (
            <Loader2 className="h-3.5 w-3.5 animate-spin" />
          ) : (
            <Check className="h-3.5 w-3.5" />
          )}
          Approve
        </button>
        <button
          type="button"
          disabled={isBusy}
          onClick={() => onDecide(gate, false, changeRequestId)}
          className="inline-flex items-center gap-1.5 rounded-lg border border-red-200 bg-white px-3 py-1.5 text-xs font-medium text-red-700 hover:bg-red-50 disabled:opacity-50 cursor-pointer"
        >
          <X className="h-3.5 w-3.5" />
          Reject
        </button>
      </div>
    );
  }
  // Live approved gates support instant-kill revocation to terminate tokens and sessions immediately.
  if (!changeRequestId && gate.status === "approved" && onRevokeApproval) {
    return (
      <button
        type="button"
        disabled={isBusy}
        onClick={() => onRevokeApproval(gate)}
        className="inline-flex items-center gap-1.5 rounded-lg border border-red-300 bg-red-50 px-3 py-1.5 text-xs font-medium text-red-800 hover:bg-red-100 disabled:opacity-50 cursor-pointer"
      >
        {isBusy ? (
          <Loader2 className="h-3.5 w-3.5 animate-spin" />
        ) : (
          <ShieldAlert className="h-3.5 w-3.5" />
        )}
        Revoke approval (instant kill)
      </button>
    );
  }
  return null;
}

/** Renders one approval gate row with Approve, Reject, and Instant-Kill Revoke controls. */
function ApprovalGateRow({
  gate,
  grantRevoked,
  changeRequestId,
  busyKey,
  onDecide,
  onRevokeApproval,
}: {
  gate: GrantServiceApproval;
  grantRevoked: boolean;
  changeRequestId?: string;
  busyKey: string | null;
  onDecide: (
    gate: GrantServiceApproval,
    approve: boolean,
    changeRequestId?: string
  ) => void;
  onRevokeApproval?: (gate: GrantServiceApproval) => void;
}) {
  const target = gateTargetInfo(gate);
  const teamLabel =
    gate.approving_team_name || gate.approving_team_slug || gate.approving_team_id;

  return (
    <div className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-slate-200 bg-white p-3.5">
      <div className="min-w-0 space-y-1">
        <div className="flex flex-wrap items-center gap-2">
          <span className="rounded bg-slate-100 px-1.5 py-0.5 text-[11px] font-medium text-slate-600">
            {target.kind}
          </span>
          <span className="font-mono text-sm font-semibold text-slate-900">
            {target.label}
          </span>
          <ApprovalGateBadge status={gate.status} />
        </div>
        <p className="text-xs text-slate-500">
          Approving team: <strong className="font-medium text-slate-700">{teamLabel}</strong>
          {gate.decided_at ? ` · Decided ${formatGrantTimestamp(gate.decided_at)}` : ""}
        </p>
        {gate.decision_reason && (
          <p className="text-xs text-slate-600">
            Reason: <span className="italic">{gate.decision_reason}</span>
          </p>
        )}
      </div>

      {/* Show direct team approval buttons to owning-team members regardless of token.manage admin role. */}
      {!grantRevoked && (
        <ApprovalGateActions
          gate={gate}
          changeRequestId={changeRequestId}
          isBusy={busyKey === gate.id}
          onDecide={onDecide}
          onRevokeApproval={onRevokeApproval}
        />
      )}
    </div>
  );
}

/** Renders a staged zero-downtime widening change request and its per-team approval gates. */
function PendingChangeRequestPanel({
  changeRequest,
  grantRevoked,
  busyKey,
  onDecide,
}: {
  changeRequest: GrantChangeRequest;
  grantRevoked: boolean;
  busyKey: string | null;
  onDecide: (
    gate: GrantServiceApproval,
    approve: boolean,
    changeRequestId?: string
  ) => void;
}) {
  const proposed = changeRequest.proposed_spec;
  const addedBindingName = proposed?.add_oidc_binding?.name;

  return (
    <section className="rounded-xl border border-amber-200 bg-amber-50/60 p-4 space-y-3">
      <div className="space-y-1">
        <div className="flex flex-wrap items-center gap-2">
          <h3 className="text-sm font-semibold text-amber-950">
            Pending staged widening request
          </h3>
          <span className="rounded-full border border-amber-300 bg-white px-2 py-0.5 font-mono text-[11px] text-amber-900">
            base rev {changeRequest.base_grant_rev}
          </span>
        </div>
        <p className="text-xs text-amber-900">
          Existing workloads keep running uninterrupted on the currently approved revision until all owning teams below approve this widening diff.
        </p>
        {addedBindingName && (
          <p className="text-xs font-medium text-amber-950">
            Proposed OIDC trust binding:{" "}
            <code className="font-mono">{addedBindingName}</code>
          </p>
        )}
      </div>

      <CopyValue
        sensitive={false}
        label="Proposed scope digest"
        prefix="DIGEST"
        value={changeRequest.proposed_scope_digest}
        className="border-amber-200 bg-white"
      />

      <div className="space-y-2">
        {(changeRequest.approvals ?? []).map((gate) => (
          <ApprovalGateRow
            key={gate.id}
            gate={gate}
            grantRevoked={grantRevoked}
            changeRequestId={changeRequest.id}
            busyKey={busyKey}
            onDecide={onDecide}
          />
        ))}
      </div>
    </section>
  );
}

/** Normalizes live approval snapshot fields by merging the latest GraphQL fetch with Grant props. */
function resolveApprovalSnapshot(
  grant: ExecutionGrant,
  data: GrantApprovalsResponse | null
) {
  // Prefer the dedicated approvals query snapshot once loaded; otherwise fall back to hydrated Grant fields.
  const base = data
    ? {
        status: data.approval_status,
        grantRev: data.grant_rev,
        scopeDigest: data.scope_digest,
        approvals: data.approvals,
        pendingCR: data.pending_change_request,
      }
    : {
        status: grant.approval_status,
        grantRev: grant.grant_rev,
        scopeDigest: grant.scope_digest,
        approvals: grant.approvals,
        pendingCR: grant.pending_change_request,
      };
  return {
    ...base,
    approvals: base.approvals ?? [],
    pendingCR: base.pendingCR ?? null,
    grantRevoked: base.status === "revoked" || Boolean(grant.revoked_at),
  };
}

/** Renders the live per-service and App approval gates section. */
function LiveApprovalGatesList({
  loading,
  hasData,
  approvals,
  grantRevoked,
  busyKey,
  onDecide,
  onRevokeApproval,
}: {
  loading: boolean;
  hasData: boolean;
  approvals: GrantServiceApproval[];
  grantRevoked: boolean;
  busyKey: string | null;
  onDecide: (
    gate: GrantServiceApproval,
    approve: boolean,
    changeRequestId?: string
  ) => void;
  onRevokeApproval: (gate: GrantServiceApproval) => void;
}) {
  if (loading && !hasData) {
    return (
      <div className="rounded-xl border border-slate-200 bg-white p-8 text-center text-sm text-slate-500">
        Loading approval gates…
      </div>
    );
  }
  if (approvals.length === 0) {
    return (
      <div className="rounded-xl border border-dashed border-slate-300 bg-white p-6 text-center">
        <p className="text-sm font-medium text-slate-900">
          No external team approval gates required
        </p>
        <p className="mt-1 text-xs text-slate-500">
          None of the services or Apps referenced by this Grant are locked to an external owning team.
        </p>
      </div>
    );
  }
  return (
    <div className="space-y-2.5">
      {approvals.map((gate) => (
        <ApprovalGateRow
          key={gate.id}
          gate={gate}
          grantRevoked={grantRevoked}
          busyKey={busyKey}
          onDecide={onDecide}
          onRevokeApproval={onRevokeApproval}
        />
      ))}
    </div>
  );
}

/** Displays live per-service/app approval gates, staged widening requests, and direct team approval actions. */
export function GrantApprovalsTab({
  grant,
  onReload,
}: {
  grant: ExecutionGrant;
  onReload: () => Promise<void>;
}) {
  const toast = useToast();
  const [data, setData] = useState<GrantApprovalsResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState("");
  const [busyKey, setBusyKey] = useState<string | null>(null);

  /** Fetches the latest live approvals and pending change request from GET /v1/grants/{id}/approvals. */
  const loadApprovals = useCallback(async () => {
    setLoading(true);
    setLoadError("");
    try {
      const response = await api.grants.getApprovals(grant.id);
      setData(response);
    } catch (err) {
      setLoadError(errorMessage(err, "Failed to load Grant approvals."));
    } finally {
      setLoading(false);
    }
  }, [grant.id]);

  useEffect(() => {
    void loadApprovals();
  }, [loadApprovals, grant.grant_rev, grant.approval_status]);

  /** Prompts for an optional reason and submits Approve or Reject for one approval gate. */
  async function handleDecide(
    gate: GrantServiceApproval,
    approve: boolean,
    changeRequestId?: string
  ) {
    const target = gateTargetInfo(gate);
    const verb = approve ? "Approve" : "Reject";
    const reason = await toast.prompt(
      `${verb} ${target.kind.toLowerCase()} "${target.label}" for Grant "${grant.name}"? (Optional reason)`,
      { placeholder: approve ? "Reviewed scope and bindings" : "Reason for rejection" }
    );
    // Cancel decision when operator dismisses the prompt dialog.
    if (reason === null) return;
    setBusyKey(gate.id);
    try {
      const payload = buildGateDecisionPayload(gate, reason, changeRequestId);
      if (approve) {
        await api.grants.approve(grant.id, payload);
        toast.success(`Approved "${target.label}".`);
      } else {
        await api.grants.reject(grant.id, payload);
        toast.success(`Rejected "${target.label}".`);
      }
      await Promise.all([loadApprovals(), onReload()]);
    } catch (err) {
      toast.error(errorMessage(err, `Failed to ${verb.toLowerCase()} gate.`));
    } finally {
      setBusyKey(null);
    }
  }

  /** Withdraws owning-team approval and synchronously kills all live minted tokens, static tokens, and sessions. */
  async function handleRevokeApproval(gate: GrantServiceApproval) {
    const target = gateTargetInfo(gate);
    const reason = await toast.prompt(
      `Withdraw team approval for "${target.label}"? This revokes Grant "${grant.name}" and IMMEDIATELY kills all live tokens, MCP sessions, and SSE streams.`,
      { placeholder: "Incident or rotation reason (optional)" }
    );
    // Abort instant-kill withdrawal when operator cancels.
    if (reason === null) return;
    setBusyKey(gate.id);
    try {
      const payload = buildGateDecisionPayload(gate, reason);
      await api.grants.revokeApproval(grant.id, payload);
      toast.success(`Withdrew approval for "${target.label}" and revoked Grant.`);
      await Promise.all([loadApprovals(), onReload()]);
    } catch (err) {
      toast.error(errorMessage(err, "Failed to withdraw approval."));
    } finally {
      setBusyKey(null);
    }
  }

  const snapshot = resolveApprovalSnapshot(grant, data);

  return (
    <div className="space-y-5">
      <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-slate-200 bg-white p-4">
        <div className="space-y-1">
          <div className="flex items-center gap-2">
            <span className="text-sm font-semibold text-slate-900">
              Approval state
            </span>
            <GrantStatusBadge status={snapshot.status} />
            <span className="font-mono text-xs text-slate-500">
              rev {snapshot.grantRev}
            </span>
          </div>
          <p className="text-xs text-slate-500">
            Active members of owning teams can approve, reject, or instantly revoke approval for their locked services or Apps.
          </p>
        </div>
        <div className="w-full max-w-sm">
          <CopyValue
            sensitive={false}
            label="Grant scope digest"
            prefix="DIGEST"
            value={snapshot.scopeDigest}
          />
        </div>
      </div>

      {loadError && (
        <div
          role="alert"
          className="rounded-xl border border-red-200 bg-red-50 p-4 text-sm text-red-700"
        >
          {loadError}
        </div>
      )}

      {snapshot.pendingCR && (
        <PendingChangeRequestPanel
          changeRequest={snapshot.pendingCR}
          grantRevoked={snapshot.grantRevoked}
          busyKey={busyKey}
          onDecide={handleDecide}
        />
      )}

      <section className="space-y-3">
        <h3 className="text-sm font-semibold text-slate-900">
          Service &amp; App approval gates
        </h3>
        <LiveApprovalGatesList
          loading={loading}
          hasData={Boolean(data)}
          approvals={snapshot.approvals}
          grantRevoked={snapshot.grantRevoked}
          busyKey={busyKey}
          onDecide={handleDecide}
          onRevokeApproval={handleRevokeApproval}
        />
      </section>
    </div>
  );
}
