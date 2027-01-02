import { useCallback, useEffect, useMemo, useState, type FormEvent } from "react";
import { createPortal } from "react-dom";
import {
  AlertTriangle,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  KeyRound,
  Loader2,
  Plus,
  Terminal,
  Trash2,
  X,
} from "lucide-react";
import { CopyValue } from "~/components/CopyValue";
import { FieldLabel } from "~/components/forms/FieldLabel";
import { StaticTokenStatusBadge } from "~/components/grants/GrantStatusBadge";
import { useToast } from "~/components/Toast";
import {
  api,
  type ExecutionGrant,
  type ExecutionTokenResponse,
  type ExecutionTokenSummary,
  type GrantStaticTokenCreateRequest,
} from "~/lib/api";
import { errorMessage } from "~/lib/buckets";
import {
  formatGrantTimestamp,
  generateStaticTokenMintCommand,
  normalizeStaticTokenScope,
  resolveStaticTokenStatus,
} from "~/lib/grants-codegen";
import { workspaceDialogHost } from "~/lib/workspace-dialog-host";

interface MintTokenFormState {
  name: string;
  allow: string[];
  events: string[];
  transports: string[];
  expiresInSec: string;
  rateLimitRpm: string;
  concurrencyLimit: string;
  canDelegate: boolean;
  maxChildTtlSec: string;
}

/** Computes a clear operator-facing reason whenever static token minting is currently disallowed. */
function staticMintDisabledReason(
  grant: ExecutionGrant,
  canManage: boolean
): string | null {
  // Check authorization, lifecycle status, actor_mode, and opt-in policy in priority order.
  if (!canManage) {
    return "You need the token.manage permission to mint or revoke static tokens.";
  }
  if (grant.approval_status === "revoked" || grant.revoked_at) {
    return "This Execution Grant has been revoked and cannot issue new tokens.";
  }
  if (grant.approval_status !== "approved") {
    return "Complete all required owning-team approvals before minting static tokens.";
  }
  if (grant.actor_mode === "required") {
    return "Static tokens are forbidden when actor_mode is required because they carry no verified end-user actor_token.";
  }
  if (!grant.allow_static_tokens) {
    return "Static tokens are disabled on this Grant. Use OIDC token exchange or enable allowStaticTokens.";
  }
  return null;
}

/** Builds initial Mint Static Token modal state inheriting the Grant's full approved scope. */
function initialMintFormState(grant: ExecutionGrant): MintTokenFormState {
  return {
    name: "",
    allow: [...grant.allowed_operations],
    events: [...grant.allowed_events],
    transports: [...grant.allowed_transports],
    expiresInSec: "",
    rateLimitRpm: "",
    concurrencyLimit: "",
    canDelegate: false,
    maxChildTtlSec: "",
  };
}

/** Parses an optional positive integer input for narrowed static token quotas or lifetimes. */
function parseOptionalPositiveNumber(
  raw: string,
  label: string
): number | undefined {
  const trimmed = raw.trim();
  // Omitted numeric fields inherit the Grant's ceiling or no expiry.
  if (!trimmed) return undefined;
  const num = Number(trimmed);
  if (!Number.isInteger(num) || num <= 0) {
    throw new Error(`${label} must be a positive whole number.`);
  }
  return num;
}

/** Attaches optional expiry, quota, and delegation narrowing fields onto a static token request. */
function attachOptionalMintTokenLimits(
  payload: GrantStaticTokenCreateRequest,
  grant: ExecutionGrant,
  form: MintTokenFormState
): GrantStaticTokenCreateRequest {
  const next = { ...payload };
  const expiresIn = parseOptionalPositiveNumber(form.expiresInSec, "Expires in");
  const rateLimitRpm = parseOptionalPositiveNumber(form.rateLimitRpm, "Rate limit RPM");
  const concurrencyLimit = parseOptionalPositiveNumber(form.concurrencyLimit, "Concurrency limit");
  if (expiresIn) next.expires_in = expiresIn;
  if (rateLimitRpm) next.rate_limit_rpm = rateLimitRpm;
  if (concurrencyLimit) next.concurrency_limit = concurrencyLimit;
  // Only allow static token delegation when the backing Grant enables can_delegate.
  if (grant.can_delegate) {
    next.can_delegate = form.canDelegate;
    if (form.canDelegate) {
      const maxChildTtl = parseOptionalPositiveNumber(
        form.maxChildTtlSec,
        "Max child TTL"
      );
      if (maxChildTtl) next.max_child_ttl_sec = maxChildTtl;
    }
  }
  return next;
}

