import { RequiredIndicator } from "~/components/forms/FieldLabel";
import { useEffect, useRef, useState, type KeyboardEvent as ReactKeyboardEvent } from "react";
import { createPortal } from "react-dom";
import { Check, Copy, X } from "lucide-react";
import { OperationCodeExample, OperationSection } from "~/components/OperationDetailsParts";
import { SchemaViewer } from "~/components/SchemaViewer";
import { handleDrawerKeyboard } from "~/lib/focus-trap";
import { mcpItemKey, type McpCatalogItem, type McpCatalogKind } from "~/lib/mcp-catalog";

export const catalogTypeBadges: Record<McpCatalogKind, { label: string; color: string }> = {
  tools: { label: "TOOL", color: "bg-blue-100 text-blue-700 border-blue-200" },
  prompts: { label: "PROMPT", color: "bg-purple-100 text-purple-700 border-purple-200" },
  resources: { label: "RESOURCE", color: "bg-green-100 text-green-700 border-green-200" },
  resource_templates: { label: "TEMPLATE", color: "bg-orange-100 text-orange-700 border-orange-200" },
};

const MCP_SAMPLE_BY_TYPE: Record<string, string> = {
  number: "0",
  integer: "0",
  boolean: "true",
  array: "[]",
  object: "{}",
};

/** Extracts required property placeholder lines for an MCP tool's declared JSON Schema. */
function mcpToolRequiredLines(item: McpCatalogItem): string[] {
  const rawProps = item.inputSchema?.properties;
  // Return empty when inputSchema has no object property map.
  if (!rawProps || typeof rawProps !== "object" || Array.isArray(rawProps)) return [];
  const props = rawProps as Record<string, { type?: string }>;
  const required = Array.isArray(item.inputSchema?.required)
    ? item.inputSchema.required.filter((entry): entry is string => typeof entry === "string")
    : [];
  return required.slice(0, 6).map((name) => {
    const sample = MCP_SAMPLE_BY_TYPE[props[name]?.type ?? ""] ?? '"string"';
    return `  ${JSON.stringify(name)}: ${sample},`;
  });
}

/** Extracts required argument placeholder lines for an MCP prompt declaration. */
function mcpPromptRequiredLines(item: McpCatalogItem): string[] {
  return (item.arguments ?? [])
    .filter((arg) => arg.required)
    .slice(0, 6)
    .map((arg) => `  ${JSON.stringify(arg.name)}: "string",`);
}

/** Renders a concise Fused Runtime SDK call snippet for one surface-qualified `<slug>/mcp:<op>` capability. */
function buildMcpRuntimeCallExample(callId: string, kind: McpCatalogKind, item: McpCatalogItem): string {
  const lines =
    kind === "tools"
      ? mcpToolRequiredLines(item)
      : kind === "prompts"
        ? mcpPromptRequiredLines(item)
        : [];
  // Keep zero-argument capabilities concise on a single line.
  if (lines.length === 0) {
    return `const result = await fused.call(${JSON.stringify(callId)}, {});`;
  }
  return `const result = await fused.call(${JSON.stringify(callId)}, {\n${lines.join("\n")}\n});`;
}

