import { useEffect, useState, type FormEvent } from "react";
import { createPortal } from "react-dom";
import { Loader2, Plus, ShieldCheck, Trash2, X } from "lucide-react";
import { FieldLabel } from "~/components/forms/FieldLabel";
import { Select } from "~/components/forms/Select";
import { useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import { useToast } from "~/components/Toast";
import {
  api,
  type ExecutionGrant,
  type GrantOIDCBinding,
  type GrantOIDCBindingCreateRequest,
  type OIDCClaimRule,
  type OIDCClaimRuleOp,
  type OIDCClaimScalar,
  type OIDCProvider,
} from "~/lib/api";
import { errorMessage } from "~/lib/buckets";
import { hasWorkspacePermission } from "~/lib/current-actor-access";
import {
  formatClaimRuleSummary,
  formatGrantDuration,
} from "~/lib/grants-codegen";
import { workspaceDialogHost } from "~/lib/workspace-dialog-host";

type BindingPreset = "github" | "k8s" | "gcp" | "custom";

interface CustomRuleDraft {
  id: number;
  targetType: "claim" | "path";
  target: string;
  op: OIDCClaimRuleOp;
  value: string;
}

interface BindingFormState {
  preset: BindingPreset;
  name: string;
  providerRef: string;
  ghOwnerId: string;
  ghRepoId: string;
  ghRepo: string;
  ghEnv: string;
  ghRef: string;
  ghWorkflowRef: string;
  k8sNamespace: string;
  k8sServiceAccount: string;
  gcpSub: string;
  gcpEmail: string;
  customRules: CustomRuleDraft[];
  actorProviderRef: string;
  actorAudience: string;
  actorClaimKey: string;
  maxTtlOverrideSec: string;
}

/** Builds clean initial OIDC binding form defaults for the selected preset. */
function initialBindingForm(
  preset: BindingPreset,
  providers: OIDCProvider[]
): BindingFormState {
  const preferredProvider = pickPresetProvider(preset, providers);
  return {
    preset,
    name: "",
    providerRef: preferredProvider,
    ghOwnerId: "",
    ghRepoId: "",
    ghRepo: "",
    ghEnv: "",
    ghRef: "",
    ghWorkflowRef: "",
    k8sNamespace: "",
    k8sServiceAccount: "",
    gcpSub: "",
    gcpEmail: "",
    customRules: [
      { id: 1, targetType: "claim", target: "sub", op: "eq", value: "" },
    ],
    actorProviderRef: "",
    actorAudience: "",
    actorClaimKey: "",
    maxTtlOverrideSec: "",
  };
}

/** Auto-selects a matching workspace OIDC provider when switching between GitHub and GCP presets. */
function pickPresetProvider(
  preset: BindingPreset,
  providers: OIDCProvider[]
): string {
  // Match GitHub Actions issuer or canonical name automatically when registered.
  if (preset === "github") {
    const match = providers.find(
      (p) =>
        p.issuer === "https://token.actions.githubusercontent.com" ||
        p.name === "github-actions"
    );
    return match?.id ?? "";
  }
  // Match GCP issuer or canonical name automatically when registered.
  if (preset === "gcp") {
    const match = providers.find(
      (p) => p.issuer === "https://accounts.google.com" || p.name === "gcp"
    );
    return match?.id ?? "";
  }
  return providers[0]?.id ?? "";
}

/** Compiles GitHub Actions preset fields into validated ClaimRules enforcing anti-confused-deputy rules. */
function compileGitHubRules(form: BindingFormState): OIDCClaimRule[] {
  const rules: OIDCClaimRule[] = [];
  const entries: Array<[string, string]> = [
    ["repository_owner_id", form.ghOwnerId.trim()],
    ["repository_id", form.ghRepoId.trim()],
    ["repository", form.ghRepo.trim()],
    ["environment", form.ghEnv.trim()],
    ["ref", form.ghRef.trim()],
    ["job_workflow_ref", form.ghWorkflowRef.trim()],
  ];
  for (const [claim, val] of entries) {
    if (val) rules.push({ claim, op: "eq", value: val });
  }
  const hasImmutableId = Boolean(form.ghOwnerId.trim() || form.ghRepoId.trim());
  const hasScope = Boolean(
    form.ghRepo.trim() || form.ghRepoId.trim() || form.ghWorkflowRef.trim()
  );
  // Mirror Engine's GitHub anti-confused-deputy guardrail upfront for instant feedback.
  if (!hasImmutableId || !hasScope) {
    throw new Error(
      "GitHub Actions bindings require Owner ID or Repo ID plus Repository, Repo ID, or Workflow ref."
    );
  }
  return rules;
}

/** Compiles Kubernetes projected ServiceAccount fields into dual namespace + serviceAccount path rules. */
function compileK8sRules(form: BindingFormState): OIDCClaimRule[] {
  const ns = form.k8sNamespace.trim();
  const sa = form.k8sServiceAccount.trim();
  // Require both exact namespace and ServiceAccount names without wildcards or colons.
  if (!ns || !sa) {
    throw new Error("Kubernetes bindings require both namespace and serviceAccount.");
  }
  if (ns.includes("*") || ns.includes(":") || sa.includes("*") || sa.includes(":")) {
    throw new Error("Kubernetes namespace and serviceAccount cannot contain '*' or ':'.");
  }
  return [
    { path: ["kubernetes.io", "namespace"], op: "eq", value: ns },
    { path: ["kubernetes.io", "serviceaccount", "name"], op: "eq", value: sa },
  ];
}

/** Compiles GCP Workload Identity fields into sub and/or email + email_verified rules. */
function compileGcpRules(form: BindingFormState): OIDCClaimRule[] {
  const rules: OIDCClaimRule[] = [];
  const sub = form.gcpSub.trim();
  const email = form.gcpEmail.trim();
  if (sub) rules.push({ claim: "sub", op: "eq", value: sub });
  // Always pair GCP email pins with strict boolean email_verified === true.
  if (email) {
    rules.push({ claim: "email", op: "eq", value: email });
    rules.push({ claim: "email_verified", op: "eq", value: true });
  }
  if (rules.length === 0) {
    throw new Error("GCP bindings require at least a Subject ID (sub) or Service Account email.");
  }
  return rules;
}

/** Parses one custom scalar string preserving booleans when entered as true/false. */
function parseCustomScalar(raw: string): OIDCClaimScalar {
  const trimmed = raw.trim();
  if (trimmed === "true") return true;
  if (trimmed === "false") return false;
  return trimmed;
}

/** Compiles custom non-regex rule rows into validated OIDCClaimRule payloads. */
function compileCustomRules(rows: CustomRuleDraft[]): OIDCClaimRule[] {
  // Require at least one declarative claim predicate.
  if (rows.length === 0) {
    throw new Error("Add at least one claim rule.");
  }
  return rows.map((row, idx) => compileSingleCustomRule(row, idx));
}

/** Compiles one CustomRuleDraft row into a validated OIDCClaimRule. */
function compileSingleCustomRule(
  row: CustomRuleDraft,
  index: number
): OIDCClaimRule {
  const rawTarget = row.target.trim();
  if (!rawTarget) {
    throw new Error(`Rule #${index + 1} requires a claim name or path.`);
  }
  const targetField =
    row.targetType === "path"
      ? {
          path: rawTarget
            .split(".")
            .map((s) => s.trim())
            .filter(Boolean),
        }
      : { claim: rawTarget };
  // Exists takes no value operands.
  if (row.op === "exists") return { ...targetField, op: "exists" };
  // In splits comma-separated literal scalars into values[].
  if (row.op === "in") {
    const values = row.value
      .split(",")
      .map((item) => item.trim())
      .filter(Boolean)
      .map(parseCustomScalar);
    if (values.length === 0) {
      throw new Error(`Rule #${index + 1} requires comma-separated values.`);
    }
    return { ...targetField, op: "in", values };
  }
  if (!row.value.trim()) {
    throw new Error(`Rule #${index + 1} requires a match value.`);
  }
  return {
    ...targetField,
    op: row.op,
    value: row.op === "prefix" ? row.value.trim() : parseCustomScalar(row.value),
  };
}

/** Compiles the active preset into validated OIDCClaimRule predicates. */
function compilePresetClaimRules(form: BindingFormState): OIDCClaimRule[] {
  // Dispatch strictly by closed preset enum.
  switch (form.preset) {
    case "github":
      return compileGitHubRules(form);
    case "k8s":
      return compileK8sRules(form);
    case "gcp":
      return compileGcpRules(form);
    default:
      return compileCustomRules(form.customRules);
  }
}

/** Attaches optional actor verification and binding TTL override fields onto a binding create payload. */
function attachOptionalBindingOptions(
  payload: GrantOIDCBindingCreateRequest,
  form: BindingFormState
): GrantOIDCBindingCreateRequest {
  const next = { ...payload };
  if (form.actorProviderRef.trim()) {
    next.actor_provider_id = form.actorProviderRef.trim();
  }
  if (form.actorAudience.trim()) {
    next.actor_expected_audience = form.actorAudience.trim();
  }
  if (form.actorClaimKey.trim()) {
    next.actor_end_user_ref_claim = form.actorClaimKey.trim();
  }
  if (form.maxTtlOverrideSec.trim()) {
    const ttl = Number(form.maxTtlOverrideSec.trim());
    // Enforce Engine's 60..3600s binding TTL override bounds locally.
    if (!Number.isInteger(ttl) || ttl < 60 || ttl > 3600) {
      throw new Error("Max TTL override must be between 60 and 3600 seconds.");
    }
    next.max_ttl_override_sec = ttl;
  }
  return next;
}

/** Builds the POST /v1/grants/{id}/oidc-bindings request payload from form state. */
function buildAddBindingPayload(
  form: BindingFormState
): GrantOIDCBindingCreateRequest {
  const name = form.name.trim();
  const providerRef = form.providerRef.trim();
  if (!name) throw new Error("Binding name is required.");
  if (!providerRef) throw new Error("Select or enter an OIDC provider.");
  const claimRules = compilePresetClaimRules(form);
  return attachOptionalBindingOptions(
    { name, oidc_provider_id: providerRef, claim_rules: claimRules },
    form
  );
}

/** Renders GitHub Actions preset claim inputs. */
function GitHubPresetFields({
  form,
  onChange,
}: {
  form: BindingFormState;
  onChange: (updater: (prev: BindingFormState) => BindingFormState) => void;
}) {
  return (
    <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
      <div>
        <label className="block text-xs font-medium text-slate-700">
          <FieldLabel>Owner ID (repository_owner_id)</FieldLabel>
        </label>
        <input
          value={form.ghOwnerId}
          onChange={(e) =>
            onChange((prev) => ({ ...prev, ghOwnerId: e.target.value }))
          }
          placeholder="e.g. 12345678"
          className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-1.5 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
        />
      </div>
      <div>
        <label className="block text-xs font-medium text-slate-700">
          <FieldLabel>Repo ID (repository_id)</FieldLabel>
        </label>
        <input
          value={form.ghRepoId}
          onChange={(e) =>
            onChange((prev) => ({ ...prev, ghRepoId: e.target.value }))
          }
          placeholder="Optional immutable repo ID"
          className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-1.5 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
        />
      </div>
      <div>
        <label className="block text-xs font-medium text-slate-700">
          <FieldLabel>Repository (owner/repo)</FieldLabel>
        </label>
        <input
          value={form.ghRepo}
          onChange={(e) =>
            onChange((prev) => ({ ...prev, ghRepo: e.target.value }))
          }
          placeholder="acme/billing-service"
          className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-1.5 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
        />
      </div>
      <div>
        <label className="block text-xs font-medium text-slate-700">
          <FieldLabel>Environment</FieldLabel>
        </label>
        <input
          value={form.ghEnv}
          onChange={(e) =>
            onChange((prev) => ({ ...prev, ghEnv: e.target.value }))
          }
          placeholder="Optional, e.g. production"
          className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-1.5 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
        />
      </div>
      <div>
        <label className="block text-xs font-medium text-slate-700">
          <FieldLabel>Git ref</FieldLabel>
        </label>
        <input
          value={form.ghRef}
          onChange={(e) =>
            onChange((prev) => ({ ...prev, ghRef: e.target.value }))
          }
          placeholder="Optional, e.g. refs/heads/main"
          className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-1.5 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
        />
      </div>
      <div>
        <label className="block text-xs font-medium text-slate-700">
          <FieldLabel>Workflow ref</FieldLabel>
        </label>
        <input
          value={form.ghWorkflowRef}
          onChange={(e) =>
            onChange((prev) => ({ ...prev, ghWorkflowRef: e.target.value }))
          }
          placeholder="Optional job_workflow_ref"
          className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-1.5 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
        />
      </div>
    </div>
  );
}

/** Renders Kubernetes SA, GCP, or custom claim-rule inputs based on the active preset. */
function BindingPresetFields({
  form,
  onChange,
}: {
  form: BindingFormState;
  onChange: (updater: (prev: BindingFormState) => BindingFormState) => void;
}) {
  if (form.preset === "github") {
    return <GitHubPresetFields form={form} onChange={onChange} />;
  }
  if (form.preset === "k8s") {
    return (
      <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
        <div>
          <label className="block text-xs font-medium text-slate-700">
            <FieldLabel required>Namespace</FieldLabel>
          </label>
          <input
            value={form.k8sNamespace}
            onChange={(e) =>
              onChange((prev) => ({ ...prev, k8sNamespace: e.target.value }))
            }
            placeholder="e.g. payments"
            className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-1.5 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
          />
        </div>
        <div>
          <label className="block text-xs font-medium text-slate-700">
            <FieldLabel required>ServiceAccount name</FieldLabel>
          </label>
          <input
            value={form.k8sServiceAccount}
            onChange={(e) =>
              onChange((prev) => ({
                ...prev,
                k8sServiceAccount: e.target.value,
              }))
            }
            placeholder="e.g. billing-worker"
            className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-1.5 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
          />
        </div>
      </div>
    );
  }
  if (form.preset === "gcp") {
    return (
      <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
        <div>
          <label className="block text-xs font-medium text-slate-700">
            <FieldLabel>Subject ID (sub)</FieldLabel>
          </label>
          <input
            value={form.gcpSub}
            onChange={(e) =>
              onChange((prev) => ({ ...prev, gcpSub: e.target.value }))
            }
            placeholder="Immutable Google numeric sub"
            className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-1.5 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
          />
        </div>
        <div>
          <label className="block text-xs font-medium text-slate-700">
            <FieldLabel>Service account email</FieldLabel>
          </label>
          <input
            value={form.gcpEmail}
            onChange={(e) =>
              onChange((prev) => ({ ...prev, gcpEmail: e.target.value }))
            }
            placeholder="worker@project.iam.gserviceaccount.com"
            className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-1.5 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
          />
        </div>
      </div>
    );
  }
  return <CustomClaimRulesEditor rules={form.customRules} onChange={onChange} />;
}

/** Renders a structured non-regex claim rule editor for custom OIDC bindings. */
function CustomClaimRulesEditor({
  rules,
  onChange,
}: {
  rules: CustomRuleDraft[];
  onChange: (updater: (prev: BindingFormState) => BindingFormState) => void;
}) {
  /** Updates one field on a specific custom rule row. */
  function updateRule(id: number, patch: Partial<CustomRuleDraft>) {
    onChange((prev) => ({
      ...prev,
      customRules: prev.customRules.map((row) =>
        row.id === id ? { ...row, ...patch } : row
      ),
    }));
  }

  /** Appends a fresh custom rule row with a unique local key. */
  function addRule() {
    const nextId =
      rules.reduce((max, row) => Math.max(max, row.id), 0) + 1;
    onChange((prev) => ({
      ...prev,
      customRules: [
        ...prev.customRules,
        { id: nextId, targetType: "claim", target: "", op: "eq", value: "" },
      ],
    }));
  }

  return (
    <div className="space-y-2">
      <div className="flex items-center justify-between">
        <span className="text-xs font-medium text-slate-700">
          Claim rules (at least one strong identity claim required)
        </span>
        <button
          type="button"
          onClick={addRule}
          className="inline-flex items-center gap-1 text-xs font-medium text-slate-700 hover:text-slate-950 cursor-pointer"
        >
          <Plus className="h-3.5 w-3.5" />
          Add rule
        </button>
      </div>
      {rules.map((row) => (
        <div
          key={row.id}
          className="grid grid-cols-1 gap-2 rounded-lg border border-slate-200 bg-slate-50/70 p-2.5 sm:grid-cols-[100px_1fr_110px_1fr_auto]"
        >
          <Select
            aria-label="Rule target type"
            density="compact"
            value={row.targetType}
            onChange={(e) =>
              updateRule(row.id, {
                targetType: e.target.value as "claim" | "path",
              })
            }
          >
            <option value="claim">Claim</option>
            <option value="path">Path</option>
          </Select>
          <input
            value={row.target}
            onChange={(e) => updateRule(row.id, { target: e.target.value })}
            placeholder={row.targetType === "path" ? "a.b.c" : "sub"}
            className="rounded-md border border-slate-200 bg-white px-2.5 py-1.5 text-xs font-mono"
          />
          <Select
            aria-label="Claim rule operator"
            density="compact"
            value={row.op}
            onChange={(e) =>
              updateRule(row.id, { op: e.target.value as OIDCClaimRuleOp })
            }
          >
            <option value="eq">eq</option>
            <option value="in">in</option>
            <option value="contains">contains</option>
            <option value="prefix">prefix</option>
            <option value="exists">exists</option>
          </Select>
          <input
            value={row.value}
            disabled={row.op === "exists"}
            onChange={(e) => updateRule(row.id, { value: e.target.value })}
            placeholder={
              row.op === "in"
                ? "val1, val2"
                : row.op === "prefix"
                  ? "org/repo/"
                  : "expected value"
            }
            className="rounded-md border border-slate-200 bg-white px-2.5 py-1.5 text-xs font-mono disabled:bg-slate-100"
          />
          <button
            type="button"
            disabled={rules.length <= 1}
            onClick={() =>
              onChange((prev) => ({
                ...prev,
                customRules: prev.customRules.filter((r) => r.id !== row.id),
              }))
            }
            aria-label="Remove rule"
            className="rounded-md p-1.5 text-slate-400 hover:bg-slate-200/70 hover:text-slate-700 disabled:opacity-30 cursor-pointer"
          >
            <X className="h-3.5 w-3.5" />
          </button>
        </div>
      ))}
    </div>
  );
}

/** Portaled modal for attaching a new OIDC trust binding to an Execution Grant. */
function AddOIDCBindingModal({
  grant,
  open,
  providers,
  onClose,
  onApplied,
}: {
  grant: ExecutionGrant;
  open: boolean;
  providers: OIDCProvider[];
  onClose: () => void;
  onApplied: (staged: boolean) => void;
}) {
  const [form, setForm] = useState<BindingFormState>(() =>
    initialBindingForm("github", providers)
  );
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    // Reset draft whenever the modal opens so stale rules never leak between Grants.
    if (open) {
      setForm(initialBindingForm("github", providers));
      setError("");
      setSaving(false);
    }
  }, [open, providers]);

  if (!open) return null;

  /** Changes the binding preset while preserving entered binding name. */
  function selectPreset(preset: BindingPreset) {
    setForm((prev) => ({
      ...initialBindingForm(preset, providers),
      name: prev.name,
    }));
    setError("");
  }

  /** Submits POST /v1/grants/{id}/oidc-bindings and handles both 201 immediate and 202 staged responses. */
  async function handleSubmit(event: FormEvent) {
    event.preventDefault();
    if (saving) return;
    setError("");
    let payload: GrantOIDCBindingCreateRequest;
    try {
      payload = buildAddBindingPayload(form);
    } catch (err) {
      setError(errorMessage(err, "Invalid OIDC binding configuration."));
      return;
    }
    setSaving(true);
    try {
      const response = await api.grants.addOIDCBinding(grant.id, payload);
      // Detect HTTP 202 staged widening change request vs HTTP 201 immediate attachment.
      const staged = response.status === "pending_approval";
      onApplied(staged);
      onClose();
    } catch (err) {
      setError(errorMessage(err, "Failed to add OIDC trust binding."));
    } finally {
      setSaving(false);
    }
  }

  const workloadProviders = providers.filter((p) => p.usage !== "actor");
  const actorProviders = providers.filter((p) => p.usage !== "workload");

  return createPortal(
    <div
      data-fused-workspace-dialog
      className="fixed inset-0 z-50 flex items-center justify-center p-4"
    >
      <div
        className="absolute inset-0 bg-slate-900/40 backdrop-blur-sm"
        onClick={saving ? undefined : onClose}
      />
      <form
        onSubmit={handleSubmit}
        role="dialog"
        aria-modal="true"
        aria-labelledby="add-oidc-binding-title"
        className="relative flex max-h-[90vh] w-full max-w-2xl flex-col overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xl"
      >
        <div className="flex items-center justify-between border-b border-slate-100 px-6 py-4">
          <div>
            <h2
              id="add-oidc-binding-title"
              className="text-lg font-semibold text-slate-900"
            >
              Add OIDC trust binding
            </h2>
            <p className="text-xs text-slate-500">
              Bind a trusted workload identity issuer and anti-confused-deputy claim rules to this Grant.
            </p>
          </div>
          <button
            type="button"
            onClick={onClose}
            disabled={saving}
            aria-label="Close"
            className="rounded-md p-1.5 text-slate-400 hover:bg-slate-100 hover:text-slate-600 cursor-pointer"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        <div className="flex-1 space-y-4 overflow-y-auto px-6 py-5">
          <div>
            <span className="block text-xs font-medium text-slate-600">
              Workload preset
            </span>
            <div className="mt-1.5 flex flex-wrap gap-2">
              {(
                [
                  ["github", "GitHub Actions"],
                  ["k8s", "Kubernetes SA"],
                  ["gcp", "GCP"],
                  ["custom", "Custom"],
                ] as const
              ).map(([key, label]) => (
                <button
                  key={key}
                  type="button"
                  onClick={() => selectPreset(key)}
                  className={`rounded-lg border px-3 py-1.5 text-xs font-medium transition-colors cursor-pointer ${
                    form.preset === key
                      ? "border-slate-900 bg-slate-900 text-white"
                      : "border-slate-200 bg-white text-slate-700 hover:bg-slate-50"
                  }`}
                >
                  {label}
                </button>
              ))}
            </div>
          </div>

          <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
            <div>
              <label
                htmlFor="oidc-binding-name"
                className="block text-sm font-medium text-slate-700"
              >
                <FieldLabel required>Binding name</FieldLabel>
              </label>
              <input
                id="oidc-binding-name"
                required
                autoFocus
                value={form.name}
                onChange={(e) =>
                  setForm((prev) => ({ ...prev, name: e.target.value }))
                }
                placeholder="e.g. github-prod-deploy"
                className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-2 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
              />
            </div>

            <div>
              <label
                htmlFor="oidc-binding-provider"
                className="block text-sm font-medium text-slate-700"
              >
                <FieldLabel required>OIDC provider</FieldLabel>
              </label>
              {/* Use Select when providers are available; fall back to text input if provider listing is unavailable. */}
              {workloadProviders.length > 0 ? (
                <Select
                  id="oidc-binding-provider"
                  className="mt-1 w-full"
                  value={form.providerRef}
                  onChange={(e) =>
                    setForm((prev) => ({
                      ...prev,
                      providerRef: e.target.value,
                    }))
                  }
                >
                  <option value="">Select a provider…</option>
                  {workloadProviders.map((provider) => (
                    <option key={provider.id} value={provider.id}>
                      {provider.name} ({provider.issuer})
                    </option>
                  ))}
                </Select>
              ) : (
                <input
                  id="oidc-binding-provider"
                  required
                  value={form.providerRef}
                  onChange={(e) =>
                    setForm((prev) => ({
                      ...prev,
                      providerRef: e.target.value,
                    }))
                  }
                  placeholder="Provider name or UUID (e.g. github-actions)"
                  className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-2 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
                />
              )}
            </div>
          </div>

          <div className="rounded-lg border border-slate-200 bg-slate-50/50 p-4">
            <BindingPresetFields form={form} onChange={setForm} />
          </div>

          <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
            <div>
              <label className="block text-xs font-medium text-slate-700">
                <FieldLabel>Actor IdP (optional)</FieldLabel>
              </label>
              {actorProviders.length > 0 ? (
                <Select
                  className="mt-1 w-full"
                  density="compact"
                  value={form.actorProviderRef}
                  onChange={(e) =>
                    setForm((prev) => ({
                      ...prev,
                      actorProviderRef: e.target.value,
                    }))
                  }
                >
                  <option value="">None</option>
                  {actorProviders.map((provider) => (
                    <option key={provider.id} value={provider.id}>
                      {provider.name}
                    </option>
                  ))}
                </Select>
              ) : (
                <input
                  value={form.actorProviderRef}
                  onChange={(e) =>
                    setForm((prev) => ({
                      ...prev,
                      actorProviderRef: e.target.value,
                    }))
                  }
                  placeholder="Optional actor provider"
                  className="mt-1 w-full rounded-lg border border-slate-200 px-2.5 py-1.5 text-xs font-mono"
                />
              )}
            </div>

            <div>
              <label className="block text-xs font-medium text-slate-700">
                <FieldLabel>Actor claim key</FieldLabel>
              </label>
              <input
                value={form.actorClaimKey}
                onChange={(e) =>
                  setForm((prev) => ({
                    ...prev,
                    actorClaimKey: e.target.value,
                  }))
                }
                placeholder="Default: sub"
                className="mt-1 w-full rounded-lg border border-slate-200 px-2.5 py-1.5 text-xs font-mono"
              />
            </div>

            <div>
              <label className="block text-xs font-medium text-slate-700">
                <FieldLabel>Max TTL override (sec)</FieldLabel>
              </label>
              <input
                type="number"
                min={60}
                max={3600}
                value={form.maxTtlOverrideSec}
                onChange={(e) =>
                  setForm((prev) => ({
                    ...prev,
                    maxTtlOverrideSec: e.target.value,
                  }))
                }
                placeholder="Inherit Grant max"
                className="mt-1 w-full rounded-lg border border-slate-200 px-2.5 py-1.5 text-xs"
              />
            </div>
          </div>

          {error && (
            <p
              role="alert"
              className="rounded-lg border border-red-200 bg-red-50 px-3.5 py-2.5 text-sm text-red-700"
            >
              {error}
            </p>
          )}
        </div>

        <div className="flex items-center justify-end gap-2 border-t border-slate-100 px-6 py-4">
          <button
            type="button"
            onClick={onClose}
            disabled={saving}
            className="rounded-lg border border-slate-200 px-4 py-2 text-sm font-medium text-slate-600 hover:bg-slate-50 cursor-pointer"
          >
            Cancel
          </button>
          <button
            type="submit"
            disabled={saving || !form.name.trim() || !form.providerRef.trim()}
            className="inline-flex items-center gap-2 rounded-lg bg-slate-950 px-4 py-2 text-sm font-medium text-white shadow-sm hover:bg-slate-800 disabled:opacity-50 cursor-pointer"
          >
            {saving ? (
              <Loader2 className="h-4 w-4 animate-spin" />
            ) : (
              <ShieldCheck className="h-4 w-4" />
            )}
            {saving ? "Attaching…" : "Add OIDC binding"}
          </button>
        </div>
      </form>
    </div>,
    workspaceDialogHost()
  );
}

