import { useEffect, useState, type FormEvent, type KeyboardEvent } from "react";
import { createPortal } from "react-dom";
import { Loader2, Plus, X } from "lucide-react";
import { FieldLabel } from "~/components/forms/FieldLabel";
import { Select } from "~/components/forms/Select";
import { useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import {
  api,
  type ActivatedService,
  type BucketSummary,
  type CreateExecutionGrantRequest,
  type ExecutionGrant,
  type ExecutionGrantActorMode,
} from "~/lib/api";
import { errorMessage, readBuckets, readWorkspaceServices } from "~/lib/buckets";
import {
  hasAnyPermission,
  hasWorkspacePermission,
} from "~/lib/current-actor-access";
import { listTeams, type Team } from "~/lib/teams";
import { workspaceDialogHost } from "~/lib/workspace-dialog-host";

const TRANSPORT_OPTIONS: ReadonlyArray<{
  value: "runtime" | "mcp" | "webhooks";
  label: string;
}> = [
  { value: "runtime", label: "Runtime API" },
  { value: "mcp", label: "Hosted MCP" },
  { value: "webhooks", label: "Webhooks" },
];

interface CreateGrantFormState {
  name: string;
  ownerTeamId: string;
  defaultBucketId: string;
  allow: string[];
  events: string[];
  transports: string[];
  actorMode: ExecutionGrantActorMode;
  defaultTtlSec: string;
  maxTtlSec: string;
  rateLimitRpm: string;
  concurrencyLimit: string;
  allowStaticTokens: boolean;
  allowDeveloperMint: boolean;
  canDelegate: boolean;
  maxChildTtlSec: string;
}

/** Returns clean default form values aligned with Engine's fail-closed Execution Grant defaults. */
function initialFormState(): CreateGrantFormState {
  return {
    name: "",
    ownerTeamId: "",
    defaultBucketId: "",
    allow: [],
    events: [],
    transports: ["runtime", "mcp"],
    actorMode: "none",
    defaultTtlSec: "600",
    maxTtlSec: "900",
    rateLimitRpm: "",
    concurrencyLimit: "",
    allowStaticTokens: false,
    allowDeveloperMint: false,
    canDelegate: false,
    maxChildTtlSec: "",
  };
}

/** Parses an optional positive whole-number string field, throwing a clear error on invalid input. */
function parseOptionalPositiveInt(
  raw: string,
  label: string
): number | undefined {
  const trimmed = raw.trim();
  // Blank optional numeric fields are omitted so Engine applies its defaults.
  if (!trimmed) return undefined;
  const parsed = Number(trimmed);
  if (!Number.isInteger(parsed) || parsed <= 0) {
    throw new Error(`${label} must be a positive whole number.`);
  }
  return parsed;
}

/** Appends unique trimmed comma- or whitespace-delimited scope chips without duplicates. */
function appendUniqueTokens(existing: string[], rawInput: string): string[] {
  const additions = rawInput
    .split(/[\s,]+/)
    .map((item) => item.trim())
    .filter(Boolean);
  // Skip updates when input contains no non-blank entries.
  if (additions.length === 0) return existing;
  const seen = new Set(existing);
  const next = [...existing];
  for (const token of additions) {
    if (!seen.has(token)) {
      seen.add(token);
      next.push(token);
    }
  }
  return next;
}

/** Builds and validates the POST /v1/grants JSON body from form state. */
function buildCreateGrantPayload(
  form: CreateGrantFormState
): CreateExecutionGrantRequest {
  const name = form.name.trim();
  // Require a non-empty grant name before contacting Engine.
  if (!name) throw new Error("Grant name is required.");
  // Require at least one allowed operation or webhook event to avoid empty no-op grants.
  if (form.allow.length === 0 && form.events.length === 0) {
    throw new Error("Add at least one allowed operation or webhook event.");
  }
  // Require at least one runtime transport.
  if (form.transports.length === 0) {
    throw new Error("Select at least one transport.");
  }
  const defaultTtlSec = parseOptionalPositiveInt(form.defaultTtlSec, "Default TTL");
  const maxTtlSec = parseOptionalPositiveInt(form.maxTtlSec, "Max TTL");
  // Catch inverted TTL bounds locally before submitting.
  if (defaultTtlSec && maxTtlSec && defaultTtlSec > maxTtlSec) {
    throw new Error("Default TTL cannot exceed Max TTL.");
  }
  const actorRequired = form.actorMode === "required";
  const payload: CreateExecutionGrantRequest = {
    name,
    allow: form.allow,
    events: form.events,
    transports: form.transports,
    actor_mode: form.actorMode,
    default_ttl_sec: defaultTtlSec,
    max_ttl_sec: maxTtlSec,
    // Enforce Engine invariant: actor-less static or developer-minted tokens are disabled when actor_mode=required.
    allow_static_tokens: actorRequired ? false : form.allowStaticTokens,
    allow_developer_mint: actorRequired ? false : form.allowDeveloperMint,
    can_delegate: form.canDelegate,
  };
  return attachOptionalGrantFields(payload, form);
}

/** Attaches optional bucket, team, quota, and child-TTL fields only when configured. */
function attachOptionalGrantFields(
  payload: CreateExecutionGrantRequest,
  form: CreateGrantFormState
): CreateExecutionGrantRequest {
  const next = { ...payload };
  // Forward optional bucket and owning-team references only when explicitly selected.
  if (form.defaultBucketId) next.default_bucket_id = form.defaultBucketId;
  if (form.ownerTeamId) next.owner_team_id = form.ownerTeamId;
  const rateLimitRpm = parseOptionalPositiveInt(form.rateLimitRpm, "Rate limit RPM");
  const concurrencyLimit = parseOptionalPositiveInt(form.concurrencyLimit, "Concurrency limit");
  if (rateLimitRpm) next.rate_limit_rpm = rateLimitRpm;
  if (concurrencyLimit) next.concurrency_limit = concurrencyLimit;
  // Only forward max_child_ttl_sec when delegation is enabled.
  if (form.canDelegate) {
    const maxChildTtl = parseOptionalPositiveInt(form.maxChildTtlSec, "Max child TTL");
    if (maxChildTtl) next.max_child_ttl_sec = maxChildTtl;
  }
  return next;
}

/** Loads authorized bucket, service, and team selector options when the dialog opens. */
function useCreateGrantSelectors(open: boolean) {
  const { access } = useCurrentActorAccess();
  const [buckets, setBuckets] = useState<BucketSummary[]>([]);
  const [services, setServices] = useState<ActivatedService[]>([]);
  const [teams, setTeams] = useState<Team[]>([]);

  const canReadBuckets = hasAnyPermission(access, "bucket.read");
  const canReadServices = hasAnyPermission(access, "service.read");
  const canReadTeams = hasWorkspacePermission(access, "access.read");

  useEffect(() => {
    // Avoid background fetches while the create modal is closed.
    if (!open) return;
    let active = true;
    // Load each selector list strictly behind its own permission boundary.
    if (canReadBuckets) {
      readBuckets(100, 0)
        .then((res) => {
          if (active) setBuckets(res.bucketSummaries);
        })
        .catch(() => {
          if (active) setBuckets([]);
        });
    }
    if (canReadServices) {
      readWorkspaceServices()
        .then((list) => {
          if (active) setServices(list);
        })
        .catch(() => {
          if (active) setServices([]);
        });
    }
    if (canReadTeams) {
      listTeams("", false)
        .then((page) => {
          if (active) setTeams(page.items.filter((t) => t.status === "active"));
        })
        .catch(() => {
          if (active) setTeams([]);
        });
    }
    return () => {
      active = false;
    };
  }, [open, canReadBuckets, canReadServices, canReadTeams]);

  return { buckets, services, teams, canReadBuckets, canReadServices, canReadTeams };
}

/** Renders removable scope chips for operations or webhook events. */
function ScopeChipList({
  items,
  onRemove,
  emptyHint,
}: {
  items: string[];
  onRemove: (item: string) => void;
  emptyHint: string;
}) {
  // Show a quiet helper hint when no scope items have been added yet.
  if (items.length === 0) {
    return <p className="text-xs text-slate-400">{emptyHint}</p>;
  }
  return (
    <div className="flex flex-wrap gap-1.5">
      {items.map((item) => (
        <span
          key={item}
          className="inline-flex items-center gap-1 rounded-md border border-slate-200 bg-slate-100 px-2 py-0.5 font-mono text-xs text-slate-800"
        >
          {item}
          <button
            type="button"
            onClick={() => onRemove(item)}
            aria-label={`Remove ${item}`}
            className="rounded text-slate-400 hover:text-slate-700 cursor-pointer"
          >
            <X className="h-3 w-3" />
          </button>
        </span>
      ))}
    </div>
  );
}

/** Renders the service & operation picker plus free-form allowlist and event inputs. */
function GrantScopeSection({
  form,
  services,
  onChange,
}: {
  form: CreateGrantFormState;
  services: ActivatedService[];
  onChange: (updater: (prev: CreateGrantFormState) => CreateGrantFormState) => void;
}) {
  const [selectedServiceSlug, setSelectedServiceSlug] = useState("");
  const [serviceOpInput, setServiceOpInput] = useState("");
  const [freeformOpInput, setFreeformOpInput] = useState("");
  const [eventInput, setEventInput] = useState("");

  /** Combines the selected workspace service slug and operation name into a canonical allowlist chip. */
  function addServiceOperation() {
    const op = serviceOpInput.trim() || "*";
    // Require a selected service before creating a service:operation entry.
    if (!selectedServiceSlug) return;
    onChange((prev) => ({
      ...prev,
      allow: appendUniqueTokens(prev.allow, `${selectedServiceSlug}:${op}`),
    }));
    setServiceOpInput("");
  }

  /** Commits typed free-form operation chips on button click or Enter key. */
  function commitFreeformOp() {
    if (!freeformOpInput.trim()) return;
    onChange((prev) => ({
      ...prev,
      allow: appendUniqueTokens(prev.allow, freeformOpInput),
    }));
    setFreeformOpInput("");
  }

  /** Commits typed webhook event chips on button click or Enter key. */
  function commitEvents() {
    if (!eventInput.trim()) return;
    onChange((prev) => ({
      ...prev,
      events: appendUniqueTokens(prev.events, eventInput),
    }));
    setEventInput("");
  }

  /** Prevents Enter inside chip inputs from prematurely submitting the outer modal form. */
  function handleChipKeyDown(
    event: KeyboardEvent<HTMLInputElement>,
    commit: () => void
  ) {
    if (event.key === "Enter" || event.key === ",") {
      event.preventDefault();
      commit();
    }
  }

  return (
    <div className="space-y-4 rounded-lg border border-slate-200 bg-slate-50/50 p-4">
      <div className="space-y-2">
        <label className="block text-sm font-medium text-slate-700">
          <FieldLabel required>Allowed operations</FieldLabel>
        </label>
        {/* Offer quick workspace service picker when the actor can read workspace services. */}
        {services.length > 0 && (
          <div className="grid grid-cols-1 gap-2 sm:grid-cols-[1fr_1fr_auto]">
            <Select
              aria-label="Workspace service"
              value={selectedServiceSlug}
              onChange={(e) => setSelectedServiceSlug(e.target.value)}
            >
              <option value="">Pick a workspace service…</option>
              {services.map((svc) => (
                <option key={svc.id} value={svc.service_slug}>
                  {svc.service_name} ({svc.service_slug})
                </option>
              ))}
            </Select>
            <input
              type="text"
              value={serviceOpInput}
              onChange={(e) => setServiceOpInput(e.target.value)}
              onKeyDown={(e) => handleChipKeyDown(e, addServiceOperation)}
              placeholder="operation name or *"
              className="rounded-lg border border-slate-200 bg-white px-3 py-2 text-sm focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
            />
            <button
              type="button"
              onClick={addServiceOperation}
              disabled={!selectedServiceSlug}
              className="inline-flex items-center justify-center gap-1 rounded-lg border border-slate-300 bg-white px-3 py-2 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50 cursor-pointer"
            >
              <Plus className="h-3.5 w-3.5" />
              Add
            </button>
          </div>
        )}
        <div className="flex gap-2">
          <input
            type="text"
            value={freeformOpInput}
            onChange={(e) => setFreeformOpInput(e.target.value)}
            onKeyDown={(e) => handleChipKeyDown(e, commitFreeformOp)}
            placeholder="Free-form service:operation or app:function (press Enter)"
            className="min-w-0 flex-1 rounded-lg border border-slate-200 bg-white px-3 py-2 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
          />
          <button
            type="button"
            onClick={commitFreeformOp}
            disabled={!freeformOpInput.trim()}
            className="inline-flex items-center gap-1 rounded-lg border border-slate-300 bg-white px-3 py-2 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50 cursor-pointer"
          >
            Add
          </button>
        </div>
        <ScopeChipList
          items={form.allow}
          onRemove={(item) =>
            onChange((prev) => ({
              ...prev,
              allow: prev.allow.filter((entry) => entry !== item),
            }))
          }
          emptyHint="No operations added yet (for example stripe:getInvoice or billing-app:charge)."
        />
      </div>

      <div className="space-y-2">
        <label className="block text-sm font-medium text-slate-700">
          <FieldLabel>Allowed webhook events</FieldLabel>
        </label>
        <div className="flex gap-2">
          <input
            type="text"
            value={eventInput}
            onChange={(e) => setEventInput(e.target.value)}
            onKeyDown={(e) => handleChipKeyDown(e, commitEvents)}
            placeholder="Optional service:event or service/hook:event (press Enter)"
            className="min-w-0 flex-1 rounded-lg border border-slate-200 bg-white px-3 py-2 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
          />
          <button
            type="button"
            onClick={commitEvents}
            disabled={!eventInput.trim()}
            className="inline-flex items-center gap-1 rounded-lg border border-slate-300 bg-white px-3 py-2 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50 cursor-pointer"
          >
            Add
          </button>
        </div>
        <ScopeChipList
          items={form.events}
          onRemove={(item) =>
            onChange((prev) => ({
              ...prev,
              events: prev.events.filter((entry) => entry !== item),
            }))
          }
          emptyHint="Optional. Leave empty if this Grant does not subscribe to webhook events."
        />
      </div>
    </div>
  );
}

/** Renders transport checkboxes, actor mode, TTLs, quotas, and capability policy toggles. */
function GrantPolicySection({
  form,
  onChange,
}: {
  form: CreateGrantFormState;
  onChange: (updater: (prev: CreateGrantFormState) => CreateGrantFormState) => void;
}) {
  const actorRequired = form.actorMode === "required";

  /** Toggles one runtime transport in or out of the Grant's allowed transport set. */
  function toggleTransport(transport: string) {
    onChange((prev) => {
      const exists = prev.transports.includes(transport);
      const transports = exists
        ? prev.transports.filter((t) => t !== transport)
        : [...prev.transports, transport];
      return { ...prev, transports };
    });
  }

  /** Updates actor_mode and automatically clears incompatible actor-less token flags when required. */
  function handleActorModeChange(nextMode: ExecutionGrantActorMode) {
    onChange((prev) => ({
      ...prev,
      actorMode: nextMode,
      // Fail closed in UI immediately when actor_mode=required disables static/developer-minted tokens.
      allowStaticTokens: nextMode === "required" ? false : prev.allowStaticTokens,
      allowDeveloperMint:
        nextMode === "required" ? false : prev.allowDeveloperMint,
    }));
  }

  return (
    <div className="space-y-4">
      <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
        <div>
          <span className="block text-sm font-medium text-slate-700">
            <FieldLabel required>Transports</FieldLabel>
          </span>
          <div className="mt-1.5 flex flex-wrap gap-3">
            {TRANSPORT_OPTIONS.map((opt) => (
              <label
                key={opt.value}
                className="inline-flex items-center gap-2 text-sm text-slate-700 cursor-pointer"
              >
                <input
                  type="checkbox"
                  checked={form.transports.includes(opt.value)}
                  onChange={() => toggleTransport(opt.value)}
                  className="h-4 w-4 rounded border-slate-300 text-slate-900 focus:ring-slate-900"
                />
                {opt.label}
              </label>
            ))}
          </div>
        </div>

        <div>
          <label
            htmlFor="grant-actor-mode"
            className="block text-sm font-medium text-slate-700"
          >
            <FieldLabel>End-user actor mode</FieldLabel>
          </label>
          <Select
            id="grant-actor-mode"
            className="mt-1 w-full"
            value={form.actorMode}
            onChange={(e) =>
              handleActorModeChange(e.target.value as ExecutionGrantActorMode)
            }
          >
            <option value="none">None (workload identity only)</option>
            <option value="optional">Optional (accept verified actor token)</option>
            <option value="required">Required (verified end-user actor mandatory)</option>
          </Select>
        </div>
      </div>

      <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
        <div>
          <label
            htmlFor="grant-default-ttl"
            className="block text-xs font-medium text-slate-700"
          >
            <FieldLabel>Default TTL (sec)</FieldLabel>
          </label>
          <input
            id="grant-default-ttl"
            type="number"
            min={60}
            max={3600}
            value={form.defaultTtlSec}
            onChange={(e) =>
              onChange((prev) => ({ ...prev, defaultTtlSec: e.target.value }))
            }
            className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-1.5 text-sm focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
          />
        </div>
        <div>
          <label
            htmlFor="grant-max-ttl"
            className="block text-xs font-medium text-slate-700"
          >
            <FieldLabel>Max TTL (sec)</FieldLabel>
          </label>
          <input
            id="grant-max-ttl"
            type="number"
            min={60}
            max={3600}
            value={form.maxTtlSec}
            onChange={(e) =>
              onChange((prev) => ({ ...prev, maxTtlSec: e.target.value }))
            }
            className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-1.5 text-sm focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
          />
        </div>
        <div>
          <label
            htmlFor="grant-rpm"
            className="block text-xs font-medium text-slate-700"
          >
            <FieldLabel>Rate limit (RPM)</FieldLabel>
          </label>
          <input
            id="grant-rpm"
            type="number"
            min={1}
            placeholder="Unlimited"
            value={form.rateLimitRpm}
            onChange={(e) =>
              onChange((prev) => ({ ...prev, rateLimitRpm: e.target.value }))
            }
            className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-1.5 text-sm focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
          />
        </div>
        <div>
          <label
            htmlFor="grant-concurrency"
            className="block text-xs font-medium text-slate-700"
          >
            <FieldLabel>Max concurrency</FieldLabel>
          </label>
          <input
            id="grant-concurrency"
            type="number"
            min={1}
            placeholder="Unlimited"
            value={form.concurrencyLimit}
            onChange={(e) =>
              onChange((prev) => ({ ...prev, concurrencyLimit: e.target.value }))
            }
            className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-1.5 text-sm focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
          />
        </div>
      </div>

      <div className="space-y-2.5 rounded-lg border border-slate-200 p-3.5">
        <label
          className={`flex items-start gap-2.5 text-sm ${
            actorRequired ? "text-slate-400 cursor-not-allowed" : "text-slate-800 cursor-pointer"
          }`}
        >
          <input
            type="checkbox"
            checked={form.allowStaticTokens}
            disabled={actorRequired}
            onChange={(e) =>
              onChange((prev) => ({
                ...prev,
                allowStaticTokens: e.target.checked,
              }))
            }
            className="mt-0.5 h-4 w-4 rounded border-slate-300 text-slate-900 focus:ring-slate-900 disabled:opacity-50"
          />
          <span>
            <span className="font-medium">Allow static tokens</span>
            <span className="block text-xs text-slate-500">
              {/* Explain Engine's actor_mode=required guardrail right next to the disabled toggle. */}
              {actorRequired
                ? "Disabled because actor_mode is set to required. Static tokens do not carry a verified end-user actor_token."
                : "Permit issuing break-glass static tokens (fused-tok-...) under this Grant once approved."}
            </span>
          </span>
        </label>

        <label
          className={`flex items-start gap-2.5 text-sm ${
            actorRequired ? "text-slate-400 cursor-not-allowed" : "text-slate-800 cursor-pointer"
          }`}
        >
          <input
            type="checkbox"
            checked={form.allowDeveloperMint}
            disabled={actorRequired}
            onChange={(e) =>
              onChange((prev) => ({
                ...prev,
                allowDeveloperMint: e.target.checked,
              }))
            }
            className="mt-0.5 h-4 w-4 rounded border-slate-300 text-slate-900 focus:ring-slate-900 disabled:opacity-50"
          />
          <span>
            <span className="font-medium">Allow developer mint</span>
            <span className="block text-xs text-slate-500">
              {actorRequired
                ? "Disabled when actor_mode is required because local developer minting issues actor-less JWTs."
                : "Let eligible developers mint short-lived local JWTs via fused-cli grant mint."}
            </span>
          </span>
        </label>

        <label className="flex items-start gap-2.5 text-sm text-slate-800 cursor-pointer">
          <input
            type="checkbox"
            checked={form.canDelegate}
            onChange={(e) =>
              onChange((prev) => ({ ...prev, canDelegate: e.target.checked }))
            }
            className="mt-0.5 h-4 w-4 rounded border-slate-300 text-slate-900 focus:ring-slate-900"
          />
          <span>
            <span className="font-medium">Can delegate</span>
            <span className="block text-xs text-slate-500">
              Allow root minted JWTs and delegable static tokens to derive depth-1 narrowed substitute tokens.
            </span>
          </span>
        </label>

        {/* Show optional child TTL ceiling only when delegation is turned on. */}
        {form.canDelegate && (
          <div className="pl-6 pt-1">
            <label
              htmlFor="grant-max-child-ttl"
              className="block text-xs font-medium text-slate-700"
            >
              <FieldLabel>Max delegated child TTL (sec)</FieldLabel>
            </label>
            <input
              id="grant-max-child-ttl"
              type="number"
              min={1}
              max={3600}
              placeholder="Inherit max TTL"
              value={form.maxChildTtlSec}
              onChange={(e) =>
                onChange((prev) => ({ ...prev, maxChildTtlSec: e.target.value }))
              }
              className="mt-1 w-48 rounded-lg border border-slate-200 px-3 py-1.5 text-sm focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
            />
          </div>
        )}
      </div>
    </div>
  );
}

/** Portaled modal for creating a new Execution Grant. */
export function CreateGrantModal({
  open,
  onClose,
  onCreated,
}: {
  open: boolean;
  onClose: () => void;
  onCreated: (grant: ExecutionGrant) => void;
}) {
  const [form, setForm] = useState<CreateGrantFormState>(initialFormState);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const { buckets, services, teams, canReadBuckets, canReadTeams } =
    useCreateGrantSelectors(open);

  // Reset form state cleanly every time the dialog closes so prior drafts never leak.
  useEffect(() => {
    if (!open) {
      setForm(initialFormState());
      setError("");
      setSaving(false);
    }
  }, [open]);

  // Do not mount portal markup when the dialog is closed.
  if (!open) return null;

  /** Validates fields, submits POST /v1/grants, and forwards the created Grant to the caller. */
  async function handleSubmit(event: FormEvent) {
    event.preventDefault();
    if (saving) return;
    setError("");
    let payload: CreateExecutionGrantRequest;
    try {
      payload = buildCreateGrantPayload(form);
    } catch (err) {
      setError(errorMessage(err, "Please check the Grant configuration."));
      return;
    }
    setSaving(true);
    try {
      const { grant } = await api.grants.create(payload);
      onCreated(grant);
    } catch (err) {
      setError(errorMessage(err, "Failed to create Execution Grant."));
    } finally {
      setSaving(false);
    }
  }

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
        aria-labelledby="create-grant-title"
        className="relative flex max-h-[90vh] w-full max-w-2xl flex-col overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xl"
      >
        <div className="flex items-center justify-between border-b border-slate-100 px-6 py-4">
          <div>
            <h2
              id="create-grant-title"
              className="text-lg font-semibold text-slate-900"
            >
              Create execution grant
            </h2>
            <p className="text-xs text-slate-500">
              Define an execution scope backed by OIDC trust or break-glass static tokens.
            </p>
          </div>
          <button
            type="button"
            onClick={onClose}
            disabled={saving}
            aria-label="Close"
            className="rounded-md p-1.5 text-slate-400 hover:bg-slate-100 hover:text-slate-600 disabled:opacity-50 cursor-pointer"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        <div className="flex-1 space-y-5 overflow-y-auto px-6 py-5">
          <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
            <div className="sm:col-span-2">
              <label
                htmlFor="grant-name"
                className="block text-sm font-medium text-slate-700"
              >
                <FieldLabel required>Grant name</FieldLabel>
              </label>
              <input
                id="grant-name"
                required
                autoFocus
                value={form.name}
                onChange={(e) =>
                  setForm((prev) => ({ ...prev, name: e.target.value }))
                }
                placeholder="e.g. billing-agent-prod"
                className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-2 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
              />
            </div>

            {canReadBuckets && (
              <div>
                <label
                  htmlFor="grant-bucket"
                  className="block text-sm font-medium text-slate-700"
                >
                  <FieldLabel>Default credential bucket</FieldLabel>
                </label>
                <Select
                  id="grant-bucket"
                  className="mt-1 w-full"
                  value={form.defaultBucketId}
                  onChange={(e) =>
                    setForm((prev) => ({
                      ...prev,
                      defaultBucketId: e.target.value,
                    }))
                  }
                >
                  <option value="">Workspace default / none</option>
                  {buckets.map((bucket) => (
                    <option key={bucket.id} value={bucket.id}>
                      {bucket.name}
                      {bucket.is_default ? " (default)" : ""}
                    </option>
                  ))}
                </Select>
              </div>
            )}

            {canReadTeams && teams.length > 0 && (
              <div>
                <label
                  htmlFor="grant-owner-team"
                  className="block text-sm font-medium text-slate-700"
                >
                  <FieldLabel>Owning team</FieldLabel>
                </label>
                <Select
                  id="grant-owner-team"
                  className="mt-1 w-full"
                  value={form.ownerTeamId}
                  onChange={(e) =>
                    setForm((prev) => ({
                      ...prev,
                      ownerTeamId: e.target.value,
                    }))
                  }
                >
                  <option value="">Personal / creator ownership</option>
                  {teams.map((team) => (
                    <option key={team.id} value={team.id}>
                      {team.name} ({team.slug})
                    </option>
                  ))}
                </Select>
              </div>
            )}
          </div>

          <GrantScopeSection form={form} services={services} onChange={setForm} />
          <GrantPolicySection form={form} onChange={setForm} />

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
            className="rounded-lg border border-slate-200 px-4 py-2 text-sm font-medium text-slate-600 hover:bg-slate-50 disabled:opacity-50 cursor-pointer"
          >
            Cancel
          </button>
          <button
            type="submit"
            disabled={saving || !form.name.trim()}
            className="inline-flex items-center gap-2 rounded-lg bg-slate-950 px-4 py-2 text-sm font-medium text-white shadow-sm hover:bg-slate-800 disabled:opacity-50 cursor-pointer"
          >
            {saving ? (
              <Loader2 className="h-4 w-4 animate-spin" />
            ) : (
              <Plus className="h-4 w-4" />
            )}
            {saving ? "Creating…" : "Create grant"}
          </button>
        </div>
      </form>
    </div>,
    workspaceDialogHost()
  );
}