/** Gives imported capabilities a readable overview while retaining their complete provider definition. */
export function McpCatalogDetails({
  kind,
  item,
  callId,
  onClose,
}: {
  kind: McpCatalogKind;
  item: McpCatalogItem;
  callId?: string;
  onClose: () => void;
}) {
  const [view, setView] = useState<"overview" | "definition">("overview");
  const panel = useRef<HTMLDivElement>(null);
  const close = useRef(onClose);
  close.current = onClose;
  // A modal inspection must return focus to its resource row and preserve the page's scroll position.
  useEffect(() => {
    const trigger = document.activeElement as HTMLElement;
    const previousOverflow = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    panel.current?.focus();
    /** Routes dismissal and focus wrapping through the active inspector only. */
    function keyboard(event: KeyboardEvent) { inspectorKeyboard(event, panel.current, () => close.current()); }
    document.addEventListener("keydown", keyboard);
    return () => { document.removeEventListener("keydown", keyboard); document.body.style.overflow = previousOverflow; trigger?.focus(); };
  }, []);
  /** Arrow keys follow the two visible tabs, keeping one entry point in the focus order. */
  function changeTab(event: ReactKeyboardEvent<HTMLButtonElement>) {
    // Only tab-navigation keys override normal button keyboard behavior.
    if (!["ArrowLeft", "ArrowRight", "Home", "End"].includes(event.key)) return;
    event.preventDefault();
    // Home and End target the edges; either arrow toggles this two-tab strip.
    const next = event.key === "Home" ? "overview" : event.key === "End" ? "definition" : view === "overview" ? "definition" : "overview";
    setView(next);
    panel.current?.querySelector<HTMLButtonElement>(`#mcp-${next}-tab`)?.focus();
  }
  const badge = catalogTypeBadges[kind];
  // Portaling avoids list layout and ancestor transforms changing the fixed inspector's viewport.
  return createPortal(<div className="contents">
    <div className="fixed inset-0 z-40 bg-slate-900/20 transition-opacity" onClick={onClose} />
    <div ref={panel} role="dialog" aria-modal="true" aria-label={`${badge.label} details: ${item.name}`} tabIndex={-1} data-fused-detail-sidebar className="fixed inset-y-0 right-0 z-50 flex w-full flex-col overflow-hidden border-l border-slate-200 bg-white text-slate-900 shadow-2xl outline-none sm:max-w-[640px]">
      <McpDetailsHeading kind={kind} item={item} callId={callId} onClose={onClose} />
      <div className="flex shrink-0 gap-6 border-b border-slate-200 px-5 sm:px-8" role="tablist" aria-label="MCP details view">
        {/* Both views inspect the same saved definition without contacting the upstream server. */}
        {(["overview", "definition"] as const).map((tab) => <button key={tab} type="button" role="tab" id={`mcp-${tab}-tab`} aria-selected={view === tab} tabIndex={view === tab ? 0 : -1} onKeyDown={changeTab} aria-controls="mcp-details-content" onClick={() => setView(tab)} className={`border-b-2 py-3 text-sm font-medium transition-colors ${view === tab ? "border-slate-950 text-slate-950" : "border-transparent text-slate-500 hover:text-slate-900"}`}>{tab === "overview" ? "Overview" : "Definition"}</button>)}
      </div>
      <div id="mcp-details-content" role="tabpanel" aria-labelledby={`mcp-${view}-tab`} className="min-h-0 flex-1 overflow-y-auto overscroll-contain p-5 sm:p-8">
        {/* Raw JSON is secondary to readable metadata, but never shortened or discarded. */}
        {view === "definition" ? <pre className="overflow-x-auto rounded-xl border border-slate-200 bg-slate-50 p-4 text-xs leading-6 text-slate-700">{JSON.stringify(item, null, 2)}</pre> : <div className="space-y-7">
          {/* Provider prose stays inert and keeps its original paragraph breaks. */}
          {item.description && <p className="whitespace-pre-wrap text-sm leading-6 text-slate-600">{item.description}</p>}
          {/* Surface the exact `<slug>/mcp:<op>` Fused Runtime call example whenever a service slug is known. */}
          {callId && (
            <OperationSection title="Use with Fused Runtime">
              <OperationCodeExample
                label="Runtime SDK example"
                language="TypeScript"
                code={buildMcpRuntimeCallExample(callId, kind, item)}
                copyLabel="Copy runtime SDK example"
              />
            </OperationSection>
          )}
          <McpResourceFacts item={item} />
          <McpPromptArguments argumentsList={item.arguments} />
          <McpSchema title="Input" schema={item.inputSchema} />
          <McpSchema title="Output" schema={item.outputSchema} />
        </div>}
      </div>
    </div>
  </div>, document.body);
}

/** Keeps the surface-qualified `<slug>/mcp:<op>` call ID visible and copyable alongside raw capability metadata. */
function McpDetailsHeading({
  kind,
  item,
  callId,
  onClose,
}: {
  kind: McpCatalogKind;
  item: McpCatalogItem;
  callId?: string;
  onClose: () => void;
}) {
  const [copied, setCopied] = useState(false);
  const badge = catalogTypeBadges[kind];
  const identity = mcpItemKey(kind, item);
  // Copy the surface-qualified `<slug>/mcp:<op>` call ID when known, falling back to raw protocol identity.
  const copyTarget = callId || identity;
  // A provider title is optional; the canonical call ID remains copyable in either case.
  const title = item.title || item.name;
  /** Confirms copying only after the browser accepts the public capability identifier. */
  async function copyIdentifier() {
    try {
      await navigator.clipboard.writeText(copyTarget);
      setCopied(true);
    } catch {
      // Clipboard denial must not show a false success confirmation.
      setCopied(false);
    }
  }
  return <header className="shrink-0 px-5 pb-5 pt-5 sm:px-8 sm:pt-7">
    <div className="mb-5 flex items-center justify-between gap-3">
      <div className="flex items-center gap-2.5"><span className={`rounded-md border px-2 py-1 text-[10px] font-semibold tracking-wide ${badge.color}`}>{badge.label}</span><span className="text-xs text-slate-500">MCP catalog</span></div>
      <button type="button" onClick={onClose} aria-label="Close MCP details" className="flex h-9 w-9 shrink-0 items-center justify-center rounded-lg text-slate-500 transition-colors hover:bg-slate-100 hover:text-slate-900"><X className="h-4 w-4" /></button>
    </div>
    <div className="flex items-start justify-between gap-4">
      <h2 className="min-w-0 break-words text-xl font-semibold leading-7 tracking-tight sm:text-2xl sm:leading-8">{title}</h2>
      <button type="button" onClick={copyIdentifier} aria-label={callId ? `Copy ${callId}` : "Copy MCP identifier"} title={callId ? `Copy ${callId}` : "Copy MCP identifier"} className="flex h-9 w-9 shrink-0 items-center justify-center rounded-lg border border-slate-200 bg-white text-slate-500 transition-colors hover:bg-slate-50">
        {/* Success changes the icon without moving the title or copy target. */}
        {copied ? <Check className="h-4 w-4" /> : <Copy className="h-4 w-4" />}
      </button>
    </div>
    {/* Show the canonical `<slug>/mcp:<op>` call ID (or raw wire identity when slug is unavailable) cleanly in monospace. */}
    {(callId || title !== identity) && <p className="mt-2 break-all font-mono text-xs leading-5 text-slate-500">{copyTarget}</p>}
    <span role="status" className="sr-only">{copied && "Identifier copied"}</span>
  </header>;
}