/** Renders one attached OIDC trust binding card with claim rules, actor IdP metadata, and remove action. */
function OIDCBindingRowCard({
  binding,
  canManage,
  removing,
  onRemove,
}: {
  binding: GrantOIDCBinding;
  canManage: boolean;
  removing: boolean;
  onRemove: (binding: GrantOIDCBinding) => void;
}) {
  const actorProvider = binding.actor_provider_name || binding.actor_provider_id;
  return (
    <div className="rounded-xl border border-slate-200 bg-white p-4 space-y-2.5">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0 space-y-1">
          <div className="flex flex-wrap items-center gap-2">
            <span className="font-mono text-sm font-semibold text-slate-900">
              {binding.name}
            </span>
            <span className="rounded-full border border-slate-200 bg-slate-50 px-2 py-0.5 text-[11px] font-medium text-slate-700">
              {binding.provider_name || binding.oidc_provider_id}
            </span>
            {binding.max_ttl_override_sec && (
              <span className="rounded-full border border-slate-200 bg-slate-50 px-2 py-0.5 text-[11px] text-slate-600">
                Max TTL {formatGrantDuration(binding.max_ttl_override_sec)}
              </span>
            )}
          </div>
          {binding.provider_issuer && (
            <p className="break-all font-mono text-xs text-slate-500">
              {binding.provider_issuer}
            </p>
          )}
        </div>

        {canManage && (
          <button
            type="button"
            onClick={() => onRemove(binding)}
            disabled={removing}
            className="inline-flex items-center gap-1 rounded-lg border border-red-200 bg-white px-2.5 py-1.5 text-xs font-medium text-red-700 hover:bg-red-50 disabled:opacity-50 cursor-pointer"
          >
            {removing ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" />
            ) : (
              <Trash2 className="h-3.5 w-3.5" />
            )}
            Remove
          </button>
        )}
      </div>

      <div className="flex flex-wrap gap-1.5">
        {(binding.claim_rules ?? []).map((rule, idx) => (
          <span
            key={`${binding.id}-rule-${idx}`}
            className="rounded-md border border-slate-200 bg-slate-50 px-2 py-0.5 font-mono text-xs text-slate-700"
          >
            {formatClaimRuleSummary(rule)}
          </span>
        ))}
      </div>

      {actorProvider && (
        <p className="text-xs text-slate-500">
          Actor IdP:{" "}
          <code className="font-mono text-slate-700">{actorProvider}</code> (claim{" "}
          <code className="font-mono text-slate-700">
            {binding.actor_end_user_ref_claim || "sub"}
          </code>
          )
        </p>
      )}
    </div>
  );
}

