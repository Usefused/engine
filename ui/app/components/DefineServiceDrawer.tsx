import { ImportDiagnostics, ImportRepairMode } from "~/components/ImportDiagnostics";
import { ImportPlanPreviewCard } from "~/components/ImportPlanPreviewCard";
import { DiscoveryAuthFields } from "~/components/forms/DiscoveryAuthFields";
import { FieldLabel } from "~/components/forms/FieldLabel";
import { UploadCloud } from "lucide-react";
import type { FormEvent } from "react";
import type { SpecImportDiscoveryAuth, SpecificationImportPlan, SpecificationImportDiagnostic } from "~/lib/api";

export type ServiceImportMethod = "openapi" | "mcp" | "agent" | "docs";

export interface DefineServiceDrawerProps {
  repairMode?: "safe" | "report_only";
  setRepairMode?: (mode: "safe" | "report_only") => void;
  repairDiagnostics?: SpecificationImportDiagnostic[];
  isAuth: boolean;
  /** Backdrop click / X button -- just hides the drawer, keeps form state. */
  onClose: () => void;
  /** Cancel button -- hides the drawer AND resets the form fields. */
  onCancel: () => void;
  importPlan: SpecificationImportPlan | null;
  newName: string;
  setNewName: (value: string) => void;
  isSlugManuallyEdited: boolean;
  setIsSlugManuallyEdited: (value: boolean) => void;
  newSlug: string;
  setNewSlug: (value: string) => void;
  requireVersion: boolean;
  setRequireVersion: (value: boolean) => void;
  importMethod: ServiceImportMethod;
  setImportMethod: (value: ServiceImportMethod) => void;
  newVersion: string;
  setNewVersion: (value: string) => void;
  sourceType: "url" | "text";
  setSourceType: (value: "url" | "text") => void;
  newUrl: string;
  setNewUrl: (value: string) => void;
  newContent: string;
  setNewContent: (value: string) => void;
  fileName: string;
  setFileName: (value: string) => void;
  starting: boolean;
  startError: string;
  setStartError: (value: string) => void;
  handleStart: (e: FormEvent) => void;
  handleChangeImportSource: () => void;
  canPublishToCloud?: boolean;
  publishToCloud?: boolean;
  setPublishToCloud?: (value: boolean) => void;
  discoveryAuth?: SpecImportDiscoveryAuth;
  setDiscoveryAuth?: (value: SpecImportDiscoveryAuth | undefined) => void;
  skipDiscovery?: boolean;
  setSkipDiscovery?: (value: boolean) => void;
}

const METHOD_META: Record<ServiceImportMethod, { label: string; hint: string; badge?: string; submitLabel: string; previewLabel: string }> = {
  openapi: {
    label: "API Spec",
    hint: "Supports OpenAPI, Swagger, GraphQL, AsyncAPI, Google Discovery, and Postman.",
    submitLabel: "Preview service definition",
    previewLabel: "Add service to workspace",
  },
  mcp: {
    label: "MCP Server",
    hint: "Connect a Streamable HTTP MCP server over HTTPS (public or authenticated). You can add API specs or an Agent Card later.",
    submitLabel: "Discover MCP server",
    previewLabel: "Add MCP service",
  },
  agent: {
    label: "Agent Card",
    hint: "Import an A2A 1.0 Agent Card from a URL, JSON/YAML file, or pasted document.",
    submitLabel: "Preview Agent Card",
    previewLabel: "Add agent service",
  },
  docs: {
    label: "Docs URL",
    hint: "Point at a public docs site — Fused reads it and proposes operations to extract.",
    badge: "Beta",
    submitLabel: "Discover operations",
    previewLabel: "Discover operations",
  },
};

/** Determines whether the current draft has enough source input to submit. */
function isSubmitDisabled(props: DefineServiceDrawerProps): boolean {
  const { starting, newName, importPlan, requireVersion, newVersion, importMethod, sourceType, newUrl, newContent } = props;
  // Require identity and idle state across all import modes.
  if (starting || !newName.trim()) return true;
  // Once a plan is reviewed, apply only needs the plan receipt.
  if (importPlan) return false;
  // Enforce version input only for docs discovery or after a parser requests one.
  if ((requireVersion || importMethod === "docs") && !newVersion.trim()) return true;
  // MCP and docs discovery always take a URL.
  if (importMethod === "mcp" || importMethod === "docs") return !newUrl.trim();
  return sourceType === "text" ? !newContent.trim() : !newUrl.trim();
}

