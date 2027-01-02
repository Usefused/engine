import { useEffect, useId, useState, type KeyboardEvent } from "react";
import { ChevronRight } from "lucide-react";
import { Select } from "~/components/forms/Select";
import { ServiceIcon } from "~/components/ServiceIcon";
import EndpointSelectionList from "~/components/EndpointSelectionList";
import WebhookSelectionList from "~/components/WebhookSelectionList";
import type { IntegrationObject, Service, WebhookObject } from "~/lib/api";

type CapabilityTab = "operations" | "events";
interface CompactServiceData { service: Service; integrations: IntegrationObject[]; webhooks: WebhookObject[]; serviceVersions: Array<{ id: string; name: string; header_value?: string }> }
interface Props {
  item: CompactServiceData; selectedOperations: Set<string>; selectedEvents: Set<string>;
  version: string; loaded: boolean; loading: boolean; allowEvents?: boolean;
  expanded?: boolean; onToggleExpanded?: () => void;
  preferEventsVersion?: number; eventNotice?: string;
  onLoad: () => void; onVersion: (version: string) => void;
  onOperation: (id: string) => void; onEvent: (id: string) => void;
  onResource: (id: string, name: string) => void; onMore: (name: string) => void;
  resourceLoading: Record<string, boolean>; resourceMore: Record<string, boolean>;
}

/** Summarizes selected operations and events so collapsed service headers still show active scope. */
function selectionSummary(operations: number, events: number, allowEvents?: boolean): string {
  const parts: string[] = [];
  // Omit zero counts so unselected services stay uncluttered in the collapsed list.
  if (operations > 0) parts.push(`${operations} ${operations === 1 ? "op" : "ops"}`);
  if (allowEvents && events > 0) parts.push(`${events} ${events === 1 ? "event" : "events"}`);
  return parts.join(" · ");
}

/** Resolve the full visible label for the pinned version so tooltip/title exposes long tags cleanly. */
function selectedVersionLabel(versions: CompactServiceData["serviceVersions"], versionId: string): string {
  const active = versions.find((candidate) => candidate.id === versionId) ?? versions[0];
  return active?.header_value || active?.name || "";
}

/** Renders the service card heading, icon, selection summary, optional collapse toggle, and full-width version picker. */
function CompactServiceHeader({ props, id, isExpanded, summary }: { props: Props; id: string; isExpanded: boolean; summary: string }) {
  const { item } = props;
  const versionTitle = selectedVersionLabel(item.serviceVersions, props.version);
  const title = <>
    <ServiceIcon name={item.service.name} iconURL={item.service.icon_url} />
    <div className="min-w-0 flex-1">
      <div className="flex min-w-0 items-center gap-2">
        <h4 title={item.service.canonical_ref ?? undefined} className="min-w-0 truncate text-sm font-semibold text-slate-900">{item.service.name}</h4>
        {/* Surface active count inline so collapsed cards still show selected scope at a glance. */}
        {summary && <span className="shrink-0 rounded-full bg-slate-100 px-2 py-0.5 text-xs font-medium text-slate-600">{summary}</span>}
      </div>
      {item.service.canonical_ref && <p className="truncate font-mono text-[11px] text-slate-400">{item.service.canonical_ref}</p>}
    </div>
  </>;
  return <div className="flex min-w-0 flex-wrap items-center justify-between gap-3">
    {/* Keep the toggle button separate from the version selector so changing versions never collapses the service. */}
    {props.onToggleExpanded ? <button type="button" aria-expanded={isExpanded} aria-controls={`${id}-body`} onClick={props.onToggleExpanded} className="flex min-w-0 flex-1 items-center gap-2.5 text-left">
      <ChevronRight className={`h-4 w-4 shrink-0 text-slate-400 transition-transform ${isExpanded ? "rotate-90" : ""}`} aria-hidden="true" />
      {title}
    </button> : <div className="flex min-w-0 flex-1 items-center gap-2.5">{title}</div>}
    {/* Give the version selector enough width for full dated tags such as 2026-09-30.endive. */}
    {item.serviceVersions.length > 0 && <Select aria-label={`${item.service.name} version`} title={versionTitle} density="compact" value={props.version} onChange={/** Pin every subsequent operation/resource read to the explicitly chosen immutable version. */ (event) => props.onVersion(event.target.value)} className="min-w-[10.5rem] max-w-[18rem] w-auto">
      {item.serviceVersions.map(/** Versions remain exact Registry identities rather than labels resolved at deployment time. */ (version) => <option key={version.id} value={version.id}>{version.header_value || version.name}</option>)}
    </Select>}
  </div>;
}

