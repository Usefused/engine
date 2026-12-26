import { useState } from "react";
import { ExternalLink, EyeOff, FileCode2, GitBranch, Globe, Layers, Lock, ShieldCheck, Webhook } from "lucide-react";
import { Select } from "~/components/forms/Select";
import {
  diffManifestV2,
  hasManifestV2DiffChanges,
  projectManifestV2Inspector,
  type DiffBucket,
  type InspectedService,
  type ManifestV2,
  type ManifestV2PlanDiff,
  type ManifestV2SourceFile,
  type UnifiedAppInspectorModel,
} from "~/lib/unified-app-manifest-inspector";

/** Renders a concise pill badge matching existing Fused app inspection panels. */
function InspectorBadge({ children, tone = "slate" }: { children: string; tone?: "slate" | "violet" | "emerald" | "amber" | "red" }) {
  const tones = {
    slate: "bg-slate-100 text-slate-700",
    violet: "bg-violet-50 text-violet-700",
    emerald: "bg-emerald-50 text-emerald-700",
    amber: "bg-amber-50 text-amber-800",
    red: "bg-red-50 text-red-700",
  };
  return <span className={`inline-flex items-center rounded-md px-2 py-0.5 text-xs font-medium ${tones[tone]}`}>{children}</span>;
}

/** Shows the full Services & Features Used projection derived from a Manifest v2 contract. */
export function UnifiedAppFeaturesInspector({
  manifest,
  promotedManifest,
  promotedVersion,
}: {
  manifest: ManifestV2;
  promotedManifest?: ManifestV2 | null;
  promotedVersion?: string;
}) {
  const model = projectManifestV2Inspector(manifest);
  // Compute a baseline diff only when callers pass a promoted manifest slot (including null for initial versions).
  const diff = promotedManifest !== undefined ? diffManifestV2(promotedManifest, manifest) : null;
  return (
    <section aria-label="Services and features used" className="space-y-5">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className="font-semibold text-slate-900">Services &amp; features used</h2>
          <p className="mt-1 text-xs text-slate-500">
            Manifest v{manifest.schemaVersion} · Source set <code className="text-slate-700">{manifest.app.sourceSetDigest.slice(0, 19)}</code> · Compiler <code className="text-slate-700">{manifest.app.compilerRevision}</code>
          </p>
        </div>
        <div className="flex flex-wrap gap-2">
          <InspectorBadge tone="violet">{`${model.summary.publicOperationCount} public`}</InspectorBadge>
          <InspectorBadge tone="slate">{`${model.summary.internalOperationCount} internal`}</InspectorBadge>
          <InspectorBadge tone="slate">{`${model.summary.serviceCount} services`}</InspectorBadge>
          <InspectorBadge tone="slate">{`${model.summary.dependencyCount} apps`}</InspectorBadge>
          <InspectorBadge tone="slate">{`${model.summary.triggerCount} background`}</InspectorBadge>
        </div>
      </div>

      <ServiceBindingsSection services={model.services} />
      <ProtocolFeaturesSection features={model.protocolFeatures} />
      <AppDependenciesSection dependencies={model.appDependencies} />
      <VisibilitySection model={model} />

      {/* Render the structured diff whenever comparing a candidate version against a promoted baseline. */}
      {diff && (
        <UnifiedAppPlanDiffView
          diff={diff}
          title={promotedVersion ? `Changes vs promoted version ${promotedVersion}` : "Changes vs promoted version"}
        />
      )}
    </section>
  );
}