/** Handles reading a local spec or Agent Card file with size and extension checks. */
function handleLocalFileChange(
  file: File | undefined,
  setNewContent: (value: string) => void,
  setFileName: (value: string) => void,
  setStartError: (value: string) => void,
  setRequireVersion: (value: boolean) => void,
  setNewVersion: (value: string) => void,
  clearInput: () => void,
) {
  // Clearing the file input resets buffered content.
  if (!file) {
    setNewContent("");
    setFileName("");
    return;
  }
  const ext = file.name.split(".").pop()?.toLowerCase();
  // Restrict uploads to structured contract formats accepted by Registry adapters.
  if (!["json", "yaml", "yml", "graphql"].includes(ext || "")) {
    setStartError("Only JSON, YAML, or GraphQL files are supported.");
    setNewContent("");
    setFileName("");
    clearInput();
    return;
  }
  // Bound browser uploads before sending to Registry.
  if (file.size > 5 * 1024 * 1024) {
    setStartError("File is too large. Maximum size is 5MB.");
    setNewContent("");
    setFileName("");
    clearInput();
    return;
  }
  setStartError("");
  setFileName(file.name);
  const reader = new FileReader();
  reader.onload = (ev) => {
    setNewContent(String(ev.target?.result ?? ""));
    setRequireVersion(false);
    setNewVersion("");
  };
  reader.readAsText(file);
}