/** Constructs a validated POST /v1/grants/{id}/tokens request payload from form state. */
function buildMintStaticTokenPayload(
  grant: ExecutionGrant,
  form: MintTokenFormState
): GrantStaticTokenCreateRequest {
  const name = form.name.trim();
  // Require a non-empty audit label for every break-glass static token.
  if (!name) throw new Error("Token name is required.");
  // Reject empty narrowed scope that authorizes neither operations nor events.
  if (form.allow.length === 0 && form.events.length === 0) {
    throw new Error("Keep at least one allowed operation or event.");
  }
  if (form.transports.length === 0) {
    throw new Error("Select at least one transport.");
  }
  return attachOptionalMintTokenLimits(
    {
      name,
      allow: form.allow,
      events: form.events,
      transports: form.transports,
    },
    grant,
    form
  );
}

/** Toggles one item inside a string selection array without mutating the source array. */
function toggleSelection(list: string[], item: string): string[] {
  return list.includes(item)
    ? list.filter((entry) => entry !== item)
    : [...list, item];
}

/** Renders a checkbox group for narrowing a Grant's operations, events, or transports on a static token. */
function NarrowCheckboxGroup({
  label,
  options,
  selected,
  onToggle,
}: {
  label: string;
  options: string[];
  selected: string[];
  onToggle: (item: string) => void;
}) {
  // Omit sections that the parent Grant does not authorize.
  if (options.length === 0) return null;
  return (
    <div className="space-y-1.5">
      <span className="block text-xs font-semibold uppercase tracking-wide text-slate-500">
        {label} ({selected.length}/{options.length})
      </span>
      <div className="flex flex-wrap gap-2 rounded-lg border border-slate-200 bg-slate-50/70 p-2.5">
        {options.map((item) => (
          <label
            key={item}
            className="inline-flex items-center gap-1.5 rounded-md border border-slate-200 bg-white px-2 py-1 font-mono text-xs text-slate-700 cursor-pointer"
          >
            <input
              type="checkbox"
              checked={selected.includes(item)}
              onChange={() => onToggle(item)}
              className="h-3.5 w-3.5 rounded border-slate-300 text-slate-900"
            />
            {item}
          </label>
        ))}
      </div>
    </div>
  );
}

/** Renders optional delegation opt-in fields inside MintStaticTokenModal when the Grant allows delegation. */
function MintDelegationSection({
  grant,
  form,
  onChange,
}: {
  grant: ExecutionGrant;
  form: MintTokenFormState;
  onChange: (updater: (prev: MintTokenFormState) => MintTokenFormState) => void;
}) {
  // Static tokens cannot enable delegation when the backing Grant disables can_delegate.
  if (!grant.can_delegate) return null;
  return (
    <div className="space-y-2 rounded-lg border border-slate-200 p-3">
      <label className="flex items-center gap-2 text-sm text-slate-800 cursor-pointer">
        <input
          type="checkbox"
          checked={form.canDelegate}
          onChange={(e) =>
            onChange((prev) => ({ ...prev, canDelegate: e.target.checked }))
          }
          className="h-4 w-4 rounded border-slate-300 text-slate-900"
        />
        <span className="font-medium">
          Allow this static token to derive depth-1 substitute tokens
        </span>
      </label>
      {form.canDelegate && (
        <div className="pl-6">
          <label
            htmlFor="static-token-child-ttl"
            className="block text-xs font-medium text-slate-700"
          >
            <FieldLabel>Max child TTL (sec)</FieldLabel>
          </label>
          <input
            id="static-token-child-ttl"
            type="number"
            min={1}
            placeholder="Inherit Grant ceiling"
            value={form.maxChildTtlSec}
            onChange={(e) =>
              onChange((prev) => ({ ...prev, maxChildTtlSec: e.target.value }))
            }
            className="mt-1 w-48 rounded-lg border border-slate-200 px-3 py-1.5 text-sm focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
          />
        </div>
      )}
    </div>
  );
}

