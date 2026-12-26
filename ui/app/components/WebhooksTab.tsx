import { ServiceCatalogHeader, ServiceCatalogOptions } from "~/components/integration-details/ServiceCatalogHeader";
import { hasWorkspacePermission } from "~/lib/current-actor-access";
import { useState } from "react";
import { Info, AlertTriangle, Search } from "lucide-react";
import type { IntegrationObject, Service } from "~/lib/api";
import { WebhookRow } from "~/components/EndpointRow";
import { useCurrentActorAccess } from "~/components/access/CurrentActorAccess";

interface Webhook {
  id: string;
  name: string;
  description?: string;
  method?: string;
  request_body?: unknown;
}

interface WebhooksTabProps {
  srv: Service;
  onImport?: () => void;
  setSelectedEndpoint: (ep: IntegrationObject | null) => void;
}

// Keeps provider definitions, receiver navigation, and owner imports together in their service tab.
export default function WebhooksTab({
  srv,
  setSelectedEndpoint,
  onImport,
}: WebhooksTabProps) {
	const [showGuide, setShowGuide] = useState(false);
	const [search, setSearch] = useState("");
  const { access } = useCurrentActorAccess();
  const canCreate = hasWorkspacePermission(access, "app.webhook.create");


  const renderedWebhooks = (srv.webhooks as Webhook[] || []).filter((wh) => {
    const q = search.toLowerCase();
    return !q || wh.name?.toLowerCase().includes(q) || wh.description?.toLowerCase().includes(q);
  });

  return (
    <div className="bg-white rounded-xl border border-slate-200">
      <ServiceCatalogHeader title="Receive events" description="Find a receiving URL or create one for this service.">
        <WebhookActions serviceID={srv.id} canCreate={canCreate} onImport={onImport} />
      </ServiceCatalogHeader>
      <div className="px-5 py-3 border-b border-slate-100 flex items-center justify-between gap-3 flex-wrap">
        <div className="flex w-full min-w-0 items-center gap-3">
          <div className="relative min-w-0 flex-1">
            <Search className="absolute left-2.5 top-1/2 -translate-y-1/2 w-3.5 h-3.5 text-slate-400 pointer-events-none" />
            <input
              type="text"
              placeholder="Search webhooks..."
              value={search}
              onChange={(e) => setSearch(e.target.value)}
              className="w-full text-sm border border-slate-300 rounded-md pl-9 pr-8 py-1.5 focus:outline-none focus:border-slate-500 focus:ring-1 focus:ring-gray-500"
            />
            {search && (
              <button
                onClick={() => setSearch("")}
                className="absolute right-2.5 top-1/2 -translate-y-1/2 text-slate-400 hover:text-slate-600 cursor-pointer"
              >
                ✕
              </button>
            )}
          </div>
          <button
            data-track="toggle_webhook_guide"
            onClick={() => setShowGuide(!showGuide)}
            className={`inline-flex items-center gap-1 text-xs font-semibold transition-colors cursor-pointer ${
              showGuide ? "text-slate-950 underline" : "text-slate-950 hover:text-slate-950 hover:underline"
            }`}
          >
            <Info className="w-3.5 h-3.5" />
            Guide
          </button>
        </div>
      </div>

      {showGuide && (
        <div className="p-5 bg-indigo-50/50 border-b border-indigo-100/50 space-y-3 animate-in fade-in slide-in-from-top-2 duration-200">
          <div>
            <h4 className="text-xs font-bold text-indigo-900 uppercase tracking-wider mb-1 flex items-center gap-1.5">
              <Info className="w-3.5 h-3.5 text-indigo-600" />
              Webhook Normalization Guide
            </h4>
            <p className="text-xs text-indigo-700 leading-relaxed">
              Fused automatically normalizes payloads from incoming webhooks so the generated SDK receives a standard JSON object.
            </p>
          </div>
          <ul className="list-disc pl-4 text-xs text-indigo-700 space-y-1">
            <li><strong>GET Requests</strong>: URL query parameters are parsed and converted to a JSON payload.</li>
            <li><strong>Form Data</strong>: <code className="bg-indigo-100/70 px-1 py-0.5 rounded font-mono text-[10px]">application/x-www-form-urlencoded</code> bodies are converted to JSON.</li>
            <li><strong>Duplicate Keys</strong>: Multiple query parameters or form values with the same key (e.g. <code className="bg-indigo-100/70 px-1 py-0.5 rounded font-mono text-[10px]">?tag=a&tag=b</code>) are packed into a JSON array: <code className="bg-indigo-100/70 px-1 py-0.5 rounded font-mono text-[10px]">"tag": ["a", "b"]</code>.</li>
            <li><strong>Payload Structure</strong>: Webhook events arrive as structured JSON: <code className="bg-indigo-100/70 px-1 py-0.5 rounded font-mono text-[10px]">{`{ body, headers, query, params, path }`}</code>. This makes it clear where values originated (query, header, body, or path params).</li>
          </ul>
          <div className="p-3 bg-amber-50 border border-amber-200 rounded-lg flex gap-2">
            <AlertTriangle className="w-4 h-4 text-amber-600 shrink-0 mt-0.5" />
            <div>
              <h5 className="text-xs font-semibold text-amber-950">GET HMAC Signature Limitation</h5>
              <p className="text-xs text-amber-800 leading-relaxed mt-0.5">
                We do not support HMAC signature verification for GET webhooks because signature logic for GET parameters varies heavily between third-party services. If you require security validation on GET webhooks, please use <strong>Static Token</strong> authentication.
              </p>
            </div>
          </div>
        </div>
      )}

      <div className="divide-y divide-slate-100 mt-2">
        {renderedWebhooks.length > 0 ? (
          renderedWebhooks.map((wh) => (
            <WebhookRow 
              key={wh.id} 
              wh={wh} 
              onClick={() => setSelectedEndpoint({ ...wh, path: wh.name, isWebhook: true } as unknown as IntegrationObject)} 
			  selectable={false}
            />
          ))
        ) : (
          <div className="flex flex-col items-center justify-center gap-3 px-5 py-12 text-center">
            <p className="text-sm text-slate-500">
              {search.trim() ? "No matching webhooks." : "No webhooks defined for this service yet."}
            </p>
            {/* Surface the owner webhook import action directly in the empty state rather than hiding it in Options. */}
            {!search.trim() && onImport && (
              <button type="button" onClick={onImport} className="inline-flex items-center justify-center rounded-lg bg-slate-900 px-4 py-2 text-sm font-medium text-white hover:bg-slate-700 cursor-pointer">
                Import webhooks
              </button>
            )}
          </div>
        )}
      </div>
    </div>
  );
}

/** Separates receiver provisioning grants from the owner's provider-definition import action. */
function WebhookActions({ serviceID, canCreate, onImport }: { serviceID: string; canCreate: boolean; onImport?: () => void }) {
  const actions = [{ label: "View webhook URLs", href: `/integrations/webhooks?service=${encodeURIComponent(serviceID)}` }];
  // Receiving events remains available to actors with the existing provisioning grant.
  if (canCreate) actions.push({ label: "Create webhook", href: `/integrations/webhooks/new?service=${encodeURIComponent(serviceID)}` });
  // Only the owning service route supplies an import command.
  const imports = onImport ? [{ label: "Import webhooks", onSelect: onImport }] : [];
  return <ServiceCatalogOptions actions={[...actions, ...imports]} />;
}
