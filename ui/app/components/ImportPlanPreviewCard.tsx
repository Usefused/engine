import type { SpecificationImportPlan, SpecificationImportPreviewItem } from "~/lib/api";

interface ImportPlanPreviewCardProps {
  plan: SpecificationImportPlan;
  compact?: boolean;
}

const KIND_BADGE_CLASSES: Record<string, string> = {
  skill: "bg-violet-100 text-violet-700",
  tool: "bg-emerald-100 text-emerald-700",
  prompt: "bg-amber-100 text-amber-800",
  resource: "bg-sky-100 text-sky-700",
  resource_template: "bg-sky-100 text-sky-700",
  endpoint: "bg-slate-200 text-slate-800",
  webhook: "bg-rose-100 text-rose-700",
};

const COUNT_LABELS: Record<string, [string, string]> = {
  skills: ["skill", "skills"],
  tools: ["tool", "tools"],
  prompts: ["prompt", "prompts"],
  resources: ["resource", "resources"],
  resource_templates: ["template", "templates"],
  endpoints: ["endpoint", "endpoints"],
  webhooks: ["webhook", "webhooks"],
};

// formatCountBadge formats one non-zero capability count with proper singular/plural wording.
function formatCountBadge(key: string, count: number): string {
  const pair = COUNT_LABELS[key];
  // Fall back to the raw key if a new capability kind is added on the server later.
  if (!pair) return `${count} ${key.replaceAll("_", " ")}`;
  return `${count} ${count === 1 ? pair[0] : pair[1]}`;
}

// itemBadgeLabel selects a short uppercase badge text for each preview item.
function itemBadgeLabel(item: SpecificationImportPreviewItem): string {
  // Endpoints display their HTTP verb when available instead of a generic label.
  if (item.kind === "endpoint" && item.tags && item.tags.length > 0) {
    return item.tags[0];
  }
  return item.kind === "resource_template" ? "TEMPLATE" : item.kind.toUpperCase();
}

// ImportPlanPreviewCard renders the diff counts, service metadata, and bounded capability preview before apply.
export function ImportPlanPreviewCard({ plan, compact = false }: ImportPlanPreviewCardProps) {
  const preview = plan.preview;
  const countEntries = Object.entries(preview?.counts ?? {}).filter(([, value]) => value > 0);
  const items = preview?.items ?? [];
  const hasDistinctTitle = Boolean(preview?.title && preview.title.trim().toLowerCase() !== plan.name.trim().toLowerCase());
  const hasModes = Boolean((preview?.input_modes?.length ?? 0) > 0 || (preview?.output_modes?.length ?? 0) > 0);

  return (
    <div className="space-y-3">
      {/* Keep the Added / Changed / Removed summary compact and scannable at the top of review. */}
      <div className={`rounded-lg border border-slate-200 bg-white ${compact ? "py-2" : "bg-slate-50/50 py-2.5"}`}>
        <div className="grid grid-cols-3 gap-3 text-center">
          <div><div className={`${compact ? "text-base" : "text-lg"} font-semibold text-emerald-700`}>{plan.diff.added}</div><div className="text-[11px] text-slate-500">Added</div></div>
          <div><div className={`${compact ? "text-base" : "text-lg"} font-semibold text-amber-700`}>{plan.diff.changed}</div><div className="text-[11px] text-slate-500">Changed</div></div>
          <div><div className={`${compact ? "text-base" : "text-lg"} font-semibold text-red-700`}>{plan.diff.removed}</div><div className="text-[11px] text-slate-500">Removed</div></div>
        </div>
      </div>

      {preview && (
        <div className="space-y-2.5 rounded-lg border border-slate-200 bg-white p-3.5">
          <div className="flex flex-wrap items-center gap-2">
            {preview.protocol && (
              <span className="rounded bg-slate-900 px-2 py-0.5 text-[10px] font-semibold uppercase tracking-wide text-white">
                {preview.protocol}
              </span>
            )}
            {hasDistinctTitle && (
              <span className="text-xs font-medium text-slate-800">{preview.title}</span>
            )}
            {countEntries.map(([key, count]) => (
              <span key={key} className="rounded-full bg-slate-100 px-2 py-0.5 text-[11px] font-medium text-slate-700">
                {formatCountBadge(key, count)}
              </span>
            ))}
          </div>

          {preview.description && (
            <p className="text-xs leading-relaxed text-slate-600">{preview.description}</p>
          )}

          {(preview.endpoint_url || hasModes) && (
            <div className="space-y-1 text-[11px] text-slate-500">
              {preview.endpoint_url && (
                <p className="break-all">
                  <span className="mr-1.5 font-medium text-slate-400">Endpoint</span>
                  <code className="text-slate-700">{preview.endpoint_url}</code>
                </p>
              )}
              {hasModes && (
                <p>
                  <span className="mr-1.5 font-medium text-slate-400">Modes</span>
                  {(preview.input_modes ?? []).join(", ")} → {(preview.output_modes ?? []).join(", ")}
                </p>
              )}
            </div>
          )}

          {items.length > 0 && (
            <div className="max-h-60 overflow-y-auto divide-y divide-slate-100 rounded-lg border border-slate-200 bg-slate-50/40">
              {items.map((item, index) => {
                const badgeClass = KIND_BADGE_CLASSES[item.kind] ?? "bg-slate-200 text-slate-700";
                // Omit the HTTP method tag when it is already shown as the item badge.
                const extraTags = (item.tags ?? []).filter((tag) => !(item.kind === "endpoint" && tag === item.tags?.[0])).slice(0, 4);
                return (
                  <div key={`${item.kind}:${item.detail ?? item.name}:${index}`} className="px-3 py-2.5 bg-white">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className={`shrink-0 rounded px-1.5 py-0.5 text-[10px] font-bold uppercase ${badgeClass}`}>
                        {itemBadgeLabel(item)}
                      </span>
                      <span className="text-xs font-semibold text-slate-900">{item.name}</span>
                      {item.detail && item.kind !== "endpoint" && (
                        <code className="break-all text-[11px] text-slate-500">{item.detail}</code>
                      )}
                    </div>
                    {item.kind === "endpoint" && item.detail && (
                      <code className="mt-1 block break-all text-[11px] text-slate-600">{item.detail}</code>
                    )}
                    {item.description && (
                      <p className="mt-1 text-xs leading-snug text-slate-500">{item.description}</p>
                    )}
                    {extraTags.length > 0 && (
                      <div className="mt-1.5 flex flex-wrap gap-1">
                        {extraTags.map((tag) => (
                          <span key={tag} className="rounded bg-slate-100 px-1.5 py-0.5 text-[10px] text-slate-600">
                            {tag}
                          </span>
                        ))}
                      </div>
                    )}
                  </div>
                );
              })}
            </div>
          )}

          {preview.total_items > items.length && (
            <p className="text-[11px] text-slate-400">
              Showing {items.length} of {preview.total_items} items
            </p>
          )}
        </div>
      )}
    </div>
  );
}