/** Portaled modal for minting a narrowed break-glass static token under an approved Execution Grant. */
function MintStaticTokenModal({
  grant,
  open,
  onClose,
  onMinted,
}: {
  grant: ExecutionGrant;
  open: boolean;
  onClose: () => void;
  onMinted: (response: ExecutionTokenResponse) => void;
}) {
  const [form, setForm] = useState<MintTokenFormState>(() =>
    initialMintFormState(grant)
  );
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    // Re-initialize narrowed scope selections whenever the modal opens for the latest Grant state.
    if (open) {
      setForm(initialMintFormState(grant));
      setError("");
      setSaving(false);
    }
  }, [open, grant]);

  // Do not mount dialog markup while hidden.
  if (!open) return null;

  /** Validates narrowed parameters and submits POST /v1/grants/{id}/tokens. */
  async function handleSubmit(event: FormEvent) {
    event.preventDefault();
    if (saving) return;
    setError("");
    let payload: GrantStaticTokenCreateRequest;
    try {
      payload = buildMintStaticTokenPayload(grant, form);
    } catch (err) {
      setError(errorMessage(err, "Invalid static token parameters."));
      return;
    }
    setSaving(true);
    try {
      const response = await api.grants.mintStaticToken(grant.id, payload);
      onMinted(response);
      onClose();
    } catch (err) {
      setError(errorMessage(err, "Failed to mint static token."));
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
        aria-labelledby="mint-static-token-title"
        className="relative flex max-h-[90vh] w-full max-w-xl flex-col overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xl"
      >
        <div className="flex items-center justify-between border-b border-slate-100 px-6 py-4">
          <div>
            <h2
              id="mint-static-token-title"
              className="text-lg font-semibold text-slate-900"
            >
              Mint static token
            </h2>
            <p className="text-xs text-slate-500">
              Issues a one-time break-glass secret scoped to{" "}
              <code className="font-mono text-slate-700">{grant.name}</code> or a narrowed subset.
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
            <label
              htmlFor="static-token-name"
              className="block text-sm font-medium text-slate-700"
            >
              <FieldLabel required>Token label</FieldLabel>
            </label>
            <input
              id="static-token-name"
              required
              autoFocus
              value={form.name}
              onChange={(e) =>
                setForm((prev) => ({ ...prev, name: e.target.value }))
              }
              placeholder="e.g. legacy-worker-prod"
              className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-2 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
            />
          </div>

          <NarrowCheckboxGroup
            label="Allowed operations"
            options={grant.allowed_operations}
            selected={form.allow}
            onToggle={(op) =>
              setForm((prev) => ({
                ...prev,
                allow: toggleSelection(prev.allow, op),
              }))
            }
          />

          <NarrowCheckboxGroup
            label="Allowed events"
            options={grant.allowed_events}
            selected={form.events}
            onToggle={(ev) =>
              setForm((prev) => ({
                ...prev,
                events: toggleSelection(prev.events, ev),
              }))
            }
          />

          <NarrowCheckboxGroup
            label="Allowed transports"
            options={grant.allowed_transports}
            selected={form.transports}
            onToggle={(t) =>
              setForm((prev) => ({
                ...prev,
                transports: toggleSelection(prev.transports, t),
              }))
            }
          />

          <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
            <div>
              <label
                htmlFor="static-token-expires"
                className="block text-xs font-medium text-slate-700"
              >
                <FieldLabel>Expires in (sec)</FieldLabel>
              </label>
              <input
                id="static-token-expires"
                type="number"
                min={1}
                placeholder="No expiry"
                value={form.expiresInSec}
                onChange={(e) =>
                  setForm((prev) => ({ ...prev, expiresInSec: e.target.value }))
                }
                className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-1.5 text-sm focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
              />
            </div>
            <div>
              <label
                htmlFor="static-token-rpm"
                className="block text-xs font-medium text-slate-700"
              >
                <FieldLabel>Rate limit (RPM)</FieldLabel>
              </label>
              <input
                id="static-token-rpm"
                type="number"
                min={1}
                placeholder={
                  grant.rate_limit_rpm
                    ? `Max ${grant.rate_limit_rpm}`
                    : "Inherit"
                }
                value={form.rateLimitRpm}
                onChange={(e) =>
                  setForm((prev) => ({ ...prev, rateLimitRpm: e.target.value }))
                }
                className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-1.5 text-sm focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
              />
            </div>
            <div>
              <label
                htmlFor="static-token-concurrency"
                className="block text-xs font-medium text-slate-700"
              >
                <FieldLabel>Concurrency</FieldLabel>
              </label>
              <input
                id="static-token-concurrency"
                type="number"
                min={1}
                placeholder={
                  grant.concurrency_limit
                    ? `Max ${grant.concurrency_limit}`
                    : "Inherit"
                }
                value={form.concurrencyLimit}
                onChange={(e) =>
                  setForm((prev) => ({
                    ...prev,
                    concurrencyLimit: e.target.value,
                  }))
                }
                className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-1.5 text-sm focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
              />
            </div>
          </div>

          <MintDelegationSection grant={grant} form={form} onChange={setForm} />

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
            disabled={saving || !form.name.trim()}
            className="inline-flex items-center gap-2 rounded-lg bg-slate-950 px-4 py-2 text-sm font-medium text-white shadow-sm hover:bg-slate-800 disabled:opacity-50 cursor-pointer"
          >
            {saving ? (
              <Loader2 className="h-4 w-4 animate-spin" />
            ) : (
              <KeyRound className="h-4 w-4" />
            )}
            {saving ? "Minting…" : "Mint static token"}
          </button>
        </div>
      </form>
    </div>,
    workspaceDialogHost()
  );
}