/** Renders the capability tabs and resource-grouped selection lists inside an expanded service card. */
function CompactServiceBody({ props, id, tab, onTab, onNavigate }: {
  props: Props; id: string; tab: CapabilityTab;
  onTab: (tab: CapabilityTab) => void;
  onNavigate: (event: KeyboardEvent<HTMLDivElement>) => void;
}) {
  const { item } = props;
  // Catalogue rows load their contract explicitly; hydrated source selections are already ready to edit.
  if (!props.loaded) {
    return <button type="button" disabled={props.loading} onClick={props.onLoad} className="mt-3 text-xs font-medium text-[var(--brand-violet)] hover:underline disabled:opacity-50">{props.loading ? "Loading capabilities…" : "Choose capabilities"}</button>;
  }
  return <div className="mt-3 space-y-3">
    <div role="tablist" aria-label={`${item.service.name} capability type`} onKeyDown={onNavigate} className="flex gap-4 border-b border-slate-200">
      <CapabilityTabButton id={id} value="operations" active={tab} label="Operations" count={item.service.endpoint_count ?? item.integrations.length} selected={props.selectedOperations.size} onSelect={onTab} />
      {/* Event selection is available only to callers that explicitly enabled provider ingress capabilities. */}
      {props.allowEvents && <CapabilityTabButton id={id} value="events" active={tab} label="Events" count={item.service.webhook_count ?? item.webhooks.length} selected={props.selectedEvents.size} onSelect={onTab} />}
    </div>
    <div role="tabpanel" id={`${id}-${tab}-panel`} aria-labelledby={`${id}-${tab}-tab`} className="space-y-2">
      {/* Surface attachment coverage mismatches inside Events before the author attempts to compile. */}
      {tab === "events" && props.eventNotice && <p role="note" className="rounded-md border border-amber-200 bg-amber-50 px-2.5 py-2 text-xs text-amber-900">{props.eventNotice}</p>}
      {tab === "operations" ? (
        <EndpointSelectionList
          endpoints={item.integrations}
          selectedIds={props.selectedOperations}
          onToggle={/** Forward the exact toggled operation ID into version-pinned builder state. */ (endpointId) => props.onOperation(endpointId)}
          getId={/** Operations are keyed by their immutable Registry endpoint ID. */ (ep) => ep.id}
          maxHeightClass="max-h-[360px]"
          hasMoreResources={props.resourceMore}
          onLoadMoreResource={props.onMore}
          resourceMetadata={item.service.resources || []}
          loadingResources={props.resourceLoading}
          onResourceExpand={props.onResource}
        />
      ) : (
        <WebhookSelectionList
          webhooks={item.webhooks}
          selectedIds={props.selectedEvents}
          onToggle={/** Forward the exact toggled webhook event ID independently of operations. */ (eventId) => props.onEvent(eventId)}
          getId={/** Provider webhook events are keyed by their immutable event ID. */ (wh) => wh.id}
          maxHeightClass="max-h-[360px]"
        />
      )}
    </div>
  </div>;
}

/** Presents exact-version service capabilities in a clean card with collapsible resource-grouped operations and events. */
export function CompactServiceCapabilities(props: Props) {
  const { item } = props;
  const isExpanded = props.expanded ?? true;
  const preferEvents = Boolean(props.allowEvents && props.preferEventsVersion);
  // Open directly on Events when this service was focused from a webhook registration choice.
  const [tab, setTab] = useState<CapabilityTab>(preferEvents ? "events" : "operations");
  const id = useId();
  const summary = selectionSummary(props.selectedOperations.size, props.selectedEvents.size, props.allowEvents);
  // Re-choosing a webhook for an already-mounted service switches it directly to Events without altering selections.
  useEffect(() => {
    if (preferEvents) {
      setTab("events");
    }
  }, [preferEvents, props.preferEventsVersion]);
  /** Provides native tab-list navigation while keeping one category in the page's tab order. */
  function navigate(event: KeyboardEvent<HTMLDivElement>) {
    const tabs = Array.from(event.currentTarget.querySelectorAll<HTMLButtonElement>('[role="tab"]'));
    const current = tabs.indexOf(event.target as HTMLButtonElement);
    // Only tab buttons own category navigation; ordinary search and checkbox keys remain native.
    if (current < 0) return;
    const direction: Record<string, number> = { ArrowRight: 1, ArrowLeft: -1, Home: -current, End: tabs.length - 1 - current };
    // Unhandled keys retain their normal browser behavior.
    if (!(event.key in direction)) return;
    event.preventDefault();
    const target = tabs[(current + direction[event.key] + tabs.length) % tabs.length];
    target.click(); target.focus();
  }
  return <section aria-label={`${item.service.name} capabilities`} className="min-w-0 rounded-xl border border-slate-200 bg-white p-3.5 shadow-sm">
    <CompactServiceHeader props={props} id={id} isExpanded={isExpanded} summary={summary} />
    {/* Only the active service renders its capability list; collapsed services keep their selections intact. */}
    {isExpanded && <div id={`${id}-body`}><CompactServiceBody props={props} id={id} tab={tab} onTab={setTab} onNavigate={navigate} /></div>}
  </section>;
}

/** Shares accessible category buttons while keeping counts beside the category instead of nested section headers. */
function CapabilityTabButton({ id, value, active, label, count, selected, onSelect }: { id: string; value: CapabilityTab; active: CapabilityTab; label: string; count: number; selected: number; onSelect: (tab: CapabilityTab) => void }) {
  // The active category alone participates in the tab sequence and owns the visible underline.
  const current = active === value;
  return <button type="button" role="tab" id={`${id}-${value}-tab`} aria-controls={`${id}-${value}-panel`} aria-selected={current} tabIndex={current ? 0 : -1} onClick={/** Category changes do not mutate the selected provider capabilities. */ () => onSelect(value)} className={`border-b-2 py-1.5 text-xs font-medium ${current ? "border-slate-900 text-slate-900" : "border-transparent text-slate-400 hover:text-slate-700"}`}>{label} <span className="text-slate-400">{selected}/{count}</span></button>;
}