/** Compact unified "Define a service" drawer supporting API specs, MCP servers, A2A Agent Cards, and Docs URLs. */
export function DefineServiceDrawer(props: DefineServiceDrawerProps) {
  const {
    repairMode, setRepairMode, repairDiagnostics, isAuth, onClose, onCancel, importPlan,
    newName, setNewName, isSlugManuallyEdited, setIsSlugManuallyEdited, newSlug, setNewSlug,
    requireVersion, setRequireVersion, importMethod, setImportMethod, newVersion, setNewVersion,
    sourceType, setSourceType, newUrl, setNewUrl, newContent, setNewContent, fileName, setFileName,
    starting, startError, setStartError, handleStart, handleChangeImportSource,
    canPublishToCloud, publishToCloud, setPublishToCloud, discoveryAuth, setDiscoveryAuth,
    skipDiscovery, setSkipDiscovery,
  } = props;
  const meta = METHOD_META[importMethod];
  const methods: ServiceImportMethod[] = ["openapi", "mcp", "agent", "docs"];

  /** Switches source method cleanly and resets URL/text selection for URL-only modes. */
  function selectMethod(next: ServiceImportMethod) {
    setImportMethod(next);
    setStartError("");
    // MCP and docs discovery always read from a remote URL.
    if (next === "mcp" || next === "docs") {
      setSourceType("url");
    }
  }

  return (
    <>
      <div className="fixed inset-0 bg-slate-900/20 z-40 transition-opacity" onClick={onClose} />
      <div data-fused-detail-sidebar className="fixed inset-y-0 right-0 w-full md:w-[560px] bg-white shadow-2xl z-50 overflow-y-auto transform transition-transform border-l border-slate-200 flex flex-col">
        <div className="p-5 border-b border-slate-100 sticky top-0 bg-white/95 backdrop-blur z-10">
          <div className="flex items-center justify-between">
            <h2 className="text-base font-semibold text-slate-900">Define a service</h2>
            <button data-track="close_new_service_panel" onClick={onClose} className="p-1.5 text-slate-400 hover:text-slate-600 hover:bg-slate-100 rounded-full transition-colors cursor-pointer">
              ✕
            </button>
          </div>
          <p className="text-xs text-slate-500 mt-1">Start from an API spec, MCP server, A2A Agent Card, or docs URL.</p>
        </div>

        <div className="p-5">
          {!isAuth ? (
            <div className="flex flex-col items-center justify-center py-12 text-center gap-4">
              <p className="text-slate-600 text-sm">You need to be logged in to create a service.</p>
              <a href="/login" className="px-5 py-2 bg-slate-950 hover:bg-slate-800 text-white text-sm font-medium rounded-lg transition-colors">Log in to get started</a>
            </div>
          ) : (
            <form onSubmit={handleStart} className="space-y-4" toolname="create_new_service" tooldescription="Create a new service from an API spec, MCP server URL, A2A Agent Card, or Docs URL.">
              {/* Compact 2-column identity row keeps drawer height tight. */}
              <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
                <div>
                  <label className="block text-xs font-medium text-slate-700 mb-1"><FieldLabel required>Service name</FieldLabel></label>
                  <input
                    type="text"
                    required
                    value={newName}
                    onChange={(e) => {
                      const val = e.target.value;
                      setNewName(val);
                      // Derive slug automatically until the user edits it explicitly.
                      if (!isSlugManuallyEdited) {
                        setNewSlug(val.toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-+|-+$/g, ""));
                      }
                    }}
                    placeholder="Linear"
                    className="w-full px-3 py-2 rounded-lg border border-slate-300 text-sm focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]/20 focus:border-[var(--brand-violet)]"
                    autoFocus
                  />
                </div>
                <div>
                  <label className="block text-xs font-medium text-slate-700 mb-1"><FieldLabel required>Service slug</FieldLabel></label>
                  <input
                    type="text"
                    required
                    value={newSlug}
                    onChange={(e) => {
                      setNewSlug(e.target.value);
                      setIsSlugManuallyEdited(true);
                    }}
                    placeholder="linear"
                    className="w-full px-3 py-2 rounded-lg border border-slate-300 text-sm focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]/20 focus:border-[var(--brand-violet)]"
                  />
                </div>
              </div>

              {/* Place Source type directly under identity so downstream fields reflect the active mode top-down. */}
              {!importPlan && (
                <div>
                  <label className="block text-xs font-medium text-slate-700 mb-1.5">Source type</label>
                  <div role="tablist" aria-label="Service source type" className="grid grid-cols-4 gap-1 rounded-lg bg-slate-100 p-1">
                    {methods.map((method) => {
                      const info = METHOD_META[method];
                      const active = importMethod === method;
                      return (
                        <button
                          key={method}
                          role="tab"
                          aria-selected={active}
                          data-track={`select_import_method_${method}`}
                          type="button"
                          onClick={() => selectMethod(method)}
                          className={`rounded-md px-2 py-1.5 text-xs font-medium transition-all cursor-pointer ${active ? "bg-white text-slate-900 shadow-sm" : "text-slate-500 hover:text-slate-800"}`}
                        >
                          {info.label}
                          {info.badge && <span className="ml-1 rounded bg-amber-100 px-1 py-0.5 text-[9px] font-semibold uppercase text-amber-700">{info.badge}</span>}
                        </button>
                      );
                    })}
                  </div>
                  <p className="text-xs text-slate-500 mt-1.5">{meta.hint}</p>
                </div>
              )}

              {(requireVersion || importMethod === "docs" || importPlan) && (
                <div>
                  <label className="block text-xs font-medium text-slate-700 mb-1">
                    {/* Planned versions are fixed; authoring requires a version only when needed. */}
                    <FieldLabel required={!importPlan}>Service version</FieldLabel>
                  </label>
                  <input
                    type="text"
                    required={!importPlan}
                    value={newVersion}
                    onChange={(e) => setNewVersion(e.target.value)}
                    readOnly={Boolean(importPlan)}
                    placeholder="1.0.0"
                    className="w-full px-3 py-2 rounded-lg border border-slate-300 text-sm focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]/20 focus:border-[var(--brand-violet)] read-only:bg-slate-50 read-only:text-slate-600"
                  />
                </div>
              )}

              {/* Repair policy applies only to API specification normalization. */}
              {importMethod === "openapi" && setRepairMode && <ImportRepairMode value={repairMode} onChange={setRepairMode} disabled={starting || !!importPlan} />}

              <ImportDiagnostics diagnostics={repairDiagnostics} />

              {importPlan ? (
                <div className="space-y-3">
                  <ImportDiagnostics diagnostics={importPlan.diagnostics} />
                  <ImportPlanPreviewCard plan={importPlan} />
                  <button type="button" onClick={handleChangeImportSource} disabled={starting} className="text-xs font-medium text-slate-900 underline underline-offset-2 disabled:cursor-not-allowed disabled:text-slate-400">
                    Change source
                  </button>
                </div>
              ) : (
                <div className="space-y-3">
                  {importMethod === "mcp" && (
                    <div>
                      <label className="block text-xs font-medium text-slate-700 mb-1"><FieldLabel required>MCP Server URL</FieldLabel></label>
                      {/* Allow http:// in the input so Registry/Engine can apply development loopback rules authoritatively. */}
                      <input
                        type="url"
                        required
                        pattern="https?://.*"
                        value={newUrl}
                        onChange={(e) => { setNewUrl(e.target.value); setRequireVersion(false); setNewVersion(""); }}
                        placeholder="https://example.com/mcp"
                        className="w-full px-3 py-2 rounded-lg border border-slate-300 text-sm focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]/20 focus:border-[var(--brand-violet)]"
                      />
                      <p className="mt-1.5 text-xs text-slate-500">HTTPS endpoint without embedded URL credentials, query parameters, or fragments.</p>
                    </div>
                  )}

                  {importMethod === "docs" && (
                    <div>
                      <label className="block text-xs font-medium text-slate-700 mb-1"><FieldLabel required>Service Docs URL</FieldLabel></label>
                      <input
                        type="url"
                        required
                        value={newUrl}
                        onChange={(e) => setNewUrl(e.target.value)}
                        placeholder="https://stripe.com/docs/api"
                        className="w-full px-3 py-2 rounded-lg border border-slate-300 text-sm focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]/20 focus:border-[var(--brand-violet)]"
                      />
                    </div>
                  )}

                  {(importMethod === "openapi" || importMethod === "agent") && (
                    <>
                      <div className="flex bg-slate-100 p-1 rounded-lg w-fit">
                        <button data-track="select_source_type_url" type="button" onClick={() => setSourceType("url")} className={`px-3 py-1 text-xs font-medium rounded-md transition-all cursor-pointer ${sourceType === "url" ? "bg-white text-slate-900 shadow-sm" : "text-slate-500 hover:text-slate-700"}`}>
                          Provide URL
                        </button>
                        <button data-track="select_source_type_file" type="button" onClick={() => setSourceType("text")} className={`px-3 py-1 text-xs font-medium rounded-md transition-all cursor-pointer ${sourceType === "text" ? "bg-white text-slate-900 shadow-sm" : "text-slate-500 hover:text-slate-700"}`}>
                          {importMethod === "agent" ? "Upload / Paste" : "Upload File"}
                        </button>
                      </div>

                      {sourceType === "url" ? (
                        <div>
                          <label className="block text-xs font-medium text-slate-700 mb-1">
                            <FieldLabel required>{importMethod === "agent" ? "Agent Card URL" : "Schema / Collection URL"}</FieldLabel>
                          </label>
                          <input
                            type="url"
                            required
                            value={newUrl}
                            onChange={(e) => { setNewUrl(e.target.value); setRequireVersion(false); setNewVersion(""); }}
                            placeholder={importMethod === "agent" ? "https://agent.example.com/.well-known/agent-card.json" : "https://api.example.com/openapi.json"}
                            className="w-full px-3 py-2 rounded-lg border border-slate-300 text-sm focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]/20 focus:border-[var(--brand-violet)]"
                          />
                        </div>
                      ) : (
                        <div className="space-y-3">
                          <div className="relative border-2 border-dashed border-slate-300 rounded-xl p-5 text-center hover:bg-slate-50 hover:border-[var(--brand-violet)] transition-all group">
                            <input
                              type="file"
                              required={importMethod === "openapi"}
                              className="absolute inset-0 w-full h-full opacity-0 cursor-pointer"
                              onChange={(e) => {
                                const input = e.target;
                                handleLocalFileChange(
                                  input.files?.[0],
                                  setNewContent,
                                  setFileName,
                                  setStartError,
                                  setRequireVersion,
                                  setNewVersion,
                                  () => { input.value = ""; },
                                );
                              }}
                            />
                            <div className="flex flex-col items-center gap-1.5 pointer-events-none">
                              <UploadCloud className="w-6 h-6 text-slate-400 group-hover:text-[var(--brand-violet)] transition-colors" />
                              <p className="text-xs font-medium text-slate-700">Click to upload or drag and drop</p>
                              <p className="text-[11px] text-slate-500">{importMethod === "agent" ? "JSON or YAML Agent Card (max 5MB)" : "JSON, YAML, or GraphQL (max 5MB)"}</p>
                            </div>
                          </div>
                          {fileName && <p className="text-xs text-green-600 font-medium">✓ Loaded {fileName}</p>}
                          {/* Agent Cards commonly come as copied JSON/YAML snippets; allow direct paste alongside file upload. */}
                          {importMethod === "agent" && (
                            <div>
                              <label className="block text-xs font-medium text-slate-700 mb-1">Or paste Agent Card JSON / YAML</label>
                              <textarea
                                rows={5}
                                value={newContent}
                                onChange={(e) => { setNewContent(e.target.value); setFileName(""); }}
                                placeholder='{"name": "Support Agent", "version": "1.0.0", ...}'
                                className="w-full rounded-lg border border-slate-300 px-3 py-2 font-mono text-xs focus:outline-none focus:ring-2 focus:ring-[var(--brand-violet)]/20 focus:border-[var(--brand-violet)]"
                              />
                            </div>
                          )}
                        </div>
                      )}
                    </>
                  )}
                  {/* Allow endpoint-only portfolio registration for MCP and A2A URLs (including public Cloud Registry services). */}
                  {(importMethod === "mcp" || (importMethod === "agent" && sourceType === "url")) && setSkipDiscovery && (
                    <label className="flex items-start gap-2.5 rounded-lg border border-slate-200 bg-slate-50/70 p-3 text-xs cursor-pointer">
                      <input
                        type="checkbox"
                        checked={Boolean(skipDiscovery)}
                        disabled={starting}
                        onChange={(e) => setSkipDiscovery(e.target.checked)}
                        className="mt-0.5 rounded border-slate-300 text-slate-900 focus:ring-slate-900"
                      />
                      <span>
                        <span className="block font-medium text-slate-900">Register endpoint only (discover capabilities per bucket)</span>
                        <span className="mt-0.5 block text-slate-500">
                          Registers the endpoint URL without credentials or live probing so teams discover tools using their own buckets.
                        </span>
                      </span>
                    </label>
                  )}
                  {/* Offer local bucket-secret discovery authentication on URL imports when not skipping discovery or targeting Cloud Registry. */}
                  {importMethod !== "docs" && (importMethod === "mcp" || sourceType === "url") && !skipDiscovery && !publishToCloud && setDiscoveryAuth && (
                    <DiscoveryAuthFields
                      error={startError}
                      disabled={starting}
                      value={discoveryAuth}
                      onChange={setDiscoveryAuth}
                    />
                  )}
                </div>
              )}

              {/* Place Cloud publish opt-in right before submission so it reads as a final visibility choice. */}
              {canPublishToCloud && setPublishToCloud && (
                <label className="flex items-start gap-2.5 rounded-lg border border-slate-200 bg-slate-50/70 p-3 text-xs">
                  <input
                    type="checkbox"
                    checked={Boolean(publishToCloud)}
                    disabled={starting || Boolean(importPlan)}
                    onChange={(e) => setPublishToCloud(e.target.checked)}
                    className="mt-0.5 rounded border-slate-300 text-slate-950 focus:ring-slate-900 disabled:opacity-50"
                  />
                  <span>
                    <span className="block font-medium text-slate-900">Publish publicly to Fused Cloud Registry</span>
                    <span className="mt-0.5 block text-slate-500">Leave unchecked to store privately in your Local Registry when configured.</span>
                  </span>
                </label>
              )}

              <div>
                {startError && <p className="text-xs text-red-600 bg-red-50 border border-red-100 p-2.5 rounded-lg mb-3">{startError}</p>}
                <div className="pt-2 flex justify-end gap-2">
                  <button data-track="cancel_new_service" type="button" onClick={onCancel} className="px-3.5 py-2 text-xs font-medium text-slate-600 hover:text-slate-800 cursor-pointer">
                    Cancel
                  </button>
                  <button
                    data-track="submit_new_service"
                    type="submit"
                    disabled={isSubmitDisabled(props)}
                    className="px-5 py-2 bg-slate-950 hover:bg-slate-800 disabled:opacity-50 text-white text-xs font-medium rounded-lg transition-colors flex justify-center items-center gap-2 cursor-pointer"
                  >
                    {starting ? "Processing..." : importPlan ? meta.previewLabel : meta.submitLabel}
                  </button>
                </div>
              </div>
            </form>
          )}
        </div>
      </div>
    </>
  );
}