/** Displays the one-time minted static secret inside CopyValue(sensitive=true) plus its reusable CLI command. */
function OneTimeMintedTokenBanner({
  grantName,
  minted,
  onDismiss,
}: {
  grantName: string;
  minted: ExecutionTokenResponse;
  onDismiss: () => void;
}) {
  const cliCommand = generateStaticTokenMintCommand(grantName, minted);
  return (
    <section
      role="status"
      className="rounded-xl border border-emerald-300 bg-emerald-50/80 p-4 space-y-3"
    >
      <div className="flex items-start justify-between gap-3">
        <div>
          <h3 className="text-sm font-semibold text-emerald-950">
            Static token minted: <code className="font-mono">{minted.name}</code>
          </h3>
          <p className="mt-0.5 text-xs text-emerald-800">
            Copy this secret now — Fused stores only a one-way SHA-256 hash and will never display it again.
          </p>
        </div>
        <button
          type="button"
          onClick={onDismiss}
          aria-label="Dismiss minted token banner"
          className="rounded-md p-1 text-emerald-700 hover:bg-emerald-100 cursor-pointer"
        >
          <X className="h-4 w-4" />
        </button>
      </div>

      {minted.token && (
        <div className="space-y-1">
          <span className="block text-xs font-medium text-emerald-900">
            One-time execution token
          </span>
          {/* Always mark minted static token secrets sensitive so data-fused-visible="false" is enforced. */}
          <CopyValue
            sensitive={true}
            label="Execution token"
            prefix="SECRET"
            value={minted.token}
            className="border-emerald-300 bg-white"
          />
        </div>
      )}

      <div className="space-y-1">
        <span className="block text-xs font-medium text-emerald-900">
          Reusable CLI command (save to mint a replacement later)
        </span>
        <CopyValue
          sensitive={false}
          label="Reusable CLI mint command"
          prefix="CLI"
          value={cliCommand}
          className="border-emerald-200 bg-white"
        />
      </div>
    </section>
  );
}