/** Keeps keyboard users inside the inspector until they explicitly dismiss it. */
function inspectorKeyboard(event: KeyboardEvent, panel: HTMLElement | null, close: () => void) {
  handleDrawerKeyboard(event, panel, close, {
    selector: 'button:not(:disabled):not([tabindex="-1"]), a[href], summary, [tabindex="0"]',
    includePanelOnShiftTab: true,
    preventEscapeDefault: true,
  });
}

/** Shows only metadata supplied by resource and resource-template definitions. */
function McpResourceFacts({ item }: { item: McpCatalogItem }) {
  const facts = [["URI", item.uri], ["URI template", item.uriTemplate], ["Content type", item.mimeType]].filter(([, value]) => value);
  // Tools and prompts without resource metadata do not reserve an empty details block.
  if (facts.length === 0) return null;
  return <dl className="space-y-4 rounded-xl border border-slate-200 bg-slate-50/50 p-4 text-sm">{facts.map(([label, value]) => <div key={label}><dt className="text-xs font-medium text-slate-500">{label}</dt><dd className="mt-1 break-all font-mono text-slate-800">{value}</dd></div>)}</dl>;
}

/** Displays prompt inputs without rendering or executing the remote prompt. */
function McpPromptArguments({ argumentsList }: { argumentsList?: McpCatalogItem["arguments"] }) {
  // An absent or empty declaration must not invent prompt inputs.
  if (!argumentsList?.length) return null;
  return <section><h3 className="mb-3 text-sm font-semibold text-slate-900">Arguments</h3><div className="divide-y divide-slate-200 overflow-hidden rounded-lg border border-slate-200">{argumentsList.map(/** Preserve each provider-declared argument requirement in the shared marker. */ (argument) => <div key={argument.name} className="p-4"><div className="flex justify-between gap-3"><code className="break-all text-sm text-slate-800">{argument.name}</code>{/* Requirement labels come only from the provider's declaration. */}<span className="text-xs text-slate-500">{argument.required ? <RequiredIndicator accessible /> : "Optional"}</span></div>{/* Arguments may omit descriptive copy. */}{argument.description && <p className="mt-2 whitespace-pre-wrap text-sm text-slate-500">{argument.description}</p>}</div>)}</div></section>;
}

/** Renders the provider JSON Schema once via the shared SchemaViewer without duplicating fields. */
function McpSchema({ title, schema }: { title: string; schema?: Record<string, unknown> }) {
  // Missing schemas are not evidence of an empty input or output contract.
  if (!schema) return null;
  const properties = schema.properties;
  // Count declared top-level properties when the root schema is an object map.
  const fieldCount = properties && typeof properties === "object" && !Array.isArray(properties)
    ? Object.keys(properties).length
    : 0;
  return (
    <section aria-label={`${title} schema`}>
      <h3 className="mb-3 flex items-center gap-2 text-sm font-semibold text-slate-900">
        {title}
        {/* Counts describe declared fields without repeating their definitions outside SchemaViewer. */}
        {fieldCount > 0 && <span className="rounded-md bg-slate-100 px-1.5 py-0.5 text-xs font-medium text-slate-500">{fieldCount}</span>}
      </h3>
      <div className="overflow-x-auto rounded-xl bg-[#161c27] p-4">
        <SchemaViewer schema={schema} serviceId="" componentScope="mcp-catalog" allowRemoteRefs={false} />
      </div>
    </section>
  );
}
