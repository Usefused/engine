import { useCallback, useEffect, useState, type FormEvent } from "react";
import { createPortal } from "react-dom";
import {
  CheckCircle2,
  FlaskConical,
  Loader2,
  Plus,
  Trash2,
  X,
  XCircle,
} from "lucide-react";
import { FieldLabel } from "~/components/forms/FieldLabel";
import { Select } from "~/components/forms/Select";
import { useToast } from "~/components/Toast";
import { useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import {
  api,
  type CreateOIDCProviderRequest,
  type OIDCNetworkPolicy,
  type OIDCProvider,
  type OIDCProviderTestResult,
  type OIDCProviderUsage,
} from "~/lib/api";
import { errorMessage } from "~/lib/buckets";
import { hasWorkspacePermission } from "~/lib/current-actor-access";
import { workspaceDialogHost } from "~/lib/workspace-dialog-host";

type ProviderPreset = "github" | "gcp" | "custom";

interface ProviderFormState {
  preset: ProviderPreset;
  name: string;
  issuer: string;
  jwksUri: string;
  discoveryUri: string;
  expectedAudience: string;
  usage: OIDCProviderUsage;
  networkPolicy: OIDCNetworkPolicy;
  caBundlePem: string;
  staticJwksJson: string;
}

/** Returns form defaults populated for the chosen OIDC provider preset. */
function providerPresetState(preset: ProviderPreset): ProviderFormState {
  // Pre-fill GitHub Actions canonical OIDC issuer and JWKS URLs.
  if (preset === "github") {
    return {
      preset,
      name: "github-actions",
      issuer: "https://token.actions.githubusercontent.com",
      jwksUri: "https://token.actions.githubusercontent.com/.well-known/jwks",
      discoveryUri: "",
      expectedAudience: "",
      usage: "workload",
      networkPolicy: "public_only",
      caBundlePem: "",
      staticJwksJson: "",
    };
  }
  // Pre-fill Google / GCP Workload Identity canonical issuer with auto-discovery.
  if (preset === "gcp") {
    return {
      preset,
      name: "gcp",
      issuer: "https://accounts.google.com",
      jwksUri: "",
      discoveryUri: "",
      expectedAudience: "",
      usage: "workload",
      networkPolicy: "public_only",
      caBundlePem: "",
      staticJwksJson: "",
    };
  }
  return {
    preset: "custom",
    name: "",
    issuer: "",
    jwksUri: "",
    discoveryUri: "",
    expectedAudience: "",
    usage: "workload",
    networkPolicy: "public_only",
    caBundlePem: "",
    staticJwksJson: "",
  };
}

/** Validates form inputs and constructs the POST /v1/oidc-providers payload. */
function buildCreateProviderPayload(
  form: ProviderFormState
): CreateOIDCProviderRequest {
  const name = form.name.trim();
  const issuer = form.issuer.trim();
  // Require both unique name and issuer URL before contacting Engine.
  if (!name || !issuer) {
    throw new Error("Provider name and issuer URL are required.");
  }
  const payload: CreateOIDCProviderRequest = {
    name,
    issuer,
    usage: form.usage,
    network_policy: form.networkPolicy,
  };
  if (form.jwksUri.trim()) payload.jwks_uri = form.jwksUri.trim();
  if (form.discoveryUri.trim()) payload.discovery_uri = form.discoveryUri.trim();
  if (form.expectedAudience.trim()) {
    payload.expected_audience = form.expectedAudience.trim();
  }
  return attachProviderNetworkSecrets(payload, form);
}

/** Attaches CA PEM or static JWKS JSON strictly matching the selected network_policy. */
function attachProviderNetworkSecrets(
  payload: CreateOIDCProviderRequest,
  form: ProviderFormState
): CreateOIDCProviderRequest {
  const next = { ...payload };
  // Private RFC1918 targets require an explicit pinned CA PEM bundle.
  if (form.networkPolicy === "pinned_ca_private") {
    if (!form.caBundlePem.trim()) {
      throw new Error("CA bundle PEM is required for pinned_ca_private policy.");
    }
    next.ca_bundle_pem = form.caBundlePem.trim();
  }
  // Static JWKS mode disables egress and parses the provided JSON keyset strictly.
  if (form.networkPolicy === "static_jwks") {
    if (!form.staticJwksJson.trim()) {
      throw new Error("Static JWKS JSON is required for static_jwks policy.");
    }
    try {
      next.static_jwks = JSON.parse(form.staticJwksJson);
    } catch {
      throw new Error("Static JWKS must be valid JSON.");
    }
  }
  return next;
}

/** Renders network-policy-dependent JWKS URI, CA PEM, or static JWKS JSON fields. */
function ProviderNetworkFields({
  form,
  onChange,
}: {
  form: ProviderFormState;
  onChange: (updater: (prev: ProviderFormState) => ProviderFormState) => void;
}) {
  // Static JWKS mode disables remote egress and accepts offline JSON keys directly.
  if (form.networkPolicy === "static_jwks") {
    return (
      <div>
        <label
          htmlFor="oidc-provider-static-jwks"
          className="block text-sm font-medium text-slate-700"
        >
          <FieldLabel required>Static JWKS JSON</FieldLabel>
        </label>
        <textarea
          id="oidc-provider-static-jwks"
          rows={5}
          value={form.staticJwksJson}
          onChange={(e) =>
            onChange((prev) => ({ ...prev, staticJwksJson: e.target.value }))
          }
          placeholder='{"keys":[{"kty":"RSA","kid":"key-1",...}]}'
          className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-2 text-xs font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
        />
      </div>
    );
  }
  return (
    <>
      <div>
        <label
          htmlFor="oidc-provider-jwks"
          className="block text-sm font-medium text-slate-700"
        >
          <FieldLabel>JWKS URI</FieldLabel>
        </label>
        <input
          id="oidc-provider-jwks"
          value={form.jwksUri}
          onChange={(e) =>
            onChange((prev) => ({ ...prev, jwksUri: e.target.value }))
          }
          placeholder="Leave blank to auto-discover via .well-known/openid-configuration"
          className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-2 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
        />
      </div>
      {form.networkPolicy === "pinned_ca_private" && (
        <div>
          <label
            htmlFor="oidc-provider-ca"
            className="block text-sm font-medium text-slate-700"
          >
            <FieldLabel required>CA bundle PEM</FieldLabel>
          </label>
          <textarea
            id="oidc-provider-ca"
            rows={4}
            value={form.caBundlePem}
            onChange={(e) =>
              onChange((prev) => ({ ...prev, caBundlePem: e.target.value }))
            }
            placeholder="-----BEGIN CERTIFICATE-----"
            className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-2 text-xs font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
          />
        </div>
      )}
    </>
  );
}

/** Renders the portaled modal for registering a new workspace-trusted OIDC provider. */
function AddOIDCProviderModal({
  open,
  onClose,
  onCreated,
}: {
  open: boolean;
  onClose: () => void;
  onCreated: (provider: OIDCProvider) => void;
}) {
  const [form, setForm] = useState<ProviderFormState>(() =>
    providerPresetState("github")
  );
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    // Reset to a clean preset whenever the dialog closes.
    if (!open) {
      setForm(providerPresetState("github"));
      setError("");
      setSaving(false);
    }
  }, [open]);

  // Avoid mounting portal DOM when hidden.
  if (!open) return null;

  /** Switches the active quick preset and clears stale validation errors. */
  function selectPreset(preset: ProviderPreset) {
    setForm(providerPresetState(preset));
    setError("");
  }

  /** Submits POST /v1/oidc-providers after local structural validation. */
  async function handleSubmit(event: FormEvent) {
    event.preventDefault();
    if (saving) return;
    setError("");
    let payload: CreateOIDCProviderRequest;
    try {
      payload = buildCreateProviderPayload(form);
    } catch (err) {
      setError(errorMessage(err, "Invalid OIDC provider settings."));
      return;
    }
    setSaving(true);
    try {
      const { provider } = await api.oidcProviders.create(payload);
      onCreated(provider);
      onClose();
    } catch (err) {
      setError(errorMessage(err, "Failed to add OIDC provider."));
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
        aria-labelledby="add-oidc-provider-title"
        className="relative flex max-h-[90vh] w-full max-w-xl flex-col overflow-hidden rounded-xl border border-slate-200 bg-white shadow-xl"
      >
        <div className="flex items-center justify-between border-b border-slate-100 px-6 py-4">
          <h2
            id="add-oidc-provider-title"
            className="text-lg font-semibold text-slate-900"
          >
            Add OIDC provider
          </h2>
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
              Quick presets
            </span>
            <div className="mt-1.5 flex flex-wrap gap-2">
              {(
                [
                  ["github", "GitHub Actions"],
                  ["gcp", "GCP"],
                  ["custom", "Custom"],
                ] as const
              ).map(([key, label]) => (
                <button
                  key={key}
                  type="button"
                  onClick={() => selectPreset(key)}
                  className={`rounded-lg border px-3 py-1.5 text-xs font-medium transition-colors cursor-pointer ${
                    // Visually highlight the selected preset button.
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
                htmlFor="oidc-provider-name"
                className="block text-sm font-medium text-slate-700"
              >
                <FieldLabel required>Name</FieldLabel>
              </label>
              <input
                id="oidc-provider-name"
                required
                value={form.name}
                onChange={(e) =>
                  setForm((prev) => ({ ...prev, name: e.target.value }))
                }
                placeholder="e.g. github-actions"
                className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-2 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
              />
            </div>

            <div>
              <label
                htmlFor="oidc-provider-usage"
                className="block text-sm font-medium text-slate-700"
              >
                <FieldLabel>Usage</FieldLabel>
              </label>
              <Select
                id="oidc-provider-usage"
                className="mt-1 w-full"
                value={form.usage}
                onChange={(e) =>
                  setForm((prev) => ({
                    ...prev,
                    usage: e.target.value as OIDCProviderUsage,
                  }))
                }
              >
                <option value="workload">Workload assertions</option>
                <option value="actor">End-user actor tokens</option>
                <option value="both">Both workload &amp; actor</option>
              </Select>
            </div>
          </div>

          <div>
            <label
              htmlFor="oidc-provider-issuer"
              className="block text-sm font-medium text-slate-700"
            >
              <FieldLabel required>Issuer URL</FieldLabel>
            </label>
            <input
              id="oidc-provider-issuer"
              required
              value={form.issuer}
              onChange={(e) =>
                setForm((prev) => ({ ...prev, issuer: e.target.value }))
              }
              placeholder="https://token.actions.githubusercontent.com"
              className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-2 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
            />
          </div>

          <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
            <div>
              <label
                htmlFor="oidc-provider-policy"
                className="block text-sm font-medium text-slate-700"
              >
                <FieldLabel>Network policy</FieldLabel>
              </label>
              <Select
                id="oidc-provider-policy"
                className="mt-1 w-full"
                value={form.networkPolicy}
                onChange={(e) =>
                  setForm((prev) => ({
                    ...prev,
                    networkPolicy: e.target.value as OIDCNetworkPolicy,
                  }))
                }
              >
                <option value="public_only">Public HTTPS only</option>
                <option value="pinned_ca_private">Private HTTPS (pinned CA)</option>
                <option value="static_jwks">Static JWKS (offline)</option>
              </Select>
            </div>

            <div>
              <label
                htmlFor="oidc-provider-audience"
                className="block text-sm font-medium text-slate-700"
              >
                <FieldLabel>Expected audience</FieldLabel>
              </label>
              <input
                id="oidc-provider-audience"
                value={form.expectedAudience}
                onChange={(e) =>
                  setForm((prev) => ({
                    ...prev,
                    expectedAudience: e.target.value,
                  }))
                }
                placeholder="Defaults to Engine public URL"
                className="mt-1 w-full rounded-lg border border-slate-200 px-3 py-2 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]"
              />
            </div>
          </div>

          <ProviderNetworkFields form={form} onChange={setForm} />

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
            disabled={saving || !form.name.trim() || !form.issuer.trim()}
            className="inline-flex items-center gap-2 rounded-lg bg-slate-950 px-4 py-2 text-sm font-medium text-white shadow-sm hover:bg-slate-800 disabled:opacity-50 cursor-pointer"
          >
            {saving ? (
              <Loader2 className="h-4 w-4 animate-spin" />
            ) : (
              <Plus className="h-4 w-4" />
            )}
            {saving ? "Adding…" : "Add provider"}
          </button>
        </div>
      </form>
    </div>,
    workspaceDialogHost()
  );
}

/** Renders the inline JWKS dry-run result banner for a single OIDC provider card. */
function ProviderTestBadge({ result }: { result: OIDCProviderTestResult }) {
  // Show verified key count and key IDs on success; show safe classified failure text otherwise.
  if (result.ok) {
    const kidsPreview =
      result.kids && result.kids.length > 0
        ? ` (${result.kids.slice(0, 4).join(", ")}${result.kids.length > 4 ? "…" : ""})`
        : "";
    return (
      <div className="mt-3 flex items-center gap-2 rounded-lg border border-emerald-200 bg-emerald-50 px-3 py-2 text-xs text-emerald-800">
        <CheckCircle2 className="h-4 w-4 shrink-0 text-emerald-600" />
        <span>
          JWKS verified: <strong>{result.key_count ?? 0}</strong> key(s)
          {kidsPreview}
        </span>
      </div>
    );
  }
  return (
    <div className="mt-3 flex items-center gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700">
      <XCircle className="h-4 w-4 shrink-0 text-red-600" />
      <span>{result.error || "JWKS verification failed."}</span>
    </div>
  );
}

/** Lists workspace OIDC providers with SSRF-hardened JWKS dry-run tests, creation, and deletion. */
export function OIDCProvidersTab() {
  const toast = useToast();
  const { access } = useCurrentActorAccess();
  const canManage = hasWorkspacePermission(access, "access.manage");
  const [providers, setProviders] = useState<OIDCProvider[]>([]);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState("");
  const [modalOpen, setModalOpen] = useState(false);
  const [testingId, setTestingId] = useState<string | null>(null);
  const [deletingId, setDeletingId] = useState<string | null>(null);
  const [testResults, setTestResults] = useState<
    Record<string, OIDCProviderTestResult>
  >({});

  /** Loads all workspace OIDC providers from Engine. */
  const loadProviders = useCallback(async () => {
    setLoading(true);
    setLoadError("");
    try {
      const { providers: list } = await api.oidcProviders.list();
      setProviders(list);
    } catch (err) {
      setLoadError(errorMessage(err, "Failed to load OIDC providers."));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void loadProviders();
  }, [loadProviders]);

  /** Triggers POST /v1/oidc-providers/{id}/test and stores either a success or safe error result. */
  async function handleTest(provider: OIDCProvider) {
    setTestingId(provider.id);
    try {
      const result = await api.oidcProviders.test(provider.id);
      setTestResults((prev) => ({ ...prev, [provider.id]: result }));
    } catch (err) {
      setTestResults((prev) => ({
        ...prev,
        [provider.id]: {
          ok: false,
          error: errorMessage(err, "JWKS verification failed."),
        },
      }));
    } finally {
      setTestingId(null);
    }
  }

  /** Confirms and deletes an unreferenced OIDC provider via DELETE /v1/oidc-providers/{id}. */
  async function handleDelete(provider: OIDCProvider) {
    const confirmed = await toast.confirm(
      `Delete OIDC provider "${provider.name}"? Providers referenced by Grant bindings cannot be deleted.`,
      { confirmLabel: "Delete provider" }
    );
    // Abort deletion when the operator cancels confirmation.
    if (!confirmed) return;
    setDeletingId(provider.id);
    try {
      await api.oidcProviders.delete(provider.id);
      setProviders((prev) => prev.filter((item) => item.id !== provider.id));
      toast.success(`Deleted OIDC provider "${provider.name}".`);
    } catch (err) {
      toast.error(errorMessage(err, "Failed to delete OIDC provider."));
    } finally {
      setDeletingId(null);
    }
  }

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <p className="text-sm text-slate-600">
          Trusted external OIDC issuers used by Execution Grants for zero-secret workload and end-user token exchange.
        </p>
        {canManage && (
          <button
            type="button"
            onClick={() => setModalOpen(true)}
            className="inline-flex h-9 items-center gap-2 rounded-md border border-slate-950 bg-slate-950 px-3 text-sm font-medium text-white shadow-sm hover:bg-slate-800 cursor-pointer"
          >
            <Plus className="h-4 w-4" />
            Add OIDC provider
          </button>
        )}
      </div>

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
          Loading OIDC providers…
        </div>
      ) : providers.length === 0 ? (
        <div className="rounded-xl border border-dashed border-slate-300 bg-white p-8 text-center">
          <p className="text-sm font-medium text-slate-900">
            No OIDC providers configured yet
          </p>
          <p className="mt-1 text-xs text-slate-500">
            Add GitHub Actions, GCP, Kubernetes, or a custom OIDC issuer to enable keyless token exchange.
          </p>
        </div>
      ) : (
        <div className="space-y-3">
          {providers.map((provider) => (
            <div
              key={provider.id}
              className="rounded-xl border border-slate-200 bg-white p-4 shadow-xs"
            >
              <div className="flex flex-wrap items-start justify-between gap-3">
                <div className="min-w-0 space-y-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <h3 className="font-mono text-sm font-semibold text-slate-900">
                      {provider.name}
                    </h3>
                    <span className="rounded-full border border-slate-200 bg-slate-50 px-2 py-0.5 text-[11px] font-medium text-slate-600">
                      {provider.usage}
                    </span>
                    <span className="rounded-full border border-slate-200 bg-slate-50 px-2 py-0.5 text-[11px] font-medium text-slate-600">
                      {provider.network_policy}
                    </span>
                  </div>
                  <p className="break-all font-mono text-xs text-slate-600">
                    Issuer: {provider.issuer}
                  </p>
                  {provider.jwks_uri && (
                    <p className="break-all font-mono text-xs text-slate-500">
                      JWKS: {provider.jwks_uri}
                    </p>
                  )}
                  <p className="text-xs text-slate-500">
                    Audience:{" "}
                    <code className="font-mono text-slate-700">
                      {provider.expected_audience}
                    </code>{" "}
                    · Algs: {provider.allowed_algs.join(", ")}
                  </p>
                </div>

                {/* Gate both JWKS dry-run testing and provider deletion behind access.manage to match Engine RBAC. */}
                {canManage && (
                  <div className="flex items-center gap-2">
                    <button
                      type="button"
                      onClick={() => handleTest(provider)}
                      disabled={testingId === provider.id}
                      className="inline-flex items-center gap-1.5 rounded-lg border border-slate-200 bg-white px-3 py-1.5 text-xs font-medium text-slate-700 hover:bg-slate-50 disabled:opacity-50 cursor-pointer"
                    >
                      {testingId === provider.id ? (
                        <Loader2 className="h-3.5 w-3.5 animate-spin" />
                      ) : (
                        <FlaskConical className="h-3.5 w-3.5" />
                      )}
                      Test JWKS
                    </button>
                    <button
                      type="button"
                      onClick={() => handleDelete(provider)}
                      disabled={deletingId === provider.id}
                      aria-label={`Delete ${provider.name}`}
                      className="inline-flex items-center gap-1 rounded-lg border border-red-200 bg-white px-2.5 py-1.5 text-xs font-medium text-red-700 hover:bg-red-50 disabled:opacity-50 cursor-pointer"
                    >
                      <Trash2 className="h-3.5 w-3.5" />
                      Delete
                    </button>
                  </div>
                )}
              </div>

              {testResults[provider.id] && (
                <ProviderTestBadge result={testResults[provider.id]} />
              )}
            </div>
          ))}
        </div>
      )}

      <AddOIDCProviderModal
        open={modalOpen}
        onClose={() => setModalOpen(false)}
        onCreated={(created) => {
          setProviders((prev) => [...prev, created]);
          toast.success(`Added OIDC provider "${created.name}".`);
        }}
      />
    </div>
  );
}