const STATIC_TOKENS_PAGE_SIZE = 10;

/** Renders one collapsible static token card with summary metadata, revoke action, and expandable CLI command. */
function StaticTokenRowCard({
  grantName,
  token,
  canManage,
  revoking,
  onRevoke,
}: {
  grantName: string;
  token: ExecutionTokenSummary;
  canManage: boolean;
  revoking: boolean;
  onRevoke: (token: ExecutionTokenSummary) => void;
}) {
  const status = resolveStaticTokenStatus(token);
  const scope = normalizeStaticTokenScope(token);
  const cliCommand = generateStaticTokenMintCommand(grantName, token);

  return (
    <details className="group rounded-xl border border-slate-200 bg-white overflow-hidden">
      <summary className="flex cursor-pointer list-none flex-wrap items-start justify-between gap-3 px-4 py-3 marker:content-none hover:bg-slate-50/80 sm:items-center">
        <div className="min-w-0 space-y-1">
          <div className="flex flex-wrap items-center gap-2">
            <span className="font-mono text-sm font-semibold text-slate-900">
              {token.name}
            </span>
            <StaticTokenStatusBadge status={status} />
            {token.parent_token_id && (
              <span className="rounded-full border border-indigo-200 bg-indigo-50 px-2 py-0.5 text-[11px] font-medium text-indigo-700">
                Substitute
              </span>
            )}
            {token.can_delegate && (
              <span className="rounded-full border border-slate-200 bg-slate-50 px-2 py-0.5 text-[11px] font-medium text-slate-600">
                Can delegate
              </span>
            )}
          </div>
          <p className="text-xs text-slate-500">
            {scope.allow.length} operation(s)
            {scope.events.length > 0 ? ` · ${scope.events.length} event(s)` : ""} ·{" "}
            Transports: {scope.transports.join(", ") || "none"} · Expires:{" "}
            {token.expires_at ? formatGrantTimestamp(token.expires_at) : "Never"} ·
            Last used: {formatGrantTimestamp(token.last_used_at)}
          </p>
        </div>

        <div className="flex shrink-0 items-center gap-2">
          {/* Only active tokens can be revoked; stop propagation so clicking Revoke does not toggle the row. */}
          {canManage && status === "active" && (
            <button
              type="button"
              onClick={(e) => {
                e.preventDefault();
                e.stopPropagation();
                onRevoke(token);
              }}
              disabled={revoking}
              className="inline-flex items-center gap-1.5 rounded-lg border border-red-200 bg-white px-2.5 py-1.5 text-xs font-medium text-red-700 hover:bg-red-50 disabled:opacity-50 cursor-pointer"
            >
              {revoking ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin" />
              ) : (
                <Trash2 className="h-3.5 w-3.5" />
              )}
              Revoke
            </button>
          )}
          <ChevronDown
            className="h-4 w-4 text-slate-400 transition-transform group-open:rotate-180"
            aria-hidden="true"
          />
        </div>
      </summary>

      {/* Surface the reproducible CLI mint command inside the expanded panel for every active and historical token. */}
      <div className="border-t border-slate-100 bg-slate-50/40 px-4 py-3 space-y-1.5">
        <div className="flex items-center gap-1.5 text-[11px] font-medium text-slate-500">
          <Terminal className="h-3.5 w-3.5" aria-hidden="true" />
          <span>Reproducible CLI mint command</span>
        </div>
        <CopyValue
          sensitive={false}
          label={`CLI mint command for ${token.name}`}
          prefix="CLI"
          value={cliCommand}
        />
      </div>
    </details>
  );
}