/** Displays and manages OIDC workload trust bindings attached to an Execution Grant. */
export function GrantOIDCBindingsTab({
  grant,
  canManage,
  onReload,
}: {
  grant: ExecutionGrant;
  canManage: boolean;
  onReload: () => Promise<void>;
}) {
  const toast = useToast();
  const { access } = useCurrentActorAccess();
  const canReadProviders =
    hasWorkspacePermission(access, "access.read") ||
    hasWorkspacePermission(access, "access.manage");
  const [providers, setProviders] = useState<OIDCProvider[]>([]);
  const [modalOpen, setModalOpen] = useState(false);
  const [removingId, setRemovingId] = useState<string | null>(null);

  useEffect(() => {
    // Load available providers only when the actor can manage bindings and read workspace OIDC providers.
    if (!canManage || !canReadProviders) return;
    let active = true;
    api.oidcProviders
      .list()
      .then(({ providers: list }) => {
        if (active) setProviders(list);
      })
      .catch(() => {
        if (active) setProviders([]);
      });
    return () => {
      active = false;
    };
  }, [canManage, canReadProviders]);

  /** Confirms and removes one OIDC binding (narrowing the Grant and bumping grant_rev). */
  async function handleRemove(binding: GrantOIDCBinding) {
    const confirmed = await toast.confirm(
      `Remove OIDC binding "${binding.name}"? This bumps grant_rev and invalidates minted tokens issued under older revisions.`,
      { confirmLabel: "Remove binding" }
    );
    if (!confirmed) return;
    setRemovingId(binding.id);
    try {
      await api.grants.deleteOIDCBinding(grant.id, binding.id);
      toast.success(`Removed OIDC binding "${binding.name}".`);
      await onReload();
    } catch (err) {
      toast.error(errorMessage(err, "Failed to remove OIDC binding."));
    } finally {
      setRemovingId(null);
    }
  }

  const isRevoked = grant.approval_status === "revoked" || Boolean(grant.revoked_at);

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className="text-sm font-semibold text-slate-900">
            OIDC workload trust bindings
          </h2>
          <p className="text-xs text-slate-500">
            Workloads matching these issuers and claim predicates can exchange signed OIDC assertions for short-lived Fused runtime JWTs.
          </p>
        </div>
        {canManage && !isRevoked && (
          <button
            type="button"
            onClick={() => setModalOpen(true)}
            className="inline-flex h-9 items-center gap-2 rounded-md border border-slate-950 bg-slate-950 px-3 text-sm font-medium text-white shadow-sm hover:bg-slate-800 cursor-pointer"
          >
            <Plus className="h-4 w-4" />
            Add OIDC binding
          </button>
        )}
      </div>

      {(grant.oidc_bindings ?? []).length === 0 ? (
        <div className="rounded-xl border border-dashed border-slate-300 bg-white p-8 text-center">
          <p className="text-sm font-medium text-slate-900">
            No OIDC trust bindings attached yet
          </p>
          <p className="mt-1 text-xs text-slate-500">
            Attach GitHub Actions, Kubernetes ServiceAccount, GCP, or custom OIDC rules for keyless runtime exchange.
          </p>
        </div>
      ) : (
        <div className="space-y-3">
          {(grant.oidc_bindings ?? []).map((binding) => (
            <OIDCBindingRowCard
              key={binding.id}
              binding={binding}
              canManage={canManage}
              removing={removingId === binding.id}
              onRemove={handleRemove}
            />
          ))}
        </div>
      )}

      <AddOIDCBindingModal
        grant={grant}
        open={modalOpen}
        providers={providers}
        onClose={() => setModalOpen(false)}
        onApplied={(staged) => {
          // Explain staged zero-downtime approval vs immediate attachment clearly.
          if (staged) {
            toast.info(
              "OIDC binding staged as a zero-downtime change request awaiting owning-team approval."
            );
          } else {
            toast.success("OIDC trust binding attached to this Grant.");
          }
          void onReload();
        }}
      />
    </div>
  );
}