/** Lists each pinned service, its parent extension lineage, headers, and layered effective policy. */
function ServiceBindingsSection({ services }: { services: InspectedService[] }) {
  return (
    <div className="overflow-hidden rounded-xl border border-slate-200 bg-white">
      <div className="flex items-center gap-2 border-b border-slate-100 px-5 py-3">
        <Layers className="h-4 w-4 text-slate-500" aria-hidden="true" />
        <h3 className="text-sm font-semibold text-slate-900">Service pins &amp; effective policy</h3>
      </div>
      {/* Empty service sets remain explicit so service-free apps do not look broken. */}
      {services.length === 0 ? (
        <p className="px-5 py-4 text-sm text-slate-500">No external services pinned.</p>
      ) : (
        <ul className="divide-y divide-slate-100">
          {services.map((service) => (
            <li key={service.localId} className="space-y-3 px-5 py-4">
              <div className="flex flex-wrap items-start justify-between gap-2">
                <div className="min-w-0">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="font-medium text-slate-900">{service.serviceKey}</span>
                    <InspectorBadge>{service.localId}</InspectorBadge>
                    <InspectorBadge tone="violet">{`${service.operationCount} ops`}</InspectorBadge>
                  </div>
                  <p className="mt-1 break-all text-xs text-slate-500">
                    Service <code>{service.serviceId}</code> · Version pin <code>{service.serviceVersionId}</code>
                    {service.bucketRef ? <> · Bucket <code>{service.bucketRef}</code></> : null}
                  </p>
                  {/* Surface extension lineage so reviewers know which parent contract a fork extends. */}
                  {(service.parentServiceRef || service.parentLineage.length > 0) && (
                    <p className="mt-1 text-xs text-slate-600">
                      Extends: <code>{[service.parentServiceRef, ...service.parentLineage].filter(Boolean).join(" → ")}</code>
                    </p>
                  )}
                </div>
              </div>
              {/* Display every materialized policy entry alongside its winning source layer. */}
              {service.policies.length > 0 ? (
                <dl className="grid gap-2 sm:grid-cols-2">
                  {service.policies.map((policy) => (
                    <div key={policy.key} className="rounded-lg border border-slate-100 bg-slate-50 px-3 py-2">
                      <dt className="flex items-center justify-between gap-2 text-xs font-medium text-slate-600">
                        <span>{policy.label}</span>
                        <InspectorBadge tone="slate">{policy.sourceLayer}</InspectorBadge>
                      </dt>
                      <dd className="mt-1 break-words font-mono text-xs text-slate-800">{policy.summary}</dd>
                    </div>
                  ))}
                </dl>
              ) : (
                <p className="text-xs text-slate-500">Uses default Registry auth, header, and execution policy.</p>
              )}
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

/** Groups pinned capabilities across REST/Discovery, GraphQL, MCP, A2A, webhooks, schedules, and lifecycle hooks. */
function ProtocolFeaturesSection({ features }: { features: UnifiedAppInspectorModel["protocolFeatures"] }) {
  const hasAny =
    features.rest.length +
    features.graphql.length +
    features.mcp.length +
    features.a2a.length +
    features.webhooks.length +
    features.schedules.length +
    features.lifecycle.length > 0;
  return (
    <div className="overflow-hidden rounded-xl border border-slate-200 bg-white">
      <div className="flex items-center gap-2 border-b border-slate-100 px-5 py-3">
        <Globe className="h-4 w-4 text-slate-500" aria-hidden="true" />
        <h3 className="text-sm font-semibold text-slate-900">Protocol features used</h3>
      </div>
      {/* Explicitly state when no protocols or triggers exist so reviewers can confirm an empty surface. */}
      {!hasAny ? (
        <p className="px-5 py-4 text-sm text-slate-500">No protocol operations or triggers declared.</p>
      ) : (
        <div className="divide-y divide-slate-100">
          {features.rest.length > 0 && (
            <div className="space-y-2 px-5 py-3">
              <h4 className="text-xs font-semibold uppercase tracking-wide text-slate-500">REST &amp; Discovery endpoints</h4>
              <ul className="space-y-1.5">
                {features.rest.map((item) => (
                  <li key={item.operationId} className="flex flex-wrap items-center gap-2 text-xs">
                    <InspectorBadge tone="violet">{item.method}</InspectorBadge>
                    <code className="text-slate-900">{item.path}</code>
                    <span className="text-slate-500">({item.stableKey} · {item.protocol})</span>
                  </li>
                ))}
              </ul>
            </div>
          )}
          {features.graphql.length > 0 && (
            <div className="space-y-2 px-5 py-3">
              <h4 className="text-xs font-semibold uppercase tracking-wide text-slate-500">GraphQL operations</h4>
              <ul className="space-y-1.5">
                {features.graphql.map((item) => (
                  <li key={item.operationId} className="flex flex-wrap items-center gap-2 text-xs">
                    <InspectorBadge tone="emerald">{item.operationType}</InspectorBadge>
                    <code className="text-slate-900">{item.rootFields.join(", ")}</code>
                    <span className="text-slate-500">({item.stableKey})</span>
                  </li>
                ))}
              </ul>
            </div>
          )}
          {features.mcp.length > 0 && (
            <div className="space-y-2 px-5 py-3">
              <h4 className="text-xs font-semibold uppercase tracking-wide text-slate-500">Imported MCP tools</h4>
              <ul className="space-y-1.5">
                {features.mcp.map((item) => (
                  <li key={item.operationId} className="flex flex-wrap items-center gap-2 text-xs">
                    <InspectorBadge>MCP</InspectorBadge>
                    <code className="text-slate-900">{item.stableKey}</code>
                    {item.description ? <span className="text-slate-500">— {item.description}</span> : null}
                  </li>
                ))}
              </ul>
            </div>
          )}
          {features.a2a.length > 0 && (
            <div className="space-y-2 px-5 py-3">
              <h4 className="text-xs font-semibold uppercase tracking-wide text-slate-500">A2A actions</h4>
              <ul className="space-y-1.5">
                {features.a2a.map((item) => (
                  <li key={item.operationId} className="flex flex-wrap items-center gap-2 text-xs">
                    <InspectorBadge tone="amber">A2A</InspectorBadge>
                    <code className="text-slate-900">{item.stableKey}</code>
                    {item.description ? <span className="text-slate-500">— {item.description}</span> : null}
                  </li>
                ))}
              </ul>
            </div>
          )}
          {(features.webhooks.length > 0 || features.schedules.length > 0 || features.lifecycle.length > 0) && (
            <div className="space-y-2 px-5 py-3">
              <h4 className="flex items-center gap-1.5 text-xs font-semibold uppercase tracking-wide text-slate-500">
                <Webhook className="h-3.5 w-3.5" aria-hidden="true" />
                Webhooks, schedules &amp; lifecycle
              </h4>
              <ul className="space-y-1.5">
                {features.webhooks.map((item) => (
                  <li key={item.id} className="flex flex-wrap items-center gap-2 text-xs">
                    <InspectorBadge tone="violet">webhook</InspectorBadge>
                    <code className="text-slate-900">{item.eventName ?? item.sourceRef}</code>
                    <span className="text-slate-500">→ {item.handlerEntryId}</span>
                  </li>
                ))}
                {features.schedules.map((item) => (
                  <li key={item.id} className="flex flex-wrap items-center gap-2 text-xs">
                    <InspectorBadge>schedule</InspectorBadge>
                    <code className="text-slate-900">{item.sourceRef}</code>
                    <span className="text-slate-500">→ {item.handlerEntryId}</span>
                  </li>
                ))}
                {features.lifecycle.map((item) => (
                  <li key={`${item.phase}-${item.serviceLocalId}`} className="flex flex-wrap items-center gap-2 text-xs">
                    <InspectorBadge tone="amber">{item.phase}</InspectorBadge>
                    <code className="text-slate-900">{item.serviceLocalId}</code>
                    <span className="text-slate-500">→ {item.handlerEntryId}</span>
                  </li>
                ))}
              </ul>
            </div>
          )}
        </div>
      )}
    </div>
  );
}

/** Shows cross-repo useApp(...) dependencies and the exact public exports called on each app. */
function AppDependenciesSection({ dependencies }: { dependencies: UnifiedAppInspectorModel["appDependencies"] }) {
  return (
    <div className="overflow-hidden rounded-xl border border-slate-200 bg-white">
      <div className="flex items-center gap-2 border-b border-slate-100 px-5 py-3">
        <GitBranch className="h-4 w-4 text-slate-500" aria-hidden="true" />
        <h3 className="text-sm font-semibold text-slate-900">Cross-app dependencies (useApp)</h3>
      </div>
      {/* Render an explicit empty state so reviewers can distinguish standalone apps from missing metadata. */}
      {dependencies.length === 0 ? (
        <p className="px-5 py-4 text-sm text-slate-500">No cross-app dependencies declared.</p>
      ) : (
        <ul className="divide-y divide-slate-100">
          {dependencies.map((dep) => (
            <li key={dep.localId} className="space-y-1.5 px-5 py-3 text-xs">
              <div className="flex flex-wrap items-center gap-2">
                <span className="font-medium text-slate-900">{dep.name}</span>
                <InspectorBadge>{dep.localId}</InspectorBadge>
                <span className="text-slate-500">{dep.versionConstraint}</span>
              </div>
              <p className="text-slate-500">
                Family <code>{dep.targetFamilyId}</code> · Called exports:{" "}
                <code className="text-slate-800">{dep.calledExports.join(", ") || "none"}</code>
              </p>
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

/** Contrasts public exported paths against hidden internal operations and non-exported entries. */
function VisibilitySection({ model }: { model: UnifiedAppInspectorModel }) {
  const internalOnly = model.internalOperations.filter((item) => !item.exposedDirectly);
  return (
    <div className="grid gap-4 xl:grid-cols-2">
      <div className="overflow-hidden rounded-xl border border-emerald-200 bg-white">
        <div className="flex items-center gap-2 border-b border-emerald-100 bg-emerald-50/50 px-5 py-3">
          <ShieldCheck className="h-4 w-4 text-emerald-700" aria-hidden="true" />
          <h3 className="text-sm font-semibold text-emerald-950">Public operations</h3>
        </div>
        {/* Explicitly state empty exports so trigger-only or internal-only apps do not look truncated. */}
        {model.publicOperations.length === 0 ? (
          <p className="px-5 py-4 text-sm text-slate-500">No public exports declared.</p>
        ) : (
          <ul className="divide-y divide-slate-100">
            {model.publicOperations.map((item) => (
              <li key={item.exportPath} className="space-y-1 px-5 py-3 text-xs">
                <div className="flex flex-wrap items-center gap-2">
                  <code className="font-semibold text-slate-900">{item.exportPath}</code>
                  <InspectorBadge tone="emerald">{item.kind}</InspectorBadge>
                  <InspectorBadge>{`idempotency: ${item.idempotency}`}</InspectorBadge>
                </div>
                {item.description ? <p className="text-slate-600">{item.description}</p> : null}
                <p className="text-slate-500">
                  Calls internally: <code>{item.transitiveOperations.join(", ") || "none"}</code>
                </p>
              </li>
            ))}
          </ul>
        )}
      </div>

      <div className="overflow-hidden rounded-xl border border-slate-200 bg-white">
        <div className="flex items-center gap-2 border-b border-slate-100 bg-slate-50 px-5 py-3">
          <Lock className="h-4 w-4 text-slate-600" aria-hidden="true" />
          <h3 className="text-sm font-semibold text-slate-900">Hidden from direct callers</h3>
        </div>
        {/* Confirm explicitly when every pinned operation is directly exported with no hidden surface. */}
        {internalOnly.length === 0 && model.hiddenFromDirectCallers.length === 0 ? (
          <p className="px-5 py-4 text-sm text-slate-500">No internal-only operations or entries.</p>
        ) : (
          <ul className="divide-y divide-slate-100">
            {internalOnly.map((item) => (
              <li key={item.operationId} className="space-y-1 px-5 py-3 text-xs">
                <div className="flex flex-wrap items-center gap-2">
                  <EyeOff className="h-3.5 w-3.5 text-slate-400" aria-hidden="true" />
                  <code className="font-medium text-slate-900">{item.stableKey}</code>
                  <InspectorBadge tone="slate">internal only</InspectorBadge>
                </div>
                <p className="text-slate-500">
                  Used by: {item.usedByEntries.concat(item.usedByTriggers, item.usedByLifecycle).join(", ") || "none"}
                </p>
              </li>
            ))}
            {model.hiddenFromDirectCallers.map((entry) => (
              <li key={entry.entryId} className="space-y-1 px-5 py-3 text-xs">
                <div className="flex flex-wrap items-center gap-2">
                  <code className="font-medium text-slate-900">{entry.entryId}</code>
                  <InspectorBadge tone="amber">{entry.kind}</InspectorBadge>
                </div>
                <p className="text-slate-500">
                  Ops: <code>{entry.operationKeys.join(", ") || "none"}</code>
                </p>
              </li>
            ))}
          </ul>
        )}
      </div>
    </div>
  );
}

/** Renders the five-category plan diff comparing a candidate Manifest v2 against the promoted version. */
export function UnifiedAppPlanDiffView({ diff, title = "Plan diff vs promoted version" }: { diff: ManifestV2PlanDiff; title?: string }) {
  const sections: Array<{ label: string; bucket: DiffBucket }> = [
    { label: "Public operations", bucket: diff.publicOperations },
    { label: "Internal access", bucket: diff.internalAccess },
    { label: "Background access", bucket: diff.backgroundAccess },
    { label: "Policy", bucket: diff.policy },
    { label: "Hidden from direct callers", bucket: diff.hiddenFromDirectCallers },
  ];
  const anyChanges = hasManifestV2DiffChanges(diff);
  return (
    <section aria-label="Manifest plan diff" className="overflow-hidden rounded-xl border border-slate-200 bg-white">
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-slate-100 px-5 py-3">
        <h3 className="text-sm font-semibold text-slate-900">{title}</h3>
        {/* Distinguish initial deployments from unchanged updates and contract or policy drift. */}
        <InspectorBadge tone={anyChanges ? "amber" : "emerald"}>
          {diff.hasBaseline ? (anyChanges ? "Changes detected" : "No changes") : "Initial version"}
        </InspectorBadge>
      </div>
      <div className="divide-y divide-slate-100">
        {sections.map(({ label, bucket }) => {
          const empty = bucket.added.length === 0 && bucket.removed.length === 0 && bucket.changed.length === 0;
          return (
            <div key={label} className="space-y-2 px-5 py-3">
              <div className="flex items-center justify-between gap-2">
                <h4 className="text-xs font-semibold text-slate-800">{label}</h4>
                <span className="text-xs text-slate-500">
                  {empty ? "No changes" : `+${bucket.added.length} −${bucket.removed.length} ~${bucket.changed.length}`}
                </span>
              </div>
              {!empty && (
                <ul className="space-y-1 font-mono text-xs">
                  {bucket.added.map((item) => (
                    <li key={`add-${item}`} className="rounded bg-emerald-50 px-2 py-1 text-emerald-800">+ {item}</li>
                  ))}
                  {bucket.removed.map((item) => (
                    <li key={`rem-${item}`} className="rounded bg-red-50 px-2 py-1 text-red-800">− {item}</li>
                  ))}
                  {bucket.changed.map((change) => (
                    <li key={`chg-${change.key}`} className="rounded bg-amber-50 px-2 py-1 text-amber-900">
                      ~ {change.key}: {change.before} → {change.after}
                    </li>
                  ))}
                </ul>
              )}
            </div>
          );
        })}
      </div>
    </section>
  );
}

/** Displays compiled multi-file v2 source read-only and directs edits back to the owning repository. */
export function UnifiedAppMultiFileSourceView({
  files,
  repositoryUrl,
  label = "App source (read-only)",
}: {
  files: ManifestV2SourceFile[];
  repositoryUrl?: string;
  label?: string;
}) {
  const [selectedPath, setSelectedPath] = useState(files[0]?.path ?? "");
  const activeFile = files.find((file) => file.path === selectedPath) ?? files[0];
  return (
    <section aria-label={label} className="overflow-hidden rounded-xl border border-slate-200 bg-white">
      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-slate-100 px-4 py-3">
        <div className="flex items-center gap-2">
          <FileCode2 className="h-4 w-4 text-slate-500" aria-hidden="true" />
          <h3 className="text-sm font-semibold text-slate-900">{label}</h3>
          <InspectorBadge tone="slate">Read-only</InspectorBadge>
        </div>
        <div className="flex flex-wrap items-center gap-3">
          {/* Show a file picker only when the source set contains multiple files. */}
          {files.length > 1 && (
            <Select
              aria-label="Source file"
              value={activeFile?.path ?? ""}
              onChange={(event) => setSelectedPath(event.target.value)}
              className="rounded-md border border-slate-200 bg-white px-2.5 py-1 text-xs text-slate-700"
            >
              {files.map((file) => (
                <option key={file.path} value={file.path}>{file.path}</option>
              ))}
            </Select>
          )}
          {/* Only allow http(s) repository links so metadata can never inject unsafe URL schemes. */}
          {repositoryUrl && /^https?:\/\//i.test(repositoryUrl) ? (
            <a
              href={repositoryUrl}
              target="_blank"
              rel="noreferrer"
              className="inline-flex items-center gap-1 text-xs font-medium text-[var(--brand-violet)] hover:underline"
            >
              Edit in repository
              <ExternalLink className="h-3 w-3" aria-hidden="true" />
            </a>
          ) : (
            <span className="text-xs text-slate-500">Edit source in your repository and push via <code>fused-cli</code>.</span>
          )}
        </div>
      </div>
      {/* Render an explicit empty-source notice instead of a blank viewer panel. */}
      {!activeFile ? (
        <p className="px-4 py-6 text-sm text-slate-500">No source files attached to this version.</p>
      ) : (
        <div>
          <div className="flex items-center justify-between border-b border-slate-100 bg-slate-50 px-4 py-1.5 text-xs text-slate-500">
            <code>{activeFile.path}</code>
            {activeFile.digest ? <code className="truncate">{activeFile.digest}</code> : null}
          </div>
          <pre className="max-h-96 overflow-auto bg-[#161c27] p-4 font-mono text-xs leading-6 text-slate-100">
            <code>{activeFile.content}</code>
          </pre>
        </div>
      )}
    </section>
  );
}