/** Manages break-glass static tokens for an Execution Grant with minting, one-time reveal, CLI reuse, and revocation. */
export function GrantStaticTokensTab({
  grant,
  canManage,
}: {
  grant: ExecutionGrant;
  canManage: boolean;
}) {
  const toast = useToast();
  const [tokens, setTokens] = useState<ExecutionTokenSummary[]>([]);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState("");
  const [mintModalOpen, setMintModalOpen] = useState(false);
  const [mintedSecret, setMintedSecret] =
    useState<ExecutionTokenResponse | null>(null);
  const [revokingId, setRevokingId] = useState<string | null>(null);
  const [hideInactive, setHideInactive] = useState(false);
  const [page, setPage] = useState(1);

  const disabledReason = staticMintDisabledReason(grant, canManage);

  const inactiveCount = useMemo(
    () => tokens.filter((tok) => resolveStaticTokenStatus(tok) !== "active").length,
    [tokens]
  );

  const visibleTokens = useMemo(() => {
    // Allow operators to hide expired and revoked tokens when auditing active credentials.
    if (!hideInactive) return tokens;
    return tokens.filter((tok) => resolveStaticTokenStatus(tok) === "active");
  }, [tokens, hideInactive]);

  const totalPages = Math.max(
    1,
    Math.ceil(visibleTokens.length / STATIC_TOKENS_PAGE_SIZE)
  );
  // Clamp current page within bounds whenever filtering or revocation shrinks the token list.
  const safePage = Math.min(page, totalPages);
  const pageStart = (safePage - 1) * STATIC_TOKENS_PAGE_SIZE;
  const paginatedTokens = useMemo(
    () => visibleTokens.slice(pageStart, pageStart + STATIC_TOKENS_PAGE_SIZE),
    [visibleTokens, pageStart]
  );

  /** Loads both active and historical (revoked/expired) static tokens issued under this Grant. */
  const loadTokens = useCallback(async () => {
    setLoading(true);
    setLoadError("");
    try {
      const { tokens: list } = await api.grants.listTokens(grant.id);
      setTokens(list);
    } catch (err) {
      setLoadError(errorMessage(err, "Failed to load static tokens."));
    } finally {
      setLoading(false);
    }
  }, [grant.id]);

  useEffect(() => {
    void loadTokens();
  }, [loadTokens]);

  /** Confirms and revokes one active static token (and any derived substitute tokens). */
  async function handleRevoke(token: ExecutionTokenSummary) {
    const confirmed = await toast.confirm(
      `Revoke static token "${token.name}"? This immediately invalidates it and any derived substitute tokens.`,
      { confirmLabel: "Revoke token" }
    );
    // Cancel revocation cleanly if operator declines.
    if (!confirmed) return;
    setRevokingId(token.id);
    try {
      await api.grants.revokeToken(token.id);
      toast.success(`Revoked static token "${token.name}".`);
      await loadTokens();
    } catch (err) {
      toast.error(errorMessage(err, "Failed to revoke static token."));
    } finally {
      setRevokingId(null);
    }
  }

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className="text-sm font-semibold text-slate-900">
            Break-glass static tokens
          </h2>
          <p className="text-xs text-slate-500">
            Opaque <code className="font-mono">fused-tok-...</code> secrets bound to this Grant. Copy any token&apos;s CLI command to reproduce its exact scope later.
          </p>
        </div>
        <button
          type="button"
          onClick={() => setMintModalOpen(true)}
          disabled={Boolean(disabledReason)}
          title={disabledReason ?? "Mint a break-glass static token"}
          className="inline-flex h-9 items-center gap-2 rounded-md border border-slate-950 bg-slate-950 px-3 text-sm font-medium text-white shadow-sm hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-45 cursor-pointer"
        >
          <Plus className="h-4 w-4" />
          Mint static token
        </button>
      </div>

      {disabledReason && (
        <div className="flex items-start gap-2.5 rounded-xl border border-amber-200 bg-amber-50 px-4 py-3 text-xs text-amber-900">
          <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-600" />
          <span>{disabledReason}</span>
        </div>
      )}

      {mintedSecret && (
        <OneTimeMintedTokenBanner
          grantName={grant.name}
          minted={mintedSecret}
          onDismiss={() => setMintedSecret(null)}
        />
      )}

      {loadError && (
        <div
          role="alert"
          className="rounded-xl border border-red-200 bg-red-50 p-4 text-sm text-red-700"
        >
          {loadError}
        </div>
      )}

      {loading ? (
        <div className="rounded-xl border border-slate-200 bg-white p-8 text-center text-sm text-slate-500">
          Loading static tokens…
        </div>
      ) : tokens.length === 0 ? (
        <div className="rounded-xl border border-dashed border-slate-300 bg-white p-8 text-center">
          <p className="text-sm font-medium text-slate-900">
            No static tokens issued under this Grant
          </p>
          <p className="mt-1 text-xs text-slate-500">
            Prefer OIDC workload token exchange whenever possible; mint a static token only for break-glass or legacy callers.
          </p>
        </div>
      ) : (
        <div className="space-y-3">
          {inactiveCount > 0 && (
            <div className="flex items-center justify-between gap-2 text-xs text-slate-500">
              <span>
                {visibleTokens.length} token{visibleTokens.length === 1 ? "" : "s"} shown
              </span>
              <label className="inline-flex items-center gap-1.5 cursor-pointer select-none text-slate-600 hover:text-slate-900">
                <input
                  type="checkbox"
                  checked={hideInactive}
                  onChange={(e) => {
                    setHideInactive(e.target.checked);
                    setPage(1);
                  }}
                  className="h-3.5 w-3.5 rounded border-slate-300 text-slate-900 focus:ring-slate-400"
                />
                <span>Hide expired/revoked ({inactiveCount})</span>
              </label>
            </div>
          )}

          {visibleTokens.length === 0 ? (
            <div className="rounded-xl border border-dashed border-slate-300 bg-white p-6 text-center text-xs text-slate-500">
              No active static tokens. Uncheck &ldquo;Hide expired/revoked&rdquo; to view historical tokens.
            </div>
          ) : (
            <div className="space-y-2.5">
              {paginatedTokens.map((tok) => (
                <StaticTokenRowCard
                  key={tok.id}
                  grantName={grant.name}
                  token={tok}
                  canManage={canManage}
                  revoking={revokingId === tok.id}
                  onRevoke={handleRevoke}
                />
              ))}
            </div>
          )}

          {totalPages > 1 && (
            <div className="flex flex-wrap items-center justify-between gap-3 pt-1 text-xs text-slate-600">
              <span>
                Showing {pageStart + 1}–
                {Math.min(pageStart + STATIC_TOKENS_PAGE_SIZE, visibleTokens.length)} of{" "}
                {visibleTokens.length} tokens
              </span>
              <div className="flex items-center gap-1.5">
                <button
                  type="button"
                  onClick={() => setPage((p) => Math.max(1, p - 1))}
                  disabled={safePage <= 1}
                  className="inline-flex items-center gap-1 rounded-md border border-slate-200 bg-white px-2.5 py-1 font-medium text-slate-700 hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-45 cursor-pointer"
                >
                  <ChevronLeft className="h-3.5 w-3.5" aria-hidden="true" />
                  Previous
                </button>
                <span className="px-2 text-slate-500">
                  Page {safePage} of {totalPages}
                </span>
                <button
                  type="button"
                  onClick={() => setPage((p) => Math.min(totalPages, p + 1))}
                  disabled={safePage >= totalPages}
                  className="inline-flex items-center gap-1 rounded-md border border-slate-200 bg-white px-2.5 py-1 font-medium text-slate-700 hover:bg-slate-50 disabled:cursor-not-allowed disabled:opacity-45 cursor-pointer"
                >
                  Next
                  <ChevronRight className="h-3.5 w-3.5" aria-hidden="true" />
                </button>
              </div>
            </div>
          )}
        </div>
      )}

      <MintStaticTokenModal
        grant={grant}
        open={mintModalOpen}
        onClose={() => setMintModalOpen(false)}
        onMinted={(response) => {
          setMintedSecret(response);
          toast.success(`Minted static token "${response.name}".`);
          void loadTokens();
        }}
      />
    </div>
  );
}
